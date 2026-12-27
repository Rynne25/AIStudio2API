package camoufoxnative

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
)

const countTokensRewriteWindow = 2 * time.Minute

// generateSession 管理单轮界面 Generate 的 proof 通道、正文替换交付与流接收通道
type generateSession struct {
	worker          *Worker
	tab             *chatTab
	requestID       string
	proofChannelID  string
	streamChannelID string
	proofChannel    *bidiChannel
	streamChannel   *bidiChannel
	sentAck         chan string
	targetModel     string
	turn            GenerateTurn

	proofCancel context.CancelFunc
	sentCh      chan protectedMessage
	delivering  atomic.Bool

	mu          sync.Mutex
	bridgeArmed bool
}

func newGenerateSession(worker *Worker, tab *chatTab, requestID string, turn GenerateTurn) (*generateSession, error) {
	proofChannelID := requestID + ":proof"
	proofChannel, err := worker.client.openChannel(proofChannelID)
	if err != nil {
		return nil, err
	}
	bridge := worker.openBridgeStream(requestID)
	proofCtx, proofCancel := context.WithCancel(context.Background())
	session := &generateSession{
		worker:          worker,
		tab:             tab,
		requestID:       requestID,
		proofChannelID:  proofChannelID,
		streamChannelID: requestID,
		proofChannel:    proofChannel,
		streamChannel:   bridge.channel,
		sentAck:         bridge.sentAck,
		targetModel:     generateModel(turn.Body),
		turn:            turn,
		proofCancel:     proofCancel,
		sentCh:          make(chan protectedMessage, 1),
	}
	go func() {
		failSent := func(msg protectedMessage) {
			session.unwatchResponse()
			select {
			case session.sentCh <- msg:
			default:
			}
		}
		msg, err := readProtectedMessage(proofCtx, proofChannel)
		if err != nil {
			if proofCtx.Err() == nil {
				failSent(protectedMessage{Error: err.Error()})
			}
			return
		}
		if msg.Error != "" {
			failSent(msg)
			return
		}
		encodedProof, marshalErr := json.Marshal(msg.Proof)
		if marshalErr != nil {
			failSent(protectedMessage{Error: fmt.Sprintf("编码 proof 失败: %v", marshalErr)})
			return
		}
		head := session.turn.Body[:session.turn.ProofStart]
		tail := session.turn.Body[session.turn.ProofEnd:]
		replaced := make([]byte, 0, len(head)+len(encodedProof)+len(tail))
		replaced = append(replaced, head...)
		replaced = append(replaced, encodedProof...)
		replaced = append(replaced, tail...)
		b64 := base64.StdEncoding.EncodeToString(replaced)
		session.delivering.Store(true)
		deliverCtx, cancelDeliver := context.WithTimeout(proofCtx, 10*time.Second)
		res, deliverErr := worker.chromeCallFunction(deliverCtx, chromeBridgeDeliverBodyFunction, session.streamChannelID, b64)
		cancelDeliver()
		if deliverErr != nil {
			if proofCtx.Err() == nil {
				failSent(protectedMessage{Error: fmt.Sprintf("交付替换正文失败: %v", deliverErr)})
			}
			return
		}
		status, _ := res["value"].(string)
		switch status {
		case "canceled":
			return
		case "missing":
			failSent(protectedMessage{Error: "浏览器流式响应桥未安装"})
			return
		case "resumed":
			msg.Sent = true
			select {
			case session.sentCh <- msg:
			default:
			}
			return
		}
		select {
		case ackErr := <-session.sentAck:
			if ackErr != "" {
				failSent(protectedMessage{Error: ackErr})
				return
			}
			msg.Sent = true
			select {
			case session.sentCh <- msg:
			default:
			}
		case <-proofCtx.Done():
		}
	}()
	return session, nil
}

// unwatchResponse 清理浏览器主窗口流式桥中本轮登记的上下文监听、挂起请求与活动流
func (session *generateSession) unwatchResponse() {
	session.mu.Lock()
	armed := session.bridgeArmed
	session.bridgeArmed = false
	session.mu.Unlock()
	if !armed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = session.worker.chromeCallFunction(ctx, chromeBridgeUnarmFunction, session.tab.contextID, session.streamChannelID)
	session.worker.releaseArmedGenerate(session.tab.contextID)
}

func (session *generateSession) abort() {
	session.proofCancel()
	session.worker.client.closeChannel(session.proofChannelID)
	session.worker.closeBridgeStream(session.streamChannelID)
	session.unwatchResponse()
}

func (session *generateSession) closeProof() {
	session.proofCancel()
	session.worker.client.closeChannel(session.proofChannelID)
}

// generateResponseBody 读取浏览器主窗口界面层流式转发的明文响应正文，检测函数调用标记并在关闭时释放标签页与延迟降帧
type generateResponseBody struct {
	ctx     context.Context
	cancel  context.CancelFunc
	session *generateSession
	stop    func() error
	release func(completed, call bool)

	// mu 保护其后各字段
	mu sync.Mutex
	responseChunks
	closed bool
}

func (body *generateResponseBody) Read(target []byte) (int, error) {
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return 0, io.ErrClosedPipe
	}
	for len(body.buffer) == 0 && !body.done {
		value, err := body.session.streamChannel.next(body.ctx)
		if err := body.ctx.Err(); err != nil {
			return 0, err
		}
		if err != nil {
			body.done = true
			body.session.unwatchResponse()
			body.session.worker.closeBridgeStream(body.session.streamChannelID)
			return 0, err
		}
		if !strings.HasPrefix(value, "{") {
			if err := body.decode(value); err != nil {
				return 0, err
			}
			continue
		}
		err = body.control(value)
		if body.done {
			body.session.worker.closeBridgeStream(body.session.streamChannelID)
		}
		if err != nil {
			return 0, err
		}
	}
	return body.take(target)
}

func (body *generateResponseBody) Close() error {
	body.cancel()
	body.mu.Lock()
	if body.closed {
		body.mu.Unlock()
		return nil
	}
	body.closed = true
	done, completed, call := body.done, body.completed, body.call
	body.mu.Unlock()
	if body.release != nil {
		defer body.release(completed, call)
	}
	if done {
		return nil
	}
	body.session.unwatchResponse()
	body.session.worker.closeBridgeStream(body.session.streamChannelID)
	if body.stop != nil {
		return body.stop()
	}
	return nil
}

const generateCancelFunction = `(page, id) => page.requests?.get(id)?.cancel()`

// Generate 在标签页界面运行一轮 GenerateContent
// 页面应用自己取 proof、构造请求头并发出请求，发送时正文换成 turn 的正文
// 最后一个 user 轮次是函数结果时，在最后一轮是其所回应函数调用的标签页中运行
// 一轮成功完成后在后台新开对话，回答为函数调用时留在当前对话；上游返回错误时下一轮在当前对话中继续
// 全部标签页都在运行对话时在新标签页中载入官网页面
func (worker *Worker) Generate(ctx context.Context, turn GenerateTurn) (response *ProtectedResponse, err error) {
	shown := worker.showRequest(ctx, generatingText(generateModel(turn.Body)))
	defer func() { shown(response, err) }()
	contents := turn.Contents
	if len(contents) == 0 {
		contents, err = generateContents(turn.Body)
		if err != nil {
			return nil, err
		}
	}
	prompt, ok := GeneratePrompt(turn.Body)
	if !ok && turn.Result == "" {
		if GenerateAttachments(turn.Body) == 0 {
			return nil, errors.New("GenerateContent 最后一个轮次不是带文本、附件或函数结果的 user 轮次")
		}
		prompt = "."
	}
	lockStarted := time.Now()
	turn.report(StepAcquireTab)
	if err := worker.checkResponding(ctx); err != nil {
		return nil, err
	}
	acquireCtx, cancel := context.WithTimeout(ctx, chatAcquireTimeout)
	defer cancel()
	var tab *chatTab
	model := generateModel(turn.Body)
	if turn.Result != "" {
		tab, err = worker.acquireFunctionChat(contents)
	} else {
		tab, err = worker.acquireChat(acquireCtx, model)
	}
	var unboost func()
	if err == nil {
		if unboost, err = worker.boostFrames(acquireCtx); err != nil {
			worker.releaseChat(tab, false)
		}
	}
	if err != nil {
		if ctx.Err() == nil && acquireCtx.Err() != nil {
			err = fmt.Errorf("%w: %w", stepTimeout(StepAcquireTab, chatAcquireTimeout), err)
		}
		return nil, err
	}
	prooftime.Observe(ctx, prooftime.Lock, time.Since(lockStarted))
	response, err = worker.generate(ctx, tab, unboost, turn, contents, prompt)
	if err != nil {
		worker.releaseChat(tab, false)
	}
	return response, err
}

// generate 在已取得并提高了刷新帧率的标签页上运行一轮对话并等待响应头，失败时立即调用 unboost，成功后推迟至响应结束 responseUnboostDelay 后再降帧率
func (worker *Worker) generate(ctx context.Context, tab *chatTab, unboost func(), turn GenerateTurn, contents []json.RawMessage, prompt string) (*ProtectedResponse, error) {
	requestID := rand.Text()
	session, err := newGenerateSession(worker, tab, requestID, turn)
	if err != nil {
		unboost()
		return nil, fmt.Errorf("界面运行 GenerateContent: %w", err)
	}
	tab.activeGen.Store(session)
	inputStarted := time.Now()
	if err := worker.acquireArmedGenerate(ctx, tab.contextID); err != nil {
		tab.activeGen.CompareAndSwap(session, nil)
		unboost()
		session.abort()
		return nil, fmt.Errorf("界面运行 GenerateContent: %w", err)
	}
	turn.report(StepLockInput)
	if err := worker.lockInputWithin(ctx, inputLockTimeout); err != nil {
		tab.activeGen.CompareAndSwap(session, nil)
		unboost()
		session.abort()
		worker.releaseArmedGenerate(tab.contextID)
		if ctx.Err() == nil {
			err = stepTimeout(StepLockInput, inputLockTimeout)
		}
		return nil, err
	}
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(inputStarted))
	turned := make(chan error, 1)
	go func() {
		defer worker.unlockInput()
		// input 是界面操作使用的上下文，只在 turnInputTimeout 到期时结束；turnCtx 是它的子上下文，另随 ctx 结束
		input, cancelInput := context.WithTimeoutCause(context.WithoutCancel(ctx), turnInputTimeout, errTurnInputTimeout)
		turnCtx, cancelTurn := context.WithCancelCause(input)
		stop := context.AfterFunc(ctx, func() { cancelTurn(context.Cause(ctx)) })
		current := StepSelectTab
		err := worker.startTurn(turnCtx, input, tab, turn, contents, prompt, requestID, func(step GenerateStep) {
			current = step
			turn.report(step)
		})
		if err != nil && context.Cause(input) == errTurnInputTimeout {
			err = fmt.Errorf("%w: %w", stepTimeout(current, turnInputTimeout), err)
		}
		stop()
		cancelTurn(nil)
		cancelInput()
		turned <- err
	}()
	sent, err := worker.waitSent(ctx, tab, turn, requestID, session.sentCh, turned)
	if err != nil {
		tab.activeGen.CompareAndSwap(session, nil)
		unboost()
		session.abort()
		worker.releaseArmedGenerate(tab.contextID)
		prooftime.Observe(ctx, prooftime.Interaction, time.Since(locked))
		abandonErr := worker.abandonProtectedRequest(ctx, tab.contextID, tab.page, requestID, err)
		if session.delivering.Load() {
			return nil, errors.Join(abandonErr, worker.stopTurn(tab))
		}
		return nil, abandonErr
	}
	tab.activeGen.CompareAndSwap(session, nil)
	worker.releaseArmedGenerate(tab.contextID)
	session.closeProof()
	turn.report(StepSent)
	sent.observe(ctx, locked)
	worker.mu.Lock()
	tab.contents = nil
	tab.rerunContents = nil
	tab.unsent = false
	tab.awaitingFunctionUntil = time.Time{}
	worker.mu.Unlock()
	status, header, err := readResponseHead(ctx, session.streamChannel)
	if err != nil {
		unboost()
		session.abort()
		return nil, errors.Join(err, worker.stopTurn(tab))
	}
	bodyCtx, cancelBody := context.WithCancel(ctx)
	return &ProtectedResponse{
		StatusCode: status,
		Header:     header,
		Proof:      sent.Proof,
		Body: &generateResponseBody{
			ctx: bodyCtx, cancel: cancelBody, session: session,
			stop: func() error { return worker.stopTurn(tab) },
			release: func(completed, call bool) {
				ok := completed && status == http.StatusOK
				worker.mu.Lock()
				if ok {
					tab.contents = contents
					tab.rerunContents = nil
					if call {
						tab.awaitingFunctionUntil = time.Now().Add(functionTabReserveDuration)
					} else {
						tab.awaitingFunctionUntil = time.Time{}
					}
				} else {
					if status == http.StatusOK && !completed {
						tab.rerunContents = contents
					} else {
						tab.rerunContents = nil
					}
					tab.awaitingFunctionUntil = time.Time{}
				}
				worker.mu.Unlock()
				worker.releaseChat(tab, ok && !call)
				worker.unboostAfter(unboost, responseUnboostDelay)
			},
		},
	}, nil
}

var errTurnInputTimeout = errors.New("界面输入超时")

// startTurn 在已持有 inputMu 的前提下完成单轮界面操作：关闭已知弹层、按需新开对话与粘贴提示词（或提交函数结果），
// 安装钩子后以可信指针点击 Run 或 Rerun；input 控制不可中断的单步界面操作，ctx 取消只在步骤间生效
func (worker *Worker) startTurn(ctx, input context.Context, tab *chatTab, turn GenerateTurn, contents []json.RawMessage, prompt string, requestID string, step func(GenerateStep)) error {
	client := worker.client
	step(StepSelectTab)
	if err := worker.selectChat(input, tab); err != nil {
		return err
	}
	preflight, err := readTurnPreflight(ctx, client, tab.contextID)
	if err != nil {
		return err
	}
	var dismissed int
	var promptFocusedKnown bool
	var promptFocused bool
	if preflight.Running {
		if err := client.waitFor(ctx, tab.contextID, `!`+generationRunningExpression, 15*time.Second); err != nil {
			return fmt.Errorf("等待上一轮生成结束: %w", err)
		}
		dismissed, err = dismissKnownOverlays(input, client, tab.contextID)
		if err != nil {
			return err
		}
	} else {
		dismissed, err = dismissOverlaySelectors(input, client, tab.contextID, preflight.Overlays)
		if err != nil {
			return err
		}
		if dismissed == 0 {
			promptFocusedKnown = true
			promptFocused = preflight.Focused
		}
	}
	worker.mu.Lock()
	previous := tab.contents
	rerunPrevious := tab.rerunContents
	unsent := tab.unsent
	action := nextChatAction(previous, contents)
	hovered := tab.runHovered && dismissed == 0
	tab.runHovered = false
	if unsent && action == chatRerun {
		action = chatNew
	}
	worker.mu.Unlock()
	if turn.Result != "" {
		return worker.submitResult(ctx, input, tab, turn, requestID, step)
	}
	if action == chatContinue && previous == nil && !unsent && rerunPrevious != nil && nextChatAction(rerunPrevious, contents) == chatRerun {
		if hasRerun, err := client.evaluateBool(ctx, tab.contextID, `Boolean(document.querySelector('`+rerunButtonSelector+`'))`); err == nil && hasRerun {
			action = chatRerun
		}
	}
	if action == chatNew {
		hovered = false
		promptFocusedKnown = false
		if err := ctx.Err(); err != nil {
			return err
		}
		step(StepNewChat)
		if err := worker.newChat(input, tab); err != nil {
			return err
		}
	}
	if model := generateModel(turn.Body); model != "" {
		worker.mu.Lock()
		tab.desiredModel = model
		worker.mu.Unlock()
	}
	if action != chatRerun {
		if err := ctx.Err(); err != nil {
			return err
		}
		step(StepPastePrompt)
		if !promptFocusedKnown {
			focused, err := client.evaluate(input, tab.contextID, promptFocusedExpression)
			if err != nil {
				return fmt.Errorf("检查官网输入框焦点: %w", err)
			}
			promptFocused = focused["value"] == true
		}
		if !promptFocused {
			hovered = false
			if err := worker.click(input, tab.contextID, promptBoxSelector, "", "官网输入框", pointerMoveDuration); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		worker.mu.Lock()
		unsent := tab.unsent
		tab.unsent = true
		worker.mu.Unlock()
		if unsent {
			if err := pressKeys(input, client, tab.contextID, selectAllKeyActions(client.rhythmFor(tab.contextID).Sample())); err != nil {
				return fmt.Errorf("全选官网输入框中未发出的输入: %w", err)
			}
		}
		if err := pastePrompt(input, client, tab.contextID, promptHead(normalizePromptForPaste(prompt))); err != nil {
			return err
		}
		step(StepWaitRunnable)
		if err := worker.waitRunnable(ctx, tab); err != nil {
			return fmt.Errorf("等待官网 Run 按钮启用: %w", err)
		}
	}
	if err := worker.arm(ctx, tab, turn, requestID); err != nil {
		return err
	}
	if action == chatRerun {
		step(StepClickRerun)
		if _, err := client.pointer(input, tab.contextID, lastTurnSelector, "", false, pointerMoveDuration); err != nil {
			return fmt.Errorf("指针移到最后一轮: %w", err)
		}
		if err := client.waitFor(ctx, tab.contextID, `Boolean(document.querySelector('`+rerunButtonSelector+`'))`, 5*time.Second); err != nil {
			return fmt.Errorf("等待官网 Rerun 按钮: %w", err)
		}
		return worker.clickArmed(ctx, tab, requestID, rerunButtonSelector, "官网 Rerun 按钮", rerunMoveDuration(client.rhythmFor(tab.contextID).Sample()))
	}
	step(StepClickRun)
	return worker.clickArmedAt(ctx, tab, requestID, runButtonSelector, "官网 Run 按钮", hovered, pointerMoveDuration)
}

func (worker *Worker) clickArmed(ctx context.Context, tab *chatTab, requestID, selector, name string, move int) error {
	return worker.clickArmedAt(ctx, tab, requestID, selector, name, false, move)
}

// clickArmedAt 在已安装钩子的标签页上点击目标按钮；hovered 为真且指针仍在按钮可见矩形内时原地点击，否则沿微弧移动 move 毫秒后点击
// ctx 在点击前已结束时不点击；点击期间结束时通知页面拦截未落下的点击并返回 ctx 错误
func (worker *Worker) clickArmedAt(ctx context.Context, tab *chatTab, requestID, selector, name string, hovered bool, move int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var cancelErr error
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(canceled)
		cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := worker.client.callFunction(cancelCtx, tab.contextID, generateCancelFunction, tab.page, requestID); err != nil {
			cancelErr = fmt.Errorf("让页面拦下点击%s: %w", name, err)
		}
	})
	clickCtx := context.WithoutCancel(ctx)
	var err error
	if hovered {
		err = worker.clickHovered(clickCtx, tab.contextID, selector, "", name, move)
	} else {
		err = worker.click(clickCtx, tab.contextID, selector, "", name, move)
	}
	if !stop() {
		<-canceled
		return errors.Join(err, ctx.Err(), cancelErr)
	}
	return err
}

// arm 在已占有标签页 GenerateContent 路由槽的前提下并行安装页面钩子与主窗口流式桥监听
// 当目标模型与页面当前模型不一致时，同步登记伴随 CountTokens 的模型改写规则
func (worker *Worker) arm(ctx context.Context, tab *chatTab, turn GenerateTurn, requestID string) error {
	session := tab.activeGen.Load()
	if session == nil {
		return errors.New("安装界面运行钩子: 缺少活动会话")
	}
	if err := worker.ensureChromeStreamBridge(ctx); err != nil {
		return err
	}
	worker.mu.Lock()
	needCountRewrite := session.targetModel != "" && tab.model != session.targetModel
	worker.mu.Unlock()
	countModel := ""
	countTTL := 0
	if needCountRewrite {
		countModel = session.targetModel
		countTTL = int(countTokensRewriteWindow.Milliseconds())
	}
	session.mu.Lock()
	session.bridgeArmed = true
	session.mu.Unlock()
	tasks := []func() error{
		func() error {
			if _, err := worker.chromeCallFunction(ctx, chromeBridgeArmFunction, tab.contextID, session.streamChannelID, countModel, countTTL); err != nil {
				return fmt.Errorf("登记浏览器流式响应监听: %w", err)
			}
			return nil
		},
		func() error {
			if _, err := worker.client.callFunction(ctx, tab.contextID, generateArmFunction, tab.page, requestID, turn.Digest, bidiChannelArgument(session.proofChannelID)); err != nil {
				return fmt.Errorf("安装界面运行钩子: %w", err)
			}
			return nil
		},
	}
	if err := parallel(tasks...); err != nil {
		session.unwatchResponse()
		return err
	}
	return nil
}
