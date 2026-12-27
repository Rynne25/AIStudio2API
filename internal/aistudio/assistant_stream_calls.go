package aistudio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// AssistantStreamDecoder 按 docs/build.md「任务流」把写代码助手的步骤快照流解码为增量事件
// 单流独占，非并发安全
func (d *AssistantStreamDecoder) noteLine(s string) {
	if nl := strings.LastIndexByte(s, '\n'); nl >= 0 {
		d.lineCols = 0
		s = s[nl+1:]
	}
	for i := 0; i < len(s) && d.lineCols <= 3; i++ {
		if s[i] == ' ' {
			d.lineCols++
		} else {
			d.lineCols = 4
		}
	}
}

// closingFenceLine 判断不含末尾换行符的一行是否为至少 minTicks 个反引号且不带 info string 的合法闭合围栏
func closingFenceLine(line string, minTicks int) bool {
	spaces := 0
	for spaces < len(line) && spaces < 3 && line[spaces] == ' ' {
		spaces++
	}
	rest := line[spaces:]
	ticks := 0
	for ticks < len(rest) && rest[ticks] == '`' {
		ticks++
	}
	return ticks >= minTicks && strings.TrimSpace(rest[ticks:]) == ""
}

// text 处理正文增量；声明函数时扣下调用候选代码块并在闭合后解码，紧随其后仅隔空白的续写调用块一并解码
// 调用之后出现其他非空白正文或模型自写 function_results 时丢弃并立即截断
func (d *AssistantStreamDecoder) text(delta string) []Event {
	if len(d.Functions) == 0 {
		return []Event{{Kind: EventText, Text: delta}}
	}
	if d.stopped {
		return nil
	}
	if d.called {
		return d.postCallText(delta)
	}
	d.held += delta
	var events []Event
	emit := func(text string) {
		if text != "" {
			events = append(events, Event{Kind: EventText, Text: text})
		}
	}
	consume := func(n int) {
		text := d.held[:n]
		d.held = d.held[n:]
		emit(text)
		d.noteLine(text)
	}
	for !d.called {
		switch {
		case d.other:
			if d.lineCols > 3 {
				nl := strings.IndexByte(d.held, '\n')
				if nl < 0 {
					consume(len(d.held))
					return events
				}
				consume(nl + 1)
				continue
			}
			nl := strings.IndexByte(d.held, '\n')
			if nl < 0 {
				trimmed := strings.TrimLeft(d.held, " ")
				if len(d.held)-len(trimmed) > 3 || strings.Trim(trimmed, "` \t\r") != "" {
					consume(len(d.held))
				}
				return events
			}
			line := d.held[:nl]
			if closingFenceLine(line, d.otherFence) {
				consume(nl + 1)
				d.other = false
				d.otherFence = 0
				continue
			}
			consume(nl + 1)
		case d.block:
			opening := strings.IndexByte(d.held, '\n')
			end := strings.Index(d.held[opening:], "\n"+assistantFence)
			if end < 0 {
				return events
			}
			end += opening + 1 + len(assistantFence)
			block := d.held[:end]
			d.held = d.held[end:]
			d.block = false
			d.noteLine(block)
			events = append(events, d.callBlock(block)...)
		default:
			start := strings.Index(d.held, assistantFence)
			if start < 0 {
				keep := len(d.held) - len(strings.TrimRight(d.held, "`"))
				prefix := d.held[:len(d.held)-keep]
				if d.malformed && strings.TrimSpace(prefix) == "" {
					return events
				}
				emit(prefix)
				d.noteLine(prefix)
				d.held = d.held[len(d.held)-keep:]
				return events
			}
			prefix := d.held[:start]
			if !d.malformed || strings.TrimSpace(prefix) != "" {
				emit(prefix)
			}
			d.noteLine(prefix)
			d.held = d.held[start:]
			newline := strings.IndexByte(d.held, '\n')
			if newline < 0 {
				return events
			}
			ticks := 0
			for ticks < newline && d.held[ticks] == '`' {
				ticks++
			}
			info := strings.TrimSpace(d.held[ticks:newline])
			if ticks == len(assistantFence) && assistantCallFences[info] {
				d.block = true
				continue
			}
			if d.lineCols <= 3 && !strings.ContainsRune(d.held[ticks:newline], '`') {
				consume(newline + 1)
				d.other = true
				d.otherFence = ticks
				continue
			}
			consume(ticks)
		}
	}
	return append(events, d.postCallText("")...)
}

// isAssistantCallFencePrefix 判断 info 是否为除 function_results 之外的调用代码块语言标记前缀
func isAssistantCallFencePrefix(info string) bool {
	if info == "" {
		return true
	}
	for fence := range assistantCallFences {
		if fence != "function_results" && strings.HasPrefix(fence, info) {
			return true
		}
	}
	return false
}

// postCallText 在已经解码出函数调用后继续处理增量：允许紧随其后的连续调用代码块，遇到其他非空白正文或 function_results 时立即停止读取
func (d *AssistantStreamDecoder) postCallText(delta string) []Event {
	d.held += delta
	var events []Event
	for !d.stopped {
		if d.block {
			opening := strings.IndexByte(d.held, '\n')
			end := strings.Index(d.held[opening:], "\n"+assistantFence)
			if end < 0 {
				return events
			}
			end += opening + 1 + len(assistantFence)
			block := d.held[:end]
			d.held = d.held[end:]
			d.block = false
			info := strings.TrimSpace(block[len(assistantFence):opening])
			body := block[opening+1 : len(block)-len(assistantFence)]
			if calls, ok := assistantCalls(body, info == "function_calls", d.Functions); ok {
				events = append(events, calls...)
				continue
			}
			d.stopped = true
			d.held = ""
			return events
		}
		d.held = strings.TrimLeft(d.held, " \t\r\n")
		if d.held == "" {
			return events
		}
		if len(d.held) < len(assistantFence) {
			if strings.HasPrefix(assistantFence, d.held) {
				return events
			}
			d.stopped = true
			d.held = ""
			return events
		}
		if !strings.HasPrefix(d.held, assistantFence) {
			d.stopped = true
			d.held = ""
			return events
		}
		newline := strings.IndexByte(d.held, '\n')
		if newline < 0 {
			if !isAssistantCallFencePrefix(strings.TrimSpace(d.held[len(assistantFence):])) {
				d.stopped = true
				d.held = ""
			}
			return events
		}
		info := strings.TrimSpace(d.held[len(assistantFence):newline])
		if info == "function_results" || !assistantCallFences[info] {
			d.stopped = true
			d.held = ""
			return events
		}
		d.block = true
	}
	return events
}

// callBlock 解码单个调用候选代码块：合法调用转为函数调用，function_results 丢弃，
// 无法解码的 function_calls 记为 malformed_function_call，其余按正文输出
func (d *AssistantStreamDecoder) callBlock(block string) []Event {
	opening := strings.IndexByte(block, '\n')
	info := strings.TrimSpace(block[len(assistantFence):opening])
	body := block[opening+1 : len(block)-len(assistantFence)]
	if info == "function_results" {
		return nil
	}
	if calls, ok := assistantCalls(body, info == "function_calls", d.Functions); ok {
		d.called = true
		return calls
	}
	if info == "function_calls" {
		d.malformed = true
		return nil
	}
	return []Event{{Kind: EventText, Text: block}}
}

// assistantCalls 把代码块中首个 JSON 值解码为函数调用（先原样解析，失败后经 repairJSONStrings 修复再试）
// 接受调用数组或单个对象；anyName 为 false 时函数须已声明，非合法调用返回 false
func assistantCalls(body string, anyName bool, functions []string) ([]Event, bool) {
	var value json.RawMessage
	if json.NewDecoder(strings.NewReader(body)).Decode(&value) != nil && json.NewDecoder(strings.NewReader(repairJSONStrings(body))).Decode(&value) != nil {
		return nil, false
	}
	var calls []assistantCall
	if json.Unmarshal(value, &calls) != nil {
		var call assistantCall
		if json.Unmarshal(value, &call) != nil {
			return nil, false
		}
		calls = []assistantCall{call}
	}
	if len(calls) == 0 {
		return nil, false
	}
	events := make([]Event, 0, len(calls))
	for _, call := range calls {
		if call.Name == "" || !anyName && !slices.Contains(functions, call.Name) {
			return nil, false
		}
		arguments, ok := normalizeAssistantArguments(call.Arguments)
		if !ok {
			return nil, false
		}
		events = append(events, Event{Kind: EventToolCall, FunctionCall: &FunctionCall{ID: newUUIDv4(), Name: call.Name, Arguments: arguments}})
	}
	return events, true
}

// normalizeAssistantArguments 把函数调用参数规范为 JSON 对象：null 或空串转为 {}，JSON 字符串形式的对象解包，非对象返回 false
func normalizeAssistantArguments(raw json.RawMessage) (json.RawMessage, bool) {
	if isJSONNull(raw) {
		return json.RawMessage(`{}`), true
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), true
	}
	if trimmed[0] == '{' && json.Valid(trimmed) {
		return raw, true
	}
	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(trimmed, &text) != nil {
			return nil, false
		}
		inner := strings.TrimSpace(text)
		if inner == "" {
			return json.RawMessage(`{}`), true
		}
		if strings.HasPrefix(inner, "{") {
			if json.Valid([]byte(inner)) {
				return json.RawMessage(inner), true
			}
			if repaired := repairJSONStrings(inner); json.Valid([]byte(repaired)) {
				return json.RawMessage(repaired), true
			}
		}
	}
	return nil, false
}

// repairJSONStrings 修复模型写出 JSON 字符串中的非法转义与原始控制字符，并移除 } 或 ] 前的尾随逗号
// 非法转义（如 \x27、非 4 位十六进制的 \u 路径）改为字面反斜杠，控制字符转为 \u00xx
func repairJSONStrings(body string) string {
	var repaired strings.Builder
	quoted := false
	for index := 0; index < len(body); index++ {
		char := body[index]
		switch {
		case quoted && char == '\\' && validJSONEscape(body[index+1:]):
			repaired.WriteString(body[index : index+2])
			index++
		case quoted && char == '\\':
			repaired.WriteString(`\\`)
		case quoted && char < 0x20:
			fmt.Fprintf(&repaired, `\u%04x`, char)
		case !quoted && char == ',' && nextNonSpaceCloses(body[index+1:]):
			continue
		default:
			if char == '"' {
				quoted = !quoted
			}
			repaired.WriteByte(char)
		}
	}
	return repaired.String()
}

// nextNonSpaceCloses 表示 rest 在跳过空白后紧跟 } 或 ]
func nextNonSpaceCloses(rest string) bool {
	for index := 0; index < len(rest); index++ {
		switch rest[index] {
		case ' ', '\t', '\n', '\r':
			continue
		case '}', ']':
			return true
		default:
			return false
		}
	}
	return false
}

// validJSONEscape 表示反斜杠之后的 rest 以 JSON 合法转义开头，\u 之后须为 4 位十六进制
func validJSONEscape(rest string) bool {
	if strings.HasPrefix(rest, "u") {
		return len(rest) >= 5 && strings.Trim(rest[1:5], "0123456789abcdefABCDEF") == ""
	}
	return rest != "" && strings.IndexByte(`"\/bfnrt`, rest[0]) >= 0
}

// decodeQuestion 解码 ask_question 工具动作 field 22 [标题, null, 说明, [[参数名, 值]...]]
// 尚未输出函数调用时把问题与选项输出为正文；用于交回函数调用的固定提问不输出
