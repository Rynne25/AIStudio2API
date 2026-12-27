package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
)

// strict 返回函数工具是否按 strict 校验：省略 strict 时参数 Schema 已满足 strict 要求即按 strict 处理
func (tool responsesTool) strict() bool {
	if tool.Strict != nil {
		return *tool.Strict
	}
	if len(tool.Parameters) == 0 {
		return false
	}
	if !bytes.Contains(tool.Parameters, []byte(`"additionalProperties"`)) && !hasJSONLowerASCIIEscape(tool.Parameters) && rawJSONTopObjectSchema(tool.Parameters) {
		return false
	}
	var schema any
	return json.Unmarshal(tool.Parameters, &schema) == nil && strictCompatible(schema)
}

// rawJSONTopObjectSchema 仅扫描顶层对象成员名，判断 Schema 顶层是否声明了 properties 或 type 为 object
func rawJSONTopObjectSchema(raw []byte) bool {
	decoder := jsontext.NewDecoder(bytes.NewReader(raw))
	tok, err := decoder.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return false
	}
	for decoder.PeekKind() != '}' {
		key, err := decoder.ReadToken()
		if err != nil || key.Kind() != '"' {
			return false
		}
		switch key.String() {
		case "properties":
			val, err := decoder.ReadValue()
			if err != nil {
				return false
			}
			trimmed := bytes.TrimSpace(val)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				return true
			}
		case "type":
			val, err := decoder.ReadValue()
			if err != nil {
				return false
			}
			if bytes.Equal(bytes.TrimSpace(val), []byte(`"object"`)) {
				return true
			}
		default:
			if err := decoder.SkipValue(); err != nil {
				return false
			}
		}
	}
	return false
}

// strictCompatible 判断 Schema 是否满足 strict 要求
// 每个对象须设 additionalProperties 为 false 且全部属性必填，并不含 strict 不支持的组合关键字
func strictCompatible(schema any) bool {
	value, ok := schema.(map[string]any)
	if !ok {
		return false
	}
	for _, keyword := range [...]string{"allOf", "oneOf", "not", "if", "then", "else", "patternProperties", "dependentRequired", "dependentSchemas"} {
		if _, ok := value[keyword]; ok {
			return false
		}
	}
	properties, _ := value["properties"].(map[string]any)
	if value["type"] == "object" || properties != nil {
		required, _ := value["required"].([]any)
		if value["additionalProperties"] != false || len(required) != len(properties) {
			return false
		}
		for _, name := range required {
			if key, _ := name.(string); properties[key] == nil {
				return false
			}
		}
	}
	for _, child := range properties {
		if !strictCompatible(child) {
			return false
		}
	}
	for _, key := range [...]string{"$defs", "definitions"} {
		if definitions, ok := value[key].(map[string]any); ok {
			for _, child := range definitions {
				if !strictCompatible(child) {
					return false
				}
			}
		}
	}
	if anyOf, ok := value["anyOf"].([]any); ok {
		for _, child := range anyOf {
			if !strictCompatible(child) {
				return false
			}
		}
	}
	if items, ok := value["items"]; ok && !strictCompatible(items) {
		return false
	}
	return true
}

func mapResponsesTools(tools []responsesTool, choice json.RawMessage) (aistudio.Tools, error) {
	var mapped aistudio.Tools
	addDeclaration := func(declaration aistudio.FunctionDeclaration) error {
		if declaration.Name == "" {
			return fmt.Errorf("function tool name is required")
		}
		mapped.Functions = append(mapped.Functions, declaration)
		return nil
	}
	addTool := func(tool responsesTool) error {
		if tool.Type == "custom" {
			return addDeclaration(customToolDeclaration(tool.Name, tool.Description, tool.Format))
		}
		parameters := tool.Parameters
		if len(parameters) == 0 {
			parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		return addDeclaration(aistudio.FunctionDeclaration{
			Name: tool.Name, Description: tool.Description, Parameters: parameters, Strict: tool.strict(),
		})
	}
	clientSearch := false
	for _, tool := range tools {
		switch tool.Type {
		case "function", "custom":
			if err := addTool(tool); err != nil {
				return aistudio.Tools{}, err
			}
		case "local_shell", "shell", "apply_patch":
			if err := addDeclaration(shellSkills(clientToolDeclarations[tool.Type], tool.Environment)); err != nil {
				return aistudio.Tools{}, err
			}
		case "computer_use_preview", "computer":
			if err := addDeclaration(computerToolDeclaration(tool)); err != nil {
				return aistudio.Tools{}, err
			}
		case "namespace":
			if tool.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("namespace name is required")
			}
			for _, inner := range tool.Tools {
				if inner.Type != "function" && inner.Type != "custom" {
					return aistudio.Tools{}, fmt.Errorf("namespace %q tool type %q is not supported", tool.Name, inner.Type)
				}
				inner.Name = namespacedName(tool.Name, inner.Name)
				if tool.Description != "" {
					inner.Description = strings.TrimSpace(tool.Description + "\n\n" + inner.Description)
				}
				if err := addTool(inner); err != nil {
					return aistudio.Tools{}, err
				}
			}
		case "web_search", "web_search_2025_08_26", "web_search_preview", "web_search_preview_2025_03_11":
			search, err := mapSearchOptions(tool.SearchContextSize, tool.UserLocation, tool.Filters)
			if err != nil {
				return aistudio.Tools{}, err
			}
			if len(tool.SearchContentTypes) > 0 {
				search.WebSearch, search.ImageSearch = slices.Contains(tool.SearchContentTypes, "text"), slices.Contains(tool.SearchContentTypes, "image")
			}
			mapped.GoogleSearch = search
			if search.WebSearch || !search.ImageSearch {
				mapped.Google = appendUnique(mapped.Google, "google_search")
			}
			if search.ImageSearch {
				mapped.Google = appendUnique(mapped.Google, "image_search")
			}
		case "code_interpreter":
			mapped.Google = appendUnique(mapped.Google, "code_execution")
		case "url_context":
			mapped.Google = appendUnique(mapped.Google, "url_context")
		case "google_maps":
			mapped.Google = appendUnique(mapped.Google, "google_maps")
		case "image_search":
			mapped.Google = appendUnique(mapped.Google, "image_search")
		case "mcp":
			server, err := responsesMCPServer(tool)
			if err != nil {
				return aistudio.Tools{}, err
			}
			approval, err := parseMCPApproval(tool.RequireApproval)
			if err != nil {
				return aistudio.Tools{}, err
			}
			if approval.never && (server.AllowedTools == nil || len(server.AllowedTools) > 0) {
				mapped.MCPServers = append(mapped.MCPServers, server)
			}
		case "tool_search":
			if tool.Execution != "client" {
				continue
			}
			declaration := aistudio.FunctionDeclaration{Name: clientToolSearch, Description: cmp.Or(tool.Description, clientToolSearchDescription), Parameters: tool.Parameters}
			if len(declaration.Parameters) == 0 {
				declaration.Parameters = json.RawMessage(clientToolSearchParameters)
			}
			if err := addDeclaration(declaration); err != nil {
				return aistudio.Tools{}, err
			}
			clientSearch = true
		case "image_generation", "file_search", "programmatic_tool_calling", "clock":
		case "video_read":
			if tool.Execution == "client" {
				for _, name := range []string{"video_metadata", "video_read"} {
					if err := addDeclaration(clientToolDeclarations[name]); err != nil {
						return aistudio.Tools{}, err
					}
				}
			}
		default:
			return aistudio.Tools{}, fmt.Errorf("unsupported tool type %q", tool.Type)
		}
	}
	config, allowed, err := openAIToolChoice(choice)
	if err != nil {
		return aistudio.Tools{}, err
	}
	if clientSearch {
		if allowed != nil {
			for index, reference := range allowed {
				if reference.Type == "tool_search" {
					allowed[index] = toolReference{Type: "function", Name: clientToolSearch}
					config.AllowedFunctionNames = appendUnique(config.AllowedFunctionNames, clientToolSearch)
				}
			}
		} else if responsesItemType(choice) == "tool_search" {
			config = aistudio.ToolConfig{Mode: "required", AllowedFunctionNames: []string{clientToolSearch}}
		}
	}
	if allowed != nil {
		mapped = restrictAllowedTools(mapped, allowed)
		mcp := slices.ContainsFunc(tools, func(tool responsesTool) bool { return tool.Type == "mcp" })
		if config.Mode == "required" && len(mapped.Functions) == 0 && len(mapped.Google) == 0 && !mcp {
			config.Mode = "auto"
		}
	}
	mapped.ToolConfig = config
	mapped.ToolConfig.ServerSideInvocations = len(mapped.MCPServers) > 0 || slices.Contains(mapped.Google, "google_search") || slices.Contains(mapped.Google, "image_search")
	return mapped, nil
}

// responsesMCPServer 把 mcp 工具映射为 MCP 服务器连接：authorization 写为 Bearer 授权头，allowed_tools 按工具名与只读要求限定
func responsesMCPServer(tool responsesTool) (aistudio.MCPServer, error) {
	if tool.ConnectorID != "" {
		return aistudio.MCPServer{}, fmt.Errorf("mcp connector_id %q is an OpenAI hosted connector; upstream connects only to a server_url", tool.ConnectorID)
	}
	if tool.ServerLabel == "" || tool.ServerURL == "" {
		return aistudio.MCPServer{}, fmt.Errorf("mcp server_label and server_url are required")
	}
	server := aistudio.MCPServer{Name: tool.ServerLabel, URL: tool.ServerURL, Headers: maps.Clone(tool.Headers)}
	if tool.Authorization != "" {
		if server.Headers == nil {
			server.Headers = map[string]string{}
		}
		server.Headers["Authorization"] = "Bearer " + tool.Authorization
	}
	if rawJSONConfigured(tool.AllowedTools) {
		var filter struct {
			ToolNames []string `json:"tool_names"`
			ReadOnly  *bool    `json:"read_only"`
		}
		if json.Unmarshal(tool.AllowedTools, &server.AllowedTools) != nil {
			if err := json.Unmarshal(tool.AllowedTools, &filter); err != nil {
				return aistudio.MCPServer{}, fmt.Errorf("mcp allowed_tools: %w", err)
			}
			server.AllowedTools = filter.ToolNames
			server.ReadOnly = filter.ReadOnly != nil && *filter.ReadOnly
		}
	}
	return server, nil
}

// buildResponsesObjectWithContext 用与流式相同的输出累积构造非流式响应对象，prefix 排在输出首位
func buildResponsesObjectWithContext(ctx context.Context, id string, created int64, request responsesRequest, result generationResult, prefix []map[string]any) (map[string]any, error) {
	writer := newResponsesWriter(nil, id, created, request)
	writer.output.ctx = ctx
	writer.prefix = prefix
	for _, event := range result.events {
		if err := writer.live(event); err != nil {
			return nil, err
		}
	}
	if err := writer.complete(true); err != nil {
		return nil, err
	}
	return writer.response(result), nil
}

func responseShell(id string, created int64, status string, request responsesRequest) map[string]any {
	parallelToolCalls := true
	if request.ParallelToolCalls != nil {
		parallelToolCalls = *request.ParallelToolCalls
	}
	truncation := request.Truncation
	if truncation == "" {
		truncation = "disabled"
	}
	var instructions any
	if request.Instructions != "" {
		instructions = request.Instructions
	}
	text := rawJSONValue(request.Text, map[string]any{"format": map[string]string{"type": "text"}})
	reasoning := rawJSONValue(request.Reasoning, nil)
	toolChoice := rawJSONValue(request.ToolChoice, "auto")
	tools := request.Tools
	if tools == nil {
		tools = []responsesTool{}
	}
	var previousResponseID any
	if request.PreviousResponseID != "" {
		previousResponseID = request.PreviousResponseID
	}
	return map[string]any{
		"id":                   id,
		"object":               "response",
		"created_at":           created,
		"completed_at":         nil,
		"status":               status,
		"error":                nil,
		"incomplete_details":   nil,
		"instructions":         instructions,
		"metadata":             request.Metadata,
		"model":                request.Model,
		"output":               []any{},
		"output_text":          "",
		"parallel_tool_calls":  parallelToolCalls,
		"previous_response_id": previousResponseID,
		"reasoning":            reasoning,
		"temperature":          request.Temperature,
		"text":                 text,
		"tool_choice":          toolChoice,
		"tools":                tools,
		"top_p":                request.TopP,
		"truncation":           truncation,
		"max_output_tokens":    request.MaxOutputTokens,
		"max_tool_calls":       request.MaxToolCalls,
		"service_tier":         cmp.Or(request.ServiceTier, "auto"),
		"background":           request.Background,
		"usage":                nil,
	}
}

func rawJSONValue(raw json.RawMessage, defaultValue any) any {
	if !rawJSONConfigured(raw) {
		return defaultValue
	}
	var value any
	_ = json.Unmarshal(raw, &value)
	return value
}

func rawJSONConfigured(raw json.RawMessage) bool {
	value := bytes.TrimSpace(raw)
	return len(value) > 0 && string(value) != "null"
}

// responseFunctionCall 按声明的工具类型把函数调用投影为 Responses 输出项，需要批准的 MCP 工具调用投影为 mcp_approval_request 项
func responseFunctionCall(call aistudio.FunctionCall, tools []responsesTool) map[string]any {
	if label, name, ok := mcpApprovalTarget(tools, call.Name); ok {
		return map[string]any{"id": "mcpr_" + call.ID, "type": "mcp_approval_request", "server_label": label, "name": name, "arguments": string(call.Arguments)}
	}
	item := map[string]any{"id": "fc_" + call.ID, "status": "completed", "call_id": call.ID}
	switch responsesToolKind(tools, call.Name) {
	case "tool_search":
		item["id"], item["type"], item["execution"], item["arguments"] = "tsc_"+call.ID, "tool_search_call", "client", rawJSONValue(call.Arguments, map[string]any{})
		return item
	case "local_shell":
		item["type"], item["action"] = "local_shell_call", localShellAction(call.Arguments)
		return item
	case "shell":
		item["type"], item["action"], item["environment"] = "shell_call", shellAction(call.Arguments), nil
		return item
	case "apply_patch":
		item["type"], item["operation"] = "apply_patch_call", rawJSONValue(call.Arguments, map[string]any{})
		return item
	case "video_metadata", "video_read":
		arguments := map[string]any{}
		_ = json.Unmarshal(call.Arguments, &arguments)
		maps.Copy(item, arguments)
		item["type"], item["execution"] = call.Name+"_call", "client"
		return item
	case "computer_use_preview":
		item["type"], item["action"], item["pending_safety_checks"] = "computer_call", rawJSONValue(call.Arguments, map[string]any{}), []any{}
		return item
	case "computer":
		var arguments struct {
			Actions []any `json:"actions"`
		}
		_ = json.Unmarshal(call.Arguments, &arguments)
		item["type"], item["actions"], item["pending_safety_checks"] = "computer_call", arguments.Actions, []any{}
		return item
	case "custom":
		item["id"], item["type"], item["name"], item["input"] = "ctc_"+call.ID, "custom_tool_call", call.Name, customToolInput(call.Arguments)
	default:
		item["type"], item["name"], item["arguments"] = "function_call", call.Name, string(call.Arguments)
	}
	if namespace := responsesNamespace(tools, call.Name); namespace != "" {
		item["namespace"] = namespace
		item["name"] = strings.TrimPrefix(call.Name, namespace+".")
		if namespace == "collaboration" && item["type"] == "function_call" && slices.Contains(collaborationPlaintextCalls, item["name"].(string)) {
			item["encrypted_function_args"] = []string{}
		}
	}
	return item
}

// collaborationPlaintextCalls 是 Codex multi_agent_v2 collaboration 命名空间中的明文参数函数
// 输出这些函数调用时以空 encrypted_function_args 标明参数未加密
var collaborationPlaintextCalls = []string{"spawn_agent", "send_message", "followup_task"}

// namespacedName 返回命名空间中函数的声明名：默认命名空间 functions 中的函数与顶层函数相同，用原名，其余为 <命名空间>.<名>
func namespacedName(namespace, name string) string {
	if namespace == "" || namespace == "functions" {
		return name
	}
	return namespace + "." + name
}

func responsesNamespace(tools []responsesTool, name string) string {
	for _, tool := range tools {
		if tool.Type != "namespace" {
			continue
		}
		for _, inner := range tool.Tools {
			if namespacedName(tool.Name, inner.Name) == name {
				return tool.Name
			}
		}
	}
	return ""
}

func responseImageGenerationItem(responseID string, index int, media aistudio.Blob) (map[string]any, error) {
	if !strings.HasPrefix(media.MIME, "image/") {
		return nil, fmt.Errorf("Responses API cannot represent media %q without inline image data", media.MIME)
	}
	return map[string]any{
		"id":     fmt.Sprintf("ig_%s_%d", responseID, index),
		"type":   "image_generation_call",
		"status": "completed",
		"result": base64simd.EncodeToString(media.Data),
	}, nil
}

func responsesUsage(usage *aistudio.Usage) map[string]any {
	return map[string]any{
		"input_tokens":  inputTokens(usage),
		"output_tokens": outputTokens(usage),
		"total_tokens":  usage.TotalTokens,
		"input_tokens_details": map[string]any{
			"cached_tokens": usage.CachedTokens, "cache_write_tokens": 0,
		},
		"output_tokens_details": map[string]any{
			"reasoning_tokens": usage.ReasoningTokens,
		},
	}
}
