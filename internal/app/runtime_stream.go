package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errStreamClosedBeforeFirstEvent = errors.New("AI Studio stream closed before first event")
var errStreamClosedBeforeFinish = errors.New("AI Studio stream closed before finish")

// firstGenerateEvent 等待首个非错误事件，遇错误事件时在 ctx 期限内排空源通道后再返回错误
// 等待达 streamStallThreshold 后每隔 waitReportInterval 以已等时长调用 onWait
func firstGenerateEvent(ctx context.Context, source <-chan aistudio.Event, onWait func(time.Duration)) (aistudio.Event, error) {
	startedAt := time.Now()
	timer := time.NewTimer(streamStallThreshold)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-source:
			if !ok {
				return aistudio.Event{}, errStreamClosedBeforeFirstEvent
			}
			if event.Kind != aistudio.EventError {
				return event, nil
			}
			for {
				select {
				case _, ok := <-source:
					if !ok {
						return aistudio.Event{}, event.Err
					}
				case <-ctx.Done():
					return aistudio.Event{}, ctx.Err()
				}
			}
		case <-timer.C:
			onWait(time.Since(startedAt).Round(time.Second))
			timer.Reset(waitReportInterval)
		case <-ctx.Done():
			return aistudio.Event{}, ctx.Err()
		}
	}
}

// collectGenerateEventsTracked 收齐非流式请求首事件后的全部事件并转为重放通道，上游流中断时排空并返回该错误
// 每收到事件回调 onEvent；耗时达 streamStallThreshold 后每隔 waitReportInterval 回调 onWait
func collectGenerateEventsTracked(ctx context.Context, source <-chan aistudio.Event, speed *streamSpeedTracker, onEvent func(time.Time), onWait func(time.Duration, []aistudio.Event)) (<-chan aistudio.Event, error) {
	startedAt := time.Now()
	timer := time.NewTimer(streamStallThreshold)
	defer timer.Stop()
	var events []aistudio.Event
	for {
		select {
		case event, ok := <-source:
			if !ok {
				replay := make(chan aistudio.Event, len(events))
				for _, event := range events {
					replay <- event
				}
				close(replay)
				return replay, nil
			}
			var interrupted *aistudio.StreamInterruptedError
			if event.Kind == aistudio.EventError && errors.As(event.Err, &interrupted) {
				for range source {
				}
				return nil, event.Err
			}
			now := time.Now()
			speed.observe(event, now)
			onEvent(now)
			events = append(events, event)
		case <-timer.C:
			onWait(time.Since(startedAt).Round(time.Second), events)
			timer.Reset(waitReportInterval)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// streamSpeedTracker 记录单次生成流中语义输出事件的末次到达时刻、分块计数、最长停顿间隔与是否出现非流式块
type streamSpeedTracker struct {
	startedAt       time.Time
	lastAt          time.Time
	lastOutput      time.Duration
	outputChunks    int
	reasoningChunks int
	maxGap          time.Duration
	nonStreamBlock  bool
	sealed          bool
}

func isSpeedContentEvent(kind aistudio.EventKind) bool {
	switch kind {
	case aistudio.EventText, aistudio.EventReasoning, aistudio.EventToolCall, aistudio.EventServerToolCall,
		aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult, aistudio.EventMedia:
		return true
	}
	return false
}

func isNonStreamContentEvent(kind aistudio.EventKind) bool {
	switch kind {
	case aistudio.EventToolCall, aistudio.EventServerToolCall,
		aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult, aistudio.EventMedia:
		return true
	}
	return false
}

func (t *streamSpeedTracker) observe(event aistudio.Event, at time.Time) {
	if t == nil || t.sealed || !isSpeedContentEvent(event.Kind) {
		return
	}
	if isNonStreamContentEvent(event.Kind) {
		t.nonStreamBlock = true
	}
	elapsed := max(time.Duration(0), at.Sub(t.startedAt))
	if t.outputChunks == 0 {
		t.outputChunks = 1
		if event.Kind == aistudio.EventReasoning {
			t.reasoningChunks = 1
		}
		t.lastAt = at
		t.lastOutput = elapsed
		return
	}
	gap := at.Sub(t.lastAt)
	if gap >= time.Millisecond {
		t.outputChunks++
		if gap > t.maxGap {
			t.maxGap = gap
		}
	}
	if event.Kind == aistudio.EventReasoning && (gap >= time.Millisecond || t.reasoningChunks == 0) {
		t.reasoningChunks++
	}
	t.lastAt = at
	t.lastOutput = elapsed
}

func (t *streamSpeedTracker) apply(ctx context.Context) {
	if t == nil || t.outputChunks == 0 {
		return
	}
	api.SetAccessLogStreamMetrics(ctx, t.nonStreamBlock, t.lastOutput, t.outputChunks, t.reasoningChunks, t.maxGap)
}

func retryableGenerateAccountError(ctx context.Context, err error) bool {
	if errors.Is(err, errStreamClosedBeforeFirstEvent) || errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return true
	}
	var emptyErr *EmptyStreamError
	if errors.As(err, &emptyErr) {
		return ctx.Err() == nil
	}
	var abnormal *aistudio.AbnormalFinishError
	if errors.As(err, &abnormal) {
		return ctx.Err() == nil && !isNoRetryEmptyFinish(abnormal.Reason)
	}
	if errors.Is(err, aistudio.ErrRenewalUnfinished) {
		return ctx.Err() == nil
	}
	var interrupted *aistudio.StreamInterruptedError
	if errors.As(err, &interrupted) {
		return ctx.Err() == nil
	}
	var readError *aistudio.ResponseReadError
	if errors.As(err, &readError) {
		return ctx.Err() == nil
	}
	var workerInitError *accountWorkerInitError
	if errors.As(err, &workerInitError) {
		return ctx.Err() == nil
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var transportError *url.Error
	if errors.As(err, &transportError) {
		return ctx.Err() == nil
	}
	var driveRequired *aistudio.InlineMediaDriveRequiredError
	if errors.As(err, &driveRequired) {
		return ctx.Err() == nil
	}
	var rpcError *aistudio.RPCError
	if !errors.As(err, &rpcError) {
		return false
	}
	status := rpcError.HTTPStatus()
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound ||
		status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

func (service *trackedService) lifecycleRequestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	requestCtx, cancel := context.WithTimeout(ctx, service.requestTimeout())
	stopLifecycle := context.AfterFunc(service.lifecycle, cancel)
	return requestCtx, func() {
		stopLifecycle()
		cancel()
	}
}

// dataRequestContext 返回绑定数据面生命周期的请求上下文，上游连续 REQUEST_TIMEOUT 没有数据时到期
func (service *trackedService) dataRequestContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() != serviceRunning || service.dataContext == nil {
		service.lifecycleMu.Unlock()
		return nil, nil, service.stoppedError()
	}
	deadline, cancel := newIdleDeadlineContext(ctx, service.requestTimeout())
	run := service.dataContext
	stopData := context.AfterFunc(run, cancel)
	service.lifecycleMu.Unlock()
	return aistudio.ContextWithServiceRun(aistudio.ContextWithStreamActivityObserver(deadline, deadline.observe), run), func() {
		stopData()
		cancel()
	}, nil
}

// endedRequestError 在请求所属的生成服务已停止或上游连续没有数据超过 REQUEST_TIMEOUT 时把非空的 err 换成说明原因的错误，其余原样返回 err
func endedRequestError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if aistudio.ServiceStopped(ctx) {
		return &serviceStoppedError{}
	}
	if deadline, ok := ctx.Value(idleDeadlineKey{}).(*idleDeadlineContext); ok {
		deadline.mu.Lock()
		cause := deadline.cause
		deadline.mu.Unlock()
		if cause != nil {
			return cause
		}
	}
	return err
}

// idleDeadlineContext 是上游连续 timeout 无数据时到期的上下文（含首字节前等待），到期时 Err 为 context.DeadlineExceeded
// 锁与并发：active（距 started 的纳秒数）由读流协程原子写入；mu 保护 timer、stop、err 与 cause
type idleDeadlineContext struct {
	parent  context.Context
	timeout time.Duration
	started time.Time
	active  atomic.Int64
	done    chan struct{}
	mu      sync.Mutex
	timer   *time.Timer
	stop    func() bool
	err     error
	// cause 是上游连续没有数据超过 REQUEST_TIMEOUT 时说明原因的错误，其余结束方式为 nil
	cause error
}

type idleDeadlineKey struct{}

// upstreamIdleError 是上游连续 REQUEST_TIMEOUT 没有数据时请求的结束原因
type upstreamIdleError struct {
	timeout time.Duration
}

func (e *upstreamIdleError) Error() string {
	return fmt.Sprintf("上游连续 %s 没有数据，超过 REQUEST_TIMEOUT", e.timeout)
}

func (e *upstreamIdleError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// firstEventTimeoutError 是单次尝试在 FIRST_EVENT_TIMEOUT 内没有收到首个上游事件的失败原因
type firstEventTimeoutError struct {
	timeout time.Duration
}

func (e *firstEventTimeoutError) Error() string {
	return fmt.Sprintf("上游 %s 没有返回首个事件，超过 FIRST_EVENT_TIMEOUT", e.timeout)
}

func (e *firstEventTimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// newIdleDeadlineContext 返回上游连续 timeout 没有数据时到期、随 parent 结束的请求上下文
func newIdleDeadlineContext(parent context.Context, timeout time.Duration) (*idleDeadlineContext, context.CancelFunc) {
	ctx := &idleDeadlineContext{parent: parent, timeout: timeout, started: time.Now(), done: make(chan struct{})}
	ctx.mu.Lock()
	ctx.timer = time.AfterFunc(timeout, ctx.expire)
	ctx.stop = context.AfterFunc(parent, func() { ctx.finish(parent.Err(), nil) })
	ctx.mu.Unlock()
	return ctx, func() { ctx.finish(context.Canceled, nil) }
}

func (ctx *idleDeadlineContext) observe(int) {
	ctx.active.Store(int64(time.Since(ctx.started)))
}

// expire 在计时到达时结束请求，计时期间收到过上游数据时改为从最近一次数据起再计 timeout
func (ctx *idleDeadlineContext) expire() {
	remaining := time.Duration(ctx.active.Load()) + ctx.timeout - time.Since(ctx.started)
	if remaining <= 0 {
		ctx.finish(context.DeadlineExceeded, &upstreamIdleError{timeout: ctx.timeout})
		return
	}
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	if ctx.err == nil {
		ctx.timer.Reset(remaining)
	}
}

// finish 以 err 结束请求上下文，cause 为说明原因的错误
func (ctx *idleDeadlineContext) finish(err error, cause error) {
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	if ctx.err != nil {
		return
	}
	ctx.err, ctx.cause = err, cause
	ctx.timer.Stop()
	ctx.stop()
	close(ctx.done)
}

// Deadline 返回最近一次收到上游数据之后 timeout 的时刻
func (ctx *idleDeadlineContext) Deadline() (time.Time, bool) {
	return ctx.started.Add(time.Duration(ctx.active.Load()) + ctx.timeout), true
}

func (ctx *idleDeadlineContext) Done() <-chan struct{} {
	return ctx.done
}

func (ctx *idleDeadlineContext) Err() error {
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	return ctx.err
}

func (ctx *idleDeadlineContext) Value(key any) any {
	if key == (idleDeadlineKey{}) {
		return ctx
	}
	return ctx.parent.Value(key)
}

func (service *trackedService) forwardEvents(
	clientCtx context.Context,
	requestCtx context.Context,
	cancel context.CancelFunc,
	requestID string,
	attempt *generateAttempt,
	destination chan<- aistudio.Event,
	requestedModelID string,
) {
	state := "completed"
	var requestErr error
	terminal := false
	accountLabel := func() string { return attempt.serving.Load().Account().Config.Label }
	modelID := strings.TrimPrefix(strings.TrimSpace(attempt.first.ProviderModel), "models/")
	var lastEventAt time.Time
	lastEventKind := "-"
	reasoningEvents := 0
	contentEvents := 0
	var usage *aistudio.Usage
	toolCalls := 0
	var mediaCounter outputMediaCounter
	stalled := false
	stallTimer := time.NewTimer(streamStallThreshold)
	stallTimer.Stop()
	defer stallTimer.Stop()
	var stall <-chan time.Time
	finishFromContext := func() {
		requestErr = endedRequestError(requestCtx, requestCtx.Err())
		state = finalRequestState(requestErr)
		if requestErr == nil || terminal || clientCtx.Err() != nil {
			return
		}
		select {
		case destination <- aistudio.Event{Kind: aistudio.EventError, Err: requestErr}:
		case <-clientCtx.Done():
		}
	}
	defer cancel()
	defer func() {
		attempt.speed.apply(requestCtx)
		api.SetAccessLogUpstreamBytes(requestCtx, attempt.activity.bytes.Load())
		api.SetAccessLogGenerationResult(requestCtx, usage, toolCalls)
		api.AddAccessLogOutputMedia(requestCtx, mediaCounter.images, mediaCounter.songs)
		if attempt.copies != nil {
			release, label := attempt.serving.Load().Retain(), accountLabel()
			// cleanup 删除临时 Drive 副本后归还保留的租约，有副本时在后台运行，下游事件通道不等删除
			cleanup := func() {
				if err := attempt.copies.Cleanup(); err != nil {
					service.requests.log(label, "WARN", "临时文件清理失败", "error", err)
				}
				if err := release(); err != nil {
					service.requests.log(label, "WARN", "账户租约释放失败", "error", err)
				}
			}
			if attempt.copies.Count() > 0 {
				go cleanup()
			} else {
				cleanup()
			}
		}
		if err := attempt.serving.Load().Release(); err != nil {
			state = "failed"
			requestErr = errors.Join(requestErr, err)
			if clientCtx.Err() == nil {
				select {
				case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
				case <-clientCtx.Done():
				}
			}
		}
		api.SetAccessLogError(requestCtx, requestErr)
		service.requests.finish(requestID, state)
		close(destination)
	}()
	pendingFirst := true
	verified := false
	// frameOutput 是最近一帧累计的思考与回复 token 数，变小表示上游从头重新生成
	var frameOutput int64
	for {
		var event aistudio.Event
		var ok bool
		isFirst := pendingFirst
		if pendingFirst {
			event = attempt.first
			ok = true
			pendingFirst = false
		} else {
			select {
			case event, ok = <-attempt.source:
			case <-stall:
				stalled = true
				stallTimer.Reset(waitReportInterval)
				service.requests.logRequestProgress(requestID, accountLabel(), "INFO", "等待模型继续输出",
					append([]any{"model", modelID, "waited", time.Since(lastEventAt).Round(time.Second), "last_event", lastEventKind,
						"reasoning_events", reasoningEvents, "text_events", contentEvents}, attempt.activity.logFields(time.Now())...)...)
				continue
			case <-requestCtx.Done():
				finishFromContext()
				return
			}
		}
		if !ok {
			if err := requestCtx.Err(); err != nil {
				finishFromContext()
			} else if !terminal {
				requestErr = errStreamClosedBeforeFinish
				state = "failed"
				select {
				case destination <- aistudio.Event{Kind: aistudio.EventError, Err: requestErr}:
				case <-clientCtx.Done():
				}
			}
			return
		}
		now := time.Now()
		if !isFirst {
			attempt.speed.observe(event, now)
		}
		if stalled {
			service.requests.logRequestProgress(requestID, accountLabel(), "INFO", "模型继续输出",
				"model", modelID, "waited", now.Sub(lastEventAt), "current_event", event.Kind)
			stalled = false
		}
		lastEventAt = now
		service.requests.markData(requestID, now)
		lastEventKind = string(event.Kind)
		if frame := event.FrameUsage; frame != nil {
			output := frame.OutputTokens + frame.ReasoningTokens
			if output < frameOutput {
				api.ResetAccessLogFirstOutput(requestCtx)
			}
			frameOutput = output
		}
		switch event.Kind {
		case aistudio.EventReasoning:
			reasoningEvents++
		case aistudio.EventText:
			contentEvents++
		case aistudio.EventUsage:
			usage = event.Usage
		case aistudio.EventToolCall:
			toolCalls++
		}
		mediaCounter.observe(event)
		if event.ProviderModel == "" && requestedModelID != "" {
			event.ProviderModel = requestedModelID
		}
		api.MarkAccessLogSearch(requestCtx, event.Grounding)
		api.SetAccessLogTarget(requestCtx, event.ProviderModel, accountLabel())
		if terminal {
			continue
		}
		if event.Kind == aistudio.EventError {
			event.Err = endedRequestError(requestCtx, event.Err)
			event.Err = service.settleStreamError(requestCtx, requestID, requestedModelID, attempt.serving.Load(), event.Err)
			if _, quota := aistudio.QuotaCooldownForError(event.Err, now); quota && attempt.quota != nil {
				event.Err = attempt.quota
			}
			requestErr = event.Err
			state = finalRequestState(event.Err)
			terminal = true
		}
		if event.Kind == aistudio.EventFinish {
			api.SetAccessLogFinishReason(requestCtx, cmp.Or(trailingFinishReason(event.TrailingError), event.FinishReason))
			if event.TrailingError != nil {
				api.SetAccessLogTrailingError(requestCtx, event.TrailingError)
				service.requests.logRequestProgress(requestID, accountLabel(), "WARN", "函数调用之后上游结束生成", "error", event.TrailingError)
			}
			if event.OutputStepLimited {
				service.requests.logRequestProgress(requestID, accountLabel(), "INFO", "回答分多轮生成后达到输出上限；可在设置中调大长输出每轮上限", "model", modelID)
			}
			state = "completed"
			terminal = true
		}
		if terminal {
			stall = nil
		} else {
			stallTimer.Reset(streamStallThreshold)
			stall = stallTimer.C
		}
		select {
		case destination <- event:
		case <-requestCtx.Done():
			finishFromContext()
			return
		}
		if !verified && event.Kind == aistudio.EventFinish {
			verified = true
			lease := attempt.serving.Load()
			service.markModelAccessVerifiedAsync(
				lease.Account().ID, lease.Account().Config.Label, lease.CooldownScope(requestedModelID), lease.ModelAccessGeneration(), lease.CheckedAt(),
			)
		}
	}
}

// settleStreamError 按首事件前相同规则处理流中上游错误，将 403/Code 7 与 401 映射为 503
// 依次处理认证失败确认、服务受限标记，以及权限拒绝与地区不支持冷却，详见 docs/protocol.md「Finish 与错误」
func (service *trackedService) settleStreamError(requestCtx context.Context, requestID string, modelID string, lease *aistudio.AccountLease, err error) error {
	if aistudio.DefinitiveAuthenticationFailure(err) {
		if stateErr := lease.ConfirmAuthenticationFailure(requestCtx, err); stateErr != nil {
			return errors.Join(err, stateErr)
		}
	}
	if denial := aistudio.RestrictionDenial(err); denial != nil {
		if stateErr := service.pool.MarkRestricted(lease.Account().ID, denial); stateErr != nil {
			return errors.Join(err, stateErr)
		}
	}
	var until time.Time
	if rejection, rejected := aistudio.AccountRejectionCooldown(err); rejected {
		var stateErr error
		if until, stateErr = service.markQuotaCooldown(requestID, modelID, lease, rejection); stateErr != nil {
			return errors.Join(err, stateErr)
		}
	}
	if region, unsupported := aistudio.RegionRejectionCooldown(err); unsupported {
		if _, stateErr := service.markQuotaCooldown(requestID, modelID, lease, region); stateErr != nil {
			return errors.Join(err, stateErr)
		}
	}
	return accountsUnavailable(err, until)
}

// trailingFinishReason 返回函数调用之后上游结束生成的内容策略原因，其他错误返回空字符串
func trailingFinishReason(err error) string {
	var policy *aistudio.ContentPolicyError
	if errors.As(err, &policy) {
		return policy.Reason
	}
	return ""
}

func finalRequestState(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if err != nil {
		return "failed"
	}
	return "completed"
}

// outputMediaCounter 统计单次生成输出的图片张数与歌曲首数，按 Interactions 步骤或相邻同格式音频片段去重
type outputMediaCounter struct {
	images        int
	songs         int
	audioSteps    map[int64]bool
	lastAudioMIME string
}

func (counter *outputMediaCounter) observe(event aistudio.Event) {
	if event.Kind != aistudio.EventMedia {
		if event.HasContent() && event.Kind != aistudio.EventThoughtSignature {
			counter.lastAudioMIME = ""
		}
		return
	}
	if event.Part.InlineData == nil {
		return
	}
	rawMIME := strings.ToLower(strings.TrimSpace(event.Part.InlineData.MIME))
	baseMIME, _, _ := strings.Cut(rawMIME, ";")
	baseMIME = strings.TrimSpace(baseMIME)
	switch {
	case strings.HasPrefix(baseMIME, "image/") && baseMIME != "image/svg+xml":
		counter.images++
		counter.lastAudioMIME = ""
	case strings.HasPrefix(baseMIME, "audio/") && !strings.HasPrefix(baseMIME, "audio/pcm") && baseMIME != "audio/l16":
		if event.MediaStep > 0 {
			if !counter.audioSteps[event.MediaStep] {
				if counter.audioSteps == nil {
					counter.audioSteps = make(map[int64]bool)
				}
				counter.audioSteps[event.MediaStep] = true
				counter.songs++
			}
			counter.lastAudioMIME = ""
			return
		}
		if counter.lastAudioMIME != baseMIME {
			counter.songs++
			counter.lastAudioMIME = baseMIME
		}
	default:
		counter.lastAudioMIME = ""
	}
}

func requestUsesGoogleSearch(request aistudio.GenerateRequest) bool {
	return request.Tools.GoogleSearch != nil ||
		slices.Contains(request.Tools.Google, "google_search") ||
		slices.Contains(request.Tools.Google, "image_search")
}

var _ aistudio.Service = (*trackedService)(nil)
