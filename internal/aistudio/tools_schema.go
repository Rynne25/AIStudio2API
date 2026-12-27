package aistudio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
)

// encodedToolParameters 保存单个参数 Schema 的只读 Playground 编码结果与附加规则
type encodedToolParameters struct {
	parameters       []any
	raw              string
	alwaysAppendSpec bool
}

// toolParameterCache 按参数原文缓存函数声明的 Playground 编码结果，current 满时转为 previous
// 内嵌 Mutex 保护 current 与 previous，编码与投影在锁外执行；缓存中的 parameters 只读共享
var toolParameterCache = struct {
	sync.Mutex
	current, previous map[string]encodedToolParameters
}{current: map[string]encodedToolParameters{}}

func lookupEncodedToolParameters(raw json.RawMessage) (encodedToolParameters, bool) {
	if len(raw) > toolSchemaCacheMaxBytes {
		return encodedToolParameters{}, false
	}
	toolParameterCache.Lock()
	defer toolParameterCache.Unlock()
	if entry, ok := toolParameterCache.current[string(raw)]; ok {
		return entry, true
	}
	if entry, ok := toolParameterCache.previous[string(raw)]; ok {
		rememberEncodedToolParametersLocked(string(raw), entry)
		return entry, true
	}
	return encodedToolParameters{}, false
}

func rememberEncodedToolParametersLocked(key string, entry encodedToolParameters) {
	if len(toolParameterCache.current) >= toolSchemaCacheLimit {
		toolParameterCache.previous, toolParameterCache.current = toolParameterCache.current, make(map[string]encodedToolParameters, toolSchemaCacheLimit)
	}
	toolParameterCache.current[strings.Clone(key)] = entry
}

func storeEncodedToolParameters(raw json.RawMessage, entry encodedToolParameters) {
	if len(raw) > toolSchemaCacheMaxBytes {
		return
	}
	toolParameterCache.Lock()
	rememberEncodedToolParametersLocked(string(raw), entry)
	toolParameterCache.Unlock()
}

// encodeFunctionDeclaration 编码函数声明数组 [name, description, parameters, nil, behavior?]
// 含 Playground 不支持的 Schema 约束或 strict 模式时，将完整 JSON Schema 附入 description
func encodeFunctionDeclaration(declaration FunctionDeclaration) ([]any, error) {
	if declaration.Name == "" {
		return nil, fmt.Errorf("function declaration 缺少名称")
	}
	behavior, behaviorValue, err := functionBehavior(declaration)
	if err != nil {
		return nil, err
	}
	entry, cached := lookupEncodedToolParameters(declaration.Parameters)
	if !cached {
		raw, err := normalizeFunctionParameters(declaration.Parameters)
		if err != nil {
			return nil, fmt.Errorf("parameters: %w", err)
		}
		ordered := raw
		if bytes.Contains(declaration.Parameters, schemaPropertiesToken) {
			ordered, err = normalizeFunctionParameters(schemaWithPropertyOrdering(declaration.Parameters))
			if err != nil {
				return nil, fmt.Errorf("parameters: %w", err)
			}
		}
		inlined := inlineSchemaRefs(ordered)
		parameters, encodingError := encodeJSONSchema(inlined)
		if encodingError != nil {
			var schema any
			_ = json.Unmarshal(inlined, &schema)
			shape, _ := json.Marshal(toolSchemaShape(schema))
			parameters, err = encodeJSONSchema(shape)
			if err != nil {
				return nil, fmt.Errorf("parameters: %w", err)
			}
		}
		rawString := string(raw)
		alwaysAppend := encodingError != nil || schemaWireNeedsBuild(parameters) || jsonSchemaBeyondPlayground(inlined) || strings.Contains(rawString, `"additionalProperties"`) || strings.Contains(rawString, `"$ref"`) || schemaHasEmptyEnum(raw)
		projectToolSchema(parameters)
		entry = encodedToolParameters{
			parameters:       parameters,
			raw:              rawString,
			alwaysAppendSpec: alwaysAppend,
		}
		storeEncodedToolParameters(declaration.Parameters, entry)
	}
	description := declaration.Description
	if entry.alwaysAppendSpec || declaration.Strict {
		description += "\nArguments must follow this JSON Schema: " + entry.raw
	}
	if behavior != "" {
		return []any{declaration.Name, description, entry.parameters, nil, behaviorValue}, nil
	}
	return []any{declaration.Name, description, entry.parameters}, nil
}

// toolSchemaShape 提取工具参数的层级与类型供 Playground 编码
func toolSchemaShape(value any) map[string]any {
	result := map[string]any{}
	object, ok := value.(map[string]any)
	if !ok {
		return result
	}
	for _, key := range []string{"type", "format", "nullable", "description", "required", "minimum", "maximum", "minLength", "maxLength", "pattern", "minItems", "maxItems", "minProperties", "maxProperties", "propertyOrdering"} {
		if item, exists := object[key]; exists {
			result[key] = item
		}
	}
	if constant, exists := object["const"]; exists && constant != nil {
		encoded, _ := json.Marshal(constant)
		description, _ := result["description"].(string)
		result["description"] = description + "\nThe value must be: " + string(encoded)
		switch value := constant.(type) {
		case float64:
			result["type"] = "number"
			if math.Trunc(value) == value {
				result["type"] = "integer"
			}
			result["minimum"], result["maximum"] = value, value
		case bool:
			result["type"] = "boolean"
		case string:
			result["type"], result["enum"] = "string", []any{value}
		case []any:
			result["type"] = "array"
		case map[string]any:
			result["type"] = "object"
		}
	}
	if values, ok := object["enum"].([]any); ok && len(values) > 0 {
		stringsOnly := true
		for _, value := range values {
			_, isString := value.(string)
			stringsOnly = stringsOnly && isString
		}
		if stringsOnly {
			result["enum"] = values
		}
	}
	if typeName, ok := result["type"].(string); ok {
		if strings.EqualFold(typeName, "null") {
			result["type"], result["nullable"] = "string", true
			result["description"] = "The value must be JSON null"
		} else if strings.TrimSpace(typeName) == "" {
			delete(result, "type")
		}
	} else if types, ok := result["type"].([]any); ok {
		if len(types) == 0 {
			delete(result, "type")
		} else {
			nonNull := make([]string, 0, len(types))
			nullable := false
			for _, item := range types {
				name, _ := item.(string)
				if strings.EqualFold(name, "null") {
					nullable = true
					continue
				}
				if strings.TrimSpace(name) != "" {
					nonNull = append(nonNull, name)
				}
			}
			switch {
			case len(nonNull) == 0:
				delete(result, "type")
				if nullable {
					result["type"], result["nullable"] = "string", true
					result["description"] = "The value must be JSON null"
				}
			case len(nonNull) == 1:
				result["type"] = nonNull[0]
				if nullable {
					result["nullable"] = true
				}
			default:
				delete(result, "type")
				variants := make([]any, 0, len(nonNull))
				for _, name := range nonNull {
					variants = append(variants, map[string]any{"type": name})
				}
				result["anyOf"] = variants
				if nullable {
					result["nullable"] = true
				}
			}
		}
	} else if _, exists := result["type"]; exists {
		delete(result, "type")
	}
	if constant, exists := object["const"]; exists && constant == nil {
		result["type"], result["nullable"] = "string", true
		result["description"] = "The value must be JSON null"
	}
	if properties, ok := object["properties"].(map[string]any); ok {
		children := map[string]any{}
		for key, child := range properties {
			children[key] = toolSchemaShape(child)
		}
		result["properties"] = children
	}
	if child, exists := object["items"]; exists {
		result["items"] = toolSchemaShape(child)
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		if branches, ok := object[key].([]any); ok {
			children := make([]any, len(branches))
			for index, branch := range branches {
				children[index] = toolSchemaShape(branch)
			}
			result[key] = children
		}
	}
	return result
}

// projectToolSchema 为 Playground 补齐无类型节点（type=0 兜底为 1=STRING 或首个联合分支类型）
// 递归遍历 5(items)、6(properties)、16..18(oneOf/anyOf/allOf)、19(not) 槽位
func projectToolSchema(wire []any) {
	for _, index := range []int{5, 19} {
		if len(wire) > index && wire[index] != nil {
			projectToolSchema(wire[index].([]any))
		}
	}
	if len(wire) > 6 && wire[6] != nil {
		for _, property := range wire[6].([]any) {
			projectToolSchema(property.([]any)[1].([]any))
		}
	}
	for _, index := range []int{16, 17, 18} {
		if len(wire) <= index || wire[index] == nil {
			continue
		}
		for _, variant := range wire[index].([]any) {
			projectToolSchema(variant.([]any))
		}
		if wire[0] == int64(0) {
			first := wire[index].([]any)[0].([]any)
			wire[0] = first[0]
			if first[0] == int64(5) && len(first) > 5 {
				setWireField(wire, 5, first[5])
			}
		}
	}
	if wire[0] == int64(0) {
		wire[0] = int64(1)
	}
}

func hasMethod(model Model, method string) bool {
	for _, candidate := range model.Methods {
		if candidate == method {
			return true
		}
	}
	return false
}

func validateFunctionCall(call *FunctionCall) error {
	if call.Name == "" {
		return fmt.Errorf("function call 缺少名称")
	}
	return nil
}

func decodeFunctionCall(raw json.RawMessage, path string, evidence json.RawMessage) (FunctionCall, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return FunctionCall{}, withMethod(err, "GenerateContent")
	}
	if len(values) == 0 {
		return FunctionCall{}, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: "function call 缺少名称", Raw: raw}
	}
	name, err := rawString(values[0], path+"[0]", raw)
	if err != nil {
		return FunctionCall{}, withMethod(err, "GenerateContent")
	}
	arguments := json.RawMessage(`{}`)
	if argumentsRaw := rawAt(values, 1); !isJSONNull(argumentsRaw) {
		arguments, err = decodeWireStruct(argumentsRaw, path+"[1]", evidence)
		if err != nil {
			return FunctionCall{}, err
		}
	}
	id := ""
	if idRaw := rawAt(values, 2); !isJSONNull(idRaw) {
		id, err = rawString(idRaw, path+"[2]", raw)
		if err != nil {
			return FunctionCall{}, withMethod(err, "GenerateContent")
		}
	}
	call := FunctionCall{ID: id, Name: name, Arguments: arguments}
	if err := validateFunctionCall(&call); err != nil {
		return FunctionCall{}, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: err.Error(), Raw: raw}
	}
	return call, nil
}
