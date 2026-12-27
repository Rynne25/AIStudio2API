package tokensaver

import (
	"fmt"
	"sort"
	"strings"
)

func sampleNonUniformJSONArray(arr []any) (string, bool) {
	if len(arr) < toonSampleMinLength {
		return "", false
	}
	typeCounts := make(map[string]int)
	keyCounts := make(map[string]int)
	for _, item := range arr {
		tp := jsonValueType(item)
		typeCounts[tp]++
		if obj, ok := item.(map[string]any); ok {
			for k := range obj {
				keyCounts[k]++
			}
		}
	}
	statsLine := formatSampleStats(typeCounts, keyCounts)
	headBytes, err1 := marshalNoEscape(arr[:3])
	tailBytes, err2 := marshalNoEscape(arr[len(arr)-1])
	if err1 != nil || err2 != nil {
		return "", false
	}
	omitted := len(arr) - 4
	return strings.Join([]string{
		fmt.Sprintf("[JSON-SAMPLE total=%d] %s", len(arr), statsLine),
		fmt.Sprintf("head(3): %s", string(headBytes)),
		fmt.Sprintf("... (%d items omitted) ...", omitted),
		fmt.Sprintf("tail(1): %s", string(tailBytes)),
	}, "\n"), true
}

func jsonValueType(v any) string {
	if v == nil {
		return "null"
	}
	switch v.(type) {
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case string:
		return "string"
	case bool:
		return "boolean"
	default:
		return "number"
	}
}

func formatSampleStats(typeCounts, keyCounts map[string]int) string {
	typeKeys := make([]string, 0, len(typeCounts))
	for t := range typeCounts {
		typeKeys = append(typeKeys, t)
	}
	sort.Strings(typeKeys)
	typeParts := make([]string, len(typeKeys))
	for i, t := range typeKeys {
		typeParts[i] = fmt.Sprintf("%s:%d", t, typeCounts[t])
	}
	if len(keyCounts) == 0 {
		return fmt.Sprintf("stats: types=[%s]", strings.Join(typeParts, ", "))
	}
	type kv struct {
		k string
		v int
	}
	kvs := make([]kv, 0, len(keyCounts))
	for k, v := range keyCounts {
		kvs = append(kvs, kv{k: k, v: v})
	}
	sort.Slice(kvs, func(i, j int) bool {
		if kvs[i].v != kvs[j].v {
			return kvs[i].v > kvs[j].v
		}
		return kvs[i].k < kvs[j].k
	})
	limit := min(8, len(kvs))
	keyParts := make([]string, limit)
	for i := 0; i < limit; i++ {
		keyParts[i] = fmt.Sprintf("%s:%d", kvs[i].k, kvs[i].v)
	}
	return fmt.Sprintf("stats: types=[%s] keys=[%s]", strings.Join(typeParts, ", "), strings.Join(keyParts, ", "))
}
