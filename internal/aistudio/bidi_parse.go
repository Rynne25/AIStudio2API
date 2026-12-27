package aistudio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// BidiMode 区分 Gemini Live 与 Robotics Streaming 的独立会话配置
func ParseBidiServerPayload(raw json.RawMessage) ([]BidiEvent, error) {
	return parseWebChannelPayload(raw, func(message []json.RawMessage, messageRaw json.RawMessage, _ string) ([]BidiEvent, error) {
		return parseBidiServerMessage(message, messageRaw)
	})
}

// parseWebChannelPayload 解码 WebChannel 业务 payload 的状态帧与 noop、close、stop 标记，其余按外层数组逐条交给 decode
func parseWebChannelPayload(raw json.RawMessage, decode func(message []json.RawMessage, messageRaw json.RawMessage, path string) ([]BidiEvent, error)) ([]BidiEvent, error) {
	if event, matched, err := parseBidiStatusPayload(raw); matched {
		if err != nil {
			return nil, err
		}
		return []BidiEvent{event}, nil
	}
	messages, err := rawArray(raw, "$payload", raw)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	if len(messages) == 1 {
		if marker, markerErr := rawString(messages[0], "$payload[0]", raw); markerErr == nil {
			switch marker {
			case "noop":
				return nil, nil
			case "close":
				return []BidiEvent{{Kind: BidiEventClosed}}, nil
			case "stop":
				return []BidiEvent{{Kind: BidiEventError, Err: fmt.Errorf("bidi WebChannel server sent stop")}}, nil
			}
		}
	}
	events := make([]BidiEvent, 0, len(messages))
	for index, messageRaw := range messages {
		path := fmt.Sprintf("$payload[%d]", index)
		message, err := rawArray(messageRaw, path, raw)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		decoded, err := decode(message, messageRaw, path)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	return events, nil
}

// bidiStatusHTTP 是 WebChannel 状态帧中 google.rpc.Code 0 至 16 对应的 HTTP 状态
var bidiStatusHTTP = map[int64]int{
	0: http.StatusOK, 1: 499,
	2: http.StatusInternalServerError, 3: http.StatusBadRequest, 4: http.StatusGatewayTimeout, 5: http.StatusNotFound,
	6: http.StatusConflict, 7: http.StatusForbidden, 8: http.StatusTooManyRequests, 9: http.StatusBadRequest,
	10: http.StatusConflict, 11: http.StatusBadRequest, 12: http.StatusNotImplemented, 13: http.StatusInternalServerError,
	14: http.StatusServiceUnavailable, 15: http.StatusInternalServerError, 16: http.StatusUnauthorized,
}

func parseBidiStatusPayload(raw json.RawMessage) (BidiEvent, bool, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return BidiEvent{}, false, nil
	}
	smRaw, matched := root["__sm__"]
	if !matched {
		return BidiEvent{}, false, nil
	}
	var sm map[string]json.RawMessage
	if err := json.Unmarshal(smRaw, &sm); err != nil {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__", Detail: "期望对象", Raw: cloneRaw(raw),
		}
	}
	statusRaw, exists := sm["status"]
	if !exists {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status", Detail: "缺少状态", Raw: cloneRaw(raw),
		}
	}
	outer, err := rawArray(statusRaw, "$.__sm__.status", raw)
	if err != nil || len(outer) != 1 {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status", Detail: "状态 envelope 无效", Raw: cloneRaw(raw),
		}
	}
	middle, err := rawArray(outer[0], "$.__sm__.status[0]", raw)
	if err != nil || len(middle) != 1 {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status[0]", Detail: "状态 envelope 无效", Raw: cloneRaw(raw),
		}
	}
	status, err := rawArray(middle[0], "$.__sm__.status[0][0]", raw)
	if err != nil || len(status) < 2 {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status[0][0]", Detail: "状态字段不足", Raw: cloneRaw(raw),
		}
	}
	code, err := rawInt64(status[0], "$.__sm__.status[0][0][0]", raw)
	if err != nil {
		return BidiEvent{}, true, withBidiMethod(err)
	}
	_, err = rawString(status[1], "$.__sm__.status[0][0][1]", raw)
	if err != nil {
		return BidiEvent{}, true, withBidiMethod(err)
	}
	statusCode, known := bidiStatusHTTP[code]
	if !known {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status[0][0][0]",
			Detail: fmt.Sprintf("未识别的状态码 %d", code), Raw: cloneRaw(raw),
		}
	}
	if code == 0 {
		return BidiEvent{Kind: BidiEventClosed, Raw: cloneRaw(raw)}, true, nil
	}
	if code == 1 {
		return BidiEvent{Kind: BidiEventGoAway, TimeLeft: "0s", Raw: cloneRaw(raw)}, true, nil
	}
	return BidiEvent{
		Kind: BidiEventError,
		Err:  DecodeRPCError("BidiGenerateContent", statusCode, middle[0]),
		Raw:  cloneRaw(raw),
	}, true, nil
}

// parseBidiServerMessage 解码服务端消息数组，见 docs/protocol.md「Live 与 Robotics WebSocket」
// 槽位：1 setupComplete、2 serverContent、3 toolCall、4 toolCallCancellation、
// 5 usage、6 goAway、7 sessionResumption
func parseBidiServerMessage(message []json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	events := make([]BidiEvent, 0, 4)
	if setup := rawAt(message, 1); !isJSONNull(setup) {
		if _, err := rawArray(setup, "$message[1]", evidence); err != nil {
			return nil, withBidiMethod(err)
		}
		events = append(events, BidiEvent{Kind: BidiEventSetupComplete})
	}
	if serverContent := rawAt(message, 2); !isJSONNull(serverContent) {
		decoded, err := parseBidiServerContent(serverContent, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	if toolCall := rawAt(message, 3); !isJSONNull(toolCall) {
		decoded, err := parseBidiToolCalls(toolCall, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	if toolCancellation := rawAt(message, 4); !isJSONNull(toolCancellation) {
		event, err := parseBidiToolCallCancellation(toolCancellation, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if usage := rawAt(message, 5); !isJSONNull(usage) {
		events = append(events, BidiEvent{Kind: BidiEventUsage, Raw: cloneRaw(usage)})
	}
	if goAway := rawAt(message, 6); !isJSONNull(goAway) {
		event, err := parseBidiGoAway(goAway, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if resumption := rawAt(message, 7); !isJSONNull(resumption) {
		event, err := parseBidiSessionResumption(resumption, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if len(events) == 0 && len(message) > 0 {
		events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: cloneRaw(evidence)})
	}
	return events, nil
}

func parseBidiToolCalls(raw json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	values, err := rawArray(raw, "$message[3]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	callsRaw := rawAt(values, 1)
	if isJSONNull(callsRaw) {
		return nil, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[3][1]", Detail: "tool call 列表为空", Raw: cloneRaw(raw),
		}
	}
	calls, err := rawArray(callsRaw, "$message[3][1]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	if len(calls) == 0 {
		return nil, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[3][1]", Detail: "tool call 列表为空", Raw: cloneRaw(callsRaw),
		}
	}
	events := make([]BidiEvent, 0, len(calls))
	for index, callRaw := range calls {
		path := fmt.Sprintf("$message[3][1][%d]", index)
		call, err := decodeFunctionCall(callRaw, path, evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if strings.TrimSpace(call.ID) == "" {
			return nil, &ProtocolEvidenceError{
				Method: "BidiGenerateContent", Path: path + "[2]", Detail: "tool call 缺少调用 ID", Raw: cloneRaw(callRaw),
			}
		}
		events = append(events, BidiEvent{Kind: BidiEventToolCall, ToolCall: &call})
	}
	return events, nil
}

func parseBidiToolCallCancellation(raw json.RawMessage, evidence json.RawMessage) (BidiEvent, error) {
	values, err := rawArray(raw, "$message[4]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	idsRaw := rawAt(values, 0)
	if isJSONNull(idsRaw) {
		return BidiEvent{}, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[4][0]", Detail: "tool call cancellation 列表为空", Raw: cloneRaw(raw),
		}
	}
	encodedIDs, err := rawArray(idsRaw, "$message[4][0]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	if len(encodedIDs) == 0 {
		return BidiEvent{}, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[4][0]", Detail: "tool call cancellation 列表为空", Raw: cloneRaw(idsRaw),
		}
	}
	ids := make([]string, 0, len(encodedIDs))
	for index, encoded := range encodedIDs {
		id, err := rawString(encoded, fmt.Sprintf("$message[4][0][%d]", index), evidence)
		if err != nil {
			return BidiEvent{}, withBidiMethod(err)
		}
		if id == "" {
			return BidiEvent{}, &ProtocolEvidenceError{
				Method: "BidiGenerateContent", Path: fmt.Sprintf("$message[4][0][%d]", index),
				Detail: "tool call cancellation ID 为空", Raw: cloneRaw(encoded),
			}
		}
		ids = append(ids, id)
	}
	return BidiEvent{Kind: BidiEventToolCallCancellation, ToolCallIDs: ids}, nil
}

// parseBidiServerContent 解码 serverContent（message[2]）：0 modelTurn、1 turnComplete、
// 2 interrupted、3 grounding、4 generationComplete、5/6/10 input/output/interimTranscription
func parseBidiServerContent(raw json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	content, err := rawArray(raw, "$message[2]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	events := make([]BidiEvent, 0, 6)
	if modelContent := rawAt(content, 0); !isJSONNull(modelContent) {
		decoded, err := parseBidiContent(modelContent, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	if groundingRaw := rawAt(content, 3); !isJSONNull(groundingRaw) {
		grounding, err := decodeGroundingMetadata(groundingRaw, "$message[2][3]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if hasGroundingMetadata(grounding) {
			events = append(events, BidiEvent{Kind: BidiEventGrounding, Grounding: &grounding})
		}
	}
	for _, field := range []struct {
		index int
		kind  BidiEventKind
	}{
		{index: 5, kind: BidiEventInputTranscription},
		{index: 6, kind: BidiEventOutputTranscription},
		{index: 10, kind: BidiEventInterimInputTranscription},
	} {
		transcriptionRaw := rawAt(content, field.index)
		if isJSONNull(transcriptionRaw) {
			continue
		}
		transcription, err := parseBidiTranscription(transcriptionRaw, evidence)
		if err != nil {
			return nil, err
		}
		if transcription == (BidiTranscription{}) {
			continue
		}
		events = append(events, BidiEvent{
			Kind: field.kind, Text: transcription.Text, Transcription: &transcription,
		})
	}
	for _, field := range []struct {
		index int
		kind  BidiEventKind
	}{
		{index: 2, kind: BidiEventInterrupted},
		{index: 4, kind: BidiEventGenerationComplete},
		{index: 1, kind: BidiEventTurnComplete},
	} {
		valueRaw := rawAt(content, field.index)
		if isJSONNull(valueRaw) {
			continue
		}
		value, err := rawBool(valueRaw, fmt.Sprintf("$message[2][%d]", field.index), evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if value {
			events = append(events, BidiEvent{Kind: field.kind})
		}
	}
	if len(events) == 0 {
		events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: cloneRaw(raw)})
	}
	return events, nil
}

func parseBidiContent(raw json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	content, err := rawArray(raw, "$message[2][0]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	partsRaw := rawAt(content, 0)
	if isJSONNull(partsRaw) {
		return nil, nil
	}
	parts, err := rawArray(partsRaw, "$message[2][0][0]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	decoder := NewFrameDecoder()
	events := make([]BidiEvent, 0, len(parts))
	for index, partRaw := range parts {
		decoded, err := decoder.decodePart(nil, partRaw, fmt.Sprintf("$message[2][0][0][%d]", index), evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		for _, event := range decoded {
			switch event.Kind {
			case EventText:
				events = append(events, BidiEvent{Kind: BidiEventText, Text: event.Text})
			case EventReasoning:
				if event.InlineData == nil {
					events = append(events, BidiEvent{Kind: BidiEventThought, Text: event.Text})
					continue
				}
				encoded, marshalErr := json.Marshal(event)
				if marshalErr != nil {
					return nil, fmt.Errorf("编码 bidi provider event: %w", marshalErr)
				}
				events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: encoded})
			case EventMedia:
				events = append(events, BidiEvent{Kind: BidiEventMedia, Media: event.InlineData})
			case EventToolCall:
				events = append(events, BidiEvent{Kind: BidiEventToolCall, ToolCall: event.FunctionCall})
			default:
				encoded, marshalErr := json.Marshal(event)
				if marshalErr != nil {
					return nil, fmt.Errorf("编码 bidi provider event: %w", marshalErr)
				}
				events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: encoded})
			}
		}
	}
	return events, nil
}

func parseBidiTranscription(raw json.RawMessage, evidence json.RawMessage) (BidiTranscription, error) {
	values, err := rawArray(raw, "$transcription", evidence)
	if err != nil {
		return BidiTranscription{}, withBidiMethod(err)
	}
	transcription := BidiTranscription{}
	if transcription.Text, err = optionalStringField(values, 0, "$transcription", evidence); err != nil {
		return BidiTranscription{}, withBidiMethod(err)
	}
	if transcription.Finished, err = optionalField(values, 1, "$transcription", evidence, rawBool); err != nil {
		return BidiTranscription{}, withBidiMethod(err)
	}
	if transcription.DurationMS, err = optionalIntField(values, 2, "$transcription", evidence); err != nil {
		return BidiTranscription{}, withBidiMethod(err)
	}
	if transcription.LanguageCode, err = optionalStringField(values, 3, "$transcription", evidence); err != nil {
		return BidiTranscription{}, withBidiMethod(err)
	}
	return transcription, nil
}

func parseBidiGoAway(raw json.RawMessage, evidence json.RawMessage) (BidiEvent, error) {
	values, err := rawArray(raw, "$message[6]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	event := BidiEvent{Kind: BidiEventGoAway, Raw: cloneRaw(raw)}
	if timeLeftRaw := rawAt(values, 0); !isJSONNull(timeLeftRaw) {
		duration, err := decodeTranscriptDuration(timeLeftRaw, "$message[6][0]", evidence)
		if err != nil {
			return BidiEvent{}, withBidiMethod(err)
		}
		event.TimeLeft = formatBidiDuration(duration)
	}
	return event, nil
}

// formatBidiDuration 按 protobuf JSON 规则把 Duration 写成如 "30s"、"0.500s" 的字符串
func formatBidiDuration(duration TranscriptDuration) string {
	sign := ""
	seconds, nanos := duration.Seconds, duration.Nanos
	if seconds < 0 || nanos < 0 {
		sign = "-"
		if seconds < 0 {
			seconds = -seconds
		}
		if nanos < 0 {
			nanos = -nanos
		}
	}
	switch {
	case nanos == 0:
		return fmt.Sprintf("%s%ds", sign, seconds)
	case nanos%1_000_000 == 0:
		return fmt.Sprintf("%s%d.%03ds", sign, seconds, nanos/1_000_000)
	case nanos%1_000 == 0:
		return fmt.Sprintf("%s%d.%06ds", sign, seconds, nanos/1_000)
	}
	return fmt.Sprintf("%s%d.%09ds", sign, seconds, nanos)
}

func hasGroundingMetadata(metadata GroundingMetadata) bool {
	return metadata.SearchEntryPoint != nil || len(metadata.Chunks) > 0 || len(metadata.Supports) > 0 ||
		metadata.DynamicRetrievalScore != nil || len(metadata.WebSearchQueries) > 0 || len(metadata.ImageSearchQueries) > 0 ||
		metadata.MapsWidgetContextToken != "" || len(metadata.URLContext) > 0
}

func parseBidiSessionResumption(raw json.RawMessage, evidence json.RawMessage) (BidiEvent, error) {
	values, err := rawArray(raw, "$message[7]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	event := BidiEvent{Kind: BidiEventSessionResumption}
	if event.SessionToken, err = optionalStringField(values, 0, "$message[7]", evidence); err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	if event.Resumable, err = optionalField(values, 1, "$message[7]", evidence, rawBool); err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	return event, nil
}

func withBidiMethod(err error) error {
	return withMethod(err, "BidiGenerateContent")
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), raw...)
}

// DecodeBidiUsage 解码 Live 上行事件 BidiEventUsage.Raw，兼容 MakerSuite 数组与 Gemini JSON 对象两种格式
func DecodeBidiUsage(raw json.RawMessage) (Usage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Usage{}, false
	}
	if trimmed[0] == '[' {
		usage, ok, err := decodeUsage(trimmed, trimmed)
		return usage, ok && err == nil
	}
	if trimmed[0] != '{' {
		return Usage{}, false
	}
	var metadata struct {
		PromptTokenCount        int64  `json:"promptTokenCount"`
		CandidatesTokenCount    *int64 `json:"candidatesTokenCount"`
		TotalTokenCount         int64  `json:"totalTokenCount"`
		CachedContentTokenCount int64  `json:"cachedContentTokenCount"`
		ThoughtsTokenCount      int64  `json:"thoughtsTokenCount"`
		ToolUsePromptTokenCount int64  `json:"toolUsePromptTokenCount"`
		UsageDetails
	}
	if err := json.Unmarshal(trimmed, &metadata); err != nil {
		return Usage{}, false
	}
	if metadata.PromptTokenCount == 0 && metadata.TotalTokenCount == 0 {
		return Usage{}, false
	}
	usage := Usage{
		InputTokens: metadata.PromptTokenCount, CachedTokens: metadata.CachedContentTokenCount,
		ReasoningTokens: metadata.ThoughtsTokenCount, ToolTokens: metadata.ToolUsePromptTokenCount,
		TotalTokens: metadata.TotalTokenCount,
	}
	if metadata.CandidatesTokenCount != nil {
		usage.OutputTokens = *metadata.CandidatesTokenCount
	} else if usage.TotalTokens > 0 {
		usage.OutputTokens = max(0, usage.TotalTokens-usage.InputTokens-usage.ReasoningTokens-usage.ToolTokens)
	}
	if details := metadata.UsageDetails; details.present() {
		usage.Details = &details
	}
	return usage, true
}
