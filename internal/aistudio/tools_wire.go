package aistudio

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"

	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

// encodeWireStructJSON 把 JSON 值编码为 Struct，对象成员按官网页面 JSON.parse 后的键顺序排列，非对象值放在 result 字段
func encodeWireStructJSON(raw json.RawMessage) ([]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []any{}, nil
	}
	value, err := parseOrderedJSON(trimmed)
	if err != nil {
		return nil, fmt.Errorf("必须是 JSON: %w", err)
	}
	object, ok := value.(orderedObject)
	if !ok {
		object = orderedObject{{key: "result", value: value}}
	}
	return encodeOrderedStruct(object), nil
}

// orderedMember 是 JSON 对象的一个成员
type orderedMember struct {
	key   string
	value any
}

// orderedObject 是按 JavaScript 对象键顺序排列成员的 JSON 对象：数组下标形式的键按数值升序在前，其余键按首次出现的顺序，重复的键取最后一个值
type orderedObject []orderedMember

// parseOrderedJSON 解析单个 JSON 值：对象转为 orderedObject，数字转为 float64
// 输入不合法或含尾随内容时返回 json.Unmarshal 的错误
func parseOrderedJSON(raw []byte) (any, error) {
	decoder := jsontext.NewDecoder(bytes.NewBuffer(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	value, err := decodeOrderedJSON(decoder)
	if _, end := decoder.ReadToken(); err != nil || end != io.EOF {
		if !json.Valid(raw) {
			var value any
			return nil, json.Unmarshal(raw, &value)
		}
		return nil, err
	}
	return value, nil
}

// decodeOrderedJSON 从 decoder 读取一个 JSON 值，对象转为 orderedObject，数字转为 float64
// 超出 float64 范围的数字返回 json.Unmarshal 的错误
func decodeOrderedJSON(decoder *jsontext.Decoder) (any, error) {
	if decoder.PeekKind() == '"' {
		raw, err := decoder.ReadValue()
		if err != nil {
			return nil, err
		}
		value, _ := jsonscan.String(raw)
		return value, nil
	}
	token, err := decoder.ReadToken()
	if err != nil {
		return nil, err
	}
	switch token.Kind() {
	case '[':
		values := []any{}
		for decoder.PeekKind() != ']' {
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		_, err := decoder.ReadToken()
		return values, err
	case '{':
		object := orderedObject{}
		positions := map[string]int{}
		for decoder.PeekKind() != '}' {
			keyToken, err := decoder.ReadToken()
			if err != nil {
				return nil, err
			}
			key := keyToken.String()
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			if position, ok := positions[key]; ok {
				object[position].value = value
				continue
			}
			positions[key] = len(object)
			object = append(object, orderedMember{key: key, value: value})
		}
		if _, err := decoder.ReadToken(); err != nil {
			return nil, err
		}
		slices.SortStableFunc(object, func(left, right orderedMember) int { return compareObjectKeys(left.key, right.key) })
		return object, nil
	case '0':
		number, err := token.Float()
		if err != nil {
			return nil, json.Unmarshal([]byte(token.String()), new(float64))
		}
		return number, nil
	case 't':
		return true, nil
	case 'f':
		return false, nil
	}
	return nil, nil
}

// objectKeys 返回 JSON 对象 raw 的键名，按官网页面 JSON.parse 后的键顺序排列，成员值不解码
func objectKeys(raw []byte) []string {
	decoder := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	keys := []string{}
	seen := map[string]bool{}
	_, _ = decoder.ReadToken()
	for decoder.PeekKind() == '"' {
		token, _ := decoder.ReadToken()
		if key := token.String(); !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
		_ = decoder.SkipValue()
	}
	slices.SortStableFunc(keys, compareObjectKeys)
	return keys
}

// compareObjectKeys 按 JavaScript 对象键顺序比较两个键：数组下标形式的键按数值升序排在其余键之前，其余键保持原顺序
func compareObjectKeys(left, right string) int {
	leftIndex, leftOK := arrayIndexKey(left)
	rightIndex, rightOK := arrayIndexKey(right)
	switch {
	case leftOK && rightOK:
		return cmp.Compare(leftIndex, rightIndex)
	case leftOK:
		return -1
	case rightOK:
		return 1
	}
	return 0
}

// arrayIndexKey 返回 JavaScript 视为数组下标的对象键的数值
func arrayIndexKey(key string) (uint64, bool) {
	if key == "" || len(key) > 1 && key[0] == '0' {
		return 0, false
	}
	index, err := strconv.ParseUint(key, 10, 32)
	return index, err == nil && index < math.MaxUint32
}

// encodeOrderedStruct 按成员顺序把 orderedObject 编码为 Struct
func encodeOrderedStruct(object orderedObject) []any {
	if len(object) == 0 {
		return []any{}
	}
	entries := make([]any, 0, len(object))
	for _, member := range object {
		entries = append(entries, []any{member.key, encodeWireValue(member.value)})
	}
	return []any{entries}
}

func encodeWireStruct(object map[string]any) []any {
	if len(object) == 0 {
		return []any{}
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := make([]any, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, []any{key, encodeWireValue(object[key])})
	}
	return []any{entries}
}

// encodeWireValue 编码 google.protobuf.Value oneof：0 null、1 number、2 string、3 bool、4 struct、5 list
func encodeWireValue(value any) []any {
	switch typed := value.(type) {
	case nil:
		return []any{int64(0)}
	case float64:
		return []any{nil, typed}
	case string:
		return []any{nil, nil, typed}
	case bool:
		return []any{nil, nil, nil, typed}
	case map[string]any:
		return []any{nil, nil, nil, nil, encodeWireStruct(typed)}
	case orderedObject:
		return []any{nil, nil, nil, nil, encodeOrderedStruct(typed)}
	case []any:
		values := make([]any, 0, len(typed))
		for _, item := range typed {
			values = append(values, encodeWireValue(item))
		}
		return []any{nil, nil, nil, nil, nil, []any{values}}
	default:
		panic(fmt.Sprintf("json.Unmarshal 返回未识别类型 %T", value))
	}
}

// wireArray 返回本服务编码的 GenerateContent 正文中数组 raw 的各元素，与 raw 共用字节，raw 不是数组时返回 false
func wireArray(raw []byte) ([]json.RawMessage, bool) {
	values, err := splitArray(raw, "$", nil, nil)
	return values, err == nil
}

func decodeWireStruct(raw json.RawMessage, path string, evidence json.RawMessage) (json.RawMessage, error) {
	object, err := decodeWireStructObject(raw, path, evidence)
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(object)
	return encoded, nil
}

func decodeWireStructObject(raw json.RawMessage, path string, evidence json.RawMessage) (map[string]any, error) {
	fields, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	object := make(map[string]any)
	entriesRaw := rawAt(fields, 0)
	if isJSONNull(entriesRaw) {
		return object, nil
	}
	entries, err := rawArray(entriesRaw, path+"[0]", evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	for index, entryRaw := range entries {
		entryPath := fmt.Sprintf("%s[0][%d]", path, index)
		entry, err := rawArray(entryRaw, entryPath, evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		if len(entry) != 2 {
			return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: entryPath, Detail: "Struct map entry 字段数量错误", Raw: evidence}
		}
		key, err := rawString(entry[0], entryPath+"[0]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		value, err := decodeWireValue(entry[1], entryPath+"[1]", evidence)
		if err != nil {
			return nil, err
		}
		object[key] = value
	}
	return object, nil
}

// decodeWireValue 解码 google.protobuf.Value oneof（槽位 0..5 互斥且必须恰好设置一项）
func decodeWireValue(raw json.RawMessage, path string, evidence json.RawMessage) (any, error) {
	fields, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	variant := -1
	for index := 0; index < 6; index++ {
		if !isJSONNull(rawAt(fields, index)) {
			if variant >= 0 {
				return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: "Value 同时设置多个 oneof 字段", Raw: evidence}
			}
			variant = index
		}
	}
	switch variant {
	case 0:
		code, err := rawInt64(fields[0], path+"[0]", evidence)
		if err != nil || code != 0 {
			return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path + "[0]", Detail: "null Value 枚举无效", Raw: evidence}
		}
		return nil, nil
	case 1:
		var number float64
		if err := json.Unmarshal(fields[1], &number); err != nil {
			return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path + "[1]", Detail: "number Value 无效", Raw: evidence}
		}
		return number, nil
	case 2:
		value, err := rawString(fields[2], path+"[2]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		return value, nil
	case 3:
		value, err := rawBool(fields[3], path+"[3]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		return value, nil
	case 4:
		return decodeWireStructObject(fields[4], path+"[4]", evidence)
	case 5:
		return decodeWireList(fields[5], path+"[5]", evidence)
	default:
		return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: "Value 缺少 oneof 字段", Raw: evidence}
	}
}

func decodeWireList(raw json.RawMessage, path string, evidence json.RawMessage) ([]any, error) {
	fields, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	itemsRaw := rawAt(fields, 0)
	if isJSONNull(itemsRaw) {
		return []any{}, nil
	}
	items, err := rawArray(itemsRaw, path+"[0]", evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	values := make([]any, 0, len(items))
	for index, item := range items {
		value, err := decodeWireValue(item, fmt.Sprintf("%s[0][%d]", path, index), evidence)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}
