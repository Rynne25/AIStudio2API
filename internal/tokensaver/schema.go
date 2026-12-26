package tokensaver

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxToolDescChars  = 240
	maxUtcpDescChars  = 480
	maxParamDescChars = 120
	maxSchemaDepth    = 12
)

var (
	droppedSchemaKeys = []string{
		"$schema", "$id", "$comment", "examples", "example", "title",
	}
	utcpToolNames = map[string]struct{}{
		"call_tool_chain":            {},
		"search_tools":               {},
		"tools_info":                 {},
		"get_required_keys_for_tool": {},
	}
	schemaContainers = []string{
		"properties", "$defs", "definitions", "patternProperties",
	}
	schemaObjects = []string{
		"items", "additionalProperties", "not", "if", "then", "else",
	}
	schemaArrays = []string{
		"anyOf", "oneOf", "allOf", "prefixItems",
	}
	schemaParamRoots = []string{
		"parameters", "input_schema", "parametersJsonSchema",
	}
)

func applyToolSchemaCompact(body map[string]any) (ToolSchemaStats, bool) {
	var stats ToolSchemaStats
	toolArrays := geminiToolArrays(body)
	if len(toolArrays) == 0 {
		return stats, false
	}
	names := collectToolNames(toolArrays)
	stats.HasUtcpCodemode = detectUtcpCodemode(names)

	compacted := 0
	saved := 0
	for _, arr := range toolArrays {
		for _, rawTool := range arr {
			tool, ok := rawTool.(map[string]any)
			if !ok || tool == nil {
				continue
			}
			if tp, _ := tool["type"].(string); tp == "function" {
				if fn, ok := tool["function"].(map[string]any); ok && fn != nil {
					if delta := compactToolDecl(fn); delta > 0 {
						compacted++
						saved += delta
					}
					continue
				}
			}
			if decls, ok := tool["functionDeclarations"].([]any); ok {
				for _, rawDecl := range decls {
					if decl, ok := rawDecl.(map[string]any); ok && decl != nil {
						if delta := compactToolDecl(decl); delta > 0 {
							compacted++
							saved += delta
						}
					}
				}
				continue
			}
			if delta := compactToolDecl(tool); delta > 0 {
				compacted++
				saved += delta
			}
		}
	}
	stats.BytesSaved = saved
	stats.TokensSaved = estTokens(saved)
	if saved > 0 {
		stats.Hits = compacted
	}
	return stats, saved > 0
}

func collectToolNames(toolArrays [][]any) []string {
	var names []string
	for _, arr := range toolArrays {
		for _, rawTool := range arr {
			tool, ok := rawTool.(map[string]any)
			if !ok || tool == nil {
				continue
			}
			if tp, _ := tool["type"].(string); tp == "function" {
				if fn, ok := tool["function"].(map[string]any); ok {
					if name, ok := fn["name"].(string); ok && name != "" {
						names = append(names, name)
					}
				}
				continue
			}
			if name, ok := tool["name"].(string); ok && name != "" {
				names = append(names, name)
			}
			if decls, ok := tool["functionDeclarations"].([]any); ok {
				for _, rawDecl := range decls {
					if decl, ok := rawDecl.(map[string]any); ok {
						if name, ok := decl["name"].(string); ok && name != "" {
							names = append(names, name)
						}
					}
				}
			}
		}
	}
	return names
}

func detectUtcpCodemode(names []string) bool {
	if len(names) == 0 {
		return false
	}
	hasChain := false
	hasSearch := false
	for _, name := range names {
		if name == "call_tool_chain" {
			hasChain = true
		}
		if name == "search_tools" {
			hasSearch = true
		}
		if strings.Contains(name, "call_tool_chain") || strings.HasPrefix(name, "utcp-codemode") {
			return true
		}
	}
	return hasChain && hasSearch
}

func compactToolDecl(decl map[string]any) int {
	saved := 0
	name, _ := decl["name"].(string)
	descLimit := maxToolDescChars
	if _, isUtcp := utcpToolNames[name]; isUtcp || strings.HasPrefix(name, "utcp-codemode") {
		descLimit = maxUtcpDescChars
	}
	if desc, ok := decl["description"].(string); ok {
		if next := compactDescription(desc, descLimit); next != desc {
			decl["description"] = next
			if d := len(desc) - len(next); d > 0 {
				saved += d
			}
		}
	}
	for _, key := range schemaParamRoots {
		if root, ok := decl[key]; ok && root != nil {
			saved += compactSchemaNode(root, 0)
		}
	}
	return saved
}

func compactSchemaNode(node any, depth int) int {
	if node == nil || depth > maxSchemaDepth {
		return 0
	}
	switch n := node.(type) {
	case []any:
		saved := 0
		for _, elem := range n {
			saved += compactSchemaNode(elem, depth+1)
		}
		return saved
	case map[string]any:
		saved := 0
		for _, key := range droppedSchemaKeys {
			if val, ok := n[key]; ok {
				saved += len(key) + 4 + jsonLen(val)
				delete(n, key)
			}
		}
		if desc, ok := n["description"].(string); ok {
			if next := compactDescription(desc, maxParamDescChars); next != desc {
				n["description"] = next
				if d := len(desc) - len(next); d > 0 {
					saved += d
				}
			}
		}
		for _, key := range schemaContainers {
			if sub, ok := n[key].(map[string]any); ok {
				for _, child := range sub {
					saved += compactSchemaNode(child, depth+1)
				}
			}
		}
		for _, key := range schemaObjects {
			if sub, ok := n[key]; ok && sub != nil {
				saved += compactSchemaNode(sub, depth+1)
			}
		}
		for _, key := range schemaArrays {
			if arr, ok := n[key].([]any); ok {
				for _, elem := range arr {
					saved += compactSchemaNode(elem, depth+1)
				}
			}
		}
		return saved
	default:
		return 0
	}
}

func isRE2Space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func compactDescription(s string, maxChars int) string {
	// Zero-allocation fast path for already-clean ASCII descriptions within limit.
	n := len(s)
	if n == 0 {
		return ""
	}
	if n <= maxChars && !isRE2Space(s[0]) && !isRE2Space(s[n-1]) {
		clean := true
		prevSpace := false
		for i := 0; i < n; i++ {
			b := s[i]
			if b >= utf8.RuneSelf || b == '\t' || b == '\n' || b == '\r' || b == '\f' {
				clean = false
				break
			}
			if b == ' ' {
				if prevSpace {
					clean = false
					break
				}
				prevSpace = true
			} else {
				prevSpace = false
			}
		}
		if clean {
			return s
		}
	}

	var sb strings.Builder
	sb.Grow(min(n, maxChars+4))
	inSpace := false
	started := false
	runes := 0
	keep := max(1, maxChars-3)
	keepByte := -1
	truncated := false

	for i := 0; i < n; {
		b := s[i]
		if b < utf8.RuneSelf {
			if isRE2Space(b) {
				if started {
					inSpace = true
				}
				i++
				continue
			}
			if inSpace {
				if runes == keep {
					keepByte = sb.Len()
				}
				runes++
				if runes > maxChars {
					truncated = true
					break
				}
				sb.WriteByte(' ')
				inSpace = false
			}
			started = true
			if runes == keep {
				keepByte = sb.Len()
			}
			runes++
			if runes > maxChars {
				truncated = true
				break
			}
			sb.WriteByte(b)
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		i += sz
		if !started && unicode.IsSpace(r) {
			continue
		}
		if inSpace {
			if runes == keep {
				keepByte = sb.Len()
			}
			runes++
			if runes > maxChars {
				truncated = true
				break
			}
			sb.WriteByte(' ')
			inSpace = false
		}
		started = true
		if runes == keep {
			keepByte = sb.Len()
		}
		runes++
		if runes > maxChars {
			truncated = true
			break
		}
		sb.WriteRune(r)
	}

	out := strings.TrimRightFunc(sb.String(), unicode.IsSpace)
	if !truncated {
		if utf8.RuneCountInString(out) <= maxChars {
			return out
		}
	}
	if keepByte < 0 || keepByte > len(out) {
		// Fallback if trailing unicode spaces shifted counts.
		rSlice := []rune(out)
		if len(rSlice) <= maxChars {
			return out
		}
		out = string(rSlice[:keep])
	} else {
		out = out[:keepByte]
	}
	return strings.TrimRight(out, " \t\r\n") + "..."
}
