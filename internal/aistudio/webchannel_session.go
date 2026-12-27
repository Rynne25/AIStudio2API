package aistudio

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	bidiWebChannelURL = "https://webchannel-alkalimakersuite-pa.clients6.google.com/v1/bidiGenerateContent"
)

var errBidiWebChannelClosed = errors.New("bidi WebChannel closed")

type bidiBackchannelNetworkError struct {
	err error
}

func (err *bidiBackchannelNetworkError) Error() string {
	return err.err.Error()
}

func (err *bidiBackchannelNetworkError) Unwrap() error {
	return err.err
}

// BidiService 创建 Gemini Live 或 Robotics Streaming 会话
type BidiService interface {
	OpenBidi(context.Context, BidiRequest) (*BidiSession, error)
}

// BidiProtectedTransport 建立持有当前账户租约的 WebChannel 会话
type BidiProtectedTransport interface {
	OpenBidiProtected(context.Context, BidiRequest, RequestContext, *AccountLease, func() error) (*BidiSession, error)
}

// BidiSession 保存一条 Google WebChannel 双向会话，可并发发送客户端帧与消费服务端事件
// 协议与帧序（见 docs/protocol.md「Live 与 Robotics WebSocket」）：
// - rid（请求序）初始化于 [10000, 99999]，握手及每次前向 POST 收到 ACK 后递增
// - offset（ofs）记录前向通道已 ACK 的累计消息数，按批量大小递增
// - aid（数组序）记录已解码的最高下行包序号，重复或乱序旧包（aid <= s.aid）丢弃
// 锁归属与锁序（sendMu → stateMu / headerMu；outboxMu、releaseMu 不嵌套其他锁）：
// - sendMu：串行化前向通道 HTTP POST（postBatch）
// - outboxMu：outbox 与 outboxErr；headerMu：headers（Cookie 轮换写、发请求读）
// - stateMu：aid、rid、offset、latestResumptionToken 及 qualification* 资格状态
// - releaseMu：releaseErr（由 runBackchannel 退出时写、Close 等待 done 后读）
type BidiSession struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	lease               *AccountLease
	release             func() error
	worker              ProtectedPreparer
	client              *http.Client
	headers             http.Header
	gsessionID          string
	sid                 string
	model               string
	mode                BidiMode
	buildPath           string
	modelAccessScope    string
	capabilities        map[string]bool
	interaction         bool        // 会话走 createInteractionBidiStream
	pendingTurns        []BidiTurn  // Interactions Live 会话中 turnComplete 为 false 的 clientContent 批次，只由发送客户端消息的协程使用
	duplex              bool        // 全双工模型
	manualActivity      bool        // Interactions Live 会话关闭了自动语音检测
	activityOpen        bool        // 手动语音检测处于 activity_start 与 activity_end 之间，只由发送客户端消息的协程使用
	holdAudio           bool        // Interactions Live 会话的 activity_handling 为不打断
	modelSpeaking       atomic.Bool // Interactions Live 会话的模型正在回答，由 forwardInteractionEvents 维护
	heldMu              sync.Mutex
	heldAudio           [][]byte                               // 模型回答期间暂存的用户音频消息，由 heldMu 保护
	transcripts         map[int64]interactionTranscriptSegment // 按来源保存上一段最终转写，只由 runBackchannel 协程使用
	accountID           string
	modelAccessObserver func()
	headerMu            sync.RWMutex

	stateMu                sync.Mutex
	aid                    int64
	rid                    int64
	offset                 int64
	sendMu                 sync.Mutex
	latestResumptionToken  string
	functionNamesToWire    map[string]string
	functionNamesToOrig    map[string]string
	qualificationPending   int
	qualificationCheckedAt time.Time
	qualificationLastAt    time.Time

	outboxMu   sync.Mutex
	outbox     []bidiOutgoing
	outboxErr  error
	outboxWake chan struct{}
	outboxOnce sync.Once

	events      chan BidiEvent
	wireEvents  chan BidiEvent
	forwarding  chan bool
	forwardDone chan struct{}
	done        chan struct{}
	releaseMu   sync.Mutex
	releaseErr  error
	closeErr    error
	closeOnce   sync.Once
}

// bidiForwardBatchLimit 是官网前向通道单次 POST 携带的最大消息数
const bidiForwardBatchLimit = 25

// bidiOutgoing 表示等待前向通道发送的一条 WebChannel 消息
type bidiOutgoing struct {
	payload   []byte
	qualifies bool
	done      chan error
}

var _ BidiService = (*PooledService)(nil)
var _ BidiProtectedTransport = (*WorkerProtectedTransport)(nil)

// OpenBidi 使用支持目标模型的账户创建双向会话
func (s *PooledService) OpenBidi(ctx context.Context, request BidiRequest) (*BidiSession, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return nil, fmt.Errorf("%w: bidi model 不能为空", ErrInvalidArgument)
	}
	modelAccessScope := strings.TrimSpace(request.ModelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = modelID
	}
	request.ModelAccessScope = modelAccessScope
	transport := s.client.protected.(BidiProtectedTransport)
	request.method = s.pool.BidiMethod(modelID)
	selection := AccountSelection{
		ModelID: modelID, Method: request.method, AccountID: strings.TrimSpace(request.AccountID),
		ModelAccessScope:  modelAccessScope,
		ResourceID:        strings.TrimSpace(request.SessionToken),
		AllowedAccountIDs: append([]string(nil), request.AllowedAccountIDs...),
	}
	pinned := selection.AccountID != "" || selection.ResourceID != ""
	if _, exists := AccountLeaseFromContext(ctx); exists {
		pinned = true
	}
	baseAccountID := selection.AccountID
	maxAttempts := accountAttemptLimit(s.pool, pinned)
	recoveryAccountID := ""
	var requestErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		selection.AccountID = baseAccountID
		if recoveryAccountID != "" {
			selection.AccountID = recoveryAccountID
			recoveryAccountID = ""
		}
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if selection.ResourceID != "" && errors.Is(err, ErrResourceNotFound) {
				return nil, fmt.Errorf("%w: 会话恢复句柄不存在或已过期", ErrInvalidArgument)
			}
			if requestErr != nil && NoMoreEligibleAccounts(err) {
				return nil, requestErr
			}
			return nil, err
		}
		request.AccountID = lease.Account().ID
		var session *BidiSession
		if lease.Channel() == ChannelPlayground {
			entry, entryErr := s.client.modelEntry(ctx, request.AccountID, modelID)
			if entryErr != nil {
				if owned {
					entryErr = errors.Join(entryErr, lease.Release())
				}
				return nil, entryErr
			}
			request.generationDefaults = entry.defaults
			request.defaultVoice = entry.model.DefaultVoice
			request.capabilities = entry.model.Capabilities
			if request.Mode == BidiModeLive {
				request.variant = bidiVariantFor(entry.model)
				request.interaction = LiveInteractionModel(entry.model)
				request.duplex = entry.model.Capabilities["capability_code_99"]
			}
			err = s.client.EnsureDisclaimerAcknowledged(ContextWithAccountLease(ctx, lease), request.AccountID, request.Mode)
		}
		if err == nil {
			runtime := RequestContext{}
			if s.client.contextProvider != nil {
				var runtimeErr error
				runtime, runtimeErr = s.client.contextProvider.RequestContext(ctx, request.AccountID)
				if runtimeErr != nil {
					if owned {
						runtimeErr = errors.Join(runtimeErr, lease.Release())
					}
					return nil, fmt.Errorf("读取 AI Studio bidi 请求上下文: %w", runtimeErr)
				}
			}
			var release func() error
			if owned {
				release = lease.Release
			}
			attemptCtx := ContextWithAccountLease(ctx, lease)
			session, err = transport.OpenBidiProtected(attemptCtx, request, runtime, lease, release)
		}
		if err == nil {
			if stateErr := lease.MarkAuthenticationValid(); stateErr != nil {
				slog.Error("Bidi 账户认证状态保存失败", "account", request.AccountID, "error", stateErr)
			}
			if modelAccessScope == modelID {
				checkedAt := lease.CheckedAt()
				accountID := request.AccountID
				accessGeneration := lease.ModelAccessGeneration()
				changed, stateErr := s.pool.MarkModelAccessVerifiedIfGeneration(
					accountID, lease.CooldownScope(modelAccessScope), accessGeneration, checkedAt,
				)
				if stateErr != nil {
					slog.Error("Bidi 模型资格保存失败", "account", accountID, "model", modelID, "error", stateErr)
				} else if changed {
					session.notifyModelAccessChanged()
				}
			} else {
				if stateErr := s.pool.ClearCooldownIfGeneration(
					request.AccountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
				); stateErr != nil {
					slog.Error("Bidi 账户冷却状态保存失败", "account", request.AccountID, "error", stateErr)
				}
			}
			return session, nil
		}
		if !owned {
			return nil, err
		}
		requestErr = errors.Join(err, lease.Release())
		if request.RecoverWAARuntime != nil {
			recovered, recoveryErr := request.RecoverWAARuntime(ctx, request.AccountID, err)
			if recoveryErr != nil {
				return nil, errors.Join(requestErr, recoveryErr)
			}
			if recovered {
				recoveryAccountID = request.AccountID
				maxAttempts++
				continue
			}
		}
		if !retryableBidiOpenError(ctx, err) {
			return nil, requestErr
		}
		if request.ObserveAccountFailure != nil {
			request.ObserveAccountFailure(request.AccountID, err)
		}
		if stateErr := s.markRetryableFailure(ctx, lease, lease.CooldownScope(modelAccessScope), err); stateErr != nil {
			return nil, errors.Join(requestErr, stateErr)
		}
		selection.AllowedAccountIDs = removeBidiAccount(selection.AllowedAccountIDs, request.AccountID)
	}
	return nil, requestErr
}

func removeBidiAccount(accountIDs []string, accountID string) []string {
	result := accountIDs[:0]
	for _, candidate := range accountIDs {
		if candidate != accountID {
			result = append(result, candidate)
		}
	}
	return result
}

func retryableBidiOpenError(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrInvalidArgument) {
		return false
	}
	if retryableAccountError(err) || DefinitiveWAARuntimeFailure(err) {
		return true
	}
	var rpcError *RPCError
	if errors.As(err, &rpcError) {
		return false
	}
	var evidenceError *ProtocolEvidenceError
	return !errors.As(err, &evidenceError)
}

// Events 返回上游按网络顺序产生的事件
func (s *BidiSession) Events() <-chan BidiEvent {
	return s.events
}

// Done 在 WebChannel 释放账户后关闭
func (s *BidiSession) Done() <-chan struct{} {
	return s.done
}

// Model 返回会话使用的模型
func (s *BidiSession) Model() string {
	return s.model
}

// Interaction 返回会话是否走 createInteractionBidiStream
func (s *BidiSession) Interaction() bool {
	return s.interaction
}

// IsTranscription 判断会话模型是否为实时转录模型
func (s *BidiSession) IsTranscription() bool {
	return s.capabilities["transcription_output"]
}

func (s *BidiSession) notifyModelAccessChanged() {
	if s.modelAccessObserver != nil {
		s.modelAccessObserver()
	}
}

// SendText 发送一条官网文本输入帧
func (s *BidiSession) SendText(ctx context.Context, text string) error {
	if s.interaction {
		body, err := encodeInteractionBidiText(text)
		if err != nil {
			return err
		}
		return s.enqueueMessage(ctx, body, s.modelAccessScope == s.model, true)
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return EncodeBidiTextRequest(text) },
		func() ([]byte, int, string, error) { return encodeBuildLiveText(text) },
	)
	if err != nil {
		return err
	}
	return s.sendProtected(
		ctx, body, proofAt, binding, text,
		s.modelAccessScope != "" && (s.mode == BidiModeRobotics || s.modelAccessScope == s.model), true,
	)
}

// SendMedia 把一条官网实时音频或图像输入帧排入前向通道，发送失败在后续调用返回
func (s *BidiSession) SendMedia(ctx context.Context, mimeType string, data []byte) error {
	if s.interaction && strings.HasPrefix(strings.TrimSpace(mimeType), "audio/") {
		s.heldMu.Lock()
		defer s.heldMu.Unlock()
		messages, err := s.interactionActivityMessages("audio", mimeType, data)
		for _, message := range messages {
			if err == nil {
				err = s.enqueueMessage(ctx, message, s.modelAccessScope != "", false)
			}
		}
		return err
	}
	if s.interaction {
		body, err := encodeInteractionBidiMedia(mimeType, data)
		if err != nil {
			return err
		}
		return s.enqueueMessage(ctx, body, s.modelAccessScope != "", false)
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return EncodeBidiMediaRequest(mimeType, data) },
		func() ([]byte, int, string, error) { return encodeBuildLiveMedia(mimeType, data) },
	)
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", s.modelAccessScope != "", false)
}

// SendMediaEnd 发送官网实时媒体结束帧并等待此前排队的媒体帧送达
// Interactions Live 会话自动语音检测时补发静音让上游处理已发送的音频，手动检测时不发送
func (s *BidiSession) SendMediaEnd(ctx context.Context) error {
	if s.interaction {
		return s.sendInteractionActivity(ctx, "stream_end")
	}
	body, proofAt, binding, err := s.liveFrame(EncodeBidiMediaEndRequest, func() ([]byte, int, string, error) {
		return encodeBuildBidiMessage(buildLivePath, map[string]any{"realtimeInput": map[string]any{"audioStreamEnd": true}})
	})
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// sendInteractionActivity 把活动信号换算成 Interactions Live 消息后排队发送，不需要发送时直接返回
func (s *BidiSession) sendInteractionActivity(ctx context.Context, activity string) error {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	messages, err := s.interactionActivityMessages(activity, "", nil)
	if err != nil || len(messages) == 0 {
		return err
	}
	return s.enqueueMessages(ctx, messages, false)
}

// SendActivityStart 发送手动活动开始信号并等待前序帧送达
func (s *BidiSession) SendActivityStart(ctx context.Context) error {
	if s.interaction {
		_, err := s.interactionActivityMessages("activity_start", "", nil)
		return err
	}
	body, proofAt, binding, err := s.liveFrame(EncodeBidiActivityStartRequest, func() ([]byte, int, string, error) {
		return encodeBuildBidiMessage(buildLivePath, map[string]any{"realtimeInput": map[string]any{"activityStart": map[string]any{}}})
	})
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// SendActivityEnd 发送手动活动结束信号并等待前序媒体帧送达
func (s *BidiSession) SendActivityEnd(ctx context.Context) error {
	if s.interaction {
		return s.sendInteractionActivity(ctx, "activity_end")
	}
	body, proofAt, binding, err := s.liveFrame(EncodeBidiActivityEndRequest, func() ([]byte, int, string, error) {
		return encodeBuildBidiMessage(buildLivePath, map[string]any{"realtimeInput": map[string]any{"activityEnd": map[string]any{}}})
	})
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// SendToolResponses 发送官网函数响应帧
func (s *BidiSession) SendToolResponses(ctx context.Context, results []FunctionResult) error {
	s.stateMu.Lock()
	toWire := s.functionNamesToWire
	s.stateMu.Unlock()
	if s.interaction {
		messages, err := encodeInteractionBidiToolResponsesWithNames(results, toWire)
		if err != nil {
			return err
		}
		return s.enqueueMessages(ctx, messages, false)
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return encodeBidiToolResponseRequestWithNames(results, toWire) },
		func() ([]byte, int, string, error) { return encodeBuildLiveToolResponses(results) },
	)
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// SendClientContent 发送官网 clientContent 帧
func (s *BidiSession) SendClientContent(ctx context.Context, turns []BidiTurn, turnComplete bool) error {
	if s.interaction {
		s.pendingTurns = append(s.pendingTurns, turns...)
		if !turnComplete {
			return nil
		}
		turns, s.pendingTurns = s.pendingTurns, nil
		messages, err := encodeInteractionBidiTurns(turns, s.duplex)
		if err != nil {
			return err
		}
		return s.enqueueMessages(ctx, messages, s.modelAccessScope != "")
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return EncodeBidiClientContentRequest(turns, turnComplete) },
		nil,
	)
	if err != nil {
		return err
	}
	page, hasMedia := bidiTurnsPagePrompt(turns)
	return s.sendProtectedPage(
		ctx, body, proofAt, binding, page,
		turnComplete && s.modelAccessScope != "" && (hasMedia || s.mode == BidiModeRobotics || s.modelAccessScope == s.model), true,
	)
}

// bidiTurnsPagePrompt 提取 clientContent 中的文本以空格拼接并返回是否含内联媒体，不把 Base64 写入页面提示词
func bidiTurnsPagePrompt(turns []BidiTurn) (string, bool) {
	var texts []string
	hasMedia := false
	for _, turn := range turns {
		for _, part := range turn.Parts {
			if part.InlineData != nil {
				hasMedia = true
				continue
			}
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, " "), hasMedia
}

// SendContextUpdate 发送官网 contextUpdate 帧，系统指令与工具的更新分别需要目录能力码 100 与 101
func (s *BidiSession) SendContextUpdate(ctx context.Context, update BidiContextUpdate) error {
	if s.interaction {
		return errInteractionBidiUnsupported(s.model, "context_update")
	}
	body, proofAt, binding, err := s.liveFrame(func() ([]byte, int, string, error) {
		if update.SystemInstruction != nil && !s.capabilities["capability_code_100"] {
			return nil, 0, "", fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, s.model, "context_update.system_instruction")
		}
		if update.UpdateTools && !s.capabilities["capability_code_101"] {
			return nil, 0, "", fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, s.model, "context_update.tools")
		}
		return EncodeBidiContextUpdateRequest(update)
	}, nil)
	if err != nil {
		return err
	}
	err = s.sendProtected(ctx, body, proofAt, binding, "", false, true)
	if err == nil && update.UpdateTools {
		toWire, toOrig := buildFunctionNameMap(update.Tools)
		s.stateMu.Lock()
		s.functionNamesToWire, s.functionNamesToOrig = toWire, toOrig
		s.stateMu.Unlock()
	}
	return err
}

// Close 取消网络读取并等待账户租约释放
func (s *BidiSession) Close() error {
	s.closeOnce.Do(func() {
		if s.ctx.Err() == nil {
			s.closeErr = s.terminate()
		}
		s.cancel()
	})
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
		return errors.Join(s.closeErr, fmt.Errorf("等待 bidi WebChannel 关闭超时"))
	}
	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	return errors.Join(s.closeErr, s.releaseErr)
}

// OpenBidiProtected 使用当前租约建立 WebChannel 会话
func (t *WorkerProtectedTransport) OpenBidiProtected(
	ctx context.Context,
	request BidiRequest,
	runtime RequestContext,
	lease *AccountLease,
	release func() error,
) (*BidiSession, error) {
	webChannelURL, buildPath, page := bidiWebChannelURL, "", ""
	var body []byte
	var proofAt int
	var binding string
	var err error
	rpcMethod := "BidiGenerateContent"
	if lease.Channel() == ChannelBuild {
		webChannelURL, buildPath = buildBidiWebChannelURL, buildBidiPath(request.method)
		body, proofAt, binding, err = EncodeBuildBidiSetup(request)
	} else if request.interaction {
		webChannelURL, rpcMethod = interactionBidiWebChannelURL, "CreateInteractionBidiStream"
		body, proofAt, binding, err = EncodeInteractionBidiSetupRequest(request)
		page = binding
		if ignored := interactionIgnoredSettings(request); err == nil && len(ignored) > 0 {
			slog.Warn("Live 会话的这些设置在 AI Studio 网页通道上没有生效", "model", request.Model, "account", lease.Account().ID, "settings", strings.Join(ignored, ", "))
		}
	} else {
		body, proofAt, binding, err = EncodeBidiSetupRequest(request, runtime)
		page = binding
	}
	if err != nil {
		return nil, err
	}
	worker, err := t.workers.Worker(ctx, lease.Account().ID, request.Model)
	if err != nil {
		return nil, fmt.Errorf("获取账户 WAA preparer: %w", err)
	}
	if request.ObserveWAARuntime != nil {
		if observed, ok := worker.(interface{ WorkerGeneration() uint64 }); ok {
			request.ObserveWAARuntime(lease.Account().ID, observed.WorkerGeneration())
		}
	}
	prepared, err := worker.Prepare(ctx, ProtectedRequest{
		URL: webChannelURL, Headers: http.Header{"Content-Type": []string{JSONProtobufContentType}},
		Body: body, ProofAt: proofAt, Prompt: binding, PagePrompt: page,
	})
	if err != nil {
		return nil, fmt.Errorf("准备 bidi setup fresh WAA proof: %w", err)
	}
	headerProvider := ProtocolHeaderProviderFunc(func(context.Context, string) (http.Header, error) {
		return prepared.Headers.Clone(), nil
	})
	_, protocolHeaders, err := prepareProtocolHeaders(
		ctx, lease, RPCRequest{Method: rpcMethod, URL: webChannelURL},
		t.transport.signer, headerProvider, t.transport.now(), true,
	)
	if err != nil {
		return nil, err
	}
	client, err := t.transport.clientForAccount(lease.Account())
	if err != nil {
		return nil, err
	}
	requestCtx, cancel := context.WithCancel(ctx)
	setupCtx, cancelSetup := context.WithTimeout(ctx, time.Duration(t.setupTimeout.Load()))
	defer cancelSetup()
	toWire, toOrig := buildFunctionNameMap(request.Tools)
	session := &BidiSession{
		ctx: requestCtx, cancel: cancel, lease: lease, release: release, worker: worker, client: client,
		headers: webChannelHeaders(protocolHeaders), model: strings.TrimPrefix(strings.TrimSpace(request.Model), "models/"),
		mode: request.Mode, buildPath: buildPath, modelAccessScope: strings.TrimSpace(request.ModelAccessScope), capabilities: request.capabilities,
		interaction: request.interaction && buildPath == "", duplex: request.duplex, transcripts: make(map[int64]interactionTranscriptSegment),
		manualActivity:      request.interaction && request.AutomaticActivityDetection != nil && request.AutomaticActivityDetection.Disabled,
		holdAudio:           request.interaction && request.ActivityHandling == 2,
		modelAccessObserver: request.ObserveModelAccessChange,
		accountID:           lease.Account().ID, rid: newWebChannelRID(), latestResumptionToken: strings.TrimSpace(request.SessionToken),
		functionNamesToWire: toWire, functionNamesToOrig: toOrig,
		events: make(chan BidiEvent, 32), wireEvents: make(chan BidiEvent, 32),
		forwarding: make(chan bool, 1), forwardDone: make(chan struct{}), done: make(chan struct{}),
	}
	if err := session.handshake(setupCtx, protocolHeaders); err != nil {
		cancel()
		return nil, err
	}
	ready := make(chan error, 1)
	go session.runBackchannel(ready)
	select {
	case err = <-ready:
	case <-setupCtx.Done():
		err = setupCtx.Err()
	}
	var settle func(string, bool)
	if err == nil {
		settle = beginUpstreamCall(ctx, lease, session.model)
		err = session.postBatch(setupCtx, []bidiOutgoing{{payload: prepared.Payload()}})
	}
	if err == nil {
		err = session.awaitSetup(setupCtx)
	}
	settleUpstreamCall(settle, err)
	if err != nil {
		session.disableEventForwarding()
		cancel()
		<-session.done
		return nil, err
	}
	return session, nil
}
