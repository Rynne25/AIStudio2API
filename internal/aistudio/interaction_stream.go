package aistudio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

type interactionStepState struct {
	kind     string
	toolType string
	callID   string
	funcName string
	argsMap  map[string]any
	argsJSON strings.Builder
	codeLang string
	codeText strings.Builder
	queries  []string
	emitted  bool
	// textStart 是步骤第一段文字在全部正文中的起始字节位置，texted 为真时有效
	textStart int
	texted    bool
}

// interactionStreamDecoder 维护 Interaction 流式解码的步骤与签名状态
type interactionStreamDecoder struct {
	method           string
	steps            map[int64]*interactionStepState
	callSteps        map[string]*interactionStepState
	pendingSignature string
	// textLength 是已发出正文的字节数
	textLength int
}

// flushSignature 把暂存的思考签名作为独立 EventThoughtSignature 发出
func (d *interactionStreamDecoder) flushSignature(emit func(Event) error) error {
	if d.pendingSignature == "" {
		return nil
	}
	sig := d.pendingSignature
	d.pendingSignature = ""
	return emit(Event{Kind: EventThoughtSignature, ThoughtSignature: sig})
}

// step 返回指定索引的步骤状态，不存在时按默认空步骤初始化
func (d *interactionStreamDecoder) step(index int64) *interactionStepState {
	step, ok := d.steps[index]
	if !ok {
		step = &interactionStepState{}
		d.steps[index] = step
	}
	return step
}

// DecodeInteractionStream 按网络顺序解码 CreateInteractionStream 或 GetInteractionStream 的事件与流尾状态
// 事件结构与终态映射依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func DecodeInteractionStream(method string, source io.Reader, emit func(Event) error) error {
	reader := &streamReadRecorder{source: source}
	decoder := json.NewDecoder(newSparseJSONReader(reader))
	decoder.UseNumber()
	state := &interactionStreamDecoder{
		method:    method,
		steps:     make(map[int64]*interactionStepState),
		callSteps: make(map[string]*interactionStepState),
	}
	index := 0
	fail := func(path string, detail string) error {
		return reader.failure(method, index, &ProtocolEvidenceError{Method: method, Path: path, Detail: detail})
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return fail("$", "根值不是数组")
	}
	if !decoder.More() {
		return fail("$", "根数组缺少事件列表")
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return fail("$[0]", "事件列表不是数组")
	}
	finished := false
	for ; decoder.More(); index++ {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return fail(fmt.Sprintf("$[0][%d]", index), err.Error())
		}
		done, err := state.decodeEvent(raw, emit)
		if err != nil {
			return err
		}
		finished = finished || done
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return fail("$[0]", "事件列表没有正常结束")
	}
	trailing := make([]json.RawMessage, 0, 3)
	for decoder.More() {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return fail("$", err.Error())
		}
		trailing = append(trailing, raw)
	}
	if len(trailing) > 0 {
		if err := trailerError(method, trailing[0]); err != nil {
			return interactionContentPolicyError(err)
		}
	}
	if !finished {
		return &ProtocolEvidenceError{Method: method, Path: "$", Detail: "流结束前没有最终 interaction"}
	}
	return nil
}

// interactionContentPolicyError 将流尾以 INVALID_ARGUMENT 返回的内容策略拦截转为 ContentPolicyError
// 上层协议将该错误映射为 5xx，由客户端按策略重试
func interactionContentPolicyError(err error) error {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.StatusCode != http.StatusBadRequest {
		return err
	}
	lower := strings.ToLower(rpcErr.Message)
	if !strings.Contains(lower, "blocked due to") {
		return err
	}
	reason := "image_prohibited_content"
	switch {
	case strings.Contains(lower, "recitation") || strings.Contains(lower, "copyright"):
		reason = "image_recitation"
	case strings.Contains(lower, "safety"):
		reason = "image_safety"
	}
	return &ContentPolicyError{Reason: reason, Message: rpcErr.Message}
}

// decodeEvent 解码单个流事件（step_start、content_delta、step_end 与最终 interaction），返回是否为最终 interaction
func (d *interactionStreamDecoder) decodeEvent(raw json.RawMessage, emit func(Event) error) (bool, error) {
	event, err := rawArray(raw, "$event", raw)
	if err != nil {
		return false, withMethod(err, d.method)
	}
	if start := rawAt(event, 9); !isJSONNull(start) {
		if err := d.decodeStepStart(start, raw, emit); err != nil {
			return false, err
		}
	}
	if delta := rawAt(event, 10); !isJSONNull(delta) {
		if err := d.decodeDelta(delta, raw, emit); err != nil {
			return false, err
		}
	}
	if end := rawAt(event, 11); !isJSONNull(end) {
		if err := d.decodeStepEnd(end, raw, emit); err != nil {
			return false, err
		}
	}
	final := rawAt(event, 19)
	if isJSONNull(final) {
		final = rawAt(event, 1)
	}
	if isJSONNull(final) {
		return false, nil
	}
	wrapper, err := rawArray(final, "$event[19]", raw)
	if err != nil || len(wrapper) == 0 {
		return false, &ProtocolEvidenceError{Method: d.method, Path: "$event[19]", Detail: "最终 interaction 为空", Raw: cloneRaw(raw)}
	}
	interaction, err := rawArray(wrapper[0], "$event[19][0]", raw)
	if err != nil {
		return false, withMethod(err, d.method)
	}
	status, err := optionalIntField(interaction, 1, "$event[19][0]", raw)
	if err != nil {
		return false, withMethod(err, d.method)
	}
	finishReason := "stop"
	switch status {
	case 2, 3:
	case 6:
		// 状态 6（Incomplete）对应输出上限截断，统一映射为规范终态 max_tokens
		finishReason = "max_tokens"
	case 4:
		message := decodeInteractionErrors(rawAt(interaction, 27))
		if message == "" {
			message = "interaction failed"
		}
		return false, &interactionTerminalError{err: &RPCError{Method: d.method, StatusCode: http.StatusBadGateway, Message: message}}
	case 5:
		return false, &interactionTerminalError{err: &RPCError{Method: d.method, StatusCode: http.StatusBadGateway, Message: "interaction cancelled"}}
	default:
		return false, &ProtocolEvidenceError{Method: d.method, Path: "$event[19][0][1]", Detail: fmt.Sprintf("未识别的最终状态 %d", status), Raw: cloneRaw(raw)}
	}
	if err := d.flushSignature(emit); err != nil {
		return false, err
	}
	if usage := rawAt(interaction, 12); !isJSONNull(usage) {
		decoded, err := decodeInteractionUsage(d.method, usage, raw)
		if err != nil {
			return false, err
		}
		if err := emit(Event{Kind: EventUsage, Usage: decoded}); err != nil {
			return false, err
		}
	}
	environmentID := ""
	if value := rawAt(interaction, 24); !isJSONNull(value) {
		if environmentID, err = rawString(value, "$event[19][0][24]", raw); err != nil {
			return false, withMethod(err, d.method)
		}
	}
	return true, emit(Event{Kind: EventFinish, FinishReason: finishReason, EnvironmentID: environmentID})
}

// decodeInteractionErrors 提取 interaction field 28（idx 27）中的错误码与消息
func decodeInteractionErrors(raw json.RawMessage) string {
	if isJSONNull(raw) {
		return ""
	}
	items, err := rawArray(raw, "$errors", raw)
	if err != nil {
		return ""
	}
	var messages []string
	for _, item := range items {
		fields, err := rawArray(item, "$errors[]", raw)
		if err != nil {
			continue
		}
		code, _ := optionalStringField(fields, 0, "$errors[]", raw)
		msg, _ := optionalStringField(fields, 1, "$errors[]", raw)
		switch {
		case msg != "" && code != "":
			messages = append(messages, code+": "+msg)
		case msg != "":
			messages = append(messages, msg)
		case code != "":
			messages = append(messages, code)
		}
	}
	return strings.Join(messages, "; ")
}

// decodeStepStart 解码 event field 10（idx 9）步骤开始事件，记录步骤类型与工具初始信息
func (d *interactionStreamDecoder) decodeStepStart(raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$step_start", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	stepIndex, err := optionalIntField(fields, 0, "$step_start", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	stepMsg := rawAt(fields, 1)
	if isJSONNull(stepMsg) {
		return nil
	}
	stepWire, err := rawArray(stepMsg, "$step_start[1]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state := &interactionStepState{}
	d.steps[stepIndex] = state
	switch {
	case !isJSONNull(rawAt(stepWire, 0)):
		state.kind = "user_input"
	case !isJSONNull(rawAt(stepWire, 1)):
		state.kind = "model_output"
	case !isJSONNull(rawAt(stepWire, 2)):
		state.kind = "thought"
	case !isJSONNull(rawAt(stepWire, 3)):
		state.kind = "tool_call"
		if err := d.decodeToolCallStep(state, rawAt(stepWire, 3), evidence); err != nil {
			return err
		}
		if state.callID != "" {
			d.callSteps[state.callID] = state
		}
	case !isJSONNull(rawAt(stepWire, 4)):
		state.kind = "tool_result"
		if err := d.decodeToolResultStep(state, rawAt(stepWire, 4), evidence, emit); err != nil {
			return err
		}
	}
	return nil
}

// decodeToolCallStep 解析 step_start 中 step field 4（idx 3）的工具调用元信息与初始参数
func (d *interactionStreamDecoder) decodeToolCallStep(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage) error {
	call, err := rawArray(raw, "$tool_call", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state.callID, err = optionalStringField(call, 0, "$tool_call", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	switch {
	case !isJSONNull(rawAt(call, 2)):
		// field 3：函数调用 [name, Struct(args)]
		state.toolType = "function"
		fn, err := rawArray(call[2], "$tool_call[2]", evidence)
		if err != nil {
			return withMethod(err, d.method)
		}
		state.funcName, err = optionalStringField(fn, 0, "$tool_call[2]", evidence)
		if err != nil {
			return withMethod(err, d.method)
		}
		if argsRaw := rawAt(fn, 1); !isJSONNull(argsRaw) {
			if decoded, err := decodeWireStructObject(argsRaw, "$tool_call[2][1]", evidence); err == nil {
				state.argsMap = decoded
			}
		}
	case !isJSONNull(rawAt(call, 3)):
		// field 4：代码执行 [[lang, code]]
		state.toolType = "code_execution"
		wrapper, err := rawArray(call[3], "$tool_call[3]", evidence)
		if err == nil && !isJSONNull(rawAt(wrapper, 0)) {
			if inner, err := rawArray(wrapper[0], "$tool_call[3][0]", evidence); err == nil {
				langCode, _ := optionalIntField(inner, 0, "$tool_call[3][0]", evidence)
				state.codeLang = interactionCodeLanguage(langCode)
				if code, _ := optionalStringField(inner, 1, "$tool_call[3][0]", evidence); code != "" {
					state.codeText.WriteString(code)
				}
			}
		}
	case !isJSONNull(rawAt(call, 4)):
		state.toolType = "url_context"
	case !isJSONNull(rawAt(call, 5)):
		// field 6：MCP 工具调用 [name, Struct(args)]
		state.toolType = "mcp"
		if mcp, err := rawArray(call[5], "$tool_call[5]", evidence); err == nil {
			state.funcName, _ = optionalStringField(mcp, 0, "$tool_call[5]", evidence)
			if argsRaw := rawAt(mcp, 1); !isJSONNull(argsRaw) {
				if decoded, err := decodeWireStructObject(argsRaw, "$tool_call[5][1]", evidence); err == nil {
					state.argsMap = decoded
				}
			}
		}
	case !isJSONNull(rawAt(call, 6)):
		// field 7：Google 搜索 [[queries], searchType(2=image)]
		state.toolType = "google_search"
		if wrapper, err := rawArray(call[6], "$tool_call[6]", evidence); err == nil {
			if searchType, _ := optionalIntField(wrapper, 1, "$tool_call[6]", evidence); searchType == 2 {
				state.toolType = "image_search"
			}
			if !isJSONNull(rawAt(wrapper, 0)) {
				if inner, err := rawArray(wrapper[0], "$tool_call[6][0]", evidence); err == nil {
					if queries, err := stringSliceField(inner, 0, "$tool_call[6][0]", evidence); err == nil {
						state.queries = append(state.queries, queries...)
					}
				}
			}
		}
	case !isJSONNull(rawAt(call, 7)):
		state.toolType = "file_search"
	case !isJSONNull(rawAt(call, 8)):
		state.toolType = "google_maps"
	}
	return nil
}

// decodeToolResultStep 解析 step_start 中 step field 5（idx 4）的工具结果
func (d *interactionStreamDecoder) decodeToolResultStep(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	result, err := rawArray(raw, "$tool_result", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state.callID, err = optionalStringField(result, 0, "$tool_result", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	if linked := d.callSteps[state.callID]; linked != nil {
		state.toolType = linked.toolType
		state.funcName = linked.funcName
	}
	switch {
	case !isJSONNull(rawAt(result, 3)):
		// field 4：代码执行结果 [output, isError]，流式步骤开始时为空数组，结果在其后的增量中
		if fields, err := rawArray(result[3], "$tool_result[3]", evidence); err == nil && len(fields) == 0 {
			return nil
		}
		return d.emitCodeExecutionResult(state.callID, result[3], evidence, emit)
	case !isJSONNull(rawAt(result, 4)):
		// field 5：URL 上下文结果 [[[url, status]...], isError]
		if fields, err := rawArray(result[4], "$tool_result[4]", evidence); err == nil {
			return d.emitURLContextResult(state.callID, rawAt(fields, 0), evidence, emit)
		}
	case !isJSONNull(rawAt(result, 5)):
		// field 6：Google 搜索结果 [[[..., search_suggestions(idx 4)]...], isError]
		if fields, err := rawArray(result[5], "$tool_result[5]", evidence); err == nil {
			return d.emitSearchResult(state.callID, interactionSearchToolType(state.toolType), rawAt(fields, 0), 4, evidence, emit)
		}
	case !isJSONNull(rawAt(result, 6)):
		// field 7：MCP 结果 [name, nil, struct(idx 2), str(idx 3)]
		if fields, err := rawArray(result[6], "$tool_result[6]", evidence); err == nil {
			name, _ := optionalStringField(fields, 0, "$tool_result[6]", evidence)
			data := decodeToolPayload(rawAt(fields, 2), rawAt(fields, 3), evidence)
			return emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: name, Data: data}})
		}
	}
	return nil
}

// decodeStepEnd 处理 event field 12（idx 11）步骤结束，提交缓冲的函数或服务端工具调用
func (d *interactionStreamDecoder) decodeStepEnd(raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$step_end", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	stepIndex, err := optionalIntField(fields, 0, "$step_end", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state, ok := d.steps[stepIndex]
	if !ok || state.emitted || state.kind != "tool_call" {
		return nil
	}
	state.emitted = true
	switch state.toolType {
	case "function":
		args := json.RawMessage(`{}`)
		if rawArgs := strings.TrimSpace(state.argsJSON.String()); rawArgs != "" && json.Valid([]byte(rawArgs)) {
			args = json.RawMessage(rawArgs)
		} else if len(state.argsMap) > 0 {
			if encoded, err := json.Marshal(state.argsMap); err == nil {
				args = encoded
			}
		}
		sig := d.pendingSignature
		d.pendingSignature = ""
		call := &FunctionCall{ID: state.callID, Name: state.funcName, Arguments: args, ThoughtSignature: sig}
		return emit(Event{Kind: EventToolCall, FunctionCall: call, ThoughtSignature: sig})
	case "code_execution":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		lang := state.codeLang
		if lang == "" {
			lang = "PYTHON"
		}
		return emit(Event{Kind: EventExecutableCode, ExecutableCode: &ExecutableCode{ID: state.callID, Language: lang, Code: state.codeText.String()}})
	case "google_search", "image_search":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{"queries": state.queries})
		toolType := interactionSearchToolType(state.toolType)
		if err := emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: toolType, Data: payload}}); err != nil {
			return err
		}
		if len(state.queries) > 0 {
			grounding := &GroundingMetadata{}
			if state.toolType == "image_search" {
				grounding.ImageSearchQueries = slices.Clone(state.queries)
			} else {
				grounding.WebSearchQueries = slices.Clone(state.queries)
			}
			return emit(Event{Kind: EventGrounding, Grounding: grounding})
		}
	case "url_context":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		return emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "URL_CONTEXT"}})
	case "google_maps":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{"queries": state.queries})
		if err := emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "GOOGLE_MAPS", Data: payload}}); err != nil {
			return err
		}
		return emit(Event{Kind: EventGrounding, Grounding: &GroundingMetadata{WebSearchQueries: slices.Clone(state.queries)}})
	case "file_search":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		return emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "FILE_SEARCH"}})
	case "mcp":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		var data json.RawMessage
		if len(state.argsMap) > 0 {
			data, _ = json.Marshal(state.argsMap)
		}
		return emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: state.funcName, Data: data}})
	}
	return nil
}

// decodeDelta 解码 event field 11（idx 10）的 content delta
// field 1 文本、2-5 媒体、6 思考摘要、7 思考签名、10 引用、11-14 工具增量
func (d *interactionStreamDecoder) decodeDelta(raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	delta, err := rawArray(raw, "$delta", evidence)
	if err != nil || len(delta) < 2 {
		return &ProtocolEvidenceError{Method: d.method, Path: "$delta", Detail: "content delta 字段不足", Raw: cloneRaw(raw)}
	}
	stepIndex, err := optionalIntField(delta, 0, "$delta", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state := d.step(stepIndex)
	content, err := rawArray(delta[1], "$delta[1]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	for index, value := range content {
		if isJSONNull(value) {
			continue
		}
		switch index {
		case 0:
			text, err := rawArray(value, "$delta[1][0]", evidence)
			if err != nil || len(text) == 0 {
				return &ProtocolEvidenceError{Method: d.method, Path: "$delta[1][0]", Detail: "文本 delta 无效", Raw: cloneRaw(raw)}
			}
			decoded, err := rawString(text[0], "$delta[1][0][0]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			if state.kind == "thought" {
				if err := emit(Event{Kind: EventReasoning, Text: decoded, Thought: true}); err != nil {
					return err
				}
			} else {
				if err := d.flushSignature(emit); err != nil {
					return err
				}
				if !state.texted {
					state.texted, state.textStart = true, d.textLength
				}
				d.textLength += len(decoded)
				if err := emit(Event{Kind: EventText, Text: decoded}); err != nil {
					return err
				}
			}
		case 1, 2, 3, 4:
			if err := d.flushSignature(emit); err != nil {
				return err
			}
			media, err := decodeInteractionMedia(d.method, value, index, evidence)
			if err != nil {
				return err
			}
			mediaStep := int64(0)
			if stepIndex >= 0 {
				mediaStep = stepIndex + 1
			}
			if err := emit(Event{Kind: EventMedia, InlineData: media, MediaStep: mediaStep}); err != nil {
				return err
			}
		case 5:
			text := strings.Join(interactionStrings(value), "")
			if text != "" {
				if err := emit(Event{Kind: EventReasoning, Text: text, Thought: true}); err != nil {
					return err
				}
			}
		case 6:
			// field 7 为思考签名 ["<base64>"]，暂存以便紧随的函数调用附带或在下个非函数事件前发出
			sig := ""
			if items, err := rawArray(value, "$delta[1][6]", evidence); err == nil && len(items) > 0 && !isJSONNull(items[0]) {
				sig, _ = rawString(items[0], "$delta[1][6][0]", evidence)
			}
			if sig != "" {
				if err := d.flushSignature(emit); err != nil {
					return err
				}
				d.pendingSignature = sig
			}
		case 9:
			if err := decodeInteractionAnnotations(d.method, value, state.textStart, evidence, emit); err != nil {
				return err
			}
		case 10:
			// field 11：函数调用参数 JSON 字符串增量，field 2（idx 1）为片段
			fields, err := rawArray(value, "$delta[1][10]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			if fragment, err := optionalStringField(fields, 1, "$delta[1][10]", evidence); err != nil {
				return withMethod(err, d.method)
			} else if fragment != "" {
				state.argsJSON.WriteString(fragment)
			}
		case 11:
			// field 12：服务端工具调用增量（oneof field 2..8）
			if err := d.decodeServerToolCallDelta(state, value, evidence); err != nil {
				return err
			}
		case 12:
			// field 13：服务端工具结果增量（oneof field 2..8）
			if err := d.decodeServerToolResultDelta(state, value, evidence, emit); err != nil {
				return err
			}
		case 13:
			// field 14：通用工具结果增量 [name(0), isError(1), ..., str(4), struct(5)]
			if err := d.decodeGenericToolResultDelta(state, value, evidence, emit); err != nil {
				return err
			}
		default:
			return &ProtocolEvidenceError{Method: d.method, Path: fmt.Sprintf("$delta[1][%d]", index), Detail: "未识别的 content delta 字段", Raw: cloneRaw(raw)}
		}
	}
	return nil
}

// decodeServerToolCallDelta 解码 content delta field 12（idx 11）的服务端工具调用增量
func (d *interactionStreamDecoder) decodeServerToolCallDelta(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage) error {
	fields, err := rawArray(raw, "$delta[1][11]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	switch {
	case !isJSONNull(rawAt(fields, 1)):
		// field 2：[[lang(0), code(1)]]
		state.toolType = "code_execution"
		if ox, err := rawArray(fields[1], "$delta[1][11][1]", evidence); err == nil && !isJSONNull(rawAt(ox, 0)) {
			if ia, err := rawArray(ox[0], "$delta[1][11][1][0]", evidence); err == nil {
				if langCode, err := optionalIntField(ia, 0, "$delta[1][11][1][0]", evidence); err == nil && langCode != 0 {
					state.codeLang = interactionCodeLanguage(langCode)
				}
				if fragment, err := optionalStringField(ia, 1, "$delta[1][11][1][0]", evidence); err == nil && fragment != "" {
					state.codeText.WriteString(fragment)
				}
			}
		}
	case !isJSONNull(rawAt(fields, 2)):
		state.toolType = "url_context"
	case !isJSONNull(rawAt(fields, 3)):
		// field 4：[[queries(0)], searchType(2=image)]
		if state.toolType == "" {
			state.toolType = "google_search"
		}
		if rx, err := rawArray(fields[3], "$delta[1][11][3]", evidence); err == nil {
			if searchType, _ := optionalIntField(rx, 1, "$delta[1][11][3]", evidence); searchType == 2 {
				state.toolType = "image_search"
			}
			state.addQueries(rawAt(rx, 0), "$delta[1][11][3][0]", evidence)
		}
	case !isJSONNull(rawAt(fields, 4)):
		// field 5：[工具名(0), 服务器名(1), nil, Struct(args)(3)]
		state.toolType = "mcp"
		if mcp, err := rawArray(fields[4], "$delta[1][11][4]", evidence); err == nil {
			if name, _ := optionalStringField(mcp, 0, "$delta[1][11][4]", evidence); name != "" {
				state.funcName = name
			}
			if arguments := rawAt(mcp, 3); !isJSONNull(arguments) {
				if decoded, err := decodeWireStructObject(arguments, "$delta[1][11][4][3]", evidence); err == nil {
					state.argsMap = decoded
				}
			}
		}
	case !isJSONNull(rawAt(fields, 5)):
		state.toolType = "file_search"
	case !isJSONNull(rawAt(fields, 6)):
		// field 7：[[queries(0)]]
		state.toolType = "google_maps"
		if maps, err := rawArray(fields[6], "$delta[1][11][6]", evidence); err == nil {
			state.addQueries(rawAt(maps, 0), "$delta[1][11][6][0]", evidence)
		}
	}
	return nil
}

// addQueries 追加搜索或地图调用参数 [queries] 中未记录的检索词
func (s *interactionStepState) addQueries(raw json.RawMessage, path string, evidence json.RawMessage) {
	if isJSONNull(raw) {
		return
	}
	arguments, err := rawArray(raw, path, evidence)
	if err != nil {
		return
	}
	queries, _ := stringSliceField(arguments, 0, path, evidence)
	for _, query := range queries {
		if !slices.Contains(s.queries, query) {
			s.queries = append(s.queries, query)
		}
	}
}

// decodeServerToolResultDelta 解码 content delta field 13（idx 12）的服务端工具结果增量
func (d *interactionStreamDecoder) decodeServerToolResultDelta(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$delta[1][12]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	switch {
	case !isJSONNull(rawAt(fields, 1)):
		// field 2：代码执行结果 [output(0), isError(1)]
		return d.emitCodeExecutionResult(state.callID, fields[1], evidence, emit)
	case !isJSONNull(rawAt(fields, 2)):
		// field 3：URL 上下文结果 [nil, items(1), isError(2)]
		if j1a, err := rawArray(fields[2], "$delta[1][12][2]", evidence); err == nil {
			return d.emitURLContextResult(state.callID, rawAt(j1a, 1), evidence, emit)
		}
	case !isJSONNull(rawAt(fields, 3)):
		// field 4：Google 搜索结果 [nil, items(1), isError(2)]，search_suggestions 在 idx 3
		if h1a, err := rawArray(fields[3], "$delta[1][12][3]", evidence); err == nil {
			return d.emitSearchResult(state.callID, interactionSearchToolType(state.toolType), rawAt(h1a, 1), 3, evidence, emit)
		}
	case !isJSONNull(rawAt(fields, 4)):
		// field 5：MCP 工具结果 [工具名(0), 服务器名(1), nil, nil, str(4), struct(5)]
		if i1a, err := rawArray(fields[4], "$delta[1][12][4]", evidence); err == nil {
			name, _ := optionalStringField(i1a, 0, "$delta[1][12][4]", evidence)
			data := decodeToolPayload(rawAt(i1a, 5), rawAt(i1a, 4), evidence)
			return emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: name, Data: data}})
		}
	case !isJSONNull(rawAt(fields, 6)):
		// field 7：Google 地图结果 [items(0)]，每项为 [places, 地图小组件 token]
		if maps, err := rawArray(fields[6], "$delta[1][12][6]", evidence); err == nil {
			return d.emitMapsResult(state.callID, rawAt(maps, 0), evidence, emit)
		}
	}
	return nil
}

// emitMapsResult 把地图检索结果发为 EventServerToolResponse，含小组件 token 时附发 EventGrounding
