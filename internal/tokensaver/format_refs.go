package tokensaver

import "strings"

func collectFormatToolRefs(doc map[string]any, format string) []toolTextRef {
	switch format {
	case FormatResponses:
		return collectResponsesToolRefs(doc)
	case FormatAnthropic:
		return collectAnthropicToolRefs(doc)
	case FormatOpenAI:
		return collectOpenAIToolRefs(doc)
	default:
		return nil
	}
}

func collectOpenAIToolRefs(doc map[string]any) []toolTextRef {
	msgs, ok := doc["messages"].([]any)
	if !ok {
		return nil
	}
	var refs []toolTextRef
	for i, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok || msg["role"] != "tool" || isErrorResponseMap(msg) {
			continue
		}
		callID, _ := msg["tool_call_id"].(string)
		if _, ok := msg["content"].(string); ok {
			refs = append(refs, toolTextRef{turnIdx: i, callID: callID, container: msg, key: "content"})
		} else if blocks, ok := msg["content"].([]any); ok {
			appendTextBlockRefs(&refs, i, callID, blocks)
		}
	}
	return refs
}

func collectResponsesToolRefs(doc map[string]any) []toolTextRef {
	items, ok := doc["input"].([]any)
	if !ok {
		return nil
	}
	var refs []toolTextRef
	for i, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "function_call_output" || isErrorResponseMap(item) {
			continue
		}
		callID, _ := item["call_id"].(string)
		if _, ok := item["output"].(string); ok {
			refs = append(refs, toolTextRef{turnIdx: i, callID: callID, container: item, key: "output"})
		} else if blocks, ok := item["output"].([]any); ok {
			appendTextBlockRefs(&refs, i, callID, blocks)
		}
	}
	return refs
}

func collectAnthropicToolRefs(doc map[string]any) []toolTextRef {
	msgs, ok := doc["messages"].([]any)
	if !ok {
		return nil
	}
	var refs []toolTextRef
	for i, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for j, rawBlock := range blocks {
			block, ok := rawBlock.(map[string]any)
			if !ok || block["type"] != "tool_result" || isErrorResponseMap(block) {
				continue
			}
			callID, _ := block["tool_use_id"].(string)
			if _, ok := block["content"].(string); ok {
				refs = append(refs, toolTextRef{turnIdx: i, partIdx: j, callID: callID, container: block, key: "content"})
			} else if inner, ok := block["content"].([]any); ok {
				appendTextBlockRefs(&refs, i, callID, inner)
			}
		}
	}
	return refs
}

func appendTextBlockRefs(refs *[]toolTextRef, turnIdx int, callID string, blocks []any) {
	for idx, raw := range blocks {
		part, ok := raw.(map[string]any)
		if !ok || part == nil {
			continue
		}
		tp, _ := part["type"].(string)
		if tp != "text" && tp != "input_text" && tp != "output_text" {
			continue
		}
		if _, ok := part["text"].(string); ok {
			*refs = append(*refs, toolTextRef{turnIdx: turnIdx, partIdx: idx, callID: callID, container: part, key: "text"})
		}
	}
}

func appendFormatSystemText(doc map[string]any, format, text string) bool {
	if text == "" {
		return false
	}
	switch format {
	case FormatResponses:
		existing, _ := doc["instructions"].(string)
		if strings.Contains(existing, text) {
			return false
		}
		if existing == "" {
			doc["instructions"] = text
		} else {
			doc["instructions"] = existing + "\n" + text
		}
		return true
	case FormatAnthropic:
		return appendAnthropicSystemText(doc, text)
	case FormatOpenAI:
		return appendOpenAISystemText(doc, text)
	default:
		return false
	}
}

func appendAnthropicSystemText(doc map[string]any, text string) bool {
	switch sys := doc["system"].(type) {
	case string:
		if strings.Contains(sys, text) {
			return false
		}
		if sys == "" {
			doc["system"] = text
		} else {
			doc["system"] = sys + "\n" + text
		}
		return true
	case []any:
		for _, raw := range sys {
			if m, ok := raw.(map[string]any); ok && m["text"] == text {
				return false
			}
		}
		doc["system"] = append(sys, map[string]any{"type": "text", "text": text})
		return true
	default:
		doc["system"] = text
		return true
	}
}

func appendOpenAISystemText(doc map[string]any, text string) bool {
	msgs, ok := doc["messages"].([]any)
	if !ok {
		return false
	}
	for _, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role == "system" || role == "developer" {
			if s, ok := msg["content"].(string); ok {
				if strings.Contains(s, text) {
					return false
				}
				msg["content"] = s + "\n" + text
				return true
			}
		}
	}
	doc["messages"] = append([]any{map[string]any{"role": "system", "content": text}}, msgs...)
	return true
}
