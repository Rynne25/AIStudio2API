package aistudio

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// errSchemaForbidsAll 表示 Schema 不接受任何值
var errSchemaForbidsAll = errors.New("禁止所有值")

var schemaTypeCodes = map[string]int64{
	"string":  1,
	"number":  2,
	"integer": 3,
	"boolean": 4,
	"array":   5,
	"object":  6,
}

// schemaTypeNames 是 Gemini Schema 类型编号对应的枚举名
var schemaTypeNames = []string{"TYPE_UNSPECIFIED", "STRING", "NUMBER", "INTEGER", "BOOLEAN", "ARRAY", "OBJECT"}

// playgroundSchemaFields 是 Gemini Schema 字段在 Playground Schema 数组中的位置
var playgroundSchemaFields = map[string]int{
	"type": 0, "format": 1, "description": 2, "nullable": 3, "enum": 4, "items": 5, "properties": 6, "required": 7,
	"minProperties": 8, "maxProperties": 9, "minimum": 10, "maximum": 11, "minLength": 12, "maxLength": 13, "pattern": 14,
	"example": 15, "oneOf": 16, "anyOf": 17, "allOf": 18, "not": 19, "maxItems": 20, "minItems": 21, "propertyOrdering": 22,
}

// encodeJSONSchema 把 JSON Schema 编码为 Playground Schema 数组
func encodeJSONSchema(raw json.RawMessage) ([]any, error) {
	schema, err := geminiSchema(raw)
	if err != nil {
		return nil, err
	}
	return playgroundSchema(schema, true, false), nil
}

// playgroundSchema 把 Gemini Schema 对象编码为 Playground Schema 数组
// 属性先按 propertyOrdering 排列，其余按名称升序排在后面
// emit 控制当前层是否写 propertyOrdering；联合分支内是否写由 branchEmit 决定（官网函数声明的联合分支不写）
func playgroundSchema(schema map[string]any, emit, branchEmit bool) []any {
	var wire []any
	ordering, _ := schema["propertyOrdering"].([]string)
	for name, value := range schema {
		switch name {
		case "type":
			value = int64(slices.Index(schemaTypeNames, value.(string)))
		case "items", "not":
			value = playgroundSchema(value.(map[string]any), emit, branchEmit)
		case "properties":
			properties := value.(map[string]any)
			names := make([]string, 0, len(properties))
			for name := range properties {
				names = append(names, name)
			}
			slices.SortFunc(names, func(left, right string) int {
				leftIndex, rightIndex := slices.Index(ordering, left), slices.Index(ordering, right)
				switch {
				case leftIndex >= 0 && rightIndex >= 0:
					return cmp.Compare(leftIndex, rightIndex)
				case leftIndex >= 0:
					return -1
				case rightIndex >= 0:
					return 1
				}
				return strings.Compare(left, right)
			})
			entries := make([]any, 0, len(names))
			for _, name := range names {
				entries = append(entries, []any{name, playgroundSchema(properties[name].(map[string]any), emit, branchEmit)})
			}
			value = entries
		case "example":
			value = encodeWireValue(value)
		case "oneOf", "anyOf", "allOf":
			variants := make([]any, 0, len(value.([]any)))
			for _, variant := range value.([]any) {
				variants = append(variants, playgroundSchema(variant.(map[string]any), branchEmit, branchEmit))
			}
			value = variants
		case "propertyOrdering":
			if !emit {
				continue
			}
		}
		wire = setWireField(wire, playgroundSchemaFields[name], value)
	}
	return wire
}

// allowedSchemaKeywords 是 Gemini API Schema 允许出现的 JSON Schema 字段名
var allowedSchemaKeywords = map[string]bool{
	"type": true, "format": true, "description": true, "nullable": true,
	"enum": true, "items": true, "properties": true, "required": true,
	"minItems": true, "maxItems": true, "minProperties": true, "maxProperties": true,
	"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
	"pattern": true, "example": true, "oneOf": true, "anyOf": true,
	"allOf": true, "not": true, "propertyOrdering": true,
	"$schema": true, "additionalProperties": true, "default": true, "exclusiveMinimum": true,
	"exclusiveMaximum": true, "uniqueItems": true, "multipleOf": true, "examples": true,
	"deprecated": true, "readOnly": true, "writeOnly": true,
	"propertyNames": true, "prefixItems": true,
}

// schemaNullStrippable 列出取值为 null 时在清洗阶段删除的可选 Schema 字段
var schemaNullStrippable = map[string]bool{
	"type": true, "format": true, "description": true, "nullable": true,
	"enum": true, "items": true, "properties": true, "required": true,
	"minItems": true, "maxItems": true, "minProperties": true, "maxProperties": true,
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true,
	"uniqueItems": true, "multipleOf": true, "minLength": true, "maxLength": true,
	"pattern": true, "oneOf": true, "anyOf": true, "allOf": true,
	"not": true, "propertyOrdering": true,
}

var (
	schemaIntegerFields = [...]string{"minItems", "maxItems", "minProperties", "maxProperties", "minLength", "maxLength"}
	schemaBeyondTokens  = [...][]byte{
		[]byte(`"prefixItems"`), []byte(`"propertyNames"`), []byte(`"exclusiveMinimum"`),
		[]byte(`"exclusiveMaximum"`), []byte(`"multipleOf"`), []byte(`"additionalProperties"`), []byte(`"uniqueItems"`),
	}
	schemaPropertiesToken  = []byte(`"properties"`)
	schemaDefsToken        = []byte(`"$defs"`)
	schemaDefinitionsToken = []byte(`"definitions"`)
	schemaEnumToken        = []byte(`"enum"`)
)

// geminiSchema 把 JSON Schema 规范化为 Gemini API Schema 对象
func geminiSchema(raw json.RawMessage) (map[string]any, error) {
	cleaned, err := cleanSchemaInput(raw, false)
	if err != nil {
		return nil, err
	}
	return geminiSchemaCleaned(cleaned)
}

// geminiSchemaCleaned 规范化已经顶层 cleanSchemaInput 清洗过的 Schema 节点
func geminiSchemaCleaned(raw json.RawMessage) (map[string]any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		raw = json.RawMessage(`{"type":"object"}`)
	}
	if bytes.Equal(raw, []byte("true")) {
		return openSchema(), nil
	}
	if bytes.Equal(raw, []byte("false")) {
		return nil, fmt.Errorf("schema false %w", errSchemaForbidsAll)
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return nil, fmt.Errorf("schema 必须是 JSON object 或 boolean")
	}
	if err := normalizeConstAndMetadata(schema); err != nil {
		return nil, err
	}
	if err := normalizeNullableVariants(schema); err != nil {
		return nil, err
	}
	if err := normalizeNotSchema(schema); err != nil {
		return nil, err
	}
	if raw, ok := schema["items"]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("false")) {
		if schema["prefixItems"] != nil {
			return nil, &UnverifiedProtocolError{Feature: "prefixItems 与 items=false 的位置约束"}
		}
		if minimum, ok := schema["minItems"]; ok {
			value, err := schemaInteger(minimum, "minItems")
			if err != nil || value > 0 {
				return nil, fmt.Errorf("schema.items=false 与 minItems 不兼容")
			}
		}
		schema["items"], schema["maxItems"] = json.RawMessage("true"), json.RawMessage("0")
	}
	normalizeImplicitType(schema)
	for name := range schema {
		if !allowedSchemaKeywords[name] {
			return nil, &UnverifiedProtocolError{Feature: "JSON schema 字段 " + name}
		}
	}
	typeName, err := schemaType(schema)
	if err != nil {
		return nil, err
	}
	typeName = strings.ToLower(typeName)
	typeCode, ok := schemaTypeCodes[typeName]
	if !ok && typeName != "" {
		return nil, fmt.Errorf("未知 schema.type %q", typeName)
	}
	encoded := map[string]any{"type": schemaTypeNames[typeCode]}
	if value, ok := schema["format"]; ok {
		format, err := schemaString(value, "format")
		if err != nil {
			return nil, err
		}
		encoded["format"] = format
	}
	if value, ok := schema["description"]; ok {
		description, err := schemaString(value, "description")
		if err != nil {
			return nil, err
		}
		encoded["description"] = description
	}
	if value, ok := schema["nullable"]; ok {
		var nullable bool
		if err := json.Unmarshal(value, &nullable); err != nil {
			return nil, fmt.Errorf("schema.nullable 必须是布尔值")
		}
		encoded["nullable"] = nullable
	}
	if value, ok := schema["enum"]; ok {
		values, err := schemaStrings(value, "enum")
		if err != nil {
			return nil, err
		}
		if values = slices.DeleteFunc(values, func(value string) bool { return value == "" }); len(values) > 0 {
			encoded["enum"] = values
		}
	}
	if value, ok := schema["items"]; ok {
		items, err := geminiSchemaCleaned(value)
		if err != nil {
			return nil, fmt.Errorf("schema.items: %w", err)
		}
		encoded["items"] = items
	}
	for _, name := range schemaIntegerFields {
		if value, ok := schema[name]; ok {
			integer, err := schemaInteger(value, name)
			if err != nil {
				return nil, err
			}
			encoded[name] = integer
		}
	}
	if value, ok := schema["properties"]; ok {
		var properties map[string]json.RawMessage
		_ = json.Unmarshal(value, &properties)
		names := make([]string, 0, len(properties))
		for name := range properties {
			names = append(names, name)
		}
		sort.Strings(names)
		var required []string
		_ = json.Unmarshal(schema["required"], &required)
		encodedProperties := make(map[string]any, len(names))
		for _, name := range names {
			// 可选属性为 false 表示该属性不出现
			if bytes.Equal(bytes.TrimSpace(properties[name]), []byte("false")) && !slices.Contains(required, name) {
				continue
			}
			property, err := geminiSchemaCleaned(properties[name])
			if err != nil {
				return nil, fmt.Errorf("schema.properties.%s: %w", name, err)
			}
			encodedProperties[name] = property
		}
		if len(encodedProperties) > 0 {
			encoded["properties"] = encodedProperties
		}
	}
	if value, ok := schema["required"]; ok {
		required, err := schemaStrings(value, "required")
		if err != nil {
			return nil, err
		}
		encoded["required"] = required
	}
	for _, name := range []string{"minimum", "maximum"} {
		if value, ok := schema[name]; ok {
			number, err := schemaNumber(value, name)
			if err != nil {
				return nil, err
			}
			encoded[name] = number
		}
	}
	if value, ok := schema["pattern"]; ok {
		pattern, err := schemaString(value, "pattern")
		if err != nil {
			return nil, err
		}
		encoded["pattern"] = pattern
	}
	if value, ok := schema["example"]; ok {
		var example any
		_ = json.Unmarshal(value, &example)
		encoded["example"] = example
	}
	for _, name := range []string{"oneOf", "anyOf", "allOf"} {
		if value, ok := schema[name]; ok {
			variants, err := encodeSchemaVariants(value, name)
			if err != nil {
				return nil, err
			}
			if len(variants) > 0 {
				encoded[name] = variants
			}
		}
	}
	if value, ok := schema["not"]; ok {
		notSchema, err := geminiSchemaCleaned(value)
		if err != nil {
			return nil, fmt.Errorf("schema.not: %w", err)
		}
		encoded["not"] = notSchema
	}
	if value, ok := schema["propertyOrdering"]; ok {
		ordering, err := schemaStrings(value, "propertyOrdering")
		if err != nil {
			return nil, err
		}
		// propertyOrdering 只列编码后的属性，没有列出的属性按名称排在后面
		properties, _ := encoded["properties"].(map[string]any)
		ordering = slices.DeleteFunc(ordering, func(name string) bool { return properties[name] == nil })
		var rest []string
		for name := range properties {
			if !slices.Contains(ordering, name) {
				rest = append(rest, name)
			}
		}
		sort.Strings(rest)
		if ordering = append(ordering, rest...); len(ordering) > 0 {
			encoded["propertyOrdering"] = ordering
		}
	}
	if encoded["type"] == schemaTypeNames[0] && encoded["anyOf"] == nil && encoded["oneOf"] == nil && encoded["allOf"] == nil {
		for name, value := range openSchema() {
			if _, ok := encoded[name]; !ok {
				encoded[name] = value
			}
		}
	}
	return encoded, nil
}

// openSchema 返回不限类型节点的 Gemini Schema：标量与标量数组的 anyOf，允许 null
func openSchema() map[string]any {
	scalars := func() []any {
		return []any{map[string]any{"type": "STRING"}, map[string]any{"type": "NUMBER"}, map[string]any{"type": "BOOLEAN"}}
	}
	items := map[string]any{"type": schemaTypeNames[0], "nullable": true, "anyOf": scalars()}
	return map[string]any{"type": schemaTypeNames[0], "nullable": true, "anyOf": append(scalars(), map[string]any{"type": "ARRAY", "items": items})}
}
