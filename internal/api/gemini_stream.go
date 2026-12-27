package api

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// handleGeminiCountTokens 统计请求的输入 token 数，引用显式缓存时另给出缓存部分的 token 数
func (s *server) handleGeminiCountTokens(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, cache *geminiCache) {
	request = s.prepareSearch(request)
	count, err := s.service.CountTokens(r.Context(), aistudio.TokenCountRequest{
		Model: request.Model, System: request.System, Contents: request.Contents, Tools: request.Tools,
		MediaResolution: request.Config.MediaResolution,
	})
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	if cache != nil {
		count = cache.requestTokens(count)
	}
	response := map[string]any{}
	if count.InputTokens != 0 {
		response["totalTokens"] = count.InputTokens
	}
	if count.System != nil {
		response["systemInstructionsTokens"] = count.System
	}
	if len(count.Contents) > 0 {
		response["contentTokens"] = count.Contents
	}
	if len(count.Tools) > 0 {
		response["toolTokens"] = count.Tools
	}
	if len(count.PromptTokensDetails) > 0 {
		response["promptTokensDetails"] = count.PromptTokensDetails
	}
	if cache != nil {
		response["cachedContentTokenCount"] = cache.tokens
		if len(cache.details) > 0 {
			response["cacheTokensDetails"] = cache.details
		}
	}
	writeJSON(w, http.StatusOK, officialOrder("gemini", response))
}

// handleGeminiGenerate 并发启动 count 个候选生成，任一失败即以首个错误终止，并按 output 转换音图与处理 URI 交付
func (s *server) handleGeminiGenerate(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, stream bool, count int, output geminiOutputOptions) {
	request = s.prepareSearch(request)
	request.Unary = !stream || s.responseModes().FakeStream
	if !stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	candidates := s.startChatChoices(r.Context(), request, count, stream)
	defer candidates.cancel()
	if err := candidates.err; err != nil {
		candidates.settle(r.Context())
		writeGeminiFailure(w, r, request, err, stream)
		return
	}
	if stream {
		s.streamGemini(w, r, request, candidates, output)
		return
	}
	results, err := candidates.run(func(_ int, stream eventStream) (generationResult, error) {
		result, err := collectStreamEvents(candidates.ctx, stream, nil, false)
		if err == nil && output.audio != nil {
			err = result.convertAudio(*output.audio)
		}
		for index := 0; err == nil && index < len(result.events); index++ {
			if output.image != nil {
				result.events[index], err = convertImageEvent(result.events[index], *output.image)
			}
			if err == nil {
				result.events[index], err = s.deliverMedia(candidates.ctx, output.delivery, result.events[index])
			}
		}
		return result, err
	})
	if err != nil {
		candidates.settle(r.Context())
		writeGeminiFailure(w, r, request, err, false)
		return
	}
	candidates.record(r.Context(), results)
	writeJSON(w, http.StatusOK, officialOrder("gemini", buildGeminiResponse(request, output.cache, results)))
}

// writeGeminiFailure 写出响应头之前的生成失败，上游按输入拦截时按 Gemini API 返回 200 与 promptFeedback
func writeGeminiFailure(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, err error, stream bool) {
	if !shouldWriteRequestError(r, err) {
		return
	}
	response, ok := geminiPromptFeedback(request, err)
	switch {
	case !ok:
		writeGeminiRequestError(w, err)
	case stream:
		if output, err := openGeminiStream(w, r); err == nil {
			_ = output.write(response)
			output.close()
		}
	default:
		writeJSON(w, http.StatusOK, officialOrder("gemini", response))
	}
}

// geminiPromptFeedback 把上游输入拦截投影为不含候选的 Gemini 响应，用量为拦截帧中上游计入的输入
func geminiPromptFeedback(request aistudio.GenerateRequest, err error) (map[string]any, bool) {
	var feedback *aistudio.PromptFeedbackError
	if !errors.As(err, &feedback) {
		return nil, false
	}
	block := map[string]any{"blockReason": strings.ToUpper(feedback.Reason)}
	if feedback.Message != "" {
		block["blockReasonMessage"] = feedback.Message
	}
	if len(feedback.SafetyRatings) > 0 {
		block["safetyRatings"] = feedback.SafetyRatings
	}
	response := map[string]any{"promptFeedback": block, "modelVersion": request.Model, "responseId": request.ID}
	if feedback.Usage != nil {
		response["usageMetadata"] = geminiUsage(feedback.Usage)
	}
	return response, true
}

// buildGeminiResponse 按候选序号输出各候选内容与终止原因，用量为全部候选之和，cache 非空时计入缓存部分
func buildGeminiResponse(request aistudio.GenerateRequest, cache *geminiCache, results []generationResult) map[string]any {
	candidates := make([]any, 0, len(results))
	for index, result := range results {
		candidate := map[string]any{"index": index}
		if parts := geminiOutputParts(result); len(parts) > 0 {
			candidate["content"] = map[string]any{"role": "model", "parts": parts}
		}
		setGeminiCandidateEnd(candidate, result)
		candidates = append(candidates, candidate)
	}
	response := map[string]any{
		"candidates":   candidates,
		"modelVersion": cmp.Or(results[0].providerModel, request.Model),
		"responseId":   cmp.Or(results[0].responseID, request.ID),
	}
	if results[0].turnToken != "" {
		response["turnToken"] = results[0].turnToken
	}
	if len(results[0].debugInfo) > 0 {
		response["debugInfo"] = results[0].debugInfo
	}
	if usage := choicesUsage(results); usage != nil {
		response["usageMetadata"] = geminiUsage(cache.usage(usage))
	}
	return response
}

// geminiOutputParts 把一次生成累积的 Part 投影为非流式响应 Part，独立签名并入前一个没有签名的 Part
func geminiOutputParts(result generationResult) []map[string]any {
	var output aistudio.Output
	for _, event := range result.events {
		output.Add(event)
	}
	parts := make([]map[string]any, 0, len(output.Parts))
	for _, part := range output.Parts {
		if part.SignatureOnly() && len(parts) > 0 && parts[len(parts)-1]["thoughtSignature"] == nil {
			parts[len(parts)-1]["thoughtSignature"] = part.ThoughtSignature
			continue
		}
		parts = append(parts, geminiOutputPart(part))
	}
	return parts
}

func geminiOutputPart(part aistudio.Part) map[string]any {
	var value map[string]any
	switch {
	case part.FunctionCall != nil:
		value = map[string]any{"functionCall": map[string]any{
			"id": part.FunctionCall.ID, "name": part.FunctionCall.Name, "args": part.FunctionCall.Arguments,
		}}
	case part.ToolCall != nil, part.ToolResponse != nil:
		value = geminiServerToolPart(part)
	case part.ExecutableCode != nil:
		value = map[string]any{"executableCode": part.ExecutableCode}
	case part.CodeExecutionResult != nil:
		value = map[string]any{"codeExecutionResult": part.CodeExecutionResult}
	case part.InlineData != nil:
		value = map[string]any{"inlineData": map[string]any{"mimeType": part.InlineData.MIME, "data": aistudio.Base64JSON(part.InlineData)}}
	case part.ExternalMedia != nil:
		value = map[string]any{"fileData": map[string]any{"mimeType": part.ExternalMedia.MIME, "fileUri": part.ExternalMedia.URL}}
	default:
		value = map[string]any{"text": part.Text}
		if part.Transcript != nil {
			value["audioTranscription"] = geminiAudioTranscription(*part.Transcript)
		}
	}
	if part.Thought {
		value["thought"] = true
	}
	signature := part.ThoughtSignature
	if part.FunctionCall != nil {
		signature = cmp.Or(signature, part.FunctionCall.ThoughtSignature)
	}
	if signature != "" {
		value["thoughtSignature"] = signature
	}
	return value
}

func geminiServerToolPart(part aistudio.Part) map[string]any {
	step, key, payload := part.ToolResponse, "toolResponse", "response"
	if part.ToolCall != nil {
		step, key, payload = part.ToolCall, "toolCall", "args"
	}
	value := map[string]any{"id": step.ID}
	if step.Type != "" {
		value["toolType"] = step.Type
	}
	if key == "toolCall" && step.Name != "" {
		value["toolName"] = step.Name
	}
	if len(step.Data) != 0 {
		value[payload] = step.Data
	}
	return map[string]any{key: value}
}

func geminiAudioTranscription(transcript aistudio.TranscriptMetadata) map[string]any {
	value := map[string]any{"text": transcript.Text}
	if transcript.Speaker != "" {
		value["speakerLabel"] = transcript.Speaker
	}
	if len(transcript.Words) > 0 {
		words := make([]map[string]any, 0, len(transcript.Words))
		for _, word := range transcript.Words {
			words = append(words, map[string]any{"word": word.Word, "startOffset": geminiDuration(word.Start), "endOffset": geminiDuration(word.End)})
		}
		value["words"] = words
	}
	return value
}

// geminiDuration 按 protobuf JSON 规则把转录时间写成 Duration 字符串，如 "0.800s"、"2s"
func geminiDuration(duration aistudio.TranscriptDuration) string {
	switch {
	case duration.Nanos == 0:
		return fmt.Sprintf("%ds", duration.Seconds)
	case duration.Nanos%1_000_000 == 0:
		return fmt.Sprintf("%d.%03ds", duration.Seconds, duration.Nanos/1_000_000)
	case duration.Nanos%1_000 == 0:
		return fmt.Sprintf("%d.%06ds", duration.Seconds, duration.Nanos/1_000)
	}
	return fmt.Sprintf("%d.%09ds", duration.Seconds, duration.Nanos)
}

func geminiCitationMetadata(citations []aistudio.Citation) map[string]any {
	sources := make([]map[string]any, 0, len(citations))
	for _, citation := range citations {
		source := map[string]any{
			"uri": citation.URL, "title": citation.Title, "startIndex": citation.Start, "endIndex": citation.End,
		}
		if citation.License != "" {
			source["license"] = citation.License
		}
		sources = append(sources, source)
	}
	return map[string]any{"citationSources": sources}
}

func geminiGroundingMetadata(metadata aistudio.GroundingMetadata) map[string]any {
	output := map[string]any{}
	if metadata.SearchEntryPoint != nil {
		entry := map[string]any{}
		if metadata.SearchEntryPoint.RenderedContent != "" {
			entry["renderedContent"] = metadata.SearchEntryPoint.RenderedContent
		}
		if metadata.SearchEntryPoint.SDKBlob != "" {
			entry["sdkBlob"] = metadata.SearchEntryPoint.SDKBlob
		}
		output["searchEntryPoint"] = entry
	}
	if len(metadata.Chunks) > 0 {
		chunks := make([]map[string]any, 0, len(metadata.Chunks))
		for _, chunk := range metadata.Chunks {
			value := map[string]any{"uri": chunk.URI, "title": chunk.Title}
			var entry map[string]any
			switch chunk.Source {
			case "web":
				for key, field := range map[string]string{"domain": chunk.Domain, "siteName": chunk.SiteName} {
					if field != "" {
						value[key] = field
					}
				}
				if len(chunk.SearchResultMapping) > 0 {
					value["searchResultMapping"] = chunk.SearchResultMapping
				}
				entry = map[string]any{"web": value}
			case "image":
				image := map[string]any{"sourceUri": chunk.URI}
				for key, field := range map[string]string{"imageUri": chunk.ImageURI, "title": chunk.Title, "domain": chunk.Domain} {
					if field != "" {
						image[key] = field
					}
				}
				entry = map[string]any{"image": image}
			case "retrieved_context":
				value["text"] = chunk.Text
				entry = map[string]any{"retrievedContext": value}
			case "maps":
				value["text"] = chunk.Text
				value["placeId"] = chunk.PlaceID
				if len(chunk.PlaceAnswerSources) > 0 {
					value["placeAnswerSources"] = chunk.PlaceAnswerSources
				}
				entry = map[string]any{"maps": value}
			default:
				continue
			}
			for key, field := range map[string]string{"origin": chunk.Origin, "referenceId": chunk.ReferenceID} {
				if field != "" {
					entry[key] = field
				}
			}
			chunks = append(chunks, entry)
		}
		output["groundingChunks"] = chunks
	}
	if len(metadata.Supports) > 0 {
		supports := make([]map[string]any, 0, len(metadata.Supports))
		for _, support := range metadata.Supports {
			segment := map[string]any{}
			for name, value := range map[string]int{"partIndex": support.Segment.PartIndex, "startIndex": support.Segment.StartIndex, "endIndex": support.Segment.EndIndex} {
				if value != 0 {
					segment[name] = value
				}
			}
			if support.Segment.Text != "" {
				segment["text"] = support.Segment.Text
			}
			value := map[string]any{"segment": segment}
			if len(support.ChunkIndices) > 0 {
				value["groundingChunkIndices"] = support.ChunkIndices
			}
			if support.Origin != "" {
				value["origin"] = support.Origin
			}
			if len(support.ConfidenceScores) > 0 {
				value["confidenceScores"] = support.ConfidenceScores
			}
			if len(support.RenderedParts) > 0 {
				value["renderedParts"] = support.RenderedParts
			}
			supports = append(supports, value)
		}
		output["groundingSupports"] = supports
	}
	if metadata.DynamicRetrievalScore != nil {
		output["retrievalMetadata"] = map[string]any{
			"googleSearchDynamicRetrievalScore": *metadata.DynamicRetrievalScore,
		}
	}
	if len(metadata.WebSearchQueries) > 0 {
		output["webSearchQueries"] = metadata.WebSearchQueries
	}
	if len(metadata.ImageSearchQueries) > 0 {
		output["imageSearchQueries"] = metadata.ImageSearchQueries
	}
	if metadata.MapsWidgetContextToken != "" {
		output["googleMapsWidgetContextToken"] = metadata.MapsWidgetContextToken
	}
	return output
}

var geminiUpperReasons = map[string]bool{
	"max_tokens": true, "language": true, "other": true, "malformed_function_call": true,
	"unexpected_tool_call": true, "too_many_tool_calls": true, "image_other": true,
	"no_image": true, "missing_thought_signature": true, "malformed_response": true, "continuation": true,
}

func geminiFinishReason(reason string) string {
	switch {
	case reason == "", reason == "stop", reason == "stop_sequence":
		return "STOP"
	case reason == "unspecified":
		return "FINISH_REASON_UNSPECIFIED"
	case geminiUpperReasons[reason]:
		return strings.ToUpper(reason)
	}
	if name, ok := strings.CutPrefix(reason, "provider_"); ok && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz_") == "" {
		return strings.ToUpper(name)
	}
	return "OTHER"
}

// setGeminiCandidateEnd 写入候选的终止原因、搜索来源与上游引用
func setGeminiCandidateEnd(candidate map[string]any, result generationResult) {
	setGeminiFinish(candidate, result.finishReason, result.finishMessage)
	if len(result.safetyRatings) > 0 {
		candidate["safetyRatings"] = result.safetyRatings
	}
	if len(result.detailedFinishReason) > 0 {
		candidate["detailedFinishReason"] = result.detailedFinishReason
	}
	if result.grounding != nil {
		if grounding := geminiGroundingMetadata(*result.grounding); len(grounding) > 0 {
			candidate["groundingMetadata"] = grounding
		}
		if len(result.grounding.URLContext) > 0 {
			urls := make([]map[string]any, 0, len(result.grounding.URLContext))
			for _, item := range result.grounding.URLContext {
				urls = append(urls, map[string]any{"retrievedUrl": item.RetrievedURL, "urlRetrievalStatus": item.Status})
			}
			candidate["urlContextMetadata"] = map[string]any{"urlMetadata": urls}
		}
	}
	citations := make([]aistudio.Citation, 0)
	for _, event := range result.events {
		if event.Kind == aistudio.EventCitation {
			citations = append(citations, *event.Citation)
		}
	}
	if len(citations) > 0 {
		candidate["citationMetadata"] = geminiCitationMetadata(citations)
	}
}

func setGeminiFinish(candidate map[string]any, reason, message string) {
	candidate["finishReason"] = geminiFinishReason(reason)
	if message != "" {
		candidate["finishMessage"] = message
	} else if strings.HasPrefix(reason, "provider_") && candidate["finishReason"] == "OTHER" {
		candidate["finishMessage"] = "AI Studio finish reason " + strings.TrimPrefix(reason, "provider_")
	}
}

// geminiUsageMetadata 是 Gemini API 的 usageMetadata，字段按官方顺序，值为 0 的计数与上游没有的字段省略
type geminiUsageMetadata struct {
	PromptTokenCount                       int64                         `json:"promptTokenCount,omitempty"`
	CandidatesTokenCount                   int64                         `json:"candidatesTokenCount,omitempty"`
	TotalTokenCount                        int64                         `json:"totalTokenCount,omitempty"`
	CachedContentTokenCount                int64                         `json:"cachedContentTokenCount,omitempty"`
	PromptTokensDetails                    []aistudio.ModalityTokenCount `json:"promptTokensDetails,omitempty"`
	CacheTokensDetails                     []aistudio.ModalityTokenCount `json:"cacheTokensDetails,omitempty"`
	CandidatesTokensDetails                []aistudio.ModalityTokenCount `json:"candidatesTokensDetails,omitempty"`
	ToolUsePromptTokenCount                int64                         `json:"toolUsePromptTokenCount,omitempty"`
	ToolUsePromptTokensDetails             []aistudio.ModalityTokenCount `json:"toolUsePromptTokensDetails,omitempty"`
	ThoughtsTokenCount                     int64                         `json:"thoughtsTokenCount,omitempty"`
	BilledToolCalls                        json.RawMessage               `json:"billedToolCalls,omitempty"`
	ToolCallStats                          json.RawMessage               `json:"toolCallStats,omitempty"`
	ServiceTier                            string                        `json:"serviceTier,omitempty"`
	ModelInvocationTokenCounts             json.RawMessage               `json:"modelInvocationTokenCounts,omitempty"`
	RawPromptTokenCount                    int64                         `json:"rawPromptTokenCount,omitempty"`
	NonGroundingModelInvocationTokenCounts json.RawMessage               `json:"nonGroundingModelInvocationTokenCounts,omitempty"`
}

func geminiUsage(usage *aistudio.Usage) geminiUsageMetadata {
	metadata := geminiUsageMetadata{
		PromptTokenCount: usage.InputTokens, CandidatesTokenCount: usage.OutputTokens, TotalTokenCount: usage.TotalTokens,
		CachedContentTokenCount: usage.CachedTokens, ToolUsePromptTokenCount: usage.ToolTokens, ThoughtsTokenCount: usage.ReasoningTokens,
	}
	if details := usage.Details; details != nil {
		metadata.PromptTokensDetails, metadata.CacheTokensDetails = details.PromptTokensDetails, details.CacheTokensDetails
		metadata.CandidatesTokensDetails, metadata.ToolUsePromptTokensDetails = details.CandidatesTokensDetails, details.ToolUsePromptTokensDetails
		metadata.BilledToolCalls, metadata.ToolCallStats, metadata.ServiceTier = details.BilledToolCalls, details.ToolCallStats, details.ServiceTier
		metadata.ModelInvocationTokenCounts, metadata.RawPromptTokenCount = details.ModelInvocationTokenCounts, details.RawPromptTokenCount
		metadata.NonGroundingModelInvocationTokenCounts = details.NonGroundingModelInvocationTokenCounts
	}
	return metadata
}

// geminiStream 串行写出 streamGenerateContent 响应块：alt=sse 时为带心跳的 SSE，否则为流式 JSON 数组
// w、keepalive 与 bareError 创建后只读；mu 保护并发候选写出及 written、scratch 状态
type geminiStream struct {
	w         http.ResponseWriter
	keepalive *streamKeepalive
	bareError bool
	mu        sync.Mutex
	written   bool
	scratch   []byte
}

// openGeminiStream 按 alt 参数写出流式响应头
func openGeminiStream(w http.ResponseWriter, r *http.Request) (*geminiStream, error) {
	if r.URL.Query().Get("alt") == "sse" {
		keepalive, err := openStream(w, geminiHeartbeat)
		return &geminiStream{w: keepalive, keepalive: keepalive, bareError: geminiBareStreamError(r)}, err
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	return &geminiStream{w: w}, http.NewResponseController(w).Flush()
}

// geminiBareStreamError 判断客户端是否为仅识别裸 JSON 流内错误的 Node @google/genai（< 3.2）
func geminiBareStreamError(r *http.Request) bool {
	if r == nil {
		return false
	}
	client := strings.Join(r.Header.Values("X-Goog-Api-Client"), " ")
	if !strings.Contains(client, "google-genai-sdk/") {
		client = r.Header.Get("User-Agent")
	}
	if !strings.Contains(client, "gl-node/") {
		return false
	}
	_, rest, ok := strings.Cut(client, "google-genai-sdk/")
	if !ok {
		return false
	}
	version, _, _ := strings.Cut(rest, " ")
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (major < 3 || (major == 3 && minor < 2))
}

func (stream *geminiStream) write(value map[string]any) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	ordered := officialOrder("gemini", value)
	if stream.keepalive != nil {
		return ordered.writeSSETo(stream.w, "")
	}
	prefix := "["
	if stream.written {
		prefix = "\r\n,\r\n"
	}
	sw := orderedWriter{buf: []byte(prefix)}
	if err := sw.writeValue(ordered.order, ordered.value, ordered.parent); err != nil {
		return err
	}
	stream.written = true
	if _, err := stream.w.Write(sw.buf); err != nil {
		return err
	}
	return http.NewResponseController(stream.w).Flush()
}

func appendModalityTokenCounts(dst []byte, counts []aistudio.ModalityTokenCount) []byte {
	dst = append(dst, '[')
	for i, item := range counts {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, `{"modality":`...)
		dst = appendJSONString(dst, item.Modality)
		if item.TokenCount != 0 {
			dst = append(dst, `,"tokenCount":`...)
			dst = strconv.AppendInt(dst, item.TokenCount, 10)
		}
		dst = append(dst, '}')
	}
	return append(dst, ']')
}

// appendGeminiUsage 按 geminiUsageMetadata 字段顺序零分配写出 usageMetadata，含罕见原始 JSON 扩展字段时返回 false 回退 json.Marshal
func appendGeminiUsage(dst []byte, usage *aistudio.Usage) ([]byte, bool) {
	details := usage.Details
	if details != nil && (len(details.BilledToolCalls) > 0 || len(details.ToolCallStats) > 0 || len(details.ModelInvocationTokenCounts) > 0 || len(details.NonGroundingModelInvocationTokenCounts) > 0) {
		return dst, false
	}
	dst = append(dst, '{')
	needComma := false
	addInt := func(name string, val int64) {
		if val == 0 {
			return
		}
		if needComma {
			dst = append(dst, ',')
		}
		needComma = true
		dst = append(dst, '"')
		dst = append(dst, name...)
		dst = append(dst, `":`...)
		dst = strconv.AppendInt(dst, val, 10)
	}
	addCounts := func(name string, counts []aistudio.ModalityTokenCount) {
		if len(counts) == 0 {
			return
		}
		if needComma {
			dst = append(dst, ',')
		}
		needComma = true
		dst = append(dst, '"')
		dst = append(dst, name...)
		dst = append(dst, `":`...)
		dst = appendModalityTokenCounts(dst, counts)
	}
	addInt("promptTokenCount", usage.InputTokens)
	addInt("candidatesTokenCount", usage.OutputTokens)
	addInt("totalTokenCount", usage.TotalTokens)
	addInt("cachedContentTokenCount", usage.CachedTokens)
	if details != nil {
		addCounts("promptTokensDetails", details.PromptTokensDetails)
		addCounts("cacheTokensDetails", details.CacheTokensDetails)
		addCounts("candidatesTokensDetails", details.CandidatesTokensDetails)
	}
	addInt("toolUsePromptTokenCount", usage.ToolTokens)
	if details != nil {
		addCounts("toolUsePromptTokensDetails", details.ToolUsePromptTokensDetails)
	}
	addInt("thoughtsTokenCount", usage.ReasoningTokens)
	if details != nil {
		if details.ServiceTier != "" {
			if needComma {
				dst = append(dst, ',')
			}
			needComma = true
			dst = append(dst, `"serviceTier":`...)
			dst = appendJSONString(dst, details.ServiceTier)
		}
		addInt("rawPromptTokenCount", details.RawPromptTokenCount)
	}
	return append(dst, '}'), true
}

// writeTextPart 复用 stream.scratch 零分配写出单文本/思考 Part 的流式响应块，字节与 officialOrder 编码完全一致
func (stream *geminiStream) writeTextPart(index int, text string, thought bool, signature, model, responseID, turnToken string, usage *aistudio.Usage) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	buf := stream.scratch[:0]
	if stream.keepalive != nil {
		buf = append(buf, "data: "...)
	} else {
		if stream.written {
			buf = append(buf, "\r\n,\r\n"...)
		} else {
			buf = append(buf, '[')
		}
		stream.written = true
	}
	buf = append(buf, `{"candidates":[{"content":{"parts":[{"text":`...)
	buf = appendJSONString(buf, text)
	if thought {
		buf = append(buf, `,"thought":true`...)
	}
	if signature != "" {
		buf = appendJSONString(append(buf, `,"thoughtSignature":`...), signature)
	}
	buf = append(strconv.AppendInt(append(buf, `}],"role":"model"},"index":`...), int64(index), 10), "}]"...)
	if usage != nil {
		buf = append(buf, `,"usageMetadata":`...)
		var ok bool
		if buf, ok = appendGeminiUsage(buf, usage); !ok {
			metadata, err := json.Marshal(geminiUsage(usage))
			if err != nil {
				return err
			}
			buf = append(buf, metadata...)
		}
	}
	buf = appendJSONString(append(buf, `,"modelVersion":`...), model)
	buf = appendJSONString(append(buf, `,"responseId":`...), responseID)
	if turnToken != "" {
		buf = appendJSONString(append(buf, `,"turnToken":`...), turnToken)
	}
	buf = append(buf, '}')
	if stream.keepalive != nil {
		buf = append(buf, "\n\n"...)
		stream.scratch = buf
		return stream.keepalive.writeAndFlush(buf)
	}
	stream.scratch = buf
	if _, err := stream.w.Write(buf); err != nil {
		return err
	}
	return flushResponse(stream.w)
}

// fail 写出流内错误：JSON 数组模式下写为数组元素，SSE 模式下默认写为标准 data: 帧
// Node @google/genai < 3.2 不解析 data: 帧内的 error 字段，bareError 为真时直接写出裸 JSON 行
func (stream *geminiStream) fail(value map[string]any) error {
	if stream.keepalive == nil || !stream.bareError {
		return stream.write(value)
	}
	data, err := officialOrder("gemini", value).MarshalJSON()
	if err != nil {
		return err
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if _, err := stream.w.Write(append(data, '\n')); err != nil {
		return err
	}
	return http.NewResponseController(stream.w).Flush()
}

// close 停止 SSE 心跳，或结束 JSON 数组
func (stream *geminiStream) close() {
	if stream.keepalive != nil {
		stream.keepalive.stop()
		return
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	tail := "\r\n]"
	if !stream.written {
		tail = "[]"
	}
	_, _ = io.WriteString(stream.w, tail)
}

// streamGemini 按到达顺序输出各候选的增量块，带结束原因的上游帧中的内容与全部候选的终止原因、来源和用量之和放在最后一块
// 有候选失败时最后一块只列出已完成的候选，其后写出首个错误
func (s *server) streamGemini(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, candidates *chatChoices, output geminiOutputOptions) {
	stream, err := openGeminiStream(w, r)
	if err != nil {
		return
	}
	defer stream.close()
	write := stream.write
	finalParts := make([][]any, len(candidates.streams))
	results, err := candidates.run(func(index int, source eventStream) (generationResult, error) {
		send := func(event aistudio.Event) error {
			if !event.HasContent() {
				return nil
			}
			event, err := s.deliverMedia(candidates.ctx, output.delivery, event)
			if err != nil {
				return err
			}
			if !event.FinishFrame &&
				event.Part.FunctionCall == nil && event.Part.ToolCall == nil && event.Part.ToolResponse == nil &&
				event.Part.ExecutableCode == nil && event.Part.CodeExecutionResult == nil &&
				event.Part.InlineData == nil && event.Part.ExternalMedia == nil && event.Part.Transcript == nil {
				var usage *aistudio.Usage
				if event.FrameUsage != nil {
					usage = output.cache.usage(event.FrameUsage)
				}
				return stream.writeTextPart(index, event.Part.Text, event.Part.Thought, event.Part.ThoughtSignature,
					cmp.Or(event.ProviderModel, request.Model), cmp.Or(event.ResponseID, request.ID), event.TurnToken, usage)
			}
			part := geminiOutputPart(event.Part)
			if event.FinishFrame {
				finalParts[index] = append(finalParts[index], part)
				return nil
			}
			var usage *aistudio.Usage
			if event.FrameUsage != nil {
				usage = output.cache.usage(event.FrameUsage)
			}
			candidate := map[string]any{"index": index, "content": map[string]any{"role": "model", "parts": []any{part}}}
			frame := map[string]any{"responseId": cmp.Or(event.ResponseID, request.ID), "modelVersion": cmp.Or(event.ProviderModel, request.Model), "candidates": []any{candidate}}
			if event.TurnToken != "" {
				frame["turnToken"] = event.TurnToken
			}
			if usage != nil {
				frame["usageMetadata"] = geminiUsage(usage)
			}
			return write(frame)
		}
		buffered := false
		result, err := collectStreamEvents(candidates.ctx, source, func(event aistudio.Event) error {
			if audio := output.audio; audio != nil && audioEvent(event) {
				if output.delivery.audio || !audio.streams(*event.InlineData) {
					buffered = true
					return nil
				}
				converted, err := audio.encode(*event.InlineData)
				if err != nil {
					return err
				}
				event.InlineData = &converted
			}
			if output.image != nil {
				var err error
				if event, err = convertImageEvent(event, *output.image); err != nil {
					return err
				}
			}
			return send(event)
		}, output.audio == nil)
		if err != nil || !buffered {
			return result, err
		}
		joined, err := joinedAudio(result.media)
		if err == nil {
			joined, err = output.audio.output(joined)
		}
		if err == nil {
			err = send(aistudio.Event{Kind: aistudio.EventMedia, Part: aistudio.Part{InlineData: &joined}, ProviderModel: result.providerModel, TurnToken: result.turnToken})
		}
		return result, err
	})
	if err != nil {
		candidates.settle(r.Context())
	}
	candidates.record(r.Context(), results)
	if err != nil {
		if !shouldWriteRequestError(r, err) {
			return
		}
		if response, ok := geminiPromptFeedback(request, err); ok {
			_ = write(response)
			return
		}
	}
	finished := make([]any, 0, len(results))
	var first *generationResult
	for index := range results {
		result := &results[index]
		if !result.finished {
			continue
		}
		if first == nil {
			first = result
		}
		candidate := map[string]any{"index": index, "content": map[string]any{"role": "model", "parts": append([]any{}, finalParts[index]...)}}
		setGeminiCandidateEnd(candidate, *result)
		finished = append(finished, candidate)
	}
	if first != nil {
		final := map[string]any{
			"responseId": cmp.Or(first.responseID, request.ID), "modelVersion": cmp.Or(first.providerModel, request.Model),
			"candidates": finished,
		}
		if first.turnToken != "" {
			final["turnToken"] = first.turnToken
		}
		if usage := choicesUsage(results); usage != nil {
			final["usageMetadata"] = geminiUsage(output.cache.usage(usage))
		}
		_ = write(final)
	}
	if err != nil {
		_ = stream.fail(map[string]any{"error": geminiErrorPayload(err, retryAfterSeconds(err))})
	}
}

// convertAudio 把结果中的音频合并为一段并转换为请求的输出格式，放在第一个音频事件的位置
func (result *generationResult) convertAudio(audio outputAudioFormat) error {
	events := make([]aistudio.Event, 0, len(result.events))
	var media []aistudio.Blob
	position := -1
	for _, event := range result.events {
		if !audioEvent(event) {
			events = append(events, event)
			continue
		}
		if position < 0 {
			position = len(events)
			events = append(events, event)
		}
		media = append(media, *event.InlineData)
	}
	if position < 0 {
		return nil
	}
	joined, err := joinedAudio(media)
	if err == nil {
		joined, err = audio.output(joined)
	}
	if err != nil {
		return err
	}
	events[position].InlineData = &joined
	result.events = events
	return nil
}
