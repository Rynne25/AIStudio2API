package aistudio

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// encodeResponseSchema 编码结构化输出 Schema；无法直接表达的 Schema 按层级与类型编码并在根说明附完整 Schema
func encodeResponseSchema(raw json.RawMessage) (map[string]any, error) {
	inlined := inlineSchemaRefs(raw)
	encoded, err := geminiSchema(inlined)
	if err == nil {
		if schemaHasEmptyEnum(inlined) {
			description, _ := encoded["description"].(string)
			encoded["description"] = describedSchema(description, raw)
		}
		return encoded, nil
	}
	if errors.Is(err, errSchemaForbidsAll) {
		return nil, err
	}
	var schema any
	if json.Unmarshal(inlined, &schema) != nil {
		return nil, err
	}
	if _, ok := schema.(map[string]any); !ok {
		return nil, err
	}
	shape, _ := json.Marshal(toolSchemaShape(schema))
	encoded, shapeErr := geminiSchema(shape)
	if shapeErr != nil {
		return nil, err
	}
	description, _ := encoded["description"].(string)
	encoded["description"] = describedSchema(description, raw)
	return encoded, nil
}

// schemaHasEmptyEnum 判断 Schema 的 enum 含上游拒绝的空串，编码时去掉空串并在说明附完整 Schema
func schemaHasEmptyEnum(raw json.RawMessage) bool {
	if !bytes.Contains(raw, schemaEnumToken) {
		return false
	}
	return slices.ContainsFunc(schemaEnums(decodeSchemaValue(raw)), func(values []any) bool { return slices.Contains(values, any("")) })
}

// schemaEnums 返回 Schema 各层节点的 enum 取值
func schemaEnums(value any) [][]any {
	node, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	var enums [][]any
	if values, ok := node["enum"].([]any); ok {
		enums = append(enums, values)
	}
	for _, key := range schemaMapKeywords {
		if entries, ok := node[key].(map[string]any); ok {
			for _, child := range entries {
				enums = append(enums, schemaEnums(child)...)
			}
		}
	}
	for _, key := range schemaNodeKeywords {
		if child, ok := node[key]; ok {
			enums = append(enums, schemaEnums(child)...)
		}
	}
	for _, key := range schemaArrayKeywords {
		if entries, ok := node[key].([]any); ok {
			for _, child := range entries {
				enums = append(enums, schemaEnums(child)...)
			}
		}
	}
	return enums
}

// describedSchema 返回附加完整 JSON Schema 后的说明，已附加时原样返回
func describedSchema(description string, raw json.RawMessage) string {
	if strings.Contains(description, responseSchemaNote) {
		return description
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, raw)
	return strings.TrimSpace(description + "\n" + responseSchemaNote + compact.String())
}

// responseSchemaBeyondPlayground 判断结构化输出 Schema 是否含 Playground 无法表达的开放值或约束
// wire 为该 Schema 的 Playground 数组编码
func responseSchemaBeyondPlayground(config GenerationConfig, wire []any) bool {
	return schemaWireNeedsBuild(wire) || jsonSchemaBeyondPlayground(inlineSchemaRefs(config.responseSchema()))
}

// RequestNeedsBuild 判断请求是否含 Playground 无法完整表达的设置
func RequestNeedsBuild(request GenerateRequest) bool {
	if computer := request.Tools.ComputerUse; computer != nil {
		if len(computer.DisabledSafetyPolicies) > 0 || computer.EnablePromptInjectionDetection {
			return true
		}
	}
	if schema := request.Config.responseSchema(); len(schema) > 0 {
		inlined := inlineSchemaRefs(schema)
		wire, err := encodeJSONSchema(inlined)
		// Build 仅对 ResponseJSONSchema 原样发送 responseFormat.text.schema；
		// ResponseSchema 经 Build 会丢弃 JSON Schema 约束，留在 Playground 退回 JSON 模式并在系统指令保留完整约束
		if err != nil || schemaWireNeedsBuild(wire) || len(request.Config.ResponseJSONSchema) > 0 && jsonSchemaBeyondPlayground(inlined) {
			return true
		}
	}
	return len(request.Tools.FileSearch) > 0 ||
		request.ServiceTier != "" || request.Store != nil && !*request.Store ||
		slices.ContainsFunc(request.SafetySettings, func(setting SafetySetting) bool {
			return strings.EqualFold(strings.TrimSpace(setting.Category), buildHarmCategory)
		})
}

// RequestBuildOnly 判断请求含 Playground 没有对应形式的设置：指定存储的 File Search
func RequestBuildOnly(request GenerateRequest) bool {
	return len(request.Tools.FileSearch) > 0
}

// jsonSchemaBeyondPlayground 查找 Playground Schema 没有对应字段的 JSON Schema 约束
func jsonSchemaBeyondPlayground(raw json.RawMessage) bool {
	found := false
	for _, token := range schemaBeyondTokens {
		if bytes.Contains(raw, token) {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	var node any
	_ = json.Unmarshal(raw, &node)
	var walk func(any) bool
	walk = func(value any) bool {
		typed, ok := value.(map[string]any)
		if !ok {
			return false
		}
		for _, key := range []string{"prefixItems", "propertyNames", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
			if item, exists := typed[key]; exists && item != nil {
				return true
			}
		}
		for _, key := range []string{"additionalProperties", "uniqueItems"} {
			if item, exists := typed[key]; exists && item != nil && item != false {
				return true
			}
		}
		for _, key := range schemaMapKeywords {
			if entries, ok := typed[key].(map[string]any); ok {
				for _, child := range entries {
					if walk(child) {
						return true
					}
				}
			}
		}
		for _, key := range schemaNodeKeywords {
			if child, ok := typed[key]; ok && walk(child) {
				return true
			}
		}
		for _, key := range schemaArrayKeywords {
			if entries, ok := typed[key].([]any); ok {
				for _, child := range entries {
					if walk(child) {
						return true
					}
				}
			}
		}
		return false
	}
	return walk(node)
}

// schemaWireNeedsBuild 查找 Playground 不接受的无类型节点
func schemaWireNeedsBuild(wire []any) bool {
	if len(wire) > 0 && wire[0] == int64(0) {
		return true
	}
	for _, index := range []int{5, 19} {
		if len(wire) > index && wire[index] != nil && schemaWireNeedsBuild(wire[index].([]any)) {
			return true
		}
	}
	if len(wire) > 6 && wire[6] != nil {
		for _, entry := range wire[6].([]any) {
			if schemaWireNeedsBuild(entry.([]any)[1].([]any)) {
				return true
			}
		}
	}
	for _, index := range []int{16, 17, 18} {
		if len(wire) > index && wire[index] != nil {
			for _, variant := range wire[index].([]any) {
				if schemaWireNeedsBuild(variant.([]any)) {
					return true
				}
			}
		}
	}
	return false
}
