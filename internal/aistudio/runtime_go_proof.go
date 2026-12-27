package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/waa"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (runtime *goWAARuntime) refreshVM() *vmRefresh {
	if runtime.refreshing != nil {
		return runtime.refreshing
	}
	ctx, cancel := context.WithTimeout(context.Background(), vmRefreshTimeout)
	refresh := &vmRefresh{done: make(chan struct{}), cancel: cancel}
	runtime.refreshing = refresh
	previous := runtime.vm
	go func() {
		defer cancel()
		vm, err := runtime.nextVM(ctx, previous)
		runtime.vmMu.Lock()
		defer runtime.vmMu.Unlock()
		switch {
		case err != nil:
			slog.Warn("WAA SpiderMonkey VM 刷新失败", "error", err)
		case runtime.closed:
			runtime.closeVM(vm)
			err = errors.New("SpiderMonkey WAA runtime 已关闭")
		default:
			if previous != nil {
				runtime.closeVM(previous)
			}
			runtime.vm = vm
			runtime.scheduleRefresh()
		}
		refresh.err = err
		runtime.refreshing = nil
		close(refresh.done)
	}()
	return refresh
}

// nextVM 以旧 VM 的无绑定 snapshot 调用 Waa/Create 并返回静置后的新 VM，没有旧 VM 时按首次载入创建
func (runtime *goWAARuntime) nextVM(ctx context.Context, previous *waa.Runtime) (*waa.Runtime, error) {
	if runtime.options.RefreshCookies != nil {
		if err := runtime.options.RefreshCookies(ctx); err != nil {
			return nil, err
		}
	}
	var refresh []string
	if previous != nil {
		snapshot, err := previous.RefreshSnapshot(ctx)
		if err != nil {
			snapshot = "E:UCE"
		}
		runtime.flushVMStreamz(ctx, previous)
		refresh = []string{runtime.interpreterHash, snapshot}
	}
	ctx = withResend(ctx)
	challenge, err := runtime.createChallenge(ctx, refresh)
	if err != nil {
		return nil, err
	}
	vm, err := runtime.startVM(ctx, challenge)
	if err != nil {
		return nil, err
	}
	if err := settle(ctx, vm.Settle); err != nil {
		runtime.closeVM(vm)
		return nil, err
	}
	return vm, nil
}

// Proof 同步页面提示词后为 SHA-256 digest 生成 fresh WAA proof
func (runtime *goWAARuntime) Proof(ctx context.Context, digest string, prompt string) (string, error) {
	return runtime.proof(ctx, digest, prompt, proofSync, 0, nil, nil)
}

// SubmitProof 在 rounds 轮对话末轮函数调用块中点击响应框、粘贴 result 并提交
// 随后为 SHA-256 digest 生成 fresh WAA proof
func (runtime *goWAARuntime) SubmitProof(ctx context.Context, digest string, result string, rounds int) (string, error) {
	return runtime.proof(ctx, digest, result, proofSubmit, rounds, nil, nil)
}

// RunProof 为 SHA-256 digest 生成 GenerateContent 的 fresh WAA proof，返回 proof 与粘贴进页面的提示词
// ctx 带 pageRerunKey 且本页面点过 Run 时点击最后一轮的 Rerun，其余粘贴 prompt 后点击 Run
// prompt 为空时取 body 最后一个 user 轮次的文本；body 的对话不接着本页上一次的对话时先点 New chat
// 因空闲不够没有做的插入附件操作步数计入这次取 proof 的跳过步数
func (runtime *goWAARuntime) RunProof(ctx context.Context, digest string, prompt string, body []byte) (string, string, error) {
	prooftime.Skip(ctx, int(runtime.skippedInserts.Swap(0)))
	if _, rerun := ctx.Value(pageRerunKey{}).(int); rerun && !runtime.pointer.Clicked().IsZero() {
		proof, err := runtime.proof(ctx, digest, "", proofSync, 0, nil, nil)
		return proof, "", err
	}
	meta := bodyMetaFrom(ctx)
	if prompt == "" {
		if meta != nil {
			prompt = meta.LastUserPrompt
		} else {
			prompt, _ = camoufoxnative.GeneratePrompt(body)
		}
	}
	var contents []json.RawMessage
	if meta != nil {
		contents = meta.Contents
	} else {
		contents = generateContents(body)
	}
	proof, err := runtime.proof(ctx, digest, prompt, proofRun, 0, runtime.settingStepsMeta(body, meta), contents)
	return proof, prompt, err
}

// generateContents 返回 GenerateContent 正文中的对话轮次
func generateContents(body []byte) []json.RawMessage {
	var contents []json.RawMessage
	if fields, ok := wireArray(body); ok && len(fields) > 1 {
		contents, _ = wireArray(fields[1])
	}
	return contents
}

// userGestureKey 标记 proof 所属请求在官网由页面上的点击或按键触发
type userGestureKey struct{}

// pageRerunKey 标记 GenerateContent 是账户页面再次运行同一对话，与官网点击最后一轮的 Rerun 相同，取值为对话的轮数
type pageRerunKey struct{}

// proofInput 是取 proof 前在页面上的界面操作
type proofInput int

const (
	// proofSync 只同步页面提示词，或在本页点过 Run 后点击最后一轮的 Rerun
	proofSync proofInput = iota
	// proofRun 粘贴提示词并点击 Run
	proofRun
	// proofSubmit 在函数调用块中粘贴函数结果并点击提交
	proofSubmit
)

// proof 以当前 VM 生成 fresh WAA proof
// input 为 proofRun 时依次点 New chat（页面上一次的对话不接到 contents 时，空闲放不下时不做）、做 settings 中的各组运行设置、
// 写入提示词并以可信鼠标点击 Run；为 proofSubmit 时在 submitted 轮对话最后一轮的函数调用块中粘贴函数结果并点击提交
// ctx 带 pageRerunKey 且本页面点过 Run 时点击最后一轮的 Rerun，其余 ctx 带 userGestureKey 的请求先记录一次用户操作
// VM 到期时等待后台重建完成，等待随 ctx 结束
func (runtime *goWAARuntime) proof(ctx context.Context, digest string, prompt string, input proofInput, submitted int, settings [][]waa.SettingStep, contents []json.RawMessage) (string, error) {
	lockStarted := time.Now()
	runtime.vmMu.Lock()
	defer runtime.vmMu.Unlock()
	prooftime.Observe(ctx, prooftime.Lock, time.Since(lockStarted))
	for !runtime.closed && (runtime.vm == nil || !time.Now().Before(runtime.vmExpires)) {
		refresh := runtime.refreshVM()
		runtime.vmMu.Unlock()
		refreshStarted := time.Now()
		select {
		case <-refresh.done:
		case <-ctx.Done():
		}
		prooftime.Observe(ctx, prooftime.Refresh, time.Since(refreshStarted))
		lockStarted = time.Now()
		runtime.vmMu.Lock()
		prooftime.Observe(ctx, prooftime.Lock, time.Since(lockStarted))
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if refresh.err != nil {
			return "", refresh.err
		}
	}
	if runtime.closed {
		return "", errors.New("SpiderMonkey WAA runtime 已关闭")
	}
	vm := runtime.vm
	rounds, rerun := ctx.Value(pageRerunKey{}).(int)
	rerun = rerun && !runtime.pointer.Clicked().IsZero()
	run := input == proofRun
	if gesture, _ := ctx.Value(userGestureKey{}).(bool); gesture && input == proofSync && !rerun {
		activateStarted := time.Now()
		if err := vm.Activate(ctx); err != nil {
			return "", err
		}
		prooftime.Observe(ctx, prooftime.Interaction, time.Since(activateStarted))
	}
	var proof string
	var err error
	switch {
	case run:
		var newChat func(opened, confirmed time.Time)
		if len(contents) > 0 && camoufoxnative.StartsNewChat(runtime.chat, contents) {
			newChat = runtime.newChat
		}
		proof, err = vm.RunProofAfter(ctx, digest, prompt, newChat, settings, pickedPause)
	case input == proofSubmit:
		proof, err = vm.SubmitProof(ctx, digest, prompt, submitted)
	case rerun:
		proof, err = vm.RerunProof(ctx, digest, rounds)
	default:
		proof, err = vm.Proof(ctx, digest, prompt)
	}
	go runtime.flushVMStreamz(context.Background(), vm)
	if err != nil {
		return "", fmt.Errorf("生成 fresh WAA proof: %w", err)
	}
	switch {
	case run || rerun:
		if len(contents) > 0 || rerun {
			runtime.running = vm
			runtime.elements.press(runtime.pointer.Clicked(), rerun)
			if run {
				runtime.analytics.clicked(runtime.pointer.Clicked())
			}
		}
	case input == proofSubmit:
		runtime.running = vm
		runtime.elements.submit()
	}
	if !strings.HasPrefix(proof, "!") {
		return "", errors.New("fresh WAA proof 前缀无效")
	}
	return proof, nil
}

// newChatRoute 是官网点确认框的 Discard and continue 到页面渲染新对话页、提示词输入框取得焦点的间隔
const newChatRoute = 383 * time.Millisecond

// newChat 记录在 opened 点击 New chat、在 confirmed 点击 Discard and continue 后的新对话切换：清空本页对话并通知元素日志、vitals 与 GA4（加 newChatRoute）
// 在取 proof 的界面操作回调中调用，调用方持有 vmMu
func (runtime *goWAARuntime) newChat(opened, confirmed time.Time) {
	route := confirmed.Add(newChatRoute)
	runtime.chat = nil
	if runtime.elements != nil {
		runtime.elements.newChat(opened, confirmed, route)
	}
	if runtime.vitals != nil {
		runtime.vitals.route()
	}
	runtime.analytics.newChat(route)
	if text := systemText(runtime.settings.system); text != "" {
		runtime.settings.countSystem(route.Add(systemKeptDelay), text, runtime.elements.pageModel())
	}
}

// PageCatalog 返回页面载入时 GetLoggingContext、GetAiStudioBenefitTier 与 ListModels 的响应正文
func (runtime *goWAARuntime) PageCatalog() camoufoxnative.PageCatalog {
	return runtime.pageCatalog
}

// PageModel 返回页面当前选中的模型短名（不含 models/ 前缀）
func (runtime *goWAARuntime) PageModel() string {
	if runtime.elements != nil {
		if model := strings.TrimPrefix(runtime.elements.pageModel(), "models/"); model != "" {
			return model
		}
	}
	return strings.TrimPrefix(runtime.pageModel, "models/")
}

// loadGallery 在主体渲染后每页至多一次请求 GetAppletGalleryConfig 并曝光示例应用
func (runtime *goWAARuntime) loadGallery(ctx context.Context, apiKey string, visitID string) {
	runtime.galleryOnce.Do(func() {
		runtime.startBackground(ctx, func(bg context.Context) {
			pauseContext(bg, time.Duration(150+rand.IntN(250))*time.Millisecond)
			if bg.Err() != nil {
				return
			}
			ext := runtime.currentLoggingExtension()
			if ext != "" {
				published := runtime.loggingExtensionAt.Load()
				if published == 0 || time.Since(time.Unix(0, published)) < 100*time.Millisecond {
					ext = ""
				}
			}
			body := runtime.sendPageRPCs(bg, apiKey, visitID, ext, []pageRPC{{"GetAppletGalleryConfig", "[]"}})[0]
			if len(body) > 0 && runtime.elements != nil {
				runtime.elements.gallery(parseGalleryApplets(body))
			}
		})
	})
}

// ProtocolHeaders 返回官网 GenerateContent 的六个公共头
func (runtime *goWAARuntime) ProtocolHeaders(ctx context.Context) (http.Header, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return runtime.headers.Clone(), nil
}

// SendProtected 以官网页面 XHR 的 Firefox 请求形状流式发送受保护请求
// 点击 Run/Rerun 后的 GenerateContent 在响应头到达与正文关闭时派发元素替换事件，并记录回答占位与结束日志
func (runtime *goWAARuntime) SendProtected(ctx context.Context, rawURL string, headers http.Header, protected protectedBody) (*camoufoxnative.ProtectedResponse, error) {
	body := protected.data
	request := headers.Clone()
	request.Set("Accept", "*/*")
	request.Set("Referer", aiStudioOrigin+"/")
	request.Set("Origin", aiStudioOrigin)
	request.Set("Sec-Fetch-Dest", "empty")
	request.Set("Sec-Fetch-Mode", "cors")
	request.Set("Sec-Fetch-Site", "same-site")
	request.Del("Cookie")
	followUp, counting := followUpFrom(ctx)
	var running *waa.Runtime
	var turn *pageTurn
	if strings.HasSuffix(rawURL, "/GenerateContent") {
		meta := bodyMetaFrom(ctx)
		runtime.vmMu.Lock()
		running, runtime.running = runtime.running, nil
		if running != nil {
			if running.LastProofAsync() {
				request.Del("Priority")
			}
			if meta != nil {
				runtime.chat = meta.Contents
			} else {
				runtime.chat = generateContents(body)
			}
		}
		system := runtime.settings.systemCount
		if running != nil {
			runtime.settings.systemCount = systemCount{}
		}
		runtime.vmMu.Unlock()
		if running != nil && system.body != nil {
			companion := request.Clone()
			companion.Del("Priority")
			runtime.countChip(ctx, system.body, func(bg context.Context, body []byte) ([]byte, error) {
				pauseContext(bg, time.Until(system.due))
				return runtime.drain(runtime.do(bg, http.MethodPost, makerSuiteRPCURL+"CountTokens", body, companion)), nil
			})
		}
		turn = runtime.elements.turnMeta(body, meta, counting)
		if turn != nil {
			turn.started()
			runtime.surveyStarted(turn)
		}
		runtime.readAttachedMeta(ctx, body, meta)
	}
	if counting {
		companion := request.Clone()
		companion.Del("Priority")
		runtime.afterBackground(ctx, followUp.Delay, func(bg context.Context) {
			counted := runtime.drain(runtime.do(bg, http.MethodPost, followUp.URL, followUp.Body, companion))
			if turn != nil {
				count, _ := ParseTokenCount(bytes.NewReader(counted))
				turn.count(time.Now(), int(count.InputTokens))
			}
		})
	}
	sendCtx := ctx
	if onSent := camoufoxnative.ProtectedSent(ctx); onSent != nil {
		sendCtx = withRequestWroteHeaders(sendCtx, onSent)
	}
	response, err := runtime.send(sendCtx, http.MethodPost, rawURL, &protected, request)
	if running != nil && (err != nil || response.StatusCode != http.StatusOK) {
		runtime.vmMu.Lock()
		runtime.chat = nil
		runtime.vmMu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	if running == nil {
		return &camoufoxnative.ProtectedResponse{StatusCode: response.StatusCode, Header: response.Header, Body: response.Body}, nil
	}
	go running.Replaced(context.Background())
	return &camoufoxnative.ProtectedResponse{StatusCode: response.StatusCode, Header: response.Header, Body: &runningBody{ReadCloser: response.Body, vm: running, turn: turn, runtime: runtime}}, nil
}

// runningBody 包装点击 Run、Rerun 或提交函数结果后的 GenerateContent 响应正文
// 读取时按首个思考/函数调用 Part 与正文增量更新界面元素日志与 VM 滚动事件
// 关闭时派发指针下元素替换事件，取末尾 usage 记录回答结束，并按是否读至 EOF 处理页面问卷
type runningBody struct {
	io.ReadCloser
	vm *waa.Runtime
	// turn 是这次回答的界面元素日志，页面日志已关闭时为 nil
	turn *pageTurn
	once sync.Once
	// tail 是读到的最后 runningTailSize 个字节，用于查找跨读取边界的思考 Part 与最后一帧的 usage
	tail []byte
	// thought 表示已读到思考 Part，call 表示已读到函数调用 Part，text 表示已读到思考之后的回答正文 Part，blank 表示已读到没有其余字段的空正文 Part
	thought, call, text, blank bool
	// reads 是读到数据的次数，textFrom 是 tail 中查找回答正文 Part 的起点，answerFrom 是 tail 中取回答正文增量的起点
	reads, textFrom, answerFrom int
	// runtime 是发出这次 GenerateContent 的页面，ended 表示正文已读到结尾
	runtime *goWAARuntime
	ended   bool
}

// runningTailSize 是响应正文保留的末尾字节数，覆盖最后一帧 usage 之后的字段
const runningTailSize = 8 << 10

var (
	// thoughtPartMarker 是响应流中思考文本 Part 在文本之后的字段：十个空字段后 thought 为 1
	thoughtPartMarker = []byte(`",null,null,null,null,null,null,null,null,null,null,1`)
	// blankPartMarker 是响应帧中文本为空且没有其余字段的 Part，Gemma 的回答以它结尾，Gemini 的思考签名 Part 在空文本后还有字段
	blankPartMarker = []byte(`[[[[[[null,""]]`)
	// frameUsagePattern 匹配响应帧 candidates 之后 usage 的输入、可见输出与总 token 数
	frameUsagePattern = regexp.MustCompile(`,null,\[(\d+),(\d*|null),(\d+)`)
)

// Read 读取响应正文并识别首个思考 Part、首个函数调用 Part 与首个正文 Part
// 正文增长触发滚动条估算，非思考阶段的其余后续读取向 VM 派发静止指针下元素变化事件
func (body *runningBody) Read(buffer []byte) (int, error) {
	read, err := body.ReadCloser.Read(buffer)
	body.ended = body.ended || err == io.EOF
	if read > 0 && body.turn != nil {
		start := len(body.tail)
		body.tail = append(body.tail, buffer[:read]...)
		scrolled := body.reads > 0
		body.reads++
		if !body.thought && bytes.Contains(body.tail[max(start-len(thoughtPartMarker)+1, 0):], thoughtPartMarker) {
			body.thought, scrolled = true, false
			body.turn.thought(time.Now())
		}
		if !body.call && bytes.Contains(body.tail[max(start-len(camoufoxnative.FunctionCallMarker)+1, 0):], camoufoxnative.FunctionCallMarker) {
			body.call, scrolled = true, false
			body.turn.functionCall(time.Now())
		}
		if !body.text {
			if body.text, body.textFrom = answerTextPart(body.tail, body.textFrom); body.text {
				scrolled = false
				body.turn.answerText(time.Now())
			}
		}
		var grown string
		grown, body.answerFrom = answerTexts(body.tail, body.answerFrom)
		if grown != "" {
			body.turn.grew(time.Now(), grown)
		}
		if !body.blank && bytes.Contains(body.tail[max(start-len(blankPartMarker)+1, 0):], blankPartMarker) {
			body.blank = true
			body.turn.blankPart(time.Now())
		}
		if scrolled && (body.text || !body.thought) {
			body.vm.Streamed()
		}
		if len(body.tail) > runningTailSize {
			trimmed := len(body.tail) - runningTailSize
			body.tail = append(body.tail[:0], body.tail[trimmed:]...)
			body.textFrom = max(body.textFrom-trimmed, 0)
			body.answerFrom = max(body.answerFrom-trimmed, 0)
		}
	}
	return read, err
}

// framePartPrefix 是响应帧中第一个 Part 以文本开头时文本之前的字段
var framePartPrefix = []byte(`[[[[[[null,"`)

// answerTextPart 从 data[from:] 起查找文本非空且文本后没有其他字段的 Part（回答正文，思考与思考签名在文本后还有字段），返回是否找到与下次查找的起点
func answerTextPart(data []byte, from int) (bool, int) {
	for {
		index := bytes.Index(data[from:], framePartPrefix)
		if index < 0 {
			return false, max(from, len(data)-len(framePartPrefix)+1)
		}
		start := from + index + len(framePartPrefix)
		end := start
		for end < len(data) && data[end] != '"' {
			if data[end] == '\\' {
				end++
			}
			end++
		}
		if end+1 >= len(data) {
			return false, from + index
		}
		if end > start && data[end+1] == ']' {
			return true, end
		}
		from = end + 1
	}
}

// answerTexts 返回 data[from:] 中完整到达的各回答正文 Part 的文本之和与下次查找的起点
func answerTexts(data []byte, from int) (string, int) {
	var text strings.Builder
	for {
		index := bytes.Index(data[from:], framePartPrefix)
		if index < 0 {
			return text.String(), max(from, len(data)-len(framePartPrefix)+1)
		}
		start := from + index + len(framePartPrefix)
		end := start
		for end < len(data) && data[end] != '"' {
			if data[end] == '\\' {
				end++
			}
			end++
		}
		if end+1 >= len(data) {
			return text.String(), from + index
		}
		if data[end+1] == ']' {
			var value string
			if json.Unmarshal(data[start-1:end+1], &value) == nil {
				text.WriteString(value)
			}
		}
		from = end + 1
	}
}

// Close 关闭响应正文，派发一次指针下元素被替换的事件，记录回答结束并处理页面问卷
func (body *runningBody) Close() error {
	body.once.Do(func() {
		go body.vm.Replaced(context.Background())
		if body.turn != nil {
			if matches := frameUsagePattern.FindAllSubmatch(body.tail, -1); matches != nil {
				usage := matches[len(matches)-1]
				input, _ := strconv.Atoi(string(usage[1]))
				output, _ := strconv.Atoi(string(usage[2]))
				total, _ := strconv.Atoi(string(usage[3]))
				body.turn.usage(input, output, total)
			}
			body.turn.done(time.Now())
			body.runtime.surveyEnded(body.ended && frameUsagePattern.Match(body.tail))
		}
	})
	return body.ReadCloser.Close()
}

// StorageState 返回经 Validate 校验的账户当前 Cookie 状态
func (runtime *goWAARuntime) StorageState(ctx context.Context) (StorageState, error) {
	if err := ctx.Err(); err != nil {
		return StorageState{}, err
	}
	state := StorageState{Cookies: runtime.cookies().Cookies}
	if err := state.Validate(); err != nil {
		return StorageState{}, err
	}
	return state, nil
}

// StorageCookies 返回账户当前 Cookie，格式与 Camoufox storage.getCookies 导出一致
func (runtime *goWAARuntime) StorageCookies(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(runtime.cookies().Cookies)
}

// MergeSetCookieHeaders 把账户在页面之外取得的响应 Cookie 写入 runtime 的 Cookie 状态
func (runtime *goWAARuntime) MergeSetCookieHeaders(_ context.Context, headers []string, requestURL string) error {
	runtime.session.mu.Lock()
	defer runtime.session.mu.Unlock()
	return runtime.session.state.MergeSetCookieHeaders(headers, requestURL, time.Now())
}

// Close 结束 VM 生命周期、停止遥测并取消等待所有页面后台任务退出
func (runtime *goWAARuntime) Close() error {
	runtime.vmMu.Lock()
	runtime.closed = true
	if runtime.refreshTimer != nil {
		runtime.refreshTimer.Stop()
	}
	if runtime.refreshing != nil {
		runtime.refreshing.cancel()
	}
	if runtime.incidentsTimer != nil {
		runtime.incidentsTimer.Stop()
	}
	vm := runtime.vm
	runtime.vm = nil
	runtime.vmMu.Unlock()
	runtime.surveys.close()
	runtime.closeTelemetry()
	runtime.closeBackground()
	runtime.storage.flush()
	if vm != nil {
		runtime.closeVM(vm)
	}
	if runtime.client != nil && !runtime.clientHandedOff.Load() {
		runtime.client.CloseIdleConnections()
	}
	return nil
}
