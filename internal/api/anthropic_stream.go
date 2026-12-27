package api

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// messageStartUsage 返回 message_start 的用量：首个上游帧带输入 token 时取上游值，否则取本地估算
func (writer *anthropicStreamWriter) messageStartUsage() anthropicStartUsage {
	usage := anthropicStartUsage{InputTokens: writer.inputTokens, ServiceTier: "standard"}
	if start := writer.startUsage; start != nil && start.InputTokens > 0 {
		usage.InputTokens, usage.CacheReadInputTokens = inputTokens(start)-start.CachedTokens, start.CachedTokens
		usage.ServiceTier = anthropicServiceTier(start)
	}
	return usage
}

// anthropicServiceTier 返回 Usage.service_tier：上游用量报告 priority 时为 priority，其余为 standard
func anthropicServiceTier(usage *aistudio.Usage) string {
	if usage != nil && usage.Details != nil && strings.EqualFold(usage.Details.ServiceTier, "priority") {
		return "priority"
	}
	return "standard"
}

// buildAnthropicResponse 构造非流式 Message，内容块由流式状态机生成，omitted 时思考块不带正文
func buildAnthropicResponse(id string, model string, result generationResult, searchKey string, omitted bool, media mediaOutput, toolNames map[string]string) map[string]any {
	stopReason, stopSequence := anthropicStop(result.finishReason, len(result.toolCalls) > 0, result.stopSequence)
	blocks, searchCount, fetchCount := anthropicBlocks(result, omitted, media, searchKey, toolNames)
	response := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       blocks,
		"stop_reason":   stopReason,
		"stop_sequence": stopSequence,
		"stop_details":  nil,
		"container":     nil,
	}
	if result.providerModel != "" {
		response["provider_model"] = result.providerModel
	}
	if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
		response["provider_finish_reason"] = providerReason
	}
	usage := anthropicUsage(&aistudio.Usage{})
	if result.usage != nil {
		usage = anthropicUsage(result.usage)
	}
	usage["cache_creation"] = map[string]any{"ephemeral_1h_input_tokens": 0, "ephemeral_5m_input_tokens": 0}
	usage["inference_geo"], usage["server_tool_use"], usage["service_tier"] = nil, nil, anthropicServiceTier(result.usage)
	if searchCount > 0 || fetchCount > 0 {
		usage["server_tool_use"] = map[string]int{"web_search_requests": searchCount, "web_fetch_requests": fetchCount}
	}
	response["usage"] = usage
	return response
}

// anthropicBlocks 用流式状态机生成非流式 Message 的内容块，返回内容块、搜索次数与网址读取次数
func anthropicBlocks(result generationResult, omitted bool, media mediaOutput, searchKey string, toolNames map[string]string) ([]map[string]any, int, int) {
	collected := anthropicBlockCollector{blocks: []map[string]any{}}
	writer := &anthropicStreamWriter{send: collected.collect, collector: &collected, searchKey: searchKey, omitted: omitted, media: media, search: true, toolNames: toolNames}
	for _, event := range result.events {
		_ = writer.live(event)
	}
	searchCount, _ := writer.finishContent(&result)
	return collected.blocks, searchCount, len(writer.fetched)
}

func sseSender(w http.ResponseWriter) func(string, any) error {
	return func(eventType string, payload any) error {
		if frame, ok := anthropicDelta(eventType, payload); ok {
			return writeSSEFrame(w, frame)
		}
		return writeSSE(w, eventType, officialOrder("anthropic", payload))
	}
}

// appendAnthropicDeltaFrame 将 text_delta 或 thinking_delta 拼装为 content_block_delta SSE 帧追加到 dst
func appendAnthropicDeltaFrame(dst []byte, index int, kind, field, value string) []byte {
	dst = append(dst, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":"...)
	dst = strconv.AppendInt(dst, int64(index), 10)
	dst = append(dst, `,"delta":{"type":"`...)
	dst = append(dst, kind...)
	dst = append(dst, `","`...)
	dst = append(dst, field...)
	dst = append(dst, `":`...)
	dst = appendJSONString(dst, value)
	return append(dst, "}}\n\n"...)
}

// anthropicDelta 为正文 text_delta 或思考 thinking_delta 直接拼装 content_block_delta SSE 帧
// 输出字节与按官方字段顺序编码的同一事件逐字节等价；其他事件返回 false
func anthropicDelta(eventType string, payload any) ([]byte, bool) {
	event, _ := payload.(map[string]any)
	delta, _ := event["delta"].(map[string]any)
	index, indexed := event["index"].(int)
	kind, _ := delta["type"].(string)
	field := ""
	switch kind {
	case "text_delta":
		field = "text"
	case "thinking_delta":
		field = "thinking"
	}
	value, valued := delta[field].(string)
	if eventType != "content_block_delta" || field == "" || len(event) != 3 || len(delta) != 2 || !indexed || !valued {
		return nil, false
	}
	return appendAnthropicDeltaFrame(make([]byte, 0, 128+len(value)), index, kind, field, value), true
}

// anthropicBlockCollector 把流式内容块事件累积为非流式 Message 的内容块
type anthropicBlockCollector struct {
	blocks  []map[string]any
	buffers map[anthropicBlockField]*strings.Builder
}

// anthropicBlockField 是内容块序号与其中由增量累积的字段 text、thinking 或 input
type anthropicBlockField struct {
	index int
	name  string
}

// cloneAnthropicBlock 深拷贝内容块；map[string]any 直接递归克隆，其余类型经 JSON 编解码转为动态映射
func cloneAnthropicBlock(value any) (map[string]any, error) {
	source, ok := value.(map[string]any)
	if !ok {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		var block map[string]any
		if err := json.Unmarshal(encoded, &block); err != nil {
			return nil, err
		}
		return block, nil
	}
	return cloneBlockMap(source), nil
}

func cloneBlockMap(source map[string]any) map[string]any {
	if source == nil {
		return nil
	}
	out := make(map[string]any, len(source))
	for k, v := range source {
		out[k] = cloneBlockItem(v)
	}
	return out
}

func cloneBlockItem(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return cloneBlockMap(v)
	case []any:
		if v == nil {
			return v
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneBlockItem(item)
		}
		return out
	case []map[string]any:
		if v == nil {
			return v
		}
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i] = cloneBlockMap(item)
		}
		return out
	default:
		return value
	}
}

// appendDelta 把一段增量接到内容块字段之后，首段接在块开始时的文本之后
func (collector *anthropicBlockCollector) appendDelta(index int, name, text string) {
	field := anthropicBlockField{index, name}
	buffer := collector.buffers[field]
	if buffer == nil {
		if collector.buffers == nil {
			collector.buffers = make(map[anthropicBlockField]*strings.Builder)
		}
		buffer = &strings.Builder{}
		initial, _ := collector.blocks[index][name].(string)
		buffer.WriteString(initial)
		collector.buffers[field] = buffer
	}
	buffer.WriteString(text)
}

func (collector *anthropicBlockCollector) collect(eventType string, payload any) error {
	event := payload.(map[string]any)
	index := event["index"].(int)
	switch eventType {
	case "content_block_start":
		block, err := cloneAnthropicBlock(event["content_block"])
		if err != nil {
			return err
		}
		collector.blocks = append(collector.blocks, block)
	case "content_block_delta":
		block := collector.blocks[index]
		delta := event["delta"].(map[string]any)
		switch delta["type"] {
		case "text_delta":
			collector.appendDelta(index, "text", delta["text"].(string))
		case "thinking_delta":
			collector.appendDelta(index, "thinking", delta["thinking"].(string))
		case "signature_delta":
			block["signature"] = delta["signature"]
		case "input_json_delta":
			collector.appendDelta(index, "input", delta["partial_json"].(string))
		case "citations_delta":
			citations, _ := block["citations"].([]any)
			block["citations"] = append(citations, delta["citation"])
		}
	case "content_block_stop":
		for _, name := range []string{"text", "thinking", "input"} {
			field := anthropicBlockField{index, name}
			buffer := collector.buffers[field]
			if buffer == nil {
				continue
			}
			delete(collector.buffers, field)
			switch {
			case name != "input":
				collector.blocks[index][name] = buffer.String()
			case buffer.Len() > 0:
				collector.blocks[index][name] = json.RawMessage(buffer.String())
			}
		}
	}
	return nil
}

func anthropicStop(reason string, hasTools bool, stopSequence string) (string, *string) {
	switch reason {
	case "max_tokens", "continuation":
		return "max_tokens", nil
	case "stop_sequence":
		return "stop_sequence", &stopSequence
	case "compaction":
		return "compaction", nil
	default:
		if contentFilterFinishReason(reason) {
			return "refusal", nil
		}
		if hasTools {
			return "tool_use", nil
		}
		return "end_turn", nil
	}
}

func anthropicUsage(usage *aistudio.Usage) map[string]any {
	return map[string]any{
		"input_tokens":                inputTokens(usage) - usage.CachedTokens,
		"cache_creation_input_tokens": 0,
		"cache_read_input_tokens":     usage.CachedTokens,
		"output_tokens":               outputTokens(usage),
		"output_tokens_details":       map[string]any{"thinking_tokens": usage.ReasoningTokens},
	}
}

// writeAnthropicModels 按 Anthropic Models API 的生命周期、游标与条数参数返回一页模型，limit 默认 20
func writeAnthropicModels(w http.ResponseWriter, r *http.Request, models []aistudio.Model) {
	query := r.URL.Query()
	if lifecycles := append(query["lifecycle"], query["lifecycle[]"]...); len(lifecycles) > 0 && !slices.Contains(strings.Split(strings.Join(lifecycles, ","), ","), "active") {
		models = nil
	}
	page, hasMore, err := anthropicListPage(query, models, func(model aistudio.Model) string { return model.ID }, listLimits{fallback: 20, min: 1, max: 1000})
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	data := make([]map[string]any, 0, len(page))
	for _, model := range page {
		data = append(data, anthropicModelObject(model))
	}
	response := map[string]any{"data": data, "has_more": hasMore, "first_id": nil, "last_id": nil}
	if len(page) > 0 {
		response["first_id"] = page[0].ID
		response["last_id"] = page[len(page)-1].ID
	}
	writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
}

// anthropicModelObject 投影列表与单模型共用的 Anthropic ModelInfo 字段，输入与输出上限取实时目录
func anthropicModelObject(model aistudio.Model) map[string]any {
	return map[string]any{
		"type": "model", "id": model.ID, "display_name": model.Name, "created_at": "1970-01-01T00:00:00Z",
		"max_input_tokens": anthropicTokenLimit(model.InputTokenLimit), "max_tokens": anthropicTokenLimit(model.OutputTokenLimit),
		"capabilities": anthropicCapabilities(model), "lifecycle": "active", "line": nil, "deprecated_at": nil, "retires_at": nil,
	}
}

// anthropicCapabilities 按实时目录投影 Anthropic ModelCapabilities，effort 只列出模型实际执行的档位
func anthropicCapabilities(model aistudio.Model) map[string]any {
	support := func(supported bool) map[string]bool { return map[string]bool{"supported": supported} }
	chat := model.Capabilities["chat_model"]
	thinking := model.Capabilities["thinking"]
	return map[string]any{
		"batch":          support(false),
		"citations":      support(false),
		"code_execution": support(model.Capabilities["code_execution"]),
		"context_management": map[string]any{
			"supported": true, "clear_thinking_20251015": support(true), "clear_tool_uses_20250919": support(true), "compact_20260112": support(true),
		},
		"effort": map[string]any{
			"supported": len(model.ThinkingLevels) > 0,
			"low":       support(slices.Contains(model.ThinkingLevels, "LOW")),
			"medium":    support(slices.Contains(model.ThinkingLevels, "MEDIUM")),
			"high":      support(slices.Contains(model.ThinkingLevels, "HIGH")),
			"xhigh":     support(slices.Contains(model.ThinkingLevels, "EXTRA_HIGH")),
			"max":       support(false),
		},
		"image_input":        support(chat),
		"pdf_input":          support(chat),
		"structured_outputs": support(model.Capabilities["capability_code_6"]),
		"thinking": map[string]any{
			"supported": thinking,
			"types":     map[string]any{"enabled": support(thinking), "adaptive": support(thinking)},
		},
	}
}

func anthropicTokenLimit(limit int64) any {
	if limit <= 0 {
		return nil
	}
	return limit
}

type anthropicStreamWriter struct {
	send        func(eventType string, payload any) error
	sseOut      http.ResponseWriter
	sseScratch  []byte
	collector   *anthropicBlockCollector
	id          string
	model       string
	inputTokens int64
	// startUsage 是首个上游帧给出的用量，带输入 token 时 message_start 取它而不取本地估算
	startUsage        *aistudio.Usage
	blockIndex        int
	currentBlock      string
	thinkingSignature string
	searchKey         string
	omitted           bool
	media             mediaOutput
	codeIDs           codeExecutionIDs
	context           anthropicContextResult
	// toolNames 是 server tool 的规定名字到客户端声明名字的映射，输出的 server_tool_use 用后者
	toolNames map[string]string
	// search 为 true 时将思考之后的事件暂存至 deferred，待搜索块就绪后再按序写出
	// 流式请求仅在客户端声明 web_search 时置为 true；全局搜索与搜索型号的正文实时写出，搜索块附在其后
	search bool
	// deferred 是等待搜索块写出的事件
	deferred []aistudio.Event
	// fetched 是已写出 web_fetch 块的网址
	fetched []string
	// citations 是搜索回答正文中尚未写到的被来源支撑区间，cited 是正在写出的区间，source 是已写出的上游正文字节数
	citations []anthropicCitationGroup
	cited     *anthropicCitationGroup
	source    int
}

func (s *server) streamAnthropic(r *http.Request, writer *anthropicStreamWriter, events eventStream) {
	result, err := collectStreamEvents(r.Context(), events, writer.live, !writer.search)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			_ = writer.error(err)
		}
		return
	}
	_ = writer.finish(result)
}

// start 写出 message_start，本次请求压缩了上下文时接着写出 compaction 块
func (writer *anthropicStreamWriter) start() error {
	if err := writer.send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": writer.id, "type": "message", "role": "assistant", "model": writer.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "stop_details": nil, "container": nil,
			"usage": writer.messageStartUsage(),
		},
	}); err != nil || writer.context.compaction == nil {
		return err
	}
	block := writer.context.compaction.block()
	block["content"] = nil
	if err := writer.send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": block}); err != nil {
		return err
	}
	if err := writer.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "compaction_delta", "content": writer.context.compaction.summary, "encrypted_content": nil},
	}); err != nil {
		return err
	}
	writer.blockIndex = 1
	return writer.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
}

// sendDelta 复用 sseScratch 写出 text_delta 或 thinking_delta 的 SSE 帧，非流式收集直接写入 builder
func (writer *anthropicStreamWriter) sendDelta(kind, field, text string) error {
	if writer.sseOut != nil {
		writer.sseScratch = appendAnthropicDeltaFrame(writer.sseScratch[:0], writer.blockIndex, kind, field, text)
		return writeSSEFrame(writer.sseOut, writer.sseScratch)
	}
	if writer.collector != nil {
		writer.collector.appendDelta(writer.blockIndex, field, text)
		return nil
	}
	return writer.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": writer.blockIndex,
		"delta": map[string]any{"type": kind, field: text},
	})
}

func (writer *anthropicStreamWriter) live(event aistudio.Event) error {
	if writer.search && (len(writer.deferred) > 0 || event.Kind != aistudio.EventReasoning) {
		writer.deferred = append(writer.deferred, event)
		return nil
	}
	switch event.Kind {
	case aistudio.EventText:
		if len(writer.citations) > 0 || writer.cited != nil {
			return writer.citedText(event.Text)
		}
		if err := writer.ensureBlock("text"); err != nil {
			return err
		}
		return writer.sendDelta("text_delta", "text", event.Text)
	case aistudio.EventReasoning:
		if err := writer.ensureBlock("thinking"); err != nil {
			return err
		}
		if event.ThoughtSignature != "" {
			writer.thinkingSignature = event.ThoughtSignature
		}
		if writer.omitted || event.Text == "" {
			return nil
		}
		return writer.sendDelta("thinking_delta", "thinking", event.Text)
	case aistudio.EventThoughtSignature:
		if writer.currentBlock == "text" || writer.currentBlock == anthropicCitedBlock {
			return nil
		}
		return writer.signatureThinking(event.ThoughtSignature)
	case aistudio.EventToolCall:
		call := event.FunctionCall
		if call.ThoughtSignature != "" {
			if writer.currentBlock == "thinking" {
				writer.thinkingSignature = call.ThoughtSignature
			} else if err := writer.signatureThinking(call.ThoughtSignature); err != nil {
				return err
			}
		}
		if err := writer.closeBlock(); err != nil {
			return err
		}
		if err := writer.send("content_block_start", map[string]any{
			"type": "content_block_start", "index": writer.blockIndex,
			"content_block": map[string]any{"type": "tool_use", "id": call.ID, "name": call.Name, "input": map[string]any{}},
		}); err != nil {
			return err
		}
		writer.currentBlock = "tool_use"
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": string(call.Arguments)},
		}); err != nil {
			return err
		}
		return writer.closeBlock()
	case aistudio.EventMedia:
		rendered := writer.media.markdown(event.Part)
		if rendered == "" {
			return nil
		}
		if event.InlineData != nil {
			if err := writer.media.save(*event.InlineData); err != nil {
				return err
			}
		}
		if err := writer.closeBlock(); err != nil {
			return err
		}
		if err := writer.ensureBlock("text"); err != nil {
			return err
		}
		return writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "text_delta", "text": rendered},
		})
	case aistudio.EventGrounding:
		for _, page := range event.Grounding.URLContext {
			if slices.Contains(writer.fetched, page.RetrievedURL) {
				continue
			}
			writer.fetched = append(writer.fetched, page.RetrievedURL)
			id := newID("srvtoolu")
			input, _ := json.Marshal(map[string]string{"url": page.RetrievedURL})
			if err := writer.toolBlock(map[string]any{"type": "server_tool_use", "id": id, "name": "web_fetch", "input": map[string]any{}}, string(input)); err != nil {
				return err
			}
			if err := writer.toolBlock(map[string]any{"type": "web_fetch_tool_result", "tool_use_id": id, "content": anthropicFetchContent(page)}, ""); err != nil {
				return err
			}
		}
		return nil
	case aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult, aistudio.EventServerToolCall, aistudio.EventServerToolResponse:
		if step := event.ToolCall; step != nil && step.Type != mcpToolType || event.ToolResponse != nil && event.ToolResponse.Type != "" && event.ToolResponse.Type != mcpToolType {
			return nil
		}
		if event.ThoughtSignature != "" {
			if writer.currentBlock == "thinking" {
				writer.thinkingSignature = event.ThoughtSignature
			} else if err := writer.signatureThinking(event.ThoughtSignature); err != nil {
				return err
			}
		}
		if step := event.ToolCall; step != nil {
			server, name := mcpToolName(step.Name)
			input := "{}"
			if len(step.Data) > 0 {
				input = string(step.Data)
			}
			return writer.toolBlock(map[string]any{"type": "mcp_tool_use", "id": "mcptoolu_" + step.ID, "name": name, "server_name": server, "input": map[string]any{}}, input)
		}
		if step := event.ToolResponse; step != nil {
			return writer.toolBlock(anthropicMCPToolResult(step), "")
		}
		part := writer.codeIDs.assign(event.Part)
		if code := part.ExecutableCode; code != nil {
			input, err := json.Marshal(map[string]string{"code": code.Code})
			if err != nil {
				return err
			}
			return writer.toolBlock(map[string]any{"type": "server_tool_use", "id": "srvtoolu_" + code.ID, "name": "code_execution", "input": map[string]any{}}, string(input))
		}
		result := part.CodeExecutionResult
		return writer.toolBlock(map[string]any{"type": "code_execution_tool_result", "tool_use_id": "srvtoolu_" + result.ID, "content": anthropicCodeExecutionContent(*result)}, "")
	}
	return nil
}

// anthropicFetchContent 构造 web_fetch_tool_result 的 content 字段
// 上游仅返回网址与读取状态，成功时返回正文为空的 web_fetch_result，失败时映射为对应 error_code
func anthropicFetchContent(page aistudio.URLMetadata) map[string]any {
	code := "unavailable"
	switch page.Status {
	case "URL_RETRIEVAL_STATUS_SUCCESS":
		return map[string]any{
			"type": "web_fetch_result", "url": page.RetrievedURL, "retrieved_at": nil,
			"content": map[string]any{"type": "document", "source": map[string]any{"type": "text", "media_type": "text/plain", "data": ""}},
		}
	case "URL_RETRIEVAL_STATUS_UNSAFE":
		code = "url_not_allowed"
	case "URL_RETRIEVAL_STATUS_ERROR", "URL_RETRIEVAL_STATUS_PAYWALL":
		code = "url_not_accessible"
	}
	return map[string]any{"type": "web_fetch_tool_result_error", "error_code": code}
}

// toolBlock 写出一个完整的工具块，input 非空时以 input_json_delta 写出参数
func (writer *anthropicStreamWriter) toolBlock(block map[string]any, input string) error {
	if name, ok := block["name"].(string); ok && block["type"] == "server_tool_use" {
		block["name"] = cmp.Or(writer.toolNames[name], name)
	}
	if err := writer.closeBlock(); err != nil {
		return err
	}
	if err := writer.send("content_block_start", map[string]any{
		"type": "content_block_start", "index": writer.blockIndex, "content_block": block,
	}); err != nil {
		return err
	}
	writer.currentBlock = block["type"].(string)
	if input != "" {
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": input},
		}); err != nil {
			return err
		}
	}
	return writer.closeBlock()
}

// anthropicMCPToolResult 将上游 MCP 工具结果投影为 mcp_tool_result 块
// is_error 取自 call_tool_result_json 的 isError；content 仅保留 text 项，为空或无法解析时保留结果原文
func anthropicMCPToolResult(step *aistudio.ServerToolStep) map[string]any {
	block := map[string]any{"type": "mcp_tool_result", "tool_use_id": "mcptoolu_" + step.ID, "is_error": false, "content": string(step.Data)}
	var response struct {
		Result string `json:"call_tool_result_json"`
	}
	if json.Unmarshal(step.Data, &response) != nil || response.Result == "" {
		return block
	}
	block["content"] = response.Result
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if json.Unmarshal([]byte(response.Result), &result) != nil {
		return block
	}
	block["is_error"] = result.IsError
	if len(result.Content) == 0 {
		return block
	}
	content := []map[string]any{}
	for _, item := range result.Content {
		if item.Type == "text" {
			content = append(content, map[string]any{"type": "text", "text": item.Text})
		}
	}
	block["content"] = content
	return block
}

// anthropicCodeExecutionContent 把代码执行结果投影为 code_execution_tool_result 的内容，失败输出写入 stderr，超时为执行超时错误
func anthropicCodeExecutionContent(result aistudio.CodeExecutionResult) map[string]any {
	switch result.Outcome {
	case "OUTCOME_OK":
		return map[string]any{"type": "code_execution_result", "stdout": result.Output, "stderr": "", "return_code": 0, "content": []any{}}
	case "OUTCOME_DEADLINE_EXCEEDED":
		return map[string]any{"type": "code_execution_tool_result_error", "error_code": "execution_time_exceeded"}
	}
	return map[string]any{"type": "code_execution_result", "stdout": "", "stderr": result.Output, "return_code": 1, "content": []any{}}
}

func (writer *anthropicStreamWriter) ensureBlock(blockType string) error {
	if writer.currentBlock == blockType {
		return nil
	}
	if err := writer.closeBlock(); err != nil {
		return err
	}
	block := map[string]any{"type": blockType}
	if blockType == "thinking" {
		block["thinking"] = ""
		block["signature"] = ""
	} else {
		block["text"] = ""
		block["citations"] = nil
	}
	if err := writer.send("content_block_start", map[string]any{
		"type": "content_block_start", "index": writer.blockIndex, "content_block": block,
	}); err != nil {
		return err
	}
	writer.currentBlock = blockType
	return nil
}

// signatureThinking 把没有思考正文的思考签名输出为正文为空的 thinking 块，与官方不显示思考时的输出同形
func (writer *anthropicStreamWriter) signatureThinking(signature string) error {
	if err := writer.closeBlock(); err != nil {
		return err
	}
	if err := writer.ensureBlock("thinking"); err != nil {
		return err
	}
	writer.thinkingSignature = signature
	return writer.closeBlock()
}

func (writer *anthropicStreamWriter) closeBlock() error {
	if writer.currentBlock == "" {
		return nil
	}
	if writer.currentBlock == "thinking" && writer.thinkingSignature != "" {
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "signature_delta", "signature": writer.thinkingSignature},
		}); err != nil {
			return err
		}
	}
	if err := writer.send("content_block_stop", map[string]any{
		"type": "content_block_stop", "index": writer.blockIndex,
	}); err != nil {
		return err
	}
	writer.blockIndex++
	writer.currentBlock = ""
	writer.thinkingSignature = ""
	return nil
}

// finishContent 排空 deferred 事件并关闭最后一个内容块，返回搜索次数
// 无对应调用步骤的搜索块先于正文写出，其余紧跟各自搜索调用步骤之后；命中来源区间的正文写成带 citations 的 text 块，末尾追加其余来源
func (writer *anthropicStreamWriter) finishContent(result *generationResult) (int, error) {
	queries, searches := anthropicSearchBlocks(result.events, writer.searchKey, cmp.Or(writer.toolNames["web_search"], "web_search"))
	if len(queries) > 0 {
		writer.citations = anthropicCitationGroups(result.events, writer.searchKey)
		result.citations = nil
	}
	writeSearch := func(query string) error {
		for _, block := range searches[query] {
			if err := writer.closeBlock(); err != nil {
				return err
			}
			if err := writer.send("content_block_start", map[string]any{
				"type": "content_block_start", "index": writer.blockIndex, "content_block": block,
			}); err != nil {
				return err
			}
			writer.currentBlock = block.Type
		}
		delete(searches, query)
		return nil
	}
	called := make(map[string]bool)
	for _, event := range writer.deferred {
		if step := event.ToolCall; step != nil && groundingToolTypes[step.Type] == "google_search" {
			for _, query := range searchStepQueries(*step) {
				called[query] = true
			}
		}
	}
	for _, query := range queries {
		if !called[query] {
			if err := writeSearch(query); err != nil {
				return 0, err
			}
		}
	}
	writer.search = false
	for _, event := range writer.deferred {
		if err := writer.live(event); err != nil {
			return 0, err
		}
		if step := event.ToolCall; step != nil && groundingToolTypes[step.Type] == "google_search" {
			for _, query := range searchStepQueries(*step) {
				if err := writeSearch(query); err != nil {
					return 0, err
				}
			}
		}
	}
	if sources := renderCitationsMarkdown(result.citations); sources != "" {
		prefix := ""
		if writer.currentBlock == "text" {
			prefix = "\n\n"
		}
		if err := writer.ensureBlock("text"); err != nil {
			return 0, err
		}
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "text_delta", "text": prefix + sources},
		}); err != nil {
			return 0, err
		}
	}
	if err := writer.closeBlock(); err != nil {
		return 0, err
	}
	return len(queries), nil
}

func (writer *anthropicStreamWriter) finish(result generationResult) error {
	searchCount, err := writer.finishContent(&result)
	if err != nil {
		return err
	}
	usage := map[string]any{"output_tokens": 0}
	if result.usage != nil {
		usage = anthropicUsage(result.usage)
	}
	if searchCount > 0 || len(writer.fetched) > 0 {
		usage["server_tool_use"] = map[string]int{"web_search_requests": searchCount, "web_fetch_requests": len(writer.fetched)}
	}
	stopReason, stopSequence := anthropicStop(result.finishReason, len(result.toolCalls) > 0, result.stopSequence)
	delta := map[string]any{
		"stop_reason": stopReason, "stop_sequence": stopSequence,
	}
	if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
		delta["provider_finish_reason"] = providerReason
	}
	event := map[string]any{
		"type":  "message_delta",
		"delta": delta,
		"usage": writer.context.usage(usage, result.usage),
	}
	if writer.context.requested {
		event["context_management"] = map[string]any{"applied_edits": writer.context.applied}
	}
	if err := writer.send("message_delta", event); err != nil {
		return err
	}
	return writer.send("message_stop", map[string]string{"type": "message_stop"})
}

// error 写出流内错误事件，5xx 原因的错误类型为 Claude Code 流内会重试的 overloaded_error
func (writer *anthropicStreamWriter) error(err error) error {
	kind, status := anthropicErrorType(err), statusFromError(err)
	if status >= http.StatusInternalServerError {
		kind = "overloaded_error"
	}
	return writer.send("error", map[string]any{
		"type":  "error",
		"error": map[string]string{"type": kind, "message": retryMessage(publicErrorMessage(status, anthropicErrorMessage(err)), retryAfterSeconds(err))},
	})
}
