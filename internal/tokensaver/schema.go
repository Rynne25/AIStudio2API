package tokensaver

import (
	"regexp"
	"strings"
)

const (
	maxToolDescChars  = 240
	maxUtcpDescChars  = 480
	maxParamDescChars = 120
	maxSchemaDepth    = 12
)

var (
	whitespaceRe = regexp.MustCompile(`\s+`)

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

	bytesBefore := 0
	for _, arr := range toolArrays {
		bytesBefore += jsonLen(arr)
	}
	compacted := 0
	for _, arr := range toolArrays {
		for _, rawTool := range arr {
			tool, ok := rawTool.(map[string]any)
			if !ok || tool == nil {
				continue
			}
			if tp, _ := tool["type"].(string); tp == "function" {
				if fn, ok := tool["function"].(map[string]any); ok && fn != nil {
					if compactToolDecl(fn) {
						compacted++
					}
					continue
				}
			}
			if decls, ok := tool["functionDeclarations"].([]any); ok {
				for _, rawDecl := range decls {
					if decl, ok := rawDecl.(map[string]any); ok && decl != nil {
						if compactToolDecl(decl) {
							compacted++
						}
					}
				}
				continue
			}
			if compactToolDecl(tool) {
				compacted++
			}
		}
	}
	bytesAfter := 0
	for _, arr := range toolArrays {
		bytesAfter += jsonLen(arr)
	}
	saved := max(0, bytesBefore-bytesAfter)
	stats.BytesBefore = bytesBefore
	stats.BytesAfter = bytesAfter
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

func compactToolDecl(decl map[string]any) bool {
	changed := false
	name, _ := decl["name"].(string)
	descLimit := maxToolDescChars
	if _, isUtcp := utcpToolNames[name]; isUtcp || strings.HasPrefix(name, "utcp-codemode") {
		descLimit = maxUtcpDescChars
	}
	if desc, ok := decl["description"].(string); ok {
		if next := compactDescription(desc, descLimit); next != desc {
			decl["description"] = next
			changed = true
		}
	}
	for _, key := range schemaParamRoots {
		if root, ok := decl[key]; ok && root != nil {
			if compactSchemaNode(root, 0) {
				changed = true
			}
		}
	}
	return changed
}

func compactSchemaNode(node any, depth int) bool {
	if node == nil || depth > maxSchemaDepth {
		return false
	}
	switch n := node.(type) {
	case []any:
		changed := false
		for _, elem := range n {
			if compactSchemaNode(elem, depth+1) {
				changed = true
			}
		}
		return changed
	case map[string]any:
		changed := false
		for _, key := range droppedSchemaKeys {
			if _, ok := n[key]; ok {
				delete(n, key)
				changed = true
			}
		}
		if desc, ok := n["description"].(string); ok {
			if next := compactDescription(desc, maxParamDescChars); next != desc {
				n["description"] = next
				changed = true
			}
		}
		for _, key := range schemaContainers {
			if sub, ok := n[key].(map[string]any); ok {
				for _, child := range sub {
					if compactSchemaNode(child, depth+1) {
						changed = true
					}
				}
			}
		}
		for _, key := range schemaObjects {
			if sub, ok := n[key]; ok && sub != nil {
				if compactSchemaNode(sub, depth+1) {
					changed = true
				}
			}
		}
		for _, key := range schemaArrays {
			if arr, ok := n[key].([]any); ok {
				for _, elem := range arr {
					if compactSchemaNode(elem, depth+1) {
						changed = true
					}
				}
			}
		}
		return changed
	default:
		return false
	}
}

func compactDescription(s string, maxChars int) string {
	collapsed := strings.TrimSpace(whitespaceRe.ReplaceAllString(s, " "))
	if len([]rune(collapsed)) <= maxChars {
		return collapsed
	}
	keep := max(1, maxChars-3)
	runes := []rune(collapsed)
	trimmed := strings.TrimRight(string(runes[:keep]), " \t\r\n")
	return trimmed + "..."
}
