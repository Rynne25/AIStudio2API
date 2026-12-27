package aistudio

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type assistantTurn struct {
	request GenerateRequest
	target  assistantTarget
	// previous 是续接的 trajectory 在本轮之前的续接位置，开启新 trajectory 时为空
	previous string
	// historyGroups 是 trajectory 转录在自定义指令中的开头分组数
	historyGroups int
	// context 是 trajectory 中最近一个说明文件的系统提示词与函数声明摘要，trajectory 没有说明文件时为空
	context string
}

// assistantModelTail 表示对话最后一组是模型轮
func assistantModelTail(links []turnLink) bool {
	return len(links) > 0 && links[len(links)-1].model
}

// assistantPartsTooLong 表示 contents 中各轮的本地 Token 数之和超过 assistantTurnTokenLimit
func assistantPartsTooLong(contents []Content) bool {
	var total int64
	for _, content := range contents {
		total += localPartsTokens(content.Parts)
		if total > assistantTurnTokenLimit {
			return true
		}
	}
	return false
}

// planAssistantTurn 按续接的 trajectory 改写请求，返回本轮之后自定义指令中转录的开头分组数与说明文件摘要
// 用了说明文件时开头分组数为 0
// 续接与开启新 trajectory 的转录规则见 docs/build.md「对话历史转录」「说明文件」
func planAssistantTurn(request GenerateRequest, links []turnLink, trajectory *assistantTrajectory, start int) (GenerateRequest, int, string, error) {
	context, err := assistantContextDigest(request)
	if err != nil {
		return request, 0, "", err
	}
	groups := 0
	tail := 0
	if len(links) > 1 {
		tail = links[len(links)-2].end
	}
	switch {
	case trajectory != nil:
		groups = trajectory.HistoryGroups
	case assistantModelTail(links) || len(links) > 0 && assistantPartsTooLong(request.Contents[tail:]):
		groups = len(links)
		start = len(request.Contents)
	case len(links) > 1:
		groups = len(links) - 1
		start = tail
	}
	transcribed := 0
	if groups > 0 {
		transcribed = links[groups-1].end
	}
	filed := trajectory != nil && trajectory.Context != ""
	prepared, file, err := assistantToolPrompt(request, transcribed, start, filed, !filed || trajectory.Context != context)
	if !file {
		return prepared, groups, "", err
	}
	return prepared, 0, context, err
}

// assistantPromptText 返回提交轮次中的正文，以换行连接，作为新建应用的首条提示
func assistantPromptText(contents []Content) string {
	var texts []string
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.Text != "" && !part.Thought {
				texts = append(texts, part.Text)
			}
		}
	}
	return strings.Join(texts, "\n")
}

// prepareAssistantTurn 按 docs/build.md「对话与应用」确定本轮提交目标并改写请求
// 续接已有 trajectory 时仅提交续接点后轮次，否则新开 trajectory；无应用或 404 时新建应用
// 附件与说明文件上传和新建应用、开启新 trajectory 并发执行
func (c *Client) prepareAssistantTurn(ctx context.Context, lease *AccountLease, request GenerateRequest, rawContents []Content, links []turnLink, apiKey string, agency bool) (assistantTurn, error) {
	applet := lease.assistantAppletID()
	var opened assistantOpenedApplet
	if applet != "" {
		var err error
		if opened, err = c.openAssistantApplet(ctx, lease, applet, request.Model, agency); errors.Is(err, errAssistantAppletGone) {
			applet = ""
		} else if err != nil {
			return assistantTurn{}, err
		}
	}
	var trajectory *assistantTrajectory
	start := 0
	if applet != "" {
		trajectory, start = lease.findAssistantTrajectory(apiKey, rawContents, links)
	}
	if trajectory != nil && !canContinueAssistantTrajectory(trajectory, opened, agency) {
		trajectory, start = nil, 0
	}
	prepared, groups, context, err := planAssistantTurn(request, links, trajectory, start)
	if err != nil {
		return assistantTurn{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	turn := assistantTurn{historyGroups: groups, context: context}
	contents := prepared.Contents
	var uploaded sync.WaitGroup
	var uploadErr error
	uploaded.Go(func() { prepared.Contents, uploadErr = c.uploadAssistantAttachments(ctx, request.AccountID, contents) })
	switch {
	case applet == "":
		var initialTrajectory string
		applet, initialTrajectory, err = c.createAssistantApplet(ctx, lease, request.Model, assistantPromptText(contents))
		turn.target = assistantTarget{applet: applet, trajectory: initialTrajectory, newApplet: true, agency: agency}
	case trajectory != nil:
		cursor, interactionID := trajectory.Cursor, trajectory.InteractionID
		if cursor == 0 && opened.trajectory == trajectory.ID && opened.cursor > 0 {
			cursor, interactionID = opened.cursor, opened.interactionID
		}
		turn.target = assistantTarget{applet: applet, trajectory: trajectory.ID, cursor: cursor, interactionID: interactionID, agency: agency}
		turn.previous = trajectory.Tip
	default:
		c.startAssistantTrajectory(ctx, request.AccountID, applet)
		newTraj := ""
		if agency {
			// 已有应用中的新 trajectory 由客户端生成大写 UUIDv4 写入 field 2
			newTraj = strings.ToUpper(newUUIDv4())
		}
		turn.target = assistantTarget{applet: applet, trajectory: newTraj, fresh: true, agency: agency}
	}
	uploaded.Wait()
	if err = cmp.Or(err, uploadErr); err != nil {
		return assistantTurn{}, err
	}
	turn.request = prepared
	return turn, nil
}

// canContinueAssistantTrajectory 判断已保存的 trajectory 能否在当前协议下直接续接，不能时在同一应用内新开 trajectory 并转录历史
// legacy 切到 agency 要求 trajectory 或 LoadHistory 已回填有效游标，agency 切到 legacy 不续接
func canContinueAssistantTrajectory(trajectory *assistantTrajectory, opened assistantOpenedApplet, agency bool) bool {
	if trajectory == nil {
		return false
	}
	if agency {
		if trajectory.Protocol == assistantProtocolAgency {
			return true
		}
		return trajectory.Cursor > 0 || (opened.trajectory == trajectory.ID && opened.cursor > 0)
	}
	return trajectory.Protocol != assistantProtocolAgency
}

// assistantGeneration 是 legacy CodeAssistantOffline 返回的任务与所在 trajectory
type assistantGeneration struct {
	task       string
	trajectory string
}

// sendAssistant 按账户选定的协议（agency 走 StreamRunAgentTask，legacy 走 CodeAssistantOffline）提交本轮并返回任务流
// 回复完整结束时保存 trajectory 的续接位置与游标，否则取消未完成的任务并放弃续接位置，每轮结束异步发送 MakerSuiteService/Log
func (c *Client) sendAssistant(ctx context.Context, request GenerateRequest, entry modelEntry) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	lease, ok := AccountLeaseFromContext(ctx)
	if !ok {
		return nil, nil, fmt.Errorf("Build 写代码助手请求缺少账户租约")
	}
	agency, err := c.resolveAssistantProtocol(ctx, request.AccountID)
	if err != nil {
		return nil, nil, err
	}
	rpcMethod := assistantOfflineMethod
	if agency {
		rpcMethod = assistantStreamMethod
	}
	reason := ""
	if request.Unary {
		reason = "Build 写代码助手使用服务端流，收集完成后返回"
	}
	reportUpstreamMode(ctx, rpcMethod, "stream", 0, reason)
	c.assistants.yieldPostTurn(ctx, request.AccountID)
	var functions []string
	if request.Tools.ToolConfig.Mode != "none" {
		for _, function := range request.Tools.Functions {
			functions = append(functions, function.Name)
		}
	}
	apiKey, _ := ctx.Value(apiKeyContextKey{}).(string)
	if !request.assistantSystemResolved {
		request.System, request.Contents = lease.resolveAssistantSystemTurn(apiKey, request.System, request.Contents)
	}
	rawContents := request.Contents
	links := turnLinks(rawContents)
	request.Contents = assistantSearches.restore(apiKey, rawContents)
	cleanup := &assistantCleanup{client: c, ctx: context.WithoutCancel(ctx), lease: lease, agency: agency, startedAt: time.Now(), release: lease.Retain()}
	var stream *RPCResponse
	var legacyStreamBody []byte
	for recreated := false; ; recreated = true {
		turn, err := c.prepareAssistantTurn(ctx, lease, request, rawContents, links, apiKey, agency)
		if err != nil {
			cleanup.run()
			return nil, nil, err
		}
		cleanup.turn = turn
		runID := strings.ToUpper(newUUIDv4())
		var legacyGen assistantGeneration
		if agency {
			stream, err = c.openAssistantAgencyGeneration(ctx, turn.request, entry, turn.target, runID)
		} else {
			legacyGen, legacyStreamBody, stream, err = c.openAssistantLegacyGeneration(ctx, turn.request, entry, turn.target, runID)
		}
		var failure *RPCError
		if err != nil && !recreated && legacyGen.task == "" && !turn.target.created() && errors.As(err, &failure) && failure.StatusCode == http.StatusNotFound {
			// 应用或 trajectory 已不存在：重新打开应用，应用已删除时新建，续接的 trajectory 不再续接
			c.assistants.forget(request.AccountID)
			if turn.previous == "" {
				continue
			}
			if err = lease.dropAssistantTrajectory(turn.previous); err == nil {
				continue
			}
		}
		if err != nil {
			if legacyGen.task != "" {
				cleanup.beginLegacyRun(runID, legacyGen)
			}
			cleanup.run()
			return nil, nil, err
		}
		if agency {
			cleanup.beginRun(runID, turn.target)
		} else {
			cleanup.beginLegacyRun(runID, legacyGen)
		}
		break
	}
	turn := cleanup.turn
	if turn.target.created() {
		release := lease.Retain()
		go func() {
			defer func() {
				if err := release(); err != nil {
					slog.Warn("账户租约释放失败", "account", request.AccountID, "error", err)
				}
			}()
			c.afterAssistantCreated(cleanup.ctx, request.AccountID, turn.target.applet)
		}()
	}
	stream.Body = &assistantStreamBody{ReadCloser: stream.Body, cleanup: cleanup}
	return stream, func(source io.Reader, emit func(Event) error) error {
		newDecoder := func(baseReq GenerateRequest, streamBody []byte) *AssistantStreamDecoder {
			if !agency {
				return &AssistantStreamDecoder{
					Legacy:    true,
					Functions: functions,
					Reopen: func() (io.ReadCloser, error) {
						reopened, err := c.do(ctx, assistantLegacyStreamMethod, request.AccountID, request.ID, streamBody, true)
						if err != nil {
							return nil, err
						}
						return reopened.Body, nil
					},
				}
			}
			return &AssistantStreamDecoder{
				Functions: functions,
				OnMeta: func(trajectory string, cursor int64, interactionID string, cancelStep *int64) {
					cleanup.updateMeta(trajectory, cursor, interactionID, cancelStep)
				},
				Reopen: func() (io.ReadCloser, error) {
					runID, traj, cursor, interactionID := cleanup.snapshotResume()
					if traj == "" {
						return nil, fmt.Errorf("StreamRunAgentTask 重连缺少 trajectory ID")
					}
					reopenReq := baseReq
					reopenReq.Contents = nil
					reopened, err := c.openAssistantAgencyGeneration(ctx, reopenReq, entry, assistantTarget{
						applet: turn.target.applet, trajectory: traj, cursor: cursor, interactionID: interactionID, agency: true,
					}, runID)
					if err != nil {
						return nil, err
					}
					return reopened.Body, nil
				},
			}
		}
		var answer strings.Builder
		var reply []Part
		var usage *Usage
		var finish *Event
		record := func(event Event) error {
			cleanup.markFirstEvent()
			switch event.Kind {
			case EventText:
				answer.WriteString(event.Text)
				reply = append(reply, Part{Text: event.Text})
			case EventToolCall:
				reply = append(reply, Part{FunctionCall: event.FunctionCall})
			case EventUsage:
				if usage != nil {
					merged := mergeContinuedUsage(*usage, *event.Usage)
					event.Usage = &merged
				}
				usage = event.Usage
			case EventFinish:
				value := event
				finish = &value
				return nil
			}
			return emit(event)
		}
		decoder := newDecoder(turn.request, legacyStreamBody)
		err := DecodeAssistantStream(source, decoder, record)
		// searches 是之前各任务完成的 search_web
		var searches []string
		for followed := 0; followed < regenerations && err == nil && len(reply) == 0 && (decoder.malformed || decoder.invalidTool || !decoder.stopped); followed++ {
			prompt := assistantEmptyReplyPrompt
			switch {
			case decoder.malformed:
				prompt = assistantMalformedCallPrompt
			case decoder.invalidTool:
				prompt = assistantInvalidToolPrompt
				// 任务在被禁止的工作区工具处截断时上游仍在运行，追加用户轮之前取消
				if err = cleanup.cancel(ctx); err != nil {
					break
				}
			}
			if err != nil {
				break
			}
			searches = append(searches, decoder.searches...)
			followUp := turn.request
			followUp.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: prompt}}}}
			_, traj, cursor, interactionID := cleanup.snapshotResume()
			nextTarget := assistantTarget{applet: turn.target.applet, trajectory: traj, cursor: cursor, interactionID: interactionID, agency: agency}
			nextRunID := strings.ToUpper(newUUIDv4())
			var follow *RPCResponse
			var nextStreamBody []byte
			if agency {
				var openErr error
				follow, openErr = c.openAssistantAgencyGeneration(ctx, followUp, entry, nextTarget, nextRunID)
				if err = openErr; err != nil {
					break
				}
				cleanup.beginRun(nextRunID, nextTarget)
			} else {
				var nextGen assistantGeneration
				var openErr error
				nextGen, nextStreamBody, follow, openErr = c.openAssistantLegacyGeneration(ctx, followUp, entry, nextTarget, nextRunID)
				if err = openErr; err != nil {
					if nextGen.task != "" {
						cleanup.beginLegacyRun(nextRunID, nextGen)
					}
					break
				}
				cleanup.beginLegacyRun(nextRunID, nextGen)
			}
			decoder = newDecoder(followUp, nextStreamBody)
			err = errors.Join(DecodeAssistantStream(follow.Body, decoder, record), follow.Body.Close())
		}
		cleanup.completed.Store(decoder.failed || err == nil && decoder.finished && !decoder.stopped)
		if err != nil {
			cleanup.setError(err)
			return err
		}
		if allSearches := append(searches, decoder.searches...); len(allSearches) > 0 && strings.TrimSpace(answer.String()) != "" {
			assistantSearches.store(apiKey, assistantHistoryDigest(rawContents), answer.String(), allSearches)
		}
		if decoder.finished && !decoder.stopped && !decoder.malformed && !decoder.invalidTool {
			_, traj, cursor, interactionID := cleanup.snapshotResume()
			proto := assistantProtocolLegacy
			if agency {
				proto = assistantProtocolAgency
			}
			history := append(slices.Clone(request.Contents), Content{Role: RoleAssistant, Parts: []Part{{Text: answer.String()}}})
			cleanup.history.Store(&history)
			if traj != "" {
				tip, callTip := assistantNextTips(apiKey, rawContents, links, reply)
				cleanup.record.Store(&assistantTrajectory{
					Tip:           tip,
					CallTip:       callTip,
					ID:            traj,
					Cursor:        cursor,
					InteractionID: interactionID,
					Protocol:      proto,
					HistoryGroups: turn.historyGroups,
					Context:       turn.context,
				})
			}
		}
		if !decoder.called && (decoder.malformed || decoder.invalidTool) {
			if finish == nil {
				finish = &Event{Kind: EventFinish}
			}
			finish.FinishReason = decodeFinishReason(10)
		}
		if finish != nil {
			return emit(*finish)
		}
		return nil
	}, nil
}

// openAssistantAgencyGeneration 经 AppletGenerationService/StreamRunAgentTask 以受保护流式 RPC 提交请求并返回任务流
func (c *Client) openAssistantAgencyGeneration(ctx context.Context, request GenerateRequest, entry modelEntry, target assistantTarget, runID string) (*RPCResponse, error) {
	body, proofAt, err := EncodeAssistantRequest(request, entry.defaults, target, runID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	transport, ok := c.protected.(AppletProtectedTransport)
	if !ok {
		return nil, fmt.Errorf("AI Studio 受保护传输不支持 Build 写代码助手请求")
	}
	rpc := newRPCRequest(assistantStreamMethod, request.AccountID, request.ID, body, true)
	rpc.URL = appletGenerationRPCBase + assistantStreamMethod
	rpc.ProofAt = proofAt
	c.applyAssistantBenefitTier(request.AccountID, rpc.Header)
	page := ""
	if len(request.Contents) > 0 {
		page = contentsText(request.Contents[len(request.Contents)-1:])
	}
	response, err := transport.DoProtectedApplet(ctx, AppletProtectedRequest{
		Model:      request.Model,
		Binding:    assistantAgentBinding(target.applet, request.Contents),
		ProofField: assistantProofField,
		PagePrompt: page,
	}, rpc)
	if err == nil {
		response, err = validateRPCResponse(assistantStreamMethod, response)
	}
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio %s: %w", assistantStreamMethod, err)
	}
	return response, nil
}

// openAssistantLegacyGeneration 经 CodeAssistantOffline 提交任务，
// 再经 StreamCodeAssistantOfflineGeneration 打开任务流
func (c *Client) openAssistantLegacyGeneration(ctx context.Context, request GenerateRequest, entry modelEntry, target assistantTarget, runID string) (assistantGeneration, []byte, *RPCResponse, error) {
	body, proofAt, err := EncodeLegacyAssistantRequest(request, entry.defaults, target, runID)
	if err != nil {
		return assistantGeneration{}, nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	rpc := newRPCRequest(assistantOfflineMethod, request.AccountID, request.ID, body, false)
	rpc.ProofAt = proofAt
	c.applyAssistantBenefitTier(request.AccountID, rpc.Header)
	response, err := c.protected.DoProtected(ctx, request, rpc)
	if err == nil {
		response, err = validateRPCResponse(assistantOfflineMethod, response)
	}
	if err != nil {
		return assistantGeneration{}, nil, nil, fmt.Errorf("发送 AI Studio %s: %w", assistantOfflineMethod, err)
	}
	generation, err := decodeAssistantGeneration(response.Body)
	response.finish(err)
	if closeErr := response.Body.Close(); err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		return assistantGeneration{}, nil, nil, err
	}
	streamBody, err := json.Marshal([]any{generation.task, nil, nil, target.applet})
	if err != nil {
		return generation, nil, nil, err
	}
	stream, err := c.do(ctx, assistantLegacyStreamMethod, request.AccountID, request.ID, streamBody, true)
	if err != nil {
		return generation, nil, nil, err
	}
	return generation, streamBody, stream, nil
}

// decodeAssistantGeneration 读取 legacy CodeAssistantOffline 响应 [任务 ID, trajectory ID]
func decodeAssistantGeneration(source io.Reader) (assistantGeneration, error) {
	raw, err := io.ReadAll(source)
	if err != nil {
		return assistantGeneration{}, fmt.Errorf("读取 AI Studio %s: %w", assistantOfflineMethod, err)
	}
	values, err := rawArray(raw, "$", raw)
	if err != nil {
		return assistantGeneration{}, withMethod(err, assistantOfflineMethod)
	}
	task, err := rawString(rawAt(values, 0), "$[0]", raw)
	if err != nil || task == "" {
		return assistantGeneration{}, &ProtocolEvidenceError{Method: assistantOfflineMethod, Path: "$[0]", Detail: "缺少任务 ID", Raw: cloneRaw(raw)}
	}
	trajectory, err := rawString(rawAt(values, 1), "$[1]", raw)
	if err != nil || trajectory == "" {
		return assistantGeneration{}, &ProtocolEvidenceError{Method: assistantOfflineMethod, Path: "$[1]", Detail: "缺少 trajectory ID", Raw: cloneRaw(raw)}
	}
	return assistantGeneration{task: task, trajectory: trajectory}, nil
}

// assistantSearches 是本进程写代码助手回复的 search_web 结果
