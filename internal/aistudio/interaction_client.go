package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

func (c *Client) generateInteraction(ctx context.Context, request GenerateRequest, entry modelEntry, route InteractionRouting, apiKey string, restoring bool) (<-chan Event, error) {
	reason := ""
	if request.Unary {
		reason = "该模型使用 CreateInteractionStream，收集完成后返回"
	}
	reportUpstreamMode(ctx, "CreateInteractionStream", "stream", 0, reason)
	response, err := c.sendInteraction(ctx, request, entry, route, "CreateInteractionStream", true)
	if err != nil {
		return nil, err
	}
	return c.interactionEvents(ctx, request, entry, "CreateInteractionStream", response, nil, apiKey, restoring)
}

// sendInteraction 编码请求并以 method 发往上游，返回状态已核对的响应
func (c *Client) sendInteraction(ctx context.Context, request GenerateRequest, entry modelEntry, route InteractionRouting, method string, streaming bool) (*RPCResponse, error) {
	body, proofAt, bodyParts, proofPart, binding, err := encodeInteractionRequestParts(request, entry.model, entry.defaults, route)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	rpc := newRPCRequest(method, request.AccountID, request.ID, body, streaming)
	rpc.ProofAt = proofAt
	rpc.BodyParts = bodyParts
	rpc.ProofPart = proofPart
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	bindingRequest := request
	bindingRequest.Contents = binding
	response, err := c.protected.DoProtected(ctx, bindingRequest, rpc)
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio %s: %w", method, err)
	}
	return validateRPCResponse(method, response)
}

// interactionTask 是 CreateInteraction 后台任务的上游 interaction ID、所属账户、是否为 agent 目标与取消任务的函数
type interactionTask struct {
	id      string
	account string
	agent   bool
	cancel  func()
}

// interactionEvents 解码 Interaction 流并映射为规范事件
// 后台 agent 任务在终态附带 interaction ID 与账户；终态前取消或出错时调用 task.cancel
func (c *Client) interactionEvents(ctx context.Context, request GenerateRequest, entry modelEntry, method string, response *RPCResponse, task *interactionTask, apiKey string, restoring bool) (<-chan Event, error) {
	matcher := newStopSequenceMatcher(request.Config.StopSequences)
	var stopTokenCount <-chan tokenCountResult
	cancelTokenCount := context.CancelFunc(func() {})
	if matcher != nil {
		stopTokenCount, cancelTokenCount = c.countStopInput(ctx, request)
	}
	events := make(chan Event, 8)
	ready := make(chan error, 1)
	go func() {
		defer close(events)
		defer cancelTokenCount()
		stopClose := context.AfterFunc(ctx, func() {
			_ = response.Body.Close()
		})
		defer stopClose()
		delivered := false
		var held []Event
		var turn modelTurn
		writeEvent := func(event Event) error {
			if !delivered {
				delivered = true
				ready <- nil
			}
			event.ProviderModel = entry.model.ID
			if event.Kind == EventFinish && task != nil && task.agent {
				event.InteractionID, event.AccountID = task.id, task.account
			}
			select {
			case events <- event:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		releaseHeld := func() error {
			for _, event := range held {
				if err := writeEvent(event); err != nil {
					return err
				}
			}
			held = nil
			return nil
		}
		send := func(event Event) error {
			hiddenTool := serverToolHidden(request, event)
			if hiddenTool {
				if event.ThoughtSignature == "" {
					return nil
				}
				event = Event{Kind: EventThoughtSignature, Part: Part{ThoughtSignature: event.ThoughtSignature}}
			}
			if restoring && event.HasContent() {
				turn.parts = append(turn.parts, clonePart(event.Part))
			}
			if request.Config.HideThinking && event.Kind == EventReasoning {
				if event.ThoughtSignature == "" {
					return nil
				}
				event.Kind, event.Text = EventThoughtSignature, ""
			}
			if !delivered && event.Kind == EventThoughtSignature {
				held = append(held, event)
				return nil
			}
			if len(held) > 0 {
				if err := releaseHeld(); err != nil {
					return err
				}
			}
			return writeEvent(event)
		}
		var output Output
		var usage *Event
		finished := false
		matchedStopSequence := ""
		// forward 暂存用量，在补发 stop sequence 暂存文本后随终态发送
		forward := func(event Event) error {
			switch event.Kind {
			case EventUsage:
				usage = &event
				return nil
			case EventFinish:
				finished = true
				if usage != nil {
					if err := send(*usage); err != nil {
						return err
					}
				}
			default:
				output.Add(event)
			}
			return send(event)
		}
		emit := func(event Event) error {
			if event.Kind == EventFinish {
				finished = true
			}
			return send(event)
		}
		if matcher != nil {
			emit = stopSequenceEmitter(matcher, forward, &matchedStopSequence)
		}
		_, originals := buildFunctionNameMap(request.Tools.Functions, request.Contents)
		emit = restoreFunctionNamesMap(originals, emit)
		if request.enumText {
			emit = enumEmitter(emit)
		}
		if entry.model.Capabilities["transcription_output"] {
			emit = transcriptEmitter(emit)
		} else if task == nil || !task.agent {
			emit = groundingEmitter(emit)
		}
		var err error
		defer func() {
			_, terminal := unwrapInteractionTerminalError(err)
			if !finished && !terminal && task != nil && (ctx.Err() != nil || err != nil) {
				task.cancel()
			}
		}()
		err = DecodeInteractionStream(method, observeStreamActivity(ctx, response.Body), emit)
		response.finish(err)
		if errors.Is(err, errStopSequenceMatched) {
			_ = response.Body.Close()
			if !finished && task != nil {
				task.cancel()
			}
			if len(held) > 0 {
				_ = releaseHeld()
			}
			finishAtStopSequence(ctx, request, output, stopTokenCount, matchedStopSequence, writeEvent)
			err = ctx.Err()
		} else if closeErr := response.Body.Close(); err == nil && ctx.Err() == nil {
			err = closeErr
		}
		if err == nil && finished && restoring && c.turns != nil {
			c.turns.store(apiKey, request.turnChain.tip, turn)
		}
		if err == nil || ctx.Err() != nil {
			if !delivered {
				ready <- ctx.Err()
			}
			return
		}
		if !delivered {
			ready <- err
			return
		}
		unwrapped, _ := unwrapInteractionTerminalError(err)
		_ = writeEvent(Event{Kind: EventError, Err: unwrapped})
	}()
	select {
	case err := <-ready:
		if err != nil {
			for range events {
			}
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return events, nil
}

// interactionStepState 保存流式解码中单个步骤的类型与增量缓冲

func encodeGetInteractionStreamRequest(id string, model string, usedHostedProject bool) ([]byte, int, error) {
	req := []any{id, int64(1), nil, nil, nil, int64(1), wireModelName(model)}
	if usedHostedProject {
		req = append(req, int64(1))
	}
	return marshalWAAArray(req, 5)
}

// decodeCreateInteractionResponse 读取 CreateInteraction 返回的 interaction ID（field 1）与 used_hosted_project（field 30）
func decodeCreateInteractionResponse(raw []byte) (string, bool, error) {
	value, err := decodeJSONValue(raw)
	if err != nil {
		return "", false, withMethod(err, "CreateInteraction")
	}
	values, err := rawArray(value, "$", raw)
	if err != nil || len(values) == 0 {
		return "", false, &ProtocolEvidenceError{Method: "CreateInteraction", Path: "$", Detail: "响应不是 interaction", Raw: cloneRaw(raw)}
	}
	id, err := rawString(values[0], "$[0]", raw)
	if err != nil || strings.TrimSpace(id) == "" {
		return "", false, &ProtocolEvidenceError{Method: "CreateInteraction", Path: "$[0]", Detail: "缺少 interaction ID", Raw: cloneRaw(raw)}
	}
	usedHostedProject, err := optionalField(values, 29, "$", raw, rawBool)
	if err != nil {
		return "", false, withMethod(err, "CreateInteraction")
	}
	return id, usedHostedProject, nil
}

// interactionStreamBackoff 计算第 attempt 次重连（从 1 开始）的退避时长：min(base * 2^(attempt-1), cap) * jitter
func interactionStreamBackoff(attempt int) time.Duration {
	shift := max(attempt-1, 0)
	base := interactionStreamRetryBase
	for range shift {
		if base >= interactionStreamRetryCap/2 {
			base = interactionStreamRetryCap
			break
		}
		base *= 2
	}
	base = min(base, interactionStreamRetryCap)
	jitter := 1.0
	if interactionStreamRetryJitter != nil {
		jitter = interactionStreamRetryJitter()
	}
	return max(time.Duration(float64(base)*jitter), 0)
}

// interactionStreamRetries 累计同一后台任务取流的分类重连次数
type interactionStreamRetries struct {
	// deadlineAuth 为 RPC 码 4 与 16 的重连次数
	deadlineAuth int
	// forbidden 为建流阶段 403 短竞态的重连次数
	forbidden int
}

// isInteractionStreamForbidden 判断建流阶段的 403 是否为任务刚创建尚未可见的短竞态，写明拒绝原因的确定性 accessDenial 除外
func isInteractionStreamForbidden(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.StatusCode == http.StatusForbidden && rpcErr.accessDenial() == nil
}

// shouldRetryInteractionStream 判断 GetInteractionStream 在收到任务数据前的第 attempt 次失败是否以同一 interaction ID 重连
// 与官网前端相同重连 RPC 码 14（UNAVAILABLE）与 4（DEADLINE_EXCEEDED），码 16（UNAUTHENTICATED）只在该次取流已持续 elapsed 满 interactionStreamUnauthenticatedRetryAfter 时重连，码 4 与 16 合计受次数上限约束；
// 建流阶段（connectPhase）非 accessDenial 的 403 按任务刚创建尚未可见的短竞态重连，单独受次数上限约束
func shouldRetryInteractionStream(ctx context.Context, err error, attempt int, elapsed time.Duration, connectPhase bool, retries *interactionStreamRetries) bool {
	if ctx.Err() != nil || attempt >= interactionStreamMaxRetries {
		return false
	}
	if connectPhase && isInteractionStreamForbidden(err) {
		if retries.forbidden >= interactionStreamMaxForbiddenRetries {
			return false
		}
		retries.forbidden++
		return true
	}
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	switch {
	case rpcErr.Code == 14:
		return true
	case rpcErr.Code == 4, rpcErr.Code == 16 && elapsed >= interactionStreamUnauthenticatedRetryAfter:
		if retries.deadlineAuth >= interactionStreamMaxDeadlineAuthRetries {
			return false
		}
		retries.deadlineAuth++
		return true
	}
	return false
}

// encodeCancelInteractionPayload 按官网 3 字段格式编码 CancelInteraction：
// field 1 为 "interactions/<id>"，field 2 为 used_hosted_project，field 3 为模型名
func encodeCancelInteractionPayload(id string, model string, usedHostedProject bool) []byte {
	var hosted any
	if usedHostedProject {
		hosted = int64(1)
	}
	var wireModel any
	if trimmed := strings.TrimSpace(model); trimmed != "" {
		wireModel = wireModelName(trimmed)
	}
	body, _ := json.Marshal(trimWireNil([]any{"interactions/" + id, hosted, wireModel}))
	return body
}

// interactionCancelParams 捕获一次取消任务的重试参数快照，避免后台 goroutine 竞态读取包级变量
type interactionCancelParams struct {
	window time.Duration
	base   time.Duration
	cap    time.Duration
}

func currentInteractionCancelParams() interactionCancelParams {
	return interactionCancelParams{
		window: interactionCancelRetryWindow,
		base:   interactionCancelRetryBase,
		cap:    interactionCancelRetryCap,
	}
}

// cancelInteraction 发送 CancelInteraction，RPC 码 5 的失败发生在首次发送后 params.window 内时按 base、2·base…（上限 cap）退避重试，与官网前端相同
func (c *Client) cancelInteraction(ctx context.Context, accountID, id, model string, usedHostedProject bool, params interactionCancelParams) {
	body := encodeCancelInteractionPayload(id, model, usedHostedProject)
	startedAt := time.Now()
	delay := params.base
	for {
		response, err := c.do(ctx, "CancelInteraction", accountID, "", body, false)
		if err == nil {
			err = response.Body.Close()
		}
		if err == nil {
			return
		}
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == 5 && time.Since(startedAt) < params.window {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				slog.Warn("Deep Research 任务取消失败", "account", accountID, "interaction", id, "model", model, "error", ctx.Err())
				return
			case <-timer.C:
			}
			delay = min(delay*2, params.cap)
			continue
		}
		slog.Warn("Deep Research 任务取消失败", "account", accountID, "interaction", id, "model", model, "error", err)
		return
	}
}

// newInteractionCancel 返回幂等的后台任务取消回调（sync.Once 保护，最多执行一次）
// 透传 used_hosted_project 与模型名，任务刚创建尚未可见返回 RPC 码 5 时按 cancelInteraction 的窗口重试
func (c *Client) newInteractionCancel(accountID, id, model string, usedHostedProject bool) func() {
	params := currentInteractionCancelParams()
	var once sync.Once
	return func() {
		once.Do(func() {
			go func() {
				cancelCtx, stop := context.WithTimeout(context.Background(), interactionCancelTimeout)
				defer stop()
				c.cancelInteraction(cancelCtx, accountID, id, model, usedHostedProject, params)
			}()
		})
	}
}

// runInteractionTaskStream 按官网退避策略连接并消费同一后台任务的 GetInteractionStream
// 覆盖建连与流内首包前的瞬态错误，每次重连复用同一 interaction ID 并重签 WAA proof，避免重复创建后台任务
func (c *Client) runInteractionTaskStream(
	ctx context.Context,
	request GenerateRequest,
	entry modelEntry,
	route InteractionRouting,
	accountID string,
	id string,
	usedHostedProject bool,
	apiKey string,
	restoring bool,
) (<-chan Event, error) {
	cancel := c.newInteractionCancel(accountID, id, request.Model, usedHostedProject)
	streamBody, streamProofAt, err := encodeGetInteractionStreamRequest(id, request.Model, usedHostedProject)
	if err != nil {
		cancel()
		return nil, err
	}

	var retries interactionStreamRetries
	var lastErr error
	for attempt := 0; attempt <= interactionStreamMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			cancel()
			return nil, err
		}
		if attempt > 0 {
			timer := time.NewTimer(interactionStreamBackoff(attempt))
			select {
			case <-ctx.Done():
				timer.Stop()
				cancel()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			cancel()
			return nil, err
		}

		stream := newRPCRequest("GetInteractionStream", request.AccountID, request.ID, bytes.Clone(streamBody), true)
		stream.ProofAt = streamProofAt
		c.applyBenefitTier(stream.Method, request.AccountID, stream.Header)
		// GetInteractionStream 的 WAA 绑定输入是 interaction ID，清零 continuationProof 确保每次重签
		streamRequest := request
		streamRequest.continuationProof = ""
		streamRequest.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: id}}}}

		startedAt := time.Now()
		response, sendErr := c.protected.DoProtected(ctx, streamRequest, stream)
		if sendErr != nil {
			lastErr = fmt.Errorf("发送 AI Studio GetInteractionStream: %w", sendErr)
			if !shouldRetryInteractionStream(ctx, sendErr, attempt, time.Since(startedAt), true, &retries) {
				cancel()
				return nil, lastErr
			}
			continue
		}
		response, valErr := validateRPCResponse("GetInteractionStream", response)
		if valErr != nil {
			lastErr = valErr
			if !shouldRetryInteractionStream(ctx, valErr, attempt, time.Since(startedAt), true, &retries) {
				cancel()
				return nil, lastErr
			}
			continue
		}

		// 双状态取消锁：interactionEvents 向调用方交付首个事件、本循环接管本次尝试（accepted=true）后才允许其内部触发 cancel
		// 交付首个事件前失败先交回本循环决定同任务重连还是最终 cancel，避免重试途中误取消仍在执行的云端任务
		var mu sync.Mutex
		accepted := false
		cancelPending := false
		attemptTask := &interactionTask{
			id:      id,
			account: accountID,
			agent:   route.IsAgent(),
			cancel: func() {
				mu.Lock()
				if accepted {
					mu.Unlock()
					cancel()
					return
				}
				cancelPending = true
				mu.Unlock()
			},
		}
		events, streamErr := c.interactionEvents(ctx, request, entry, "GetInteractionStream", response, attemptTask, apiKey, restoring)
		if streamErr == nil {
			mu.Lock()
			accepted = true
			needCancel := cancelPending
			mu.Unlock()
			if needCancel {
				cancel()
			}
			return events, nil
		}
		if unwrapped, terminal := unwrapInteractionTerminalError(streamErr); terminal {
			return nil, unwrapped
		}
		lastErr = streamErr
		if !shouldRetryInteractionStream(ctx, streamErr, attempt, time.Since(startedAt), false, &retries) {
			cancel()
			return nil, lastErr
		}
	}
	cancel()
	return nil, lastErr
}

// generateInteractionTask 经 CreateInteraction 创建后台任务，再经 GetInteractionStream 读取增量与终态
// 调用方终态前取消或建流失败时，在后台发送 CancelInteraction；依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func (c *Client) generateInteractionTask(ctx context.Context, request GenerateRequest, entry modelEntry, route InteractionRouting, apiKey string, restoring bool) (<-chan Event, error) {
	reason := ""
	if request.Unary {
		reason = "该模型使用 CreateInteraction 后台任务，收集完成后返回"
	}
	reportUpstreamMode(ctx, "GetInteractionStream", "stream", 0, reason)
	response, err := c.sendInteraction(ctx, request, entry, route, "CreateInteraction", false)
	if err != nil {
		return nil, err
	}
	created, err := io.ReadAll(response.Body)
	if err != nil {
		response.finish(err)
		_ = response.Body.Close()
		return nil, fmt.Errorf("读取 AI Studio CreateInteraction: %w", err)
	}
	id, usedHostedProject, err := decodeCreateInteractionResponse(created)
	if err != nil {
		response.finish(err)
		_ = response.Body.Close()
		return nil, err
	}
	if closeErr := response.Body.Close(); closeErr != nil {
		return nil, fmt.Errorf("读取 AI Studio CreateInteraction: %w", closeErr)
	}
	accountID := request.AccountID
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		accountID = lease.Account().ID
	}
	return c.runInteractionTaskStream(ctx, request, entry, route, accountID, id, usedHostedProject, apiKey, restoring)
}

// decodeInteractionAnnotations 解码 content field 10 的注解：每项 field 1 与 2 为步骤文字中的起止字节位置，field 4 为来源网址与标题，field 6 为地点，field 7 为转写的 WordInfo
// 发出的位置加上 offset，即步骤文字在全部正文中的起始字节位置
// WordInfo 以 Text 为空的 EventText 发出，Citation 为其在正文中的位置；地点以一个来源与一个支撑片段的 EventGrounding 发出；其余种类的注解没有对应的规范事件，不发出
