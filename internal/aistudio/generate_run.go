package aistudio

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

func (c *Client) validateGenerateRequest(request GenerateRequest) error {
	normalized := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	var first error
	for _, catalog := range c.catalogs {
		entry, exists := catalog.lookup(normalized)
		if !exists {
			continue
		}
		err := validateGenerateEntry(request, entry)
		if err == nil {
			return nil
		}
		if first == nil {
			first = err
		}
	}
	return first
}

// validateGenerateEntry 按 Generate 的顺序校验工具、转写、生成参数与安全设置
func validateGenerateEntry(request GenerateRequest, entry modelEntry) error {
	if err := validateMediaParts(request.Contents); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if _, err := supportedTools(request.Tools, entry.model); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := validateTranscriptionConfig(request.Config.TranscriptionConfig, entry.model); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if interactionRouting(entry.model, entry.defaults, ChannelPlayground).IsInteraction() {
		return nil
	}
	if _, err := encodeGenerationConfig(applyModelMediaDefaults(request.Config, entry.model), entry.defaults); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if _, err := resolveSafetySettings(request.SafetySettings, entry.defaults.ImageRoute); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	return nil
}

func (c *Client) Generate(ctx context.Context, request GenerateRequest) (<-chan Event, error) {
	lease, leased := AccountLeaseFromContext(ctx)
	build := leased && lease.Channel() == ChannelBuild
	var entry modelEntry
	var err error
	if build {
		entry, err = c.buildModelEntry(ctx, request, lease)
	} else {
		entry, err = c.modelEntry(ctx, request.AccountID, request.Model)
	}
	if err != nil {
		return nil, err
	}
	channel := ChannelPlayground
	if build {
		channel = ChannelBuild
	}
	route := interactionRouting(entry.model, entry.defaults, channel)
	if leased {
		route = lease.routeFor(route)
		entry.defaults.InteractionStream, entry.defaults.InteractionTask = route.IsStream(), route.IsTask()
		entry.defaults.InteractionAgent, entry.defaults.InteractionModel = route.IsAgent(), route.IsModel()
	}
	apiKey, _ := ctx.Value(apiKeyContextKey{}).(string)
	assistant := entry.model.Capabilities["assistant_route"]
	if assistant && leased {
		request.System, request.Contents = lease.resolveAssistantSystemTurn(apiKey, request.System, request.Contents)
		request.assistantSystemResolved = true
	}
	if chineseRewriteEligible(request, entry) {
		request, err = applyChineseRewrite(request)
		if err != nil {
			return nil, err
		}
	}
	if thinkingGuardEligible(request, entry) {
		request = applyThinkingGuard(request, entry)
	}
	restoring := request.restoreModelTurns && !build && !assistant && !route.IsAgent()
	if restoring && c.turns != nil {
		var tip turnLink
		request.Contents, request.turnToken, tip = c.turns.restore(apiKey, request.Contents)
		if route.IsInteraction() {
			request.turnToken = ""
		}
		request.turnChain = turnChain{contents: request.Contents, tip: tip}
	}
	if err := validateMediaParts(request.Contents); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if !build && strings.EqualFold(strings.TrimSpace(request.Config.ResponseMIMEType), "text/x.enum") {
		request.Config.ResponseMIMEType, request.enumText = "application/json", true
	}
	request.Tools, err = supportedTools(request.Tools, entry.model)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if !entry.model.Capabilities["function_declarations"] {
		request.Contents, err = transcribeFunctionParts(request.Contents)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
		}
	}
	if route.IsStream() && entry.defaults.VideoOutput {
		request.Tools = Tools{}
	}
	if !build {
		request.Tools = declaredComputerActions(request.Tools)
	}
	useReplyTool := !route.IsInteraction() && replyToolEligible(request, entry, build, assistant)
	request, contract, err := prepareToolRequestWithReplyTool(request, true, useReplyTool)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	reportReplyToolActive(ctx, useReplyTool)
	if useReplyTool {
		request = applyReplyTool(request)
		if contract == nil {
			contract = &toolContract{}
		}
		contract.replyTool = true
		contract.stopSequences = request.Config.StopSequences
	}
	if err := validateTranscriptionConfig(request.Config.TranscriptionConfig, entry.model); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if request.Truncate && entry.model.InputTokenLimit > 0 {
		request, err = c.truncateRequest(ctx, request, entry.model.InputTokenLimit)
		if err != nil {
			return nil, err
		}
	}
	if route.IsStream() {
		events, err := c.generateInteraction(ctx, request, entry, route, apiKey, restoring)
		if err != nil {
			return nil, err
		}
		return contract.forward(ctx, events), nil
	}
	if route.IsTask() {
		events, err := c.generateInteractionTask(ctx, request, entry, route, apiKey, restoring)
		if err != nil {
			return nil, err
		}
		return contract.forward(ctx, events), nil
	}
	request.Config = applyModelMediaDefaults(request.Config, entry.model)
	request.ImageRoute = entry.defaults.ImageRoute
	request.Contents, request.Config.SpeechConfig = applySpeechTranscript(request.Contents, entry.model, request.Config.SpeechConfig)
	request.Contents = alignTurnImages(request.Contents, entry.model)
	wireRequest := request
	wireRequest.Config.StopSequences = nil
	// accountCtx 是发送请求所用的上下文，续写轮换账户后为新账户的上下文
	accountCtx := ctx
	switched := func(next context.Context, accountID string) {
		accountCtx, request.AccountID, wireRequest.AccountID = next, accountID, accountID
	}
	sendRequest := func() (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
		switch {
		case assistant:
			return c.sendAssistant(accountCtx, wireRequest, entry)
		case build:
			return c.sendBuild(accountCtx, wireRequest, entry)
		default:
			return c.sendPlayground(accountCtx, wireRequest, entry, switched)
		}
	}
	response, decodeStream, err := sendRequest()
	if err != nil {
		return nil, err
	}
	matcher := newStopSequenceMatcher(request.Config.StopSequences)
	var stopTokenCount <-chan tokenCountResult
	cancelTokenCount := context.CancelFunc(func() {})
	if matcher != nil {
		stopTokenCount, cancelTokenCount = c.countStopInput(ctx, request)
	}
	events := make(chan Event, 8)
	go func() {
		defer close(events)
		defer cancelTokenCount()
		closeOnCancel := func(response *RPCResponse) func() bool {
			return context.AfterFunc(ctx, func() {
				_ = response.Body.Close()
			})
		}
		stopClose := closeOnCancel(response)
		defer func() { stopClose() }()
		providerModel := entry.model.ID
		// sentOutput 表示下游已收到本次生成的事件
		sentOutput := false
		contractState := contract.newState(ctx)
		writeEvent := func(event Event) bool {
			select {
			case events <- event:
				sentOutput = true
				return true
			case <-ctx.Done():
				return false
			}
		}
		defer func() {
			if ctx.Err() == nil {
				contractState.close(writeEvent)
			}
		}()
		send := func(event Event) error {
			providerModel = cmp.Or(event.ProviderModel, providerModel)
			event.ProviderModel = providerModel
			if !contractState.push(event, writeEvent) {
				return ctx.Err()
			}
			return nil
		}
		var usage *Usage
		var finish *Event
		var output Output
		// turn 是按上游顺序未合并的本轮 Part 与轮次令牌，生成完整结束后保存供下一轮补回
		var turn modelTurn
		// committed 表示本次生成已有不能随重新生成丢弃的输出：客户端收到的正文、函数调用与媒体，或重新执行有外部副作用的服务端工具调用
		committed := false
		// held 暂存 committed 之前收到的网页来源、引用与思考签名，非流式请求另暂存思考内容，重新生成时丢弃
		var held []Event
		releaseHeld := func() error {
			for _, event := range held {
				if err := send(event); err != nil {
					return err
				}
			}
			held = nil
			return nil
		}
		// roundParts 记录当前上游回合收到的未合并 Part，用于回复工具在 more=true 提前收尾时自动构造续接轮
		var roundParts []Part
		matchedStopSequence := ""
		emitEvent := func(event Event) error {
			turn.turnToken = cmp.Or(event.TurnToken, turn.turnToken)
			switch event.Kind {
			case EventUsage:
				value := *event.Usage
				usage = &value
				return nil
			case EventFinish:
				value := event
				finish = &value
				return nil
			default:
				if event.Kind == EventGrounding {
					output.locateSegments(event.Grounding)
				}
				hiddenTool := serverToolHidden(request, event)
				if hiddenTool && !serverSideInvocations(request.Tools, entry.defaults.ImageRoute) {
					// 只为取得 URL context 读取状态而开启的工具步骤与不开启时一样不输出，签名属于工具步骤，回传时上游不接受
					return nil
				}
				if !hiddenTool || !serverToolReplayable(event) {
					output.Add(event)
					if event.HasContent() {
						if restoring {
							turn.parts = append(turn.parts, clonePart(event.Part))
						}
						if useReplyTool {
							roundParts = append(roundParts, clonePart(event.Part))
						}
					}
					committed = committed || !event.Thought && event.payload()
				}
				if committed {
					if err := releaseHeld(); err != nil {
						return err
					}
				} else if event.Kind == EventGrounding || event.Kind == EventCitation {
					held = append(held, event)
					return nil
				}
				if request.Config.HideThinking && event.Kind == EventReasoning || hiddenTool {
					if event.ThoughtSignature == "" {
						return nil
					}
					event = Event{
						Kind: EventThoughtSignature, Part: Part{ThoughtSignature: event.ThoughtSignature},
						TurnToken: event.TurnToken, DebugInfo: event.DebugInfo, ResponseID: event.ResponseID, FrameUsage: event.FrameUsage, FinishFrame: event.FinishFrame,
					}
				}
				if !committed && (event.Kind == EventThoughtSignature || request.Unary && event.Thought) {
					held = append(held, event)
					return nil
				}
				return send(event)
			}
		}
		// roundUsage 是本次尝试最近一帧的上游用量，流中断时没有用量事件
		var roundUsage *Usage
		roundEmit := func() func(Event) error {
			emit := stopSequenceEmitter(matcher, emitEvent, &matchedStopSequence)
			if request.enumText {
				emit = enumEmitter(emit)
			}
			return func(event Event) error {
				roundUsage = cmp.Or(event.FrameUsage, roundUsage)
				return emit(event)
			}
		}
		err := decodeStream(observeStreamActivity(ctx, response.Body), roundEmit())
		response.finish(err)
		// 写代码助手的调用块错误已在 trajectory 内重答，这里只重新生成发送与读取失败
		for regenerated := 0; regenerated < regenerations && regenerable(ctx, err, finish, committed) && (err != nil || !assistant); regenerated++ {
			if err != nil {
				reportRegeneration(ctx, regenerated+1, err.Error())
			} else {
				reportRegeneration(ctx, regenerated+1, fmt.Sprintf("结束原因 %s", finish.FinishReason))
			}
			stopClose()
			_ = response.Body.Close()
			usage, finish, held, turn, roundUsage, output, roundParts = nil, nil, nil, modelTurn{}, nil, Output{}, nil
			contractState = contract.newState(ctx)
			if response, decodeStream, err = sendRequest(); err != nil {
				if ctx.Err() == nil {
					_ = send(Event{Kind: EventError, Err: err})
				}
				return
			}
			stopClose = closeOnCancel(response)
			matcher = newStopSequenceMatcher(request.Config.StopSequences)
			err = decodeStream(observeStreamActivity(ctx, response.Body), roundEmit())
			response.finish(err)
		}
		// 回复工具开启且模型发 final(more=true) 提前收尾时，自动回传 functionResponse 续接（上限 maxReplyToolContinuationRounds 轮）
		replyContinued := false
		for replyRound := 0; useReplyTool && !build && !assistant && replyRound < maxReplyToolContinuationRounds && ctx.Err() == nil && err == nil && finish != nil && finish.FinishReason == "stop" && !contractState.stopped(); replyRound++ {
			results, ok := replyToolContinuationResults(roundParts)
			if !ok {
				break
			}
			replyContinued = true
			reportReplyToolContinuation(ctx)
			stopClose()
			_ = response.Body.Close()
			prevUsage := cmp.Or(usage, roundUsage)
			wireRequest.Contents = append(slices.Clip(wireRequest.Contents),
				Content{Role: RoleAssistant, Parts: roundParts},
				Content{Role: RoleUser, Parts: results},
			)
			wireRequest.continuationProof = ""
			wireRequest.continuationToken = ""
			wireRequest.continuationRound = 0
			wireRequest.turnToken = ""
			usage, finish, roundUsage, roundParts = nil, nil, nil, nil
			response, decodeStream, err = sendRequest()
			for err != nil && retryableAccountError(err) {
				accounts, ok := accountCtx.Value(continuationAccountsKey{}).(ContinuationAccounts)
				if !ok {
					break
				}
				next, switchErr := accounts(accountCtx, err)
				if switchErr != nil {
					if !errors.Is(switchErr, ErrNoEligibleAccount) {
						err = errors.Join(err, switchErr)
					}
					break
				}
				lease, _ := AccountLeaseFromContext(next)
				switched(next, lease.Account().ID)
				response, decodeStream, err = sendRequest()
			}
			if err != nil {
				stopClose = func() bool { return false }
				usage = prevUsage
				break
			}
			stopClose = closeOnCancel(response)
			err = decodeStream(observeStreamActivity(ctx, response.Body), roundEmit())
			response.finish(err)
			if prevUsage != nil {
				if current := cmp.Or(usage, roundUsage); current != nil {
					merged := mergeContinuedUsage(*prevUsage, *current)
					usage = &merged
				} else {
					usage = prevUsage
				}
			}
		}
		if errors.Is(err, errStopSequenceMatched) {
			if response != nil && response.Body != nil {
				_ = response.Body.Close()
			}
			if releaseHeld() != nil {
				return
			}
			finishAtStopSequence(ctx, request, output, stopTokenCount, matchedStopSequence, send)
			return
		}
		if response != nil && response.Body != nil {
			if closeErr := response.Body.Close(); err == nil {
				err = closeErr
			}
		}
		if ctx.Err() == nil && matcher != nil {
			if pending := matcher.flush(); pending != "" {
				if flushErr := emitEvent(Event{Kind: EventText, Text: pending}); err == nil {
					err = flushErr
				}
			}
		}
		// feedback 是上游拦截帧，按输入本身拦截时保持输入拒绝，其余拦截作为内容策略错误由客户端重试
		var feedback *PromptFeedbackError
		if errors.As(err, &feedback) && !feedback.InputBlocked() {
			err = &ContentPolicyError{Reason: feedback.Reason, Message: feedback.Message}
			usage = cmp.Or(usage, feedback.Usage)
		}
		// trailing 记录首轮已输出函数调用后出现的尾部错误或内容策略终态，此时按正常完成结束
		// 回复工具自动续接轮中的错误与内容策略终态走下方流中错误路径返回
		var trailing error
		switch {
		case ctx.Err() != nil:
		case err != nil && !replyContinued && calledFunction(output):
			trailing, err = err, nil
			finish = &Event{Kind: EventFinish, FinishReason: "stop"}
			if usage == nil {
				usage = roundUsage
			}
		case finish != nil && !replyContinued && contentPolicyFinish(finish.FinishReason) && calledFunction(output):
			trailing = &ContentPolicyError{Reason: finish.FinishReason, Message: finish.FinishMessage}
			finish.FinishReason, finish.FinishMessage = "stop", ""
		}
		var policy *ContentPolicyError
		switch {
		case errors.As(err, &policy):
		case err != nil:
			if ctx.Err() == nil {
				_ = send(Event{Kind: EventError, Err: err})
			}
			return
		case finish != nil && contentPolicyFinish(finish.FinishReason):
			policy = &ContentPolicyError{Reason: finish.FinishReason, Message: finish.FinishMessage}
		case finish != nil && abnormalGenerationFinish(finish.FinishReason) && len(output.Visible()) == 0 && (request.Config.HideThinking || len(output.Parts) == 0) && !request.KeepAbnormalFinish:
			if ctx.Err() == nil {
				_ = send(Event{Kind: EventError, Err: &AbnormalFinishError{Reason: finish.FinishReason, Message: finish.FinishMessage, Usage: usage}})
			}
			return
		}
		if policy != nil {
			if !sentOutput {
				policy.Usage = usage
			} else if usage != nil && send(Event{Kind: EventUsage, Usage: usage}) != nil {
				return
			}
			if ctx.Err() == nil {
				_ = send(Event{Kind: EventError, Err: policy})
			}
			return
		}
		if releaseHeld() != nil {
			return
		}
		if usage == nil {
			usage = localCompleteUsage(request, output)
		} else if usage.OutputTokensMissing {
			outputTokens := usage.TotalTokens - usage.InputTokens - usage.ToolTokens - usage.ReasoningTokens
			if outputTokens < 0 {
				outputTokens = localPartsTokens(output.Visible())
			}
			usage.OutputTokens = outputTokens
			usage.OutputTokensMissing = false
		}
		if err := send(Event{Kind: EventUsage, Usage: usage}); err != nil {
			return
		}
		if finish != nil {
			finish.TrailingError = trailing
			_ = send(*finish)
		}
		if restoring && trailing == nil && !(contract != nil && contract.replyTool && calledReplyTool(output)) {
			c.turns.store(apiKey, request.turnChain.tip, turn)
		}
	}()
	return events, nil
}

// calledFunction 表示本次生成已输出函数调用，上游的函数调用 Part 总是完整到达
func calledFunction(output Output) bool {
	return slices.ContainsFunc(output.Parts, func(part Part) bool { return part.FunctionCall != nil })
}

// contentPolicyFinish 判断结束原因是否属于内容策略拦截（按 5xx 返回供客户端重试）
// 依据见 docs/protocol.md「5. 增量流、思考、usage、来源与错误」
func contentPolicyFinish(reason string) bool {
	switch reason {
	case "safety", "recitation", "blocklist", "prohibited_content", "spii", "image_safety", "image_prohibited_content", "image_recitation":
		return true
	}
	return false
}

// abnormalGenerationFinish 判断结束原因是否属于可重新生成的异常工具调用或格式错误
func abnormalGenerationFinish(reason string) bool {
	switch reason {
	case "malformed_function_call", "unexpected_tool_call", "malformed_response":
		return true
	}
	return false
}

// regenerable 表示上游以函数调用格式错误、意外的工具调用或响应格式异常结束、流在完成帧之前中断或流尾为 5xx 错误，且本次生成还没有不能丢弃的输出
func regenerable(ctx context.Context, err error, finish *Event, committed bool) bool {
	if err != nil {
		var interrupted *StreamInterruptedError
		var rpcError *RPCError
		if ctx.Err() != nil || !errors.As(err, &interrupted) && !(errors.As(err, &rpcError) && rpcError.StatusCode >= http.StatusInternalServerError) {
			return false
		}
	} else if finish == nil || !abnormalGenerationFinish(finish.FinishReason) {
		return false
	}
	return !committed
}

// countStopInput 并发计数请求输入，供本地命中 stop sequence 后补全用量
func (c *Client) countStopInput(ctx context.Context, request GenerateRequest) (<-chan tokenCountResult, context.CancelFunc) {
	countContext, cancel := context.WithCancel(ctx)
	results := make(chan tokenCountResult, 1)
	countRequest := TokenCountRequest{
		Model: request.Model, System: request.System, Contents: request.Contents, Tools: request.Tools,
	}
	go func() {
		count, err := c.CountTokensForAccount(countContext, request.AccountID, countRequest)
		results <- tokenCountResult{count: count, err: err}
		close(results)
	}()
	return results, cancel
}

// stopSequenceEmitter 在 stop sequence 处截断正文，非正文事件前补发暂存文本，命中时记录序列并返回 errStopSequenceMatched
func stopSequenceEmitter(matcher *stopSequenceMatcher, forward func(Event) error, matched *string) func(Event) error {
	return func(event Event) error {
		if matcher == nil {
			return forward(event)
		}
		if pending := matcher.boundary(event.Kind); pending != "" {
			if err := forward(Event{Kind: EventText, ProviderModel: event.ProviderModel, Text: pending}); err != nil {
				return err
			}
		}
		if event.Kind != EventText {
			return forward(event)
		}
		text, sequence := matcher.write(event.Text)
		if text != "" {
			event.Text = text
			if err := forward(event); err != nil {
				return err
			}
		}
		if sequence != "" {
			*matched = sequence
			return errStopSequenceMatched
		}
		return nil
	}
}

// finishAtStopSequence 以权威输入计数补发用量，再发送 stop_sequence 终态；计数失败时只发送终态
func finishAtStopSequence(ctx context.Context, request GenerateRequest, output Output, counts <-chan tokenCountResult, sequence string, send func(Event) error) {
	select {
	case result := <-counts:
		if result.err == nil {
			if err := send(Event{Kind: EventUsage, Usage: countedCompleteUsage(request, output, result.count)}); err != nil {
				return
			}
		}
	case <-ctx.Done():
		return
	}
	_ = send(Event{Kind: EventFinish, FinishReason: "stop_sequence", StopSequence: sequence})
}

// truncateRequest 按权威计数删除最早的完整对话轮次，倍增定位后二分查找最少的删除轮数
func (c *Client) truncateRequest(ctx context.Context, request GenerateRequest, limit int64) (GenerateRequest, error) {
	starts := []int{0}
	for start := 0; ; {
		next := nextConversationTurn(request.Contents[start:])
		if next < 0 {
			break
		}
		start += next
		starts = append(starts, start)
	}
	fits := func(index int) (bool, error) {
		count, err := c.CountTokensForAccount(ctx, request.AccountID, TokenCountRequest{
			Model: request.Model, System: request.System, Contents: request.Contents[starts[index]:], Tools: request.Tools,
		})
		return err == nil && count.InputTokens <= limit, err
	}
	if ok, err := fits(0); err != nil || ok {
		return request, err
	}
	failed, fitted := 0, 1
	for {
		fitted = min(fitted, len(starts)-1)
		if fitted == failed {
			return request, fmt.Errorf("%w: 最新对话轮次超过模型上下文窗口 %d", ErrInvalidArgument, limit)
		}
		ok, err := fits(fitted)
		if err != nil {
			return request, err
		}
		if ok {
			break
		}
		failed, fitted = fitted, fitted*2
	}
	for fitted-failed > 1 {
		middle := (failed + fitted) / 2
		ok, err := fits(middle)
		if err != nil {
			return request, err
		}
		if ok {
			fitted = middle
		} else {
			failed = middle
		}
	}
	request.Contents = request.Contents[starts[fitted]:]
	return request, nil
}

// nextConversationTurn 查找保留工具调用与结果配对的下一轮用户消息
func nextConversationTurn(contents []Content) int {
	for index := 1; index < len(contents); index++ {
		if contents[index].Role == RoleUser && !slices.ContainsFunc(contents[index].Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			return index
		}
	}
	return -1
}

// sendPlayground 编码并发送 Playground GenerateContent，返回响应与含完成帧校验的流解码，续写轮换账户后以新账户的上下文与 ID 调用 switched
func (c *Client) sendPlayground(ctx context.Context, request GenerateRequest, entry modelEntry, switched func(context.Context, string)) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	reason := ""
	if request.Unary {
		reason = "Playground GenerateContent 使用服务端流，收集完成后返回"
	}
	reportUpstreamMode(ctx, "GenerateContent", "stream", 0, reason)
	runtime := RequestContext{}
	if c.contextProvider != nil {
		var err error
		runtime, err = c.contextProvider.RequestContext(ctx, request.AccountID)
		if err != nil {
			return nil, nil, fmt.Errorf("读取 AI Studio 请求上下文: %w", err)
		}
	}
	body, proofAt, bodyParts, proofPart, meta, err := encodeGenerateContentPrepared(request, entry.defaults, runtime)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	response, err := c.doProtectedParts(ctx, request, body, proofAt, bodyParts, proofPart, meta)
	if err != nil {
		return nil, nil, err
	}
	request.continuationProof = response.Proof
	_, originals := buildFunctionNameMap(request.Tools.Functions, request.Contents)
	return response, func(source io.Reader, emit func(Event) error) error {
		return c.decodePlaygroundRounds(ctx, request, entry.defaults, runtime, source, response.finish, restoreFunctionNamesMap(originals, emit), switched)
	}, nil
}

type continuationAccountsKey struct{}

// ContinuationAccounts 在续写轮以可换账户的错误失败后返回改由其他账户发送该轮的上下文
type ContinuationAccounts func(context.Context, error) (context.Context, error)

// ContextWithContinuationAccounts 返回续写轮可经 accounts 换账户发送的上下文
func ContextWithContinuationAccounts(ctx context.Context, accounts ContinuationAccounts) context.Context {
	return context.WithValue(ctx, continuationAccountsKey{}, accounts)
}

// decodePlaygroundRounds 解码 GenerateContent 响应流并按上游 continuation token 自动续写
// 续写轮遇可换账户错误时经 ContinuationAccounts 换号重发并回调 switched，无可用账户时返回上游错误
// 续写协议与用量合并依据见 docs/protocol.md「5. 增量流、思考、usage、来源与错误」
func (c *Client) decodePlaygroundRounds(ctx context.Context, request GenerateRequest, defaults GenerationDefaults, runtime RequestContext, source io.Reader, finishRound func(error), emit func(Event) error, switched func(context.Context, string)) error {
	total := int64(0)
	if defaults.ContinuedOutputTokens > 0 {
		config, err := encodeGenerationConfig(request.Config, defaults)
		if err != nil {
			return err
		}
		if len(config) > 3 {
			total, _ = config[3].(int64)
		}
	}
	var previous *Usage
	closeRound := func() {}
	defer func() { closeRound() }()
	for {
		decoder := NewFrameDecoder()
		decoder.continuable = defaults.ContinuedOutputTokens > 0
		if len(request.System) > 0 {
			decoder.systemRoleTokens = 1
		}
		decoder.continueAtMaxTokens = int64(request.continuationRound+1)*continuationStep(request, defaults) < total
		stepLimited := request.continuationRound > 0
		forward := emit
		if previous != nil || stepLimited {
			forward = func(event Event) error {
				if previous != nil && event.Kind == EventUsage {
					merged := mergeContinuedUsage(*previous, *event.Usage)
					event.Usage = &merged
				}
				if previous != nil && event.FrameUsage != nil {
					merged := mergeContinuedUsage(*previous, *event.FrameUsage)
					event.FrameUsage = &merged
				}
				event.OutputStepLimited = stepLimited && event.Kind == EventFinish && event.FinishReason == "max_tokens"
				return emit(event)
			}
		}
		if err := DecodeGenerateStream(source, decoder, forward); err != nil {
			finishRound(err)
			return err
		}
		if err := decoder.End(); err != nil {
			finishRound(err)
			return err
		}
		finishRound(nil)
		if decoder.continuation == "" {
			return nil
		}
		if decoder.usage != nil {
			merged := *decoder.usage
			if previous != nil {
				merged = mergeContinuedUsage(*previous, merged)
			}
			previous = &merged
		}
		request.continuationRound++
		request.continuationToken = decoder.continuation
		reportUpstreamMode(ctx, "GenerateContent", "stream", request.continuationRound, "")
		body, proofAt, bodyParts, proofPart, meta, err := encodeGenerateContentPrepared(request, defaults, runtime)
		if err != nil {
			return err
		}
		closeRound()
		response, err := c.doProtectedParts(ctx, request, body, proofAt, bodyParts, proofPart, meta)
		for err != nil && retryableAccountError(err) {
			accounts, ok := ctx.Value(continuationAccountsKey{}).(ContinuationAccounts)
			if !ok {
				break
			}
			next, switchErr := accounts(ctx, err)
			if switchErr != nil {
				if !errors.Is(switchErr, ErrNoEligibleAccount) {
					err = errors.Join(err, switchErr)
				}
				break
			}
			ctx = next
			lease, _ := AccountLeaseFromContext(ctx)
			request.AccountID, request.continuationProof = lease.Account().ID, ""
			switched(ctx, request.AccountID)
			if c.contextProvider != nil {
				if runtime, err = c.contextProvider.RequestContext(ctx, request.AccountID); err != nil {
					return fmt.Errorf("读取 AI Studio 请求上下文: %w", err)
				}
			}
			if body, proofAt, bodyParts, proofPart, meta, err = encodeGenerateContentPrepared(request, defaults, runtime); err != nil {
				return err
			}
			reportUpstreamMode(ctx, "GenerateContent", "stream", request.continuationRound, "")
			response, err = c.doProtectedParts(ctx, request, body, proofAt, bodyParts, proofPart, meta)
		}
		if err != nil {
			return err
		}
		request.continuationProof = response.Proof
		stopClose := context.AfterFunc(ctx, func() {
			_ = response.Body.Close()
		})
		closeRound = func() {
			stopClose()
			_ = response.Body.Close()
		}
		finishRound = response.finish
		source = observeStreamActivity(ctx, response.Body)
	}
}

// mergeContinuedUsage 合并续写前后两轮用量，以新一轮为基础累加输出、思考与工具用量，总量为新一轮总量加上之前各轮的这三项
func mergeContinuedUsage(previous Usage, next Usage) Usage {
	if next.OutputTokensMissing {
		next.OutputTokens = max(0, next.TotalTokens-next.InputTokens-next.ToolTokens-next.ReasoningTokens)
	}
	if previous.OutputTokensMissing {
		previous.OutputTokens = max(0, previous.TotalTokens-previous.InputTokens-previous.ToolTokens-previous.ReasoningTokens)
	}
	return Usage{
		InputTokens:     next.InputTokens,
		CachedTokens:    next.CachedTokens,
		OutputTokens:    previous.OutputTokens + next.OutputTokens,
		ReasoningTokens: previous.ReasoningTokens + next.ReasoningTokens,
		ToolTokens:      previous.ToolTokens + next.ToolTokens,
		TotalTokens:     next.TotalTokens + previous.OutputTokens + previous.ReasoningTokens + previous.ToolTokens,
	}
}

// DecodeGenerateStream 按网络到达顺序解码 GenerateContent repeated 帧
func DecodeGenerateStream(source io.Reader, decoder *FrameDecoder, emit func(Event) error) error {
	return decodeGenerateItems(source, func(raw json.RawMessage) error {
		events, err := decoder.decodeValid(raw)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := emit(event); err != nil {
				return err
			}
		}
		return nil
	})
}
