package aistudio

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
)

func (d *interactionStreamDecoder) emitMapsResult(callID string, itemsRaw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	items, err := rawArray(itemsRaw, "$maps_results", evidence)
	if err != nil {
		return nil
	}
	places := make([]map[string]any, 0)
	token := ""
	for _, item := range items {
		fields, err := rawArray(item, "$maps_results[]", evidence)
		if err != nil {
			continue
		}
		if value, _ := optionalStringField(fields, 1, "$maps_results[]", evidence); value != "" {
			token = value
		}
		entries, _ := rawArray(rawAt(fields, 0), "$maps_results[][0]", evidence)
		for _, entry := range entries {
			if place := interactionPlace(entry, evidence); place.URI != "" {
				places = append(places, map[string]any{"place_id": place.PlaceID, "title": place.Title, "uri": place.URI})
			}
		}
	}
	payload := map[string]any{"places": places}
	if token != "" {
		payload["widget_context_token"] = token
	}
	data, _ := json.Marshal(payload)
	if err := emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: callID, Type: "GOOGLE_MAPS", Data: data}}); err != nil || token == "" {
		return err
	}
	return emit(Event{Kind: EventGrounding, Grounding: &GroundingMetadata{MapsWidgetContextToken: token}})
}

// interactionPlace 解码地点 [place_id, 名称, 网址]，缺少网址时 URI 为空
func interactionPlace(raw json.RawMessage, evidence json.RawMessage) GroundingChunk {
	place := GroundingChunk{Source: "maps"}
	if fields, err := rawArray(raw, "$place", evidence); err == nil {
		place.PlaceID, _ = optionalStringField(fields, 0, "$place", evidence)
		place.Title, _ = optionalStringField(fields, 1, "$place", evidence)
		place.URI, _ = optionalStringField(fields, 2, "$place", evidence)
	}
	return place
}

// decodeGenericToolResultDelta 解码 content delta field 14（idx 13）的通用工具结果增量
func (d *interactionStreamDecoder) decodeGenericToolResultDelta(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$delta[1][13]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	name, _ := optionalStringField(fields, 0, "$delta[1][13]", evidence)
	if name == "" {
		name = state.funcName
	}
	data := decodeToolPayload(rawAt(fields, 5), rawAt(fields, 4), evidence)
	return emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: name, Data: data}})
}

// emitCodeExecutionResult 把代码执行结果 [output, isError] 发为 EventCodeExecutionResult
func (d *interactionStreamDecoder) emitCodeExecutionResult(callID string, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$code_result", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	output, _ := optionalStringField(fields, 0, "$code_result", evidence)
	isErr := false
	if v := rawAt(fields, 1); !isJSONNull(v) {
		isErr, _ = rawBool(v, "$code_result[1]", evidence)
	}
	outcome := "OUTCOME_OK"
	if isErr {
		outcome = "OUTCOME_FAILED"
	}
	return emit(Event{Kind: EventCodeExecutionResult, CodeExecutionResult: &CodeExecutionResult{ID: callID, Outcome: outcome, Output: output}})
}

// emitURLContextResult 把 URL 上下文读取条目发为 EventServerToolResponse 与 EventGrounding
func (d *interactionStreamDecoder) emitURLContextResult(callID string, itemsRaw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	if isJSONNull(itemsRaw) {
		return nil
	}
	items, err := rawArray(itemsRaw, "$url_results", evidence)
	if err != nil {
		return nil
	}
	var urls []URLMetadata
	metadata := make([]map[string]any, 0, len(items))
	for _, item := range items {
		fields, err := rawArray(item, "$url_results[]", evidence)
		if err != nil {
			continue
		}
		url, _ := optionalStringField(fields, 0, "$url_results[]", evidence)
		statusCode, _ := optionalIntField(fields, 1, "$url_results[]", evidence)
		status := interactionURLStatus(statusCode)
		if url != "" {
			urls = append(urls, URLMetadata{RetrievedURL: url, Status: status})
			metadata = append(metadata, map[string]any{"retrieved_url": url, "url_retrieval_status": status})
		}
	}
	data, _ := json.Marshal(map[string]any{"url_metadata": metadata})
	if err := emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: callID, Type: "URL_CONTEXT", Data: data}}); err != nil {
		return err
	}
	if len(urls) > 0 {
		return emit(Event{Kind: EventGrounding, Grounding: &GroundingMetadata{URLContext: urls}})
	}
	return nil
}

func interactionSearchToolType(toolType string) string {
	if toolType == "image_search" {
		return "GOOGLE_SEARCH_IMAGE"
	}
	return "GOOGLE_SEARCH_WEB"
}

// emitSearchResult 发送搜索结果 EventServerToolResponse，含来源或 search_suggestions 时附发 EventGrounding
func (d *interactionStreamDecoder) emitSearchResult(callID string, toolType string, itemsRaw json.RawMessage, suggestionIndex int, evidence json.RawMessage, emit func(Event) error) error {
	if isJSONNull(itemsRaw) {
		return nil
	}
	items, err := rawArray(itemsRaw, "$search_results", evidence)
	if err != nil {
		return nil
	}
	var chunks []GroundingChunk
	var rendered string
	var results []map[string]any
	for _, item := range items {
		fields, err := rawArray(item, "$search_results[]", evidence)
		if err != nil {
			continue
		}
		entry := map[string]any{}
		if url, _ := optionalStringField(fields, 0, "$search_results[]", evidence); url != "" {
			title, _ := optionalStringField(fields, 1, "$search_results[]", evidence)
			chunks = append(chunks, GroundingChunk{Source: "web", URI: url, Title: title})
			entry["url"] = url
			if title != "" {
				entry["title"] = title
			}
		}
		if suggestion, _ := optionalStringField(fields, suggestionIndex, "$search_results[]", evidence); rendered == "" {
			rendered = suggestion
		}
		if len(entry) > 0 {
			results = append(results, entry)
		}
	}
	payload := map[string]any{}
	if rendered != "" {
		payload["search_suggestions"] = rendered
	}
	if len(results) > 0 {
		payload["results"] = results
	}
	data, _ := json.Marshal(payload)
	if err := emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: callID, Type: toolType, Data: data}}); err != nil {
		return err
	}
	if len(chunks) > 0 || rendered != "" {
		grounding := &GroundingMetadata{Chunks: chunks}
		if rendered != "" {
			grounding.SearchEntryPoint = &SearchEntryPoint{RenderedContent: rendered}
		}
		return emit(Event{Kind: EventGrounding, Grounding: grounding})
	}
	return nil
}

// decodeToolPayload 从 Struct 槽位或字符串槽位提取工具结果 JSON
func decodeToolPayload(structRaw json.RawMessage, strRaw json.RawMessage, evidence json.RawMessage) json.RawMessage {
	if !isJSONNull(structRaw) {
		if decoded, err := decodeWireStruct(structRaw, "$tool_payload", evidence); err == nil {
			return decoded
		}
	}
	if !isJSONNull(strRaw) {
		if text, err := rawString(strRaw, "$tool_payload", evidence); err == nil {
			encoded, _ := json.Marshal(map[string]any{"result": text})
			return encoded
		}
	}
	return nil
}

func interactionCodeLanguage(code int64) string {
	switch code {
	case 1:
		return "PYTHON"
	case 2:
		return "BASH"
	default:
		return "LANGUAGE_UNSPECIFIED"
	}
}

func interactionURLStatus(code int64) string {
	switch code {
	case 1:
		return "URL_RETRIEVAL_STATUS_SUCCESS"
	case 2:
		return "URL_RETRIEVAL_STATUS_ERROR"
	default:
		return "URL_RETRIEVAL_STATUS_UNSPECIFIED"
	}
}

// interactionStrings 按顺序收集嵌套数组中的全部字符串
func interactionStrings(raw json.RawMessage) []string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	var values []string
	var walk func(any)
	walk = func(item any) {
		switch typed := item.(type) {
		case string:
			values = append(values, typed)
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	return values
}

// decodeInteractionUsage 解码 Usage：输入、输出、思考与总 token 位于索引 0、4、8、9，输入、缓存、输出与工具的按模态明细位于索引 1、3、5、7
func decodeInteractionUsage(method string, raw json.RawMessage, evidence json.RawMessage) (*Usage, error) {
	values, err := rawArray(raw, "$usage", evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	usage := &Usage{}
	for _, field := range []struct {
		index  int
		target *int64
	}{{0, &usage.InputTokens}, {4, &usage.OutputTokens}, {8, &usage.ReasoningTokens}, {9, &usage.TotalTokens}} {
		value, err := optionalIntField(values, field.index, "$usage", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		*field.target = value
	}
	if usage.TotalTokens == 0 {
		return nil, errors.New(method + " usage 缺少 total tokens")
	}
	details := &UsageDetails{}
	for _, field := range []struct {
		index  int
		target *[]ModalityTokenCount
	}{{1, &details.PromptTokensDetails}, {3, &details.CacheTokensDetails}, {5, &details.CandidatesTokensDetails}, {7, &details.ToolUsePromptTokensDetails}} {
		counts, err := decodeModalityTokenCounts(rawAt(values, field.index), fmt.Sprintf("$usage[%d]", field.index), evidence, interactionModalityNames)
		if err != nil {
			return nil, withMethod(err, method)
		}
		if *field.target = counts; counts != nil {
			usage.Details = details
		}
	}
	return usage, nil
}

// interactionTools 依次编码 Interaction field 8 的代码执行、函数声明、Google 搜索与 URL 上下文工具
// applyDefaults 为真且未显式传 tools 时补入目录 field 82 默认开启的 agent 工具
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」

func decodeInteractionAnnotations(method string, value json.RawMessage, offset int, raw json.RawMessage, emit func(Event) error) error {
	groups, err := rawArray(value, "$delta[1][9]", raw)
	if err != nil {
		return withMethod(err, method)
	}
	for _, group := range groups {
		items, err := rawArray(group, "$delta[1][9][]", raw)
		if err != nil {
			return withMethod(err, method)
		}
		for _, item := range items {
			fields, err := rawArray(item, "$delta[1][9][][]", raw)
			if err != nil || len(fields) < 4 {
				return &ProtocolEvidenceError{Method: method, Path: "$delta[1][9][][]", Detail: "引用字段不足", Raw: cloneRaw(raw)}
			}
			start, err := optionalIntField(fields, 0, "$delta[1][9][][]", raw)
			if err != nil {
				return withMethod(err, method)
			}
			end, err := optionalIntField(fields, 1, "$delta[1][9][][]", raw)
			if err != nil {
				return withMethod(err, method)
			}
			citation := &Citation{Start: offset + int(start), End: offset + int(end)}
			if word := rawAt(fields, 6); !isJSONNull(word) {
				metadata, err := decodeInteractionWordInfo(method, word, "$delta[1][9][][6]", raw)
				if err != nil {
					return err
				}
				if err := emit(Event{Kind: EventText, Part: Part{Transcript: &metadata}, Citation: citation}); err != nil {
					return err
				}
				continue
			}
			if place := interactionPlace(rawAt(fields, 5), raw); place.URI != "" {
				grounding := &GroundingMetadata{Chunks: []GroundingChunk{place}, Supports: []GroundingSupport{{
					Segment: GroundingSegment{StartIndex: citation.Start, EndIndex: citation.End}, ChunkIndices: []int{0},
				}}}
				if err := emit(Event{Kind: EventGrounding, Grounding: grounding}); err != nil {
					return err
				}
				continue
			}
			source := interactionStrings(fields[3])
			if len(source) == 0 {
				continue
			}
			citation.URL = source[0]
			if len(source) > 1 {
				citation.Title = source[1]
			}
			if err := emit(Event{Kind: EventCitation, Citation: citation}); err != nil {
				return err
			}
		}
	}
	return nil
}

// decodeInteractionMedia 解码媒体 content delta
// 优先读取 field 5 的 MIME 字符串（如 image/svg+xml），缺省时按 field 1 枚举与该类默认 MIME 回退
func decodeInteractionMedia(method string, value json.RawMessage, index int, raw json.RawMessage) (*Blob, error) {
	path := fmt.Sprintf("$delta[1][%d]", index)
	var fields [8]json.RawMessage
	media, err := splitArray(value, path, raw, fields[:0])
	if err != nil || len(media) < 2 {
		return nil, &ProtocolEvidenceError{Method: method, Path: path, Detail: "媒体 delta 无效", Raw: cloneRaw(raw)}
	}
	mimeType, _ := optionalStringField(media, 4, path, raw)
	if mimeType == "" {
		var code int64
		if !isJSONNull(media[0]) {
			if code, err = rawInt64(media[0], path+"[0]", raw); err != nil {
				return nil, withMethod(err, method)
			}
		}
		kind := interactionMediaMIME[index]
		var ok bool
		if mimeType, ok = kind.codes[code]; !ok {
			mimeType = kind.unlisted
		}
		if mimeType == "audio/l16" {
			// PCM 的采样率（Hz）与声道数写在 field 4 与 5
			for index, name := range []string{"rate", "channels"} {
				value, err := optionalIntField(media, index+3, path, raw)
				if err != nil {
					return nil, withMethod(err, method)
				}
				if value > 0 {
					mimeType += fmt.Sprintf("; %s=%d", name, value)
				}
			}
		}
	}
	b64Raw := bytes.TrimSpace(media[1])
	var src []byte
	if len(b64Raw) >= 2 && b64Raw[0] == '"' && b64Raw[len(b64Raw)-1] == '"' {
		inner := b64Raw[1 : len(b64Raw)-1]
		if base64simd.ScanJSONSafeASCIIBytes(inner) == len(inner) {
			src = inner
		}
	}
	if src == nil {
		encoded, err := rawString(media[1], path+"[1]", raw)
		if err != nil {
			return nil, withMethod(err, method)
		}
		src = []byte(encoded)
	}
	dst := make([]byte, base64simd.DecodedLen(len(src)))
	n, err := base64simd.Decode(dst, src)
	if err != nil {
		return nil, &ProtocolEvidenceError{Method: method, Path: path + "[1]", Detail: "媒体数据不是 Base64", Raw: cloneRaw(raw)}
	}
	return &Blob{MIME: mimeType, Data: dst[:n]}, nil
}
