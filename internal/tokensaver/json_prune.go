package tokensaver

import (
	"encoding/json"
	"strings"
)

const (
	jsonPruneMinChars         = 200
	jsonPruneMinSavingsPct    = 8.0
	jsonPruneMinAbsoluteSaved = 60
	jsonPruneMaxDepth         = 10
	jsonPruneRawCap           = 10 * 1024 * 1024
)

// applyJSONPrune prunes empty null/""/[]/{} fields and minifies nested JSON
// strings inside non-error Gemini functionResponse payloads.
func applyJSONPrune(contents []any, cfg Config) (LayerStats, bool) {
	var stats LayerStats
	if !cfg.JSONPruneEnabled || len(contents) == 0 {
		return stats, false
	}
	for _, rawTurn := range contents {
		turn, ok := rawTurn.(map[string]any)
		if !ok || turn == nil {
			continue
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
			if saved, hit := pruneGeminiFunctionResponse(part); hit {
				stats.BytesSaved += saved
				stats.Hits++
			}
		}
	}
	stats.TokensSaved = estTokens(stats.BytesSaved)
	return stats, stats.Hits > 0
}

func pruneGeminiFunctionResponse(part map[string]any) (int, bool) {
	fr, ok := part["functionResponse"].(map[string]any)
	if !ok || fr == nil || fr["error"] != nil {
		return 0, false
	}
	resp, ok := fr["response"].(map[string]any)
	if !ok || resp == nil || isErrorResponseMap(resp) {
		return 0, false
	}
	beforeLen := jsonLen(resp)
	if beforeLen < jsonPruneMinChars || beforeLen > jsonPruneRawCap {
		return 0, false
	}
	pruned, keep := pruneEmptyJSONFields(resp, 0)
	if !keep {
		return 0, false
	}
	prunedMap, ok := pruned.(map[string]any)
	if !ok || prunedMap == nil {
		return 0, false
	}
	minifyNestedJSONStrings(prunedMap, 0)
	afterLen := jsonLen(prunedMap)
	saved := beforeLen - afterLen
	if !meetsJSONPruneThreshold(beforeLen, saved) {
		return 0, false
	}
	fr["response"] = prunedMap
	return saved, true
}

// applyJSONPruneRefs prunes and minifies string-valued tool results in place.
func applyJSONPruneRefs(refs []toolTextRef) (LayerStats, bool) {
	var stats LayerStats
	for _, ref := range refs {
		orig := ref.get()
		if len(orig) < jsonPruneMinChars || len(orig) > jsonPruneRawCap {
			continue
		}
		out := tryPruneJSONText(orig, jsonPruneMinChars, jsonPruneMinSavingsPct)
		if out == orig || len(out) >= len(orig) {
			continue
		}
		ref.set(out)
		stats.BytesSaved += len(orig) - len(out)
		stats.Hits++
	}
	stats.TokensSaved = estTokens(stats.BytesSaved)
	return stats, stats.Hits > 0
}

// tryPruneJSONText losslessly minifies pretty-printed JSON and prunes empty
// fields inside a tool-result string when savings meet thresholds.
func tryPruneJSONText(text string, minChars int, minSavingsPct float64) string {
	beforeLen := len(text)
	if beforeLen < minChars || beforeLen > jsonPruneRawCap {
		return text
	}
	prefix, body, stripped := stripAntigravityToolEnvelope(text)
	trimmed := strings.TrimSpace(body)
	if !looksLikeJSONContainer(trimmed) || hasMarkerPrefix(trimmed) {
		return text
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return text
	}
	pruned, keep := pruneEmptyJSONFields(parsed, 0)
	if !keep {
		return text
	}
	minifyNestedJSONStrings(pruned, 0)
	encoded, err := marshalNoEscape(pruned)
	if err != nil {
		return text
	}
	out := string(encoded)
	if stripped {
		out = prefix + out
	}
	saved := beforeLen - len(out)
	if saved < jsonPruneMinAbsoluteSaved {
		return text
	}
	if float64(saved)/float64(beforeLen)*100 < minSavingsPct {
		return text
	}
	return out
}

func pruneEmptyJSONFields(val any, depth int) (any, bool) {
	if depth > jsonPruneMaxDepth {
		return val, true
	}
	if val == nil {
		return nil, false
	}
	switch v := val.(type) {
	case string:
		if v == "" {
			return nil, false
		}
		return v, true
	case []any:
		if len(v) == 0 {
			return nil, false
		}
		out := make([]any, len(v))
		for i, elem := range v {
			cleaned, keep := pruneEmptyJSONFields(elem, depth+1)
			if !keep {
				out[i] = nil
			} else {
				out[i] = cleaned
			}
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, elem := range v {
			cleaned, keep := pruneEmptyJSONFields(elem, depth+1)
			if keep {
				out[k] = cleaned
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return out, true
	default:
		return val, true
	}
}

func minifyNestedJSONStrings(val any, depth int) {
	if depth > maxToolWalkDepth || val == nil {
		return
	}
	switch v := val.(type) {
	case map[string]any:
		for k, elem := range v {
			if s, ok := elem.(string); ok {
				if next := tryPruneJSONText(s, jsonPruneMinChars, jsonPruneMinSavingsPct); next != s {
					v[k] = next
				}
			} else {
				minifyNestedJSONStrings(elem, depth+1)
			}
		}
	case []any:
		for i, elem := range v {
			if s, ok := elem.(string); ok {
				if next := tryPruneJSONText(s, jsonPruneMinChars, jsonPruneMinSavingsPct); next != s {
					v[i] = next
				}
			} else {
				minifyNestedJSONStrings(elem, depth+1)
			}
		}
	}
}

func isErrorResponseMap(m map[string]any) bool {
	if m["error"] != nil || m["is_error"] == true {
		return true
	}
	st, _ := m["status"].(string)
	return strings.EqualFold(st, "error")
}

func looksLikeJSONContainer(trimmed string) bool {
	if len(trimmed) < 2 {
		return false
	}
	first, last := trimmed[0], trimmed[len(trimmed)-1]
	return (first == '{' && last == '}') || (first == '[' && last == ']')
}

func meetsJSONPruneThreshold(beforeLen, saved int) bool {
	if beforeLen <= 0 || saved < jsonPruneMinAbsoluteSaved {
		return false
	}
	return float64(saved)/float64(beforeLen)*100 >= jsonPruneMinSavingsPct
}
