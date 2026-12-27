package tokensaver

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const (
	toonMinChars            = 400
	toonMinSavingsPct       = 15.0
	toonSampleMinChars      = 4096
	toonSampleMinLength     = 8
	toonSampleMinSavingsPct = 30.0
	toonMaxNestedDepth      = 2
	toonRawCap              = 10 * 1024 * 1024
)

// applyTOON encodes uniform JSON object arrays inside non-error Gemini tool
// responses into tabular [TOON] notation when savings meet thresholds.
func applyTOON(contents []any, cfg Config) (LayerStats, bool) {
	if !cfg.ToonEnabled || len(contents) == 0 {
		return LayerStats{}, false
	}
	return applyTOONRefs(collectToolTextRefs(contents))
}

func applyTOONRefs(refs []toolTextRef) (LayerStats, bool) {
	var stats LayerStats
	for _, ref := range refs {
		orig := ref.get()
		if len(orig) < toonMinChars || len(orig) > toonRawCap {
			continue
		}
		out := tryCompressTOONText(orig, toonMinChars, toonMinSavingsPct)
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

// tryCompressTOONText attempts to encode JSON text into [TOON] tabular format
// or [JSON-SAMPLE] statistical summary for large non-uniform arrays.
func tryCompressTOONText(text string, minChars int, minSavingsPct float64) string {
	beforeLen := len(text)
	if beforeLen < minChars || beforeLen > toonRawCap {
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
	if encoded, ok := encodeJSONToTOON(parsed); ok {
		out := "[TOON]\n" + encoded
		if stripped {
			out = prefix + out
		}
		if meetsTOONSavings(beforeLen, len(out), minSavingsPct) {
			return out
		}
	}
	if arr, ok := parsed.([]any); ok && len(arr) >= toonSampleMinLength && len(trimmed) > toonSampleMinChars {
		if sampled, ok := sampleNonUniformJSONArray(arr); ok {
			out := sampled
			if stripped {
				out = prefix + out
			}
			if meetsTOONSavings(beforeLen, len(out), toonSampleMinSavingsPct) {
				return out
			}
		}
	}
	return text
}

func meetsTOONSavings(beforeLen, afterLen int, minPct float64) bool {
	if beforeLen <= 0 || afterLen >= beforeLen {
		return false
	}
	return float64(beforeLen-afterLen)/float64(beforeLen)*100 >= minPct
}

// encodeJSONToTOON encodes a parsed JSON value into TOON tabular notation if it
// contains at least one uniform array of plain objects (length >= 3).
func encodeJSONToTOON(val any) (string, bool) {
	if rows, keys, ok := isUniformTabularArray(val); ok {
		headerKeys, formattedRows := encodeTabularRows(rows, keys, "")
		lines := make([]string, 0, len(formattedRows)+1)
		lines = append(lines, fmt.Sprintf("[%d]{%s}:", len(rows), headerKeys))
		lines = append(lines, formattedRows...)
		return strings.Join(lines, "\n"), true
	}
	if obj, ok := val.(map[string]any); ok && obj != nil {
		tabularCount := 0
		lines := encodeTOONObjectLines(obj, 0, "", &tabularCount)
		if tabularCount < 1 {
			return "", false
		}
		return strings.Join(lines, "\n"), true
	}
	return "", false
}

func isUniformTabularArray(val any) ([]map[string]any, []string, bool) {
	arr, ok := val.([]any)
	if !ok || len(arr) < 3 {
		return nil, nil, false
	}
	first, ok := arr[0].(map[string]any)
	if !ok || len(first) == 0 {
		return nil, nil, false
	}
	keys := make([]string, 0, len(first))
	for k := range first {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	rows := make([]map[string]any, len(arr))
	for i, raw := range arr {
		item, ok := raw.(map[string]any)
		if !ok || len(item) != len(keys) {
			return nil, nil, false
		}
		for _, k := range keys {
			v, exists := item[k]
			if !exists || !isTOONPrimitive(v) {
				return nil, nil, false
			}
		}
		rows[i] = item
	}
	return rows, keys, true
}

func isTOONPrimitive(val any) bool {
	if val == nil {
		return true
	}
	switch val.(type) {
	case string, float64, int, int64, bool, json.Number:
		return true
	default:
		return false
	}
}

func formatTOONScalar(val any) string {
	if val == nil {
		return "null"
	}
	switch v := val.(type) {
	case bool, float64, int, int64, json.Number:
		return fmt.Sprint(v)
	case string:
		if v == "" {
			return `""`
		}
		if strings.ContainsAny(v, ",\n\r\":") || strings.TrimSpace(v) != v {
			return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
		}
		return v
	default:
		b, err := marshalNoEscape(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}

func formatTOONKey(key string) string {
	if key == "" {
		return `""`
	}
	if strings.ContainsAny(key, ",\n\r\":{}[] \t") {
		return `"` + strings.ReplaceAll(key, `"`, `""`) + `"`
	}
	return key
}

func encodeTabularRows(rows []map[string]any, keys []string, indent string) (string, []string) {
	formattedKeys := make([]string, len(keys))
	for i, k := range keys {
		formattedKeys[i] = formatTOONKey(k)
	}
	headerKeys := strings.Join(formattedKeys, ",")
	rowIndent := indent + " "
	out := make([]string, len(rows))
	cells := make([]string, len(keys))
	for i, item := range rows {
		for kIdx, k := range keys {
			cells[kIdx] = formatTOONScalar(item[k])
		}
		out[i] = rowIndent + strings.Join(cells, ",")
	}
	return headerKeys, out
}

func encodeTOONObjectLines(obj map[string]any, depth int, indent string, tabularCount *int) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var lines []string
	for _, k := range keys {
		val := obj[k]
		fk := formatTOONKey(k)
		if rows, rowKeys, ok := isUniformTabularArray(val); ok {
			headerKeys, formattedRows := encodeTabularRows(rows, rowKeys, indent)
			lines = append(lines, fmt.Sprintf("%s%s[%d]{%s}:", indent, fk, len(rows), headerKeys))
			lines = append(lines, formattedRows...)
			*tabularCount++
			continue
		}
		if child, ok := val.(map[string]any); ok && depth+1 < toonMaxNestedDepth {
			if len(child) == 0 {
				lines = append(lines, fmt.Sprintf("%s%s: {}", indent, fk))
			} else {
				lines = append(lines, fmt.Sprintf("%s%s:", indent, fk))
				lines = append(lines, encodeTOONObjectLines(child, depth+1, indent+" ", tabularCount)...)
			}
			continue
		}
		if isTOONPrimitive(val) {
			lines = append(lines, fmt.Sprintf("%s%s: %s", indent, fk, formatTOONScalar(val)))
			continue
		}
		raw, err := marshalNoEscape(val)
		if err != nil {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s%s: %s", indent, fk, string(raw)))
	}
	return lines
}
