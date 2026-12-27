package api

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func firstProviderModel(results []generationResult) string {
	for _, result := range results {
		if result.providerModel != "" {
			return result.providerModel
		}
	}
	return ""
}

func buildChatCompletion(id string, created int64, model string, results []generationResult, tools []openAITool, media mediaOutput) map[string]any {
	choices := make([]any, 0, len(results))
	response := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
	}
	for index := range results {
		choices = append(choices, chatCompletionChoice(index, results[index], tools, media))
		if results[index].providerModel != "" && response["provider_model"] == nil {
			response["provider_model"] = results[index].providerModel
		}
	}
	response["choices"] = choices
	usage := choicesUsage(results)
	if usage != nil {
		response["usage"] = openAIUsage(usage)
	}
	response["service_tier"] = openAIResponseServiceTier(usage)
	return response
}

func chatCompletionChoice(index int, result generationResult, tools []openAITool, media mediaOutput) map[string]any {
	rendered, spans := renderedContent(result.events, media)
	content := any(rendered)
	if rendered == "" && len(result.toolCalls) > 0 {
		content = nil
	}
	message := map[string]any{"role": "assistant", "content": content}
	if result.reasoning.Len() > 0 {
		message["reasoning_content"] = result.reasoning.String()
	}
	if len(result.toolCalls) > 0 && legacyFunctionTools(tools) {
		message["function_call"] = legacyFunctionCall(result.toolCalls[0])
	} else if len(result.toolCalls) > 0 {
		calls := make([]map[string]any, 0, len(result.toolCalls))
		for _, call := range result.toolCalls {
			calls = append(calls, openAIToolCallItem(call, tools))
		}
		message["tool_calls"] = calls
	}
	if len(result.citations) > 0 {
		message["annotations"] = openAICitations(result.citations, rendered, spans)
	}
	choice := map[string]any{
		"index":         index,
		"message":       message,
		"logprobs":      nil,
		"finish_reason": chatFinishReason(result, tools),
	}
	if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
		choice["provider_finish_reason"] = providerReason
	}
	return choice
}

func (s *server) streamChatCompletion(w http.ResponseWriter, r *http.Request, request chatRequest, id string, created int64, choices *chatChoices, media mediaOutput) {
	stream, err := openStream(w, sseHeartbeat)
	defer stream.stop()
	if err != nil {
		return
	}
	w = stream
	provider := choices.firstModel
	if provider == "" && len(choices.streams) > 0 && choices.streams[0].hasFirst {
		provider = choices.streams[0].first.ProviderModel
	}
	if provider == "" && AccessLogModelGroup(r.Context()) != "" && len(choices.streams) > 0 {
		waited, waitErr := waitFirstModelEvent(r.Context(), choices.streams[0])
		if waitErr != nil {
			choices.fail(waitErr)
			choices.settle(r.Context())
			if shouldWriteRequestError(r, waitErr) {
				writeOpenAISSEError(w, waitErr)
			}
			return
		}
		choices.streams[0] = waited
		provider = waited.first.ProviderModel
	}
	streamModel := responseModel(r.Context(), request.Model, provider)
	writer := newChatStreamWriter(w, id, created, streamModel, request.StreamOptions.IncludeUsage)
	for index := range choices.streams {
		if err := writer.write(index, map[string]any{"role": "assistant", "content": ""}, nil); err != nil {
			return
		}
	}
	format, _, _ := request.audioOutput()
	streamed := format == ""
	results, err := choices.run(func(index int, stream eventStream) (generationResult, error) {
		audioID := ""
		if format != "" {
			audioID = newID("audio")
		}
		choice := &chatStreamChoice{server: s, tools: request.Tools, index: index, writer: writer, media: media, audioFormat: format, audioID: audioID, audio: speechEncoder{format: format}}
		result, err := collectStreamEvents(choices.ctx, stream, choice.emit, streamed)
		if err == nil {
			err = choice.finishAudio(result)
		}
		if err != nil {
			return result, err
		}
		if len(result.citations) > 0 {
			var rendered string
			var spans []textSpan
			if streamed {
				rendered, spans = choice.rendered.text.String(), choice.rendered.spans
			} else {
				rendered, spans = renderedContent(result.events, media)
			}
			_ = writer.write(index, map[string]any{"annotations": openAICitations(result.citations, rendered, spans)}, nil)
		}
		finish := chatFinishReason(result, request.Tools)
		finalDelta := map[string]any{}
		if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
			finalDelta["provider_finish_reason"] = providerReason
		}
		return result, writer.write(index, finalDelta, &finish)
	})
	if err != nil {
		choices.settle(r.Context())
	}
	choices.record(r.Context(), results)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAISSEError(w, err)
		}
		return
	}
	if usage := choicesUsage(results); request.StreamOptions.IncludeUsage && usage != nil {
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   streamModel,
			"choices": []any{},
			"usage":   openAIUsage(usage),
		}
		if err := writeSSE(w, "", officialOrder("chat", chunk)); err != nil {
			return
		}
	}
	_ = writeSSEText(w, "[DONE]")
}

// chatStreamWriter 预编码 Chat SSE 帧不变前后缀并复用帧缓冲，供多 choice 并发写出增量帧
// 约束：mu 串行化对 w 的写出并保护 scratch 复用；prefix、suffix 与其余字段初始化后只读
type chatStreamWriter struct {
	mu           sync.Mutex
	w            http.ResponseWriter
	id           string
	created      int64
	model        string
	includeUsage bool
	prefix       []byte
	suffix       []byte
	scratch      []byte
}

func newChatStreamWriter(w http.ResponseWriter, id string, created int64, model string, includeUsage bool) *chatStreamWriter {
	prefix := make([]byte, 0, 128+len(id)+len(model))
	prefix = append(prefix, `data: {"id":`...)
	prefix = appendJSONString(prefix, id)
	prefix = strconv.AppendInt(append(prefix, `,"object":"chat.completion.chunk","created":`...), created, 10)
	prefix = appendJSONString(append(prefix, `,"model":`...), model)
	prefix = append(prefix, `,"choices":[{"index":`...)
	suffix := []byte("},\"finish_reason\":null}]}\n\n")
	if includeUsage {
		suffix = []byte("},\"finish_reason\":null}],\"usage\":null}\n\n")
	}
	return &chatStreamWriter{
		w: w, id: id, created: created, model: model, includeUsage: includeUsage,
		prefix: prefix, suffix: suffix, scratch: make([]byte, 0, 512),
	}
}

func (cw *chatStreamWriter) writeDelta(index int, field, value string) error {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	buf := append(cw.scratch[:0], cw.prefix...)
	buf = strconv.AppendInt(buf, int64(index), 10)
	buf = append(buf, `,"delta":{"`...)
	buf = append(buf, field...)
	buf = append(buf, `":`...)
	buf = appendJSONString(buf, value)
	buf = append(buf, cw.suffix...)
	cw.scratch = buf
	return writeSSEFrame(cw.w, buf)
}

func (cw *chatStreamWriter) write(index int, delta map[string]any, finish *string) error {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	return writeChatChunk(cw.w, cw.id, cw.created, cw.model, index, delta, finish, cw.includeUsage)
}

type chatStreamChoice struct {
	server     *server
	tools      []openAITool
	index      int
	writer     *chatStreamWriter
	toolIndex  int
	hasOutput  bool
	endsWithNL bool
	media      mediaOutput
	// audioFormat 是音频输出的编码格式，空值表示不输出音频；输出音频时正文作为 transcript 输出
	audioFormat string
	audioID     string
	audio       speechEncoder
	rendered    chatContent
}

// finishAudio 输出剩余的音频与过期时间
func (choice *chatStreamChoice) finishAudio(result generationResult) error {
	if choice.audioFormat == "" || len(result.media) == 0 {
		return nil
	}
	if err := choice.server.rememberChatAudio(choice.audioID, result.media, result.text.String()); err != nil {
		return err
	}
	audio := map[string]any{"id": choice.audioID, "expires_at": time.Now().Add(chatAudioTTL).Unix()}
	data, err := choice.audio.closeBase64()
	if err != nil {
		return err
	}
	if data != "" {
		audio["data"] = data
	}
	return choice.writer.write(choice.index, map[string]any{"audio": audio}, nil)
}

func (choice *chatStreamChoice) emit(event aistudio.Event) error {
	switch event.Kind {
	case aistudio.EventText:
		if choice.audioFormat != "" {
			return choice.writer.write(choice.index, map[string]any{"audio": map[string]any{"id": choice.audioID, "transcript": event.Text}}, nil)
		}
		choice.rendered.add(event, choice.media)
		if len(event.Text) > 0 {
			choice.hasOutput = true
			choice.endsWithNL = event.Text[len(event.Text)-1] == '\n'
		}
		return choice.writer.writeDelta(choice.index, "content", event.Text)
	case aistudio.EventReasoning:
		if event.Text == "" {
			return nil
		}
		return choice.writer.writeDelta(choice.index, "reasoning_content", event.Text)
	case aistudio.EventToolCall:
		call := event.FunctionCall
		choice.server.thoughtSignatures.Remember([]aistudio.FunctionCall{*call})
		if legacyFunctionTools(choice.tools) {
			return choice.writer.write(choice.index, map[string]any{"function_call": legacyFunctionCall(*call)}, nil)
		}
		toolCall := openAIToolCallItem(*call, choice.tools)
		toolCall["index"] = choice.toolIndex
		choice.toolIndex++
		return choice.writer.write(choice.index, map[string]any{"tool_calls": []any{toolCall}}, nil)
	case aistudio.EventMedia, aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
		if choice.audioFormat != "" && audioEvent(event) {
			data, err := choice.audio.writeBase64(*event.InlineData)
			if err != nil || data == "" {
				return err
			}
			return choice.writer.write(choice.index, map[string]any{"audio": map[string]any{"id": choice.audioID, "data": data}}, nil)
		}
		var piece string
		if choice.audioFormat == "" {
			piece = choice.rendered.add(event, choice.media)
		} else {
			switch event.Kind {
			case aistudio.EventMedia:
				piece = choice.media.markdown(event.Part)
			case aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
				if piece = renderCodeExecution(event); piece != "" {
					piece += "\n"
				}
			}
			if piece != "" && choice.hasOutput && !choice.endsWithNL {
				piece = "\n" + piece
			}
		}
		if piece == "" {
			return nil
		}
		choice.hasOutput = true
		choice.endsWithNL = piece[len(piece)-1] == '\n'
		if event.InlineData != nil {
			if err := choice.media.save(*event.InlineData); err != nil {
				return err
			}
		}
		return choice.writer.writeDelta(choice.index, "content", piece)
	}
	return nil
}

func writeChatChunk(w http.ResponseWriter, id string, created int64, model string, index int, delta map[string]any, finish *string, includeUsage bool) error {
	choice := map[string]any{
		"index":         index,
		"delta":         delta,
		"finish_reason": finish,
	}
	if providerReason, ok := delta["provider_finish_reason"]; ok {
		delete(delta, "provider_finish_reason")
		choice["provider_finish_reason"] = providerReason
	}
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{choice},
	}
	if includeUsage {
		chunk["usage"] = nil
	}
	return writeSSE(w, "", officialOrder("chat", chunk))
}

func openAIFinishReason(reason string, hasTools bool) string {
	switch reason {
	case "max_tokens", "continuation":
		return "length"
	case "stop_sequence":
		return "stop"
	default:
		if contentFilterFinishReason(reason) {
			return "content_filter"
		}
		if hasTools {
			return "tool_calls"
		}
		return "stop"
	}
}

// chatFinishReason 返回 choice 的 finish_reason，旧式函数调用为 function_call
func chatFinishReason(result generationResult, tools []openAITool) string {
	finish := openAIFinishReason(result.finishReason, len(result.toolCalls) > 0)
	if finish == "tool_calls" && legacyFunctionTools(tools) {
		return "function_call"
	}
	return finish
}

func legacyFunctionTools(tools []openAITool) bool {
	return slices.ContainsFunc(tools, func(tool openAITool) bool { return tool.legacy })
}

func legacyFunctionCall(call aistudio.FunctionCall) map[string]any {
	return map[string]any{"name": call.Name, "arguments": string(call.Arguments)}
}

// contentFilterFinishReason 判断结束原因是否带有 provider_ 前缀（涵盖 Playground 未知数字编号与 Build 通道未入表命名原因）
// 这类上游未识别结束原因在 OpenAI 协议中按 content_filter 映射
func contentFilterFinishReason(reason string) bool {
	return strings.HasPrefix(reason, "provider_")
}

// openAIToolCallItem 把函数调用投影为 Chat tool_calls 项，custom 工具使用 custom 形状
func openAIToolCallItem(call aistudio.FunctionCall, tools []openAITool) map[string]any {
	item := map[string]any{"id": call.ID, "type": "function"}
	if chatCustomTool(tools, call.Name) {
		item["type"] = "custom"
		item["custom"] = map[string]any{"name": call.Name, "input": customToolInput(call.Arguments)}
	} else {
		item["function"] = map[string]any{"name": call.Name, "arguments": string(call.Arguments)}
	}
	if call.ThoughtSignature != "" {
		item["extra_content"] = map[string]any{"google": map[string]string{"thought_signature": call.ThoughtSignature}}
	}
	return item
}

// openAICitations 返回 Chat 消息的 url_citation 注释，下标为渲染后 content 中的字符位置
func openAICitations(citations []aistudio.Citation, content string, spans []textSpan) []map[string]any {
	output := make([]map[string]any, 0, len(citations))
	for _, citation := range citations {
		start, end, ok := 0, 0, citation.End == 0
		if citation.End > 0 {
			start, end, ok = spanCitation(content, spans, citation)
		}
		if !ok {
			continue
		}
		output = append(output, map[string]any{
			"type": "url_citation",
			"url_citation": map[string]any{
				"start_index": start,
				"end_index":   end,
				"title":       citation.Title,
				"url":         citation.URL,
			},
		})
	}
	return output
}

func openAIUsage(usage *aistudio.Usage) map[string]any {
	var details aistudio.UsageDetails
	if usage.Details != nil {
		details = *usage.Details
	}
	return map[string]any{
		"prompt_tokens":     inputTokens(usage),
		"completion_tokens": outputTokens(usage),
		"total_tokens":      usage.TotalTokens,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": usage.CachedTokens, "audio_tokens": modalityTokens(details.PromptTokensDetails, "AUDIO"),
		},
		"completion_tokens_details": map[string]any{
			"reasoning_tokens": usage.ReasoningTokens, "audio_tokens": modalityTokens(details.CandidatesTokensDetails, "AUDIO"),
			"accepted_prediction_tokens": 0, "rejected_prediction_tokens": 0,
		},
	}
}

func modalityTokens(counts []aistudio.ModalityTokenCount, modality string) int64 {
	var total int64
	for _, count := range counts {
		if count.Modality == modality {
			total += count.TokenCount
		}
	}
	return total
}

// renderedContent 返回 Chat 消息正文与其中各段连续正文的位置：正文原样拼接，媒体与代码执行渲染为 Markdown
func renderedContent(events []aistudio.Event, media mediaOutput) (string, []textSpan) {
	var content chatContent
	for _, event := range events {
		content.add(event, media)
	}
	return content.text.String(), content.spans
}

// chatContent 累积 Chat 正文与正文片段的来源位置，媒体与代码执行结果另起一行
type chatContent struct {
	text   strings.Builder
	spans  []textSpan
	source int
	joined bool
}

func (content *chatContent) add(event aistudio.Event, media mediaOutput) string {
	var piece string
	switch event.Kind {
	case aistudio.EventText:
		if content.joined {
			content.spans[len(content.spans)-1].length += len(event.Text)
		} else {
			content.spans = append(content.spans, textSpan{source: content.source, output: content.text.Len(), length: len(event.Text)})
			content.joined = true
		}
		content.source += len(event.Text)
		content.text.WriteString(event.Text)
		return event.Text
	case aistudio.EventMedia:
		piece = media.markdown(event.Part)
	case aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
		if piece = renderCodeExecution(event); piece != "" {
			piece += "\n"
		}
	}
	if piece == "" {
		return ""
	}
	content.joined = false
	if content.text.Len() > 0 && !strings.HasSuffix(content.text.String(), "\n") {
		piece = "\n" + piece
	}
	content.text.WriteString(piece)
	return piece
}
