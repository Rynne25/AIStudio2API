package aistudio

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// validWireFunctionName 判断函数名是否满足 Playground 接受规则：首字符 [a-zA-Z_]，其余 [a-zA-Z0-9_.-]，长度 1..63
func validWireFunctionName(name string) bool {
	if len(name) == 0 || len(name) > maxWireFunctionNameLength {
		return false
	}
	first := name[0]
	if !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first == '_') {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isWireFunctionChar(name[i]) {
			return false
		}
	}
	return true
}

// isWireFunctionChar 判断字节是否为 Playground 函数名首字符之后允许的字符
func isWireFunctionChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-'
}

// isWireFunctionChars 判断非空名称的每个字节都是 isWireFunctionChar 允许的字符
func isWireFunctionChars(name string) bool {
	if len(name) == 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isWireFunctionChar(name[i]) {
			return false
		}
	}
	return true
}

// wireFunctionName 返回发往 Playground 的合法函数名：空名保持为空交由调用方报错；合法原名不动；仅首字符不合法且加 f_ 后不超长时补 f_；含非法字符或超长时规范化并附原名哈希
func wireFunctionName(name string) string {
	if name == "" || validWireFunctionName(name) {
		return name
	}
	if isWireFunctionChars(name) && len(name)+2 <= maxWireFunctionNameLength {
		return "f_" + name
	}
	return hashedWireFunctionName(name, "")
}

// hashedWireFunctionName 返回以原名（salt 非空时加 salt）SHA-256 前 6 字节结尾的合法 Playground 函数名
func hashedWireFunctionName(name string, salt string) string {
	input := name
	if salt != "" {
		input += "\x00" + salt
	}
	digest := sha256.Sum256([]byte(input))
	suffix := "_" + hex.EncodeToString(digest[:6])
	prefixLen := maxWireFunctionNameLength - len(suffix)
	if isWireFunctionChars(name) && (name[0] >= 'a' && name[0] <= 'z' || name[0] >= 'A' && name[0] <= 'Z' || name[0] == '_') {
		return name[:min(len(name), prefixLen)] + suffix
	}
	var cleaned strings.Builder
	prevUnderscore := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if isWireFunctionChar(c) {
			if c == '_' {
				if prevUnderscore {
					continue
				}
				prevUnderscore = true
			} else {
				prevUnderscore = false
			}
			cleaned.WriteByte(c)
		} else if !prevUnderscore {
			cleaned.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(cleaned.String(), "_")
	if prefix == "" {
		prefix = "f"
	} else if first := prefix[0]; !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first == '_') {
		prefix = "f_" + prefix
	}
	if len(prefix) > prefixLen {
		prefix = prefix[:prefixLen]
	}
	return prefix + suffix
}

// buildFunctionNameMap 为同一请求里的声明与历史轮次建立无冲突的函数名双向映射
func buildFunctionNameMap(functions []FunctionDeclaration, contents ...[]Content) (map[string]string, map[string]string) {
	seen := make([]string, 0, len(functions))
	added := make(map[string]bool, len(functions))
	add := func(name string) {
		if name == "" || added[name] {
			return
		}
		added[name] = true
		seen = append(seen, name)
	}
	for _, declaration := range functions {
		add(declaration.Name)
	}
	for _, list := range contents {
		for _, content := range list {
			for _, part := range content.Parts {
				if part.FunctionCall != nil {
					add(part.FunctionCall.Name)
				}
				if part.FunctionResult != nil {
					add(part.FunctionResult.Name)
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	toWire := make(map[string]string, len(seen))
	toOrig := make(map[string]string)
	used := make(map[string]bool, len(seen))
	for _, name := range seen {
		if validWireFunctionName(name) {
			toWire[name] = name
			used[name] = true
		}
	}
	for _, name := range seen {
		if _, ok := toWire[name]; ok {
			continue
		}
		candidate := wireFunctionName(name)
		for attempt := 0; used[candidate]; attempt++ {
			candidate = hashedWireFunctionName(name, strconv.Itoa(attempt+1))
		}
		toWire[name] = candidate
		toOrig[candidate] = name
		used[candidate] = true
	}
	return toWire, toOrig
}

// mapWireFunctionName 返回 names 中 name 对应的 Playground 函数名，没有时按 wireFunctionName 改写
func mapWireFunctionName(names map[string]string, name string) string {
	if names != nil {
		if mapped, ok := names[name]; ok {
			return mapped
		}
	}
	return wireFunctionName(name)
}

// restoreFunctionNamesMap 在 emit 前按 originals 把函数调用中的 Playground 函数名换回原名
func restoreFunctionNamesMap(originals map[string]string, emit func(Event) error) func(Event) error {
	if len(originals) == 0 {
		return emit
	}
	return func(event Event) error {
		if event.FunctionCall != nil {
			if name, ok := originals[event.FunctionCall.Name]; ok {
				call := *event.FunctionCall
				call.Name = name
				event.FunctionCall = &call
			}
		}
		return emit(event)
	}
}

// toolSchemaCacheLimit 是两代工具参数缓存每代的条目上限，toolSchemaCacheMaxBytes 限制单条缓存键字节数
const (
	toolSchemaCacheLimit    = 1024
	toolSchemaCacheMaxBytes = 65536
)
