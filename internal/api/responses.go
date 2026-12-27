package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func (s *server) handleResponses(w http.ResponseWriter, r *http.Request) {
	var request responsesRequest
	if err := decodeJSON(r, &request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	request.media = s.mediaOutputFor(r)
	if rawJSONConfigured(request.Conversation) || rawJSONConfigured(request.Prompt) {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "conversation and prompt objects are not stored by this service; send the full input or previous_response_id")
		return
	}
	responseID := newID("resp")
	prepared, err := s.prepareResponses(r.Context(), &request, responseID, true)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	if responsesCompactionTrigger(request.inputItems()) {
		s.handleCompactionTrigger(w, r, request, prepared, responseID)
		return
	}
	if request.Background && !request.Stream {
		s.respondBackground(w, r, request, prepared, responseID)
		return
	}
	if request.Background {
		s.streamBackground(w, r, request, prepared, responseID)
		return
	}
	if !request.Stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	compaction, err := s.compactOverThreshold(r.Context(), &request, &prepared, responseID)
	request.Input, request.split = nil, splitInput{}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	generateRequest := prepared.generate
	generateRequest.Unary = !request.Stream || s.responseModes().FakeStream
	events, err := s.generate(r.Context(), generateRequest)
	var stream eventStream
	if err == nil && request.Stream {
		stream, _, err = awaitStreamStart(r.Context(), events)
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	created := time.Now().Unix()
	if request.Stream {
		s.streamResponses(w, r, request, prepared, responseID, created, stream, compaction)
		return
	}
	result, err := consumeEvents(r.Context(), events)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	response, err := buildResponsesObjectWithContext(r.Context(), responseID, created, request, result, outputPrefix(compaction, prepared))
	if err != nil {
		writeOpenAIRequestError(w, err)
		return
	}
	if request.storesResponse() {
		s.storeResponse(responseID, request, prepared, result, response)
	}
	writeJSON(w, http.StatusOK, officialOrder("responses", responseView(response, request.Include)))
}

// responseView 返回按 include 裁剪输出项可选字段后的响应对象
func responseView(response map[string]any, include []string) map[string]any {
	output, ok := response["output"].([]any)
	if !ok {
		return response
	}
	view := maps.Clone(response)
	items := make([]any, 0, len(output))
	for _, item := range output {
		object, _ := item.(map[string]any)
		items = append(items, responseIncludeView(object, include))
	}
	view["output"] = items
	return view
}

// responseIncludeView 按 include 裁剪输出项的可选字段
// 未含 code_interpreter_call.outputs 时 outputs 置 null，未含 web_search_call.action.sources 时省略 sources
func responseIncludeView(item map[string]any, include []string) map[string]any {
	switch item["type"] {
	case "code_interpreter_call":
		if item["outputs"] != nil && !slices.Contains(include, "code_interpreter_call.outputs") {
			view := maps.Clone(item)
			view["outputs"] = nil
			return view
		}
	case "web_search_call":
		action, _ := item["action"].(map[string]any)
		if _, ok := action["sources"]; ok && !slices.Contains(include, "web_search_call.action.sources") {
			view, trimmed := maps.Clone(item), maps.Clone(action)
			delete(trimmed, "sources")
			view["action"] = trimmed
			return view
		}
	}
	return item
}

// responsesPreparation 是转换后的生成请求，以及保存续接节点所需的前序上下文与本次输入
type responsesPreparation struct {
	generate           aistudio.GenerateRequest
	previous           responseHistory
	contents           []aistudio.Content
	inlineInstructions []string
	input              []storedItem
	// approved 是批准后由服务执行的 mcp_call 项，排在输出首位
	approved []map[string]any
	// stream 为后台流式响应的事件记录，随响应对象保存
	stream *streamLog
}

// compactOverThreshold 在 context_management 的 compaction 阈值被超过时先压缩输入，返回生成前插入输出的 compaction 项
func (s *server) compactOverThreshold(ctx context.Context, request *responsesRequest, prepared *responsesPreparation, id string) (map[string]any, error) {
	threshold := request.compactThreshold()
	if threshold <= 0 {
		return nil, nil
	}
	count, err := s.service.CountTokens(ctx, aistudio.TokenCountRequest{
		Model: prepared.generate.Model, System: prepared.generate.System, Contents: prepared.generate.Contents, Tools: prepared.generate.Tools,
	})
	if err != nil || count.InputTokens <= threshold {
		return nil, err
	}
	item, retained, instructions, _, err := s.compactResponses(ctx, *request, prepared.previous, id)
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(item)
	request.Input, _ = json.Marshal(slices.Concat(instructions, retained, []json.RawMessage{encoded}))
	request.PreviousResponseID = ""
	compacted, err := s.prepareResponses(ctx, request, id, false)
	if err != nil {
		return nil, err
	}
	compacted.approved = prepared.approved
	*prepared = compacted
	return item, nil
}

// prepareResponses 展开 item_reference、转换请求、内联外部媒体并拼接 previous_response_id 上下文
// execute 为真时执行输入中已批准的 MCP 调用
func (s *server) prepareResponses(ctx context.Context, request *responsesRequest, id string, execute bool) (responsesPreparation, error) {
	input, err := s.responseStates.ResolveItems(splitResponsesInput(request.Input))
	if err != nil {
		return responsesPreparation{}, err
	}
	for index, tool := range request.Tools {
		if tool.Type == "function" && tool.Strict == nil {
			strict := tool.strict()
			request.Tools[index].Strict = &strict
		}
	}
	tools, _ := responsesInputConfig(request.Tools, input)
	rewritten := input.raw
	var approved []map[string]any
	if input.hasType("mcp_approval_response") {
		rewritten, approved, err = s.applyMCPApprovals(ctx, request.PreviousResponseID, tools, input.raw, execute)
		if err != nil {
			return responsesPreparation{}, err
		}
	}
	request.Input, request.split = rewritten, input
	if !bytes.Equal(rewritten, input.raw) {
		request.split = splitResponsesInput(rewritten)
		tools, _ = responsesInputConfig(request.Tools, request.split)
	}
	if tools == nil {
		tools = []responsesTool{}
	}
	request.effectiveTools = tools
	var previous responseHistory
	if request.PreviousResponseID != "" {
		var ok bool
		previous, ok = s.responseStates.Load(request.PreviousResponseID)
		if !ok || previous.Interaction {
			return responsesPreparation{}, fmt.Errorf("previous response %q was not found", request.PreviousResponseID)
		}
		request.hasHistory = len(previous.Contents) > 0
	}
	consumable := request.split.array && !request.storesResponse() && request.compactThreshold() <= 0 && !responsesCompactionTrigger(request.split)
	if consumable {
		request.Input = nil
		request.split.raw = nil
	}
	generateRequest, inlineInstructions, err := request.toGenerateRequest(id)
	if consumable {
		request.split = splitInput{}
	}
	if err == nil {
		generateRequest, err = s.resolveMCPTools(ctx, generateRequest)
	}
	if err == nil {
		generateRequest, err = s.mcpApprovalTools(ctx, tools, request.ToolChoice, generateRequest)
	}
	if err != nil {
		return responsesPreparation{}, err
	}
	generateRequest = s.prepareSearch(generateRequest)
	if err := inlineRemoteMedia(ctx, generateRequest.Contents); err != nil {
		return responsesPreparation{}, err
	}
	var gifPrompt string
	if tool := imageGenerationTool(request.Tools); tool != nil {
		format, _, err := openAIImageEncoding(tool.OutputFormat, tool.OutputCompression)
		if err != nil {
			return responsesPreparation{}, fmt.Errorf("image_generation: %w", err)
		}
		gifFrames, _, err := openAIGIFOptions(format, tool.FrameCount, tool.FrameDurationMs)
		if err != nil {
			return responsesPreparation{}, fmt.Errorf("image_generation: %w", err)
		}
		if format == "image/gif" {
			gifPrompt = gifAnimationInstruction(gifFrames)
		}
	}
	if tool := imageGenerationTool(request.Tools); tool != nil && (tool.Size != "" || tool.Quality != "" || tool.Background != "" || tool.OutputFormat != "" || tool.Complexity != "") {
		models, err := s.service.Models(ctx)
		if err != nil {
			return responsesPreparation{}, err
		}
		if model, _ := LookupPublicModel(models, request.Model); model.Capabilities["image_route"] {
			if tool.Size != "" || tool.Quality != "" || tool.Background != "" || tool.OutputFormat != "" {
				if generateRequest.Config.ImageConfig, err = openAIImageConfig(tool.Size, tool.Quality, tool.Background, tool.OutputFormat, model); err != nil {
					return responsesPreparation{}, fmt.Errorf("image_generation: %w", err)
				}
			}
			if tool.Complexity != "" && generateRequest.Config.ReasoningEffort == "" {
				generateRequest.Config.ReasoningEffort = tool.Complexity
			}
		}
	}
	prepared := responsesPreparation{
		generate:           generateRequest,
		inlineInstructions: append([]string(nil), inlineInstructions...), approved: approved,
	}
	if request.storesResponse() {
		prepared.contents = cloneResponseContents(generateRequest.Contents)
		prepared.input = responsesInputItems(input, id)
	}
	if tool := imageGenerationTool(request.Tools); tool != nil && tool.InputImageMask != nil {
		mask, err := s.imageGenerationMask(ctx, *tool.InputImageMask)
		if err != nil {
			return responsesPreparation{}, fmt.Errorf("image_generation.input_image_mask: %w", err)
		}
		generateRequest.Contents = withImageMask(generateRequest.Contents, mask)
		prepared.generate.Contents = generateRequest.Contents
	}
	if gifPrompt != "" {
		appendUserText(&generateRequest.Contents, gifPrompt)
		prepared.generate.Contents = generateRequest.Contents
	}
	if request.PreviousResponseID == "" {
		return prepared, nil
	}
	prepared.previous = previous
	prepared.generate.Contents = append(cloneResponseContents(previous.Contents), generateRequest.Contents...)
	inlineInstructions = append(append([]string(nil), previous.InlineInstructions...), inlineInstructions...)
	prepared.generate.System = systemSegments(strings.Join(request.instructions(inlineInstructions), "\n"))
	return prepared, nil
}

// instructions 按顺序返回 instructions、输入中的系统消息与 mcp 工具的 server_description
func (request responsesRequest) instructions(inline []string) []string {
	instructions := make([]string, 0, 1+len(inline))
	if request.Instructions != "" {
		instructions = append(instructions, request.Instructions)
	}
	instructions = append(instructions, inline...)
	for _, tool := range request.Tools {
		if tool.Type == "mcp" && tool.ServerDescription != "" {
			instructions = append(instructions, "MCP server "+tool.ServerLabel+": "+tool.ServerDescription)
		}
	}
	return instructions
}

// storesResponse 返回响应是否保存为可续接与查询的节点，后台请求同样保存以供轮询
func (request responsesRequest) storesResponse() bool {
	return request.Store == nil || *request.Store || request.Background
}

// storeResponse 保存续接上下文与可查询的响应对象、输入项和输出项
func (s *server) storeResponse(id string, request responsesRequest, prepared responsesPreparation, result generationResult, response map[string]any) {
	shell := maps.Clone(response)
	delete(shell, "output")
	encoded, _ := json.Marshal(shell)
	record := &responseRecord{Model: request.Model, Shell: encoded, Input: prepared.input, Background: request.Background, Stream: prepared.stream, Include: request.Include}
	for _, item := range response["output"].([]any) {
		object, _ := item.(map[string]any)
		if itemID, _ := object["id"].(string); itemID != "" {
			raw, _ := officialOrder("responses", object).MarshalJSON()
			record.Output = append(record.Output, storedItem{ID: itemID, Raw: raw})
		}
	}
	s.responseStates.Store(id, prepared.previous, result, responseState{Contents: prepared.contents, InlineInstructions: prepared.inlineInstructions, Record: record})
}

// responsesInputItems 把请求输入整理为带 ID 的输入项：字符串输入与字符串内容转为内容数组，缺少 ID 的项按位置编号
