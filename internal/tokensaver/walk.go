package tokensaver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxToolWalkDepth = 8

var (
	wrapperPrefixRe = regexp.MustCompile(`^[ \t]*Created At:[ \t]*\S[^\r\n]*\r?\n[ \t]*Completed At:[ \t]*\S[^\r\n]*(?:(?:\r?\n)+|$)`)
	classifierRe    = regexp.MustCompile(`(?i)\b(title|headline|classify|classifier|categorize|isNewTopic|summarize|summary|intent|sentiment|warmup)\b`)
	agCompactRe     = regexp.MustCompile(`(?i)(Write a continuation summary|Wrap your response in <summary></summary> tags|<summary></summary>)`)

	preferredToolKeys = []string{"result", "output", "content", "text"}
	metadataToolKeys  = map[string]struct{}{
		"error":       {},
		"is_error":    {},
		"status":      {},
		"type":        {},
		"id":          {},
		"name":        {},
		"toolUseId":   {},
		"tool_use_id": {},
	}
	mediaTypes = map[string]struct{}{
		"image":       {},
		"document":    {},
		"image_url":   {},
		"input_image": {},
		"input_file":  {},
		"input_audio": {},
		"audio_url":   {},
		"file":        {},
	}
)

type toolTextRef struct {
	turnIdx   int
	partIdx   int
	callID    string
	fnName    string
	container map[string]any
	key       string
	slice     []any
	sliceIdx  int
	isSlice   bool
}

func (r toolTextRef) get() string {
	if r.isSlice {
		s, _ := r.slice[r.sliceIdx].(string)
		return s
	}
	s, _ := r.container[r.key].(string)
	return s
}

func (r toolTextRef) set(v string) {
	if r.isSlice {
		r.slice[r.sliceIdx] = v
		return
	}
	r.container[r.key] = v
}

func geminiTarget(body map[string]any) map[string]any {
	if req, ok := body["request"].(map[string]any); ok && req != nil {
		return req
	}
	return body
}

func geminiContents(body map[string]any) ([]any, bool) {
	if req, ok := body["request"].(map[string]any); ok && req != nil {
		if contents, ok := req["contents"].([]any); ok {
			return contents, true
		}
	}
	if contents, ok := body["contents"].([]any); ok {
		return contents, true
	}
	return nil, false
}

func geminiToolArrays(body map[string]any) [][]any {
	var out [][]any
	if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
		out = append(out, tools)
	}
	if req, ok := body["request"].(map[string]any); ok && req != nil {
		if tools, ok := req["tools"].([]any); ok && len(tools) > 0 {
			out = append(out, tools)
		}
	}
	return out
}

func collectToolTextRefs(contents []any) []toolTextRef {
	var refs []toolTextRef
	for turnIdx, rawTurn := range contents {
		turn, ok := rawTurn.(map[string]any)
		if !ok || turn == nil {
			continue
		}
		parts, ok := turn["parts"].([]any)
		if !ok {
			continue
		}
		for partIdx, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok || part == nil {
				continue
			}
			fr, ok := part["functionResponse"].(map[string]any)
			if !ok || fr == nil || fr["error"] != nil {
				continue
			}
			resp, ok := fr["response"]
			if !ok || resp == nil {
				continue
			}
			callID, _ := fr["id"].(string)
			fnName, _ := fr["name"].(string)
			walkToolValue(&refs, turnIdx, partIdx, callID, fnName, resp, 0)
		}
	}
	return refs
}

func walkToolValue(refs *[]toolTextRef, turnIdx, partIdx int, callID, fnName string, val any, depth int) {
	if depth > maxToolWalkDepth || val == nil {
		return
	}
	switch v := val.(type) {
	case []any:
		for i, elem := range v {
			if _, ok := elem.(string); ok {
				*refs = append(*refs, toolTextRef{
					turnIdx:  turnIdx,
					partIdx:  partIdx,
					callID:   callID,
					fnName:   fnName,
					slice:    v,
					sliceIdx: i,
					isSlice:  true,
				})
				continue
			}
			walkToolValue(refs, turnIdx, partIdx, callID, fnName, elem, depth+1)
		}
	case map[string]any:
		if v["error"] != nil || v["is_error"] == true {
			return
		}
		if st, ok := v["status"].(string); ok && strings.EqualFold(st, "error") {
			return
		}
		if tp, ok := v["type"].(string); ok && tp != "" && tp != "text" && tp != "input_text" {
			return
		}
		seen := make(map[string]struct{}, len(preferredToolKeys))
		for _, k := range preferredToolKeys {
			seen[k] = struct{}{}
			sub, ok := v[k]
			if !ok || sub == nil {
				continue
			}
			if _, ok := sub.(string); ok {
				*refs = append(*refs, toolTextRef{
					turnIdx:   turnIdx,
					partIdx:   partIdx,
					callID:    callID,
					fnName:    fnName,
					container: v,
					key:       k,
				})
				continue
			}
			walkToolValue(refs, turnIdx, partIdx, callID, fnName, sub, depth+1)
		}
		if depth == 0 {
			for k, sub := range v {
				if _, ok := seen[k]; ok {
					continue
				}
				if _, skip := metadataToolKeys[k]; skip {
					continue
				}
				if _, ok := sub.(string); ok {
					*refs = append(*refs, toolTextRef{
						turnIdx:   turnIdx,
						partIdx:   partIdx,
						callID:    callID,
						fnName:    fnName,
						container: v,
						key:       k,
					})
				}
			}
		}
	}
}

func splitWrapperPrefix(s string) (prefix, body string) {
	loc := wrapperPrefixRe.FindStringIndex(s)
	if loc == nil {
		return "", s
	}
	return s[:loc[1]], s[loc[1]:]
}

func hasMarkerPrefix(s string) bool {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	return strings.HasPrefix(trimmed, "[9router-") ||
		strings.HasPrefix(trimmed, "[aistudio2api-") ||
		strings.HasPrefix(trimmed, "[TOON]")
}

func appendSystemText(body map[string]any, text string) bool {
	if text == "" {
		return false
	}
	target := geminiTarget(body)
	key := "systemInstruction"
	if _, ok := target["system_instruction"]; ok {
		key = "system_instruction"
	}
	si, ok := target[key].(map[string]any)
	if !ok || si == nil {
		si = map[string]any{}
		target[key] = si
	}
	parts, ok := si["parts"].([]any)
	if !ok {
		parts = nil
	}
	for _, rawPart := range parts {
		if part, ok := rawPart.(map[string]any); ok {
			if existing, ok := part["text"].(string); ok && existing == text {
				return false
			}
		}
	}
	si["parts"] = append(parts, map[string]any{"text": text})
	return true
}

func bodyHasMedia(v any) bool {
	switch cur := v.(type) {
	case map[string]any:
		if _, ok := cur["inlineData"]; ok {
			return true
		}
		if _, ok := cur["inline_data"]; ok {
			return true
		}
		if _, ok := cur["fileData"]; ok {
			return true
		}
		if _, ok := cur["file_data"]; ok {
			return true
		}
		if tp, ok := cur["type"].(string); ok {
			if _, match := mediaTypes[tp]; match {
				return true
			}
		}
		for _, sub := range cur {
			if bodyHasMedia(sub) {
				return true
			}
		}
	case []any:
		for _, elem := range cur {
			if bodyHasMedia(elem) {
				return true
			}
		}
	}
	return false
}

func hasToolParts(contents []any) bool {
	for _, rawTurn := range contents {
		turn, ok := rawTurn.(map[string]any)
		if !ok || turn == nil {
			continue
		}
		if role, _ := turn["role"].(string); role == "tool" || role == "function" {
			return true
		}
		parts, ok := turn["parts"].([]any)
		if !ok {
			continue
		}
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok || part == nil {
				continue
			}
			if part["functionCall"] != nil || part["functionResponse"] != nil {
				return true
			}
		}
	}
	return false
}

func estimateConversationChars(contents []any) int {
	const limit = 16384
	total := 0
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if total >= limit || depth > 10 || v == nil {
			return
		}
		switch x := v.(type) {
		case string:
			total += len(x)
		case []any:
			for _, elem := range x {
				if total >= limit {
					return
				}
				walk(elem, depth+1)
			}
		case map[string]any:
			for _, elem := range x {
				if total >= limit {
					return
				}
				walk(elem, depth+1)
			}
		}
	}
	walk(contents, 0)
	if total > limit {
		return limit
	}
	return total
}

func extractMaxOutputTokens(body map[string]any) int {
	target := geminiTarget(body)
	if gc, ok := target["generationConfig"].(map[string]any); ok {
		if n, ok := asInt(gc["maxOutputTokens"]); ok {
			return n
		}
		if n, ok := asInt(gc["max_output_tokens"]); ok {
			return n
		}
	}
	if n, ok := asInt(target["maxOutputTokens"]); ok {
		return n
	}
	return 0
}

func shortSkipReason(body map[string]any, contents []any, model string, stream bool, cfg Config) string {
	if !cfg.ShortCallSkipEnabled {
		return ""
	}
	if strings.Contains(strings.ToLower(model), "flash-lite") {
		return "flash-lite"
	}
	if hasToolParts(contents) {
		return ""
	}
	chars := estimateConversationChars(contents)
	if chars < cfg.ShortCallMinChars {
		return "short-no-tools"
	}
	if !stream {
		maxOut := extractMaxOutputTokens(body)
		if maxOut >= 1 && maxOut <= 256 && chars < 8000 {
			return "classifier-title"
		}
		if chars < 4000 && lastUserTextMatches(contents, classifierRe) {
			return "classifier-title"
		}
	}
	return ""
}

func lastUserText(contents []any) string {
	for i := len(contents) - 1; i >= 0; i-- {
		turn, ok := contents[i].(map[string]any)
		if !ok || turn == nil {
			continue
		}
		role, _ := turn["role"].(string)
		if role != "user" {
			continue
		}
		parts, ok := turn["parts"].([]any)
		if !ok {
			return ""
		}
		var sb strings.Builder
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(text)
			}
		}
		return sb.String()
	}
	return ""
}

func lastUserTextMatches(contents []any, re *regexp.Regexp) bool {
	return re.MatchString(lastUserText(contents))
}

func isAGCompact(contents []any, userAgent, format string) bool {
	isAG := strings.Contains(strings.ToLower(userAgent), "antigravity") ||
		strings.Contains(strings.ToLower(format), "antigravity")
	if !isAG {
		return false
	}
	return agCompactRe.MatchString(lastUserText(contents))
}

func downgradeThinkingLevelValue(raw string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch lower {
	case "high", "xhigh", "max", "medium":
	default:
		return raw, false
	}
	if raw == strings.ToUpper(raw) {
		return "LOW", true
	}
	if r, _ := utf8.DecodeRuneInString(raw); unicode.IsUpper(r) {
		return "Low", true
	}
	return "low", true
}

func applyAGCompactThinkingDowngrade(body map[string]any) bool {
	changed := false
	downgradeMap := func(m map[string]any) {
		if m == nil {
			return
		}
		for _, key := range []string{"thinkingLevel", "thinking_level"} {
			if raw, ok := m[key].(string); ok {
				if next, ok := downgradeThinkingLevelValue(raw); ok {
					m[key] = next
					changed = true
				}
			}
		}
		for _, key := range []string{"thinkingBudget", "thinking_budget", "budget_tokens"} {
			if n, ok := asInt(m[key]); ok && n > 1024 {
				m[key] = float64(1024)
				changed = true
			}
		}
	}
	for _, root := range []map[string]any{body, geminiTarget(body)} {
		if root == nil {
			continue
		}
		downgradeMap(root)
		if gc, ok := root["generationConfig"].(map[string]any); ok {
			downgradeMap(gc)
			if tc, ok := gc["thinkingConfig"].(map[string]any); ok {
				downgradeMap(tc)
			}
			if tc, ok := gc["thinking_config"].(map[string]any); ok {
				downgradeMap(tc)
			}
		}
		if tc, ok := root["thinkingConfig"].(map[string]any); ok {
			downgradeMap(tc)
		}
		if th, ok := root["thinking"].(map[string]any); ok {
			downgradeMap(th)
		}
	}
	return changed
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

func jsonLen(v any) int {
	b, err := marshalNoEscape(v)
	if err != nil {
		return 0
	}
	return len(b)
}

func estTokens(byteCount int) int {
	if byteCount <= 0 {
		return 0
	}
	return int(math.Round(float64(byteCount) / 4.0))
}

func sha8(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func headUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func tailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func truncateRunes(s string, maxRunes int, suffix string) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + suffix
		}
		n++
	}
	return s
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}
