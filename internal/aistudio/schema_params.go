package aistudio

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// normalizeFunctionParameters 将零参数定义归一化为对象，并为 required 中未定义的属性补充不限类型的定义
func normalizeFunctionParameters(raw json.RawMessage) (json.RawMessage, error) {
	cleaned, err := cleanSchemaInput(raw, true)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(cleaned, []byte("{}")) || bytes.Equal(cleaned, []byte("true")) {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	schema := decodeSchemaValue(cleaned)
	if !defineRequiredProperties(schema) {
		return cleaned, nil
	}
	return json.Marshal(schema)
}

// schemaWithPropertyOrdering 为 Schema 及子 Schema 中含 properties 且无 propertyOrdering 的对象补全该字段
// 属性顺序按官网页面 JSON.parse 后的键顺序排列
func schemaWithPropertyOrdering(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, schemaPropertiesToken) {
		return raw
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return raw
	}
	if value, ok := schema["properties"]; ok {
		var properties map[string]json.RawMessage
		if json.Unmarshal(value, &properties) == nil && len(properties) > 0 {
			for name, property := range properties {
				properties[name] = schemaWithPropertyOrdering(property)
			}
			schema["properties"], _ = json.Marshal(properties)
			if _, ok := schema["propertyOrdering"]; !ok {
				schema["propertyOrdering"], _ = json.Marshal(objectKeys(value))
			}
		}
	}
	for _, name := range []string{"items", "not", "additionalProperties"} {
		if value, ok := schema[name]; ok {
			schema[name] = schemaWithPropertyOrdering(value)
		}
	}
	for _, name := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		var variants []json.RawMessage
		if json.Unmarshal(schema[name], &variants) == nil && len(variants) > 0 {
			for index, variant := range variants {
				variants[index] = schemaWithPropertyOrdering(variant)
			}
			schema[name], _ = json.Marshal(variants)
		}
	}
	for _, name := range []string{"$defs", "definitions"} {
		var definitions map[string]json.RawMessage
		if json.Unmarshal(schema[name], &definitions) == nil && len(definitions) > 0 {
			for key, definition := range definitions {
				definitions[key] = schemaWithPropertyOrdering(definition)
			}
			schema[name], _ = json.Marshal(definitions)
		}
	}
	encoded, _ := json.Marshal(schema)
	return encoded
}

// decodeSchemaValue 解码 Schema 并保留数值原文
func decodeSchemaValue(raw json.RawMessage) any {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	_ = decoder.Decode(&value)
	return value
}

// defineRequiredProperties 为 required 列出而 properties 未定义的属性补充不限类型的定义，返回是否修改
func defineRequiredProperties(value any) bool {
	schema, ok := value.(map[string]any)
	if !ok {
		return false
	}
	changed := false
	if required, ok := schema["required"].([]any); ok {
		properties, _ := schema["properties"].(map[string]any)
		for _, item := range required {
			name, ok := item.(string)
			if !ok {
				continue
			}
			if _, defined := properties[name]; defined {
				continue
			}
			if properties == nil {
				properties = map[string]any{}
				schema["properties"] = properties
			}
			properties[name] = map[string]any{}
			changed = true
		}
	}
	for key, child := range schema {
		switch key {
		case "properties", "$defs", "definitions":
			if children, ok := child.(map[string]any); ok {
				for _, nested := range children {
					changed = defineRequiredProperties(nested) || changed
				}
			}
		case "items", "additionalProperties", "not":
			changed = defineRequiredProperties(child) || changed
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if children, ok := child.([]any); ok {
				for _, nested := range children {
					changed = defineRequiredProperties(nested) || changed
				}
			}
		}
	}
	return changed
}

// maxSchemaRefExpansions 为一个 Schema 中展开本地 $ref 的总次数上限
const maxSchemaRefExpansions = 500

// inlineSchemaRefs 把指向根 $defs 或 definitions 的本地 $ref 替换为目标定义
// 循环引用与超过 maxSchemaRefExpansions 之后的引用保留原节点
func inlineSchemaRefs(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, schemaDefsToken) && !bytes.Contains(raw, schemaDefinitionsToken) {
		return raw
	}
	root, ok := decodeSchemaValue(raw).(map[string]any)
	if !ok {
		return raw
	}
	definitions := map[string]any{}
	hasDefs := false
	for _, key := range []string{"$defs", "definitions"} {
		if entries, ok := root[key].(map[string]any); ok {
			hasDefs = true
			for name, definition := range entries {
				definitions["#/"+key+"/"+name] = definition
			}
		}
	}
	if !hasDefs {
		return raw
	}
	delete(root, "$defs")
	delete(root, "definitions")
	if len(definitions) == 0 {
		encoded, _ := json.Marshal(root)
		return encoded
	}
	budget := maxSchemaRefExpansions
	encoded, _ := json.Marshal(resolveSchemaRefs(root, definitions, nil, &budget))
	return encoded
}

// lookupSchemaRef 在本地定义表中查找 $ref，支持 JSON Pointer 的 ~1 与 ~0 转义
func lookupSchemaRef(ref string, definitions map[string]any) (any, bool) {
	if definition, ok := definitions[ref]; ok {
		return definition, true
	}
	if strings.Contains(ref, "~") {
		for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
			if name, ok := strings.CutPrefix(ref, prefix); ok {
				unescaped := strings.NewReplacer("~1", "/", "~0", "~").Replace(name)
				if definition, ok := definitions[prefix+unescaped]; ok {
					return definition, true
				}
			}
		}
	}
	return nil, false
}

// schemaMapKeywords、schemaNodeKeywords 与 schemaArrayKeywords 列出值为子 Schema 的关键字
// 分别对应映射、单节点与数组形态，遍历 Schema 时仅在这些位置递归
var (
	schemaMapKeywords   = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
	schemaNodeKeywords  = []string{"items", "not", "additionalProperties", "contains", "if", "then", "else", "propertyNames", "unevaluatedProperties", "unevaluatedItems"}
	schemaArrayKeywords = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
)

// resolveSchemaRefs 递归替换本地 $ref，节点自身的其他字段优先于被引用定义的同名字段，budget 为剩余的展开次数
func resolveSchemaRefs(value any, definitions map[string]any, active []string, budget *int) any {
	node, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if ref, ok := node["$ref"].(string); ok {
		if definition, ok := lookupSchemaRef(ref, definitions); ok && !slices.Contains(active, ref) && *budget > 0 {
			*budget--
			merged := map[string]any{}
			if target, ok := resolveSchemaRefs(definition, definitions, append(slices.Clip(active), ref), budget).(map[string]any); ok {
				for key, item := range target {
					merged[key] = item
				}
			}
			for key, item := range resolveSchemaChildren(node, "$ref", definitions, active, budget) {
				merged[key] = item
			}
			return merged
		}
	}
	return resolveSchemaChildren(node, "", definitions, active, budget)
}

// resolveSchemaChildren 复制 Schema 节点并只在子 Schema 位置递归展开 $ref，skip 非空时跳过该键
func resolveSchemaChildren(node map[string]any, skip string, definitions map[string]any, active []string, budget *int) map[string]any {
	result := make(map[string]any, len(node))
	for key, item := range node {
		if key == skip {
			continue
		}
		switch {
		case slices.Contains(schemaMapKeywords, key):
			if entries, ok := item.(map[string]any); ok {
				copied := make(map[string]any, len(entries))
				for name, child := range entries {
					copied[name] = resolveSchemaRefs(child, definitions, active, budget)
				}
				result[key] = copied
				continue
			}
		case slices.Contains(schemaNodeKeywords, key):
			result[key] = resolveSchemaRefs(item, definitions, active, budget)
			continue
		case slices.Contains(schemaArrayKeywords, key):
			if entries, ok := item.([]any); ok {
				copied := make([]any, len(entries))
				for index, child := range entries {
					copied[index] = resolveSchemaRefs(child, definitions, active, budget)
				}
				result[key] = copied
				continue
			}
		}
		result[key] = item
	}
	return result
}

// responseSchemaNote 为附加在结构化输出根说明或系统指令中的完整 Schema 前缀
const responseSchemaNote = "The response must follow this JSON Schema: "
