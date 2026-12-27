package api

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

func (request anthropicRequest) toGenerateRequest(id string) (aistudio.GenerateRequest, error) {
	if request.Thinking != nil {
		switch request.Thinking.Type {
		case "enabled", "adaptive", "disabled":
		default:
			return aistudio.GenerateRequest{}, fmt.Errorf("thinking.type must be enabled, adaptive or disabled")
		}
	}
	system, err := anthropicSystemText(request.System)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	contents := make([]aistudio.Content, 0, len(request.Messages))
	var reminders []aistudio.Part
	declared := request.Tools
	var known map[string]anthropicTool
	messageEffort := ""
	for _, message := range request.Messages {
		if hasJSONTokenHint(message.Content, []byte("tool_addition"), []byte("tool_removal")) {
			if known == nil {
				known = make(map[string]anthropicTool, len(request.Tools))
				for _, tool := range request.Tools {
					known[tool.Name] = tool
				}
			}
			message.Content, declared, err = anthropicToolChanges(message.Content, declared, known)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("%s message: %w", message.Role, err)
			}
		}
		if message.Role == "system" {
			if message.OutputConfig != nil && message.OutputConfig.Effort != "" {
				messageEffort = message.OutputConfig.Effort
			}
			var text string
			text, err = anthropicSystemText(message.Content)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("system message: %w", err)
			}
			if strings.TrimSpace(text) != "" {
				if len(contents) == 0 {
					if system != "" {
						system += "\n"
					}
					system += text
				} else {
					reminders = addSystemReminder(contents, reminders, text)
				}
			}
			continue
		}
		role, err := anthropicRole(message.Role)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		parts, err := anthropicParts(message.Content)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("%s message: %w", message.Role, err)
		}
		if len(parts) == 0 {
			continue
		}
		contents, reminders = appendWithReminders(contents, aistudio.Content{Role: role, Parts: parts}, reminders)
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	tools, err := mapAnthropicTools(declared, request.ToolChoice)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if tools.MCPServers, err = anthropicMCPServers(request.MCPServers, declared); err != nil {
		return aistudio.GenerateRequest{}, err
	}
	tools.ToolConfig.ServerSideInvocations = len(tools.MCPServers) > 0 || slices.Contains(tools.Google, "google_search")
	config := aistudio.GenerationConfig{
		Temperature:     request.Temperature,
		TopP:            request.TopP,
		TopK:            request.TopK,
		MaxOutputTokens: request.MaxTokens,
		StopSequences:   normalizeStopSequences(request.StopSequences),
	}
	if request.Thinking != nil && request.Thinking.Type == "enabled" {
		config.ThinkingBudget = request.Thinking.BudgetTokens
	}
	if request.Thinking == nil || request.Thinking.Type == "disabled" {
		config.HideThinking = true
	}
	if request.Thinking != nil && request.Thinking.Type == "disabled" {
		config.ReasoningEffort = "none"
	}
	format := request.OutputFormat
	if request.OutputConfig != nil {
		if request.OutputConfig.Effort != "" && config.ReasoningEffort != "none" {
			config.ReasoningEffort = request.OutputConfig.Effort
		}
		if request.OutputConfig.Format != nil {
			format = request.OutputConfig.Format
		}
	}
	if messageEffort != "" && config.ReasoningEffort != "none" {
		config.ReasoningEffort = messageEffort
	}
	if format != nil {
		if format.Type != "json_schema" {
			return aistudio.GenerateRequest{}, fmt.Errorf("unsupported output format type %q", format.Type)
		}
		config.ResponseMIMEType, config.ResponseJSONSchema = "application/json", format.Schema
	}
	return aistudio.GenerateRequest{
		ID: id, Model: request.Model, System: systemSegments(system), Contents: contents, Config: config, Tools: tools,
	}, nil
}

func anthropicSystemText(raw json.RawMessage) (string, error) {
	if !rawJSONConfigured(raw) {
		return "", nil
	}
	if text, ok := jsonscan.String(raw); ok {
		return text, nil
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", fmt.Errorf("system must be a string or text block array")
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type != "text" {
			return "", fmt.Errorf("unsupported system block type %q", block.Type)
		}
		if block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

// anthropicToolChange 表示 tool_addition 或 tool_removal 块中的单个工具项
// tool_definition 携带完整定义，tool_reference 与移除仅携带名称
type anthropicToolChange struct {
	Type       string        `json:"type"`
	Name       string        `json:"name"`
	Definition anthropicTool `json:"definition"`
}

// anthropicToolChanges 按消息中的 tool_addition 与 tool_removal 块更新工具列表并返回剩余内容块
// 块可通过 tool 指定单个工具或通过 tools 指定多个；tool_definition 记入 known，tool_reference 从 known 恢复，已声明工具不重复加入
func anthropicToolChanges(raw json.RawMessage, tools []anthropicTool, known map[string]anthropicTool) (json.RawMessage, []anthropicTool, error) {
	if !hasJSONTokenHint(raw, []byte("tool_addition"), []byte("tool_removal")) {
		return raw, tools, nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return raw, tools, nil
	}
	kept := make([]json.RawMessage, 0, len(blocks))
	for _, rawBlock := range blocks {
		var block struct {
			Type  string                `json:"type"`
			Tool  *anthropicToolChange  `json:"tool"`
			Tools []anthropicToolChange `json:"tools"`
		}
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			return nil, nil, err
		}
		if block.Type != "tool_addition" && block.Type != "tool_removal" {
			kept = append(kept, rawBlock)
			continue
		}
		changes := block.Tools
		if block.Tool != nil {
			changes = append(changes, *block.Tool)
		}
		for _, change := range changes {
			if block.Type == "tool_removal" {
				tools = slices.DeleteFunc(slices.Clone(tools), func(tool anthropicTool) bool { return tool.Name == change.Name })
				continue
			}
			tool, ok := change.Definition, change.Type == "tool_definition"
			if ok {
				known[tool.Name] = tool
			} else if change.Type == "tool_reference" {
				tool, ok = known[change.Name]
			}
			if ok && !slices.ContainsFunc(tools, func(declared anthropicTool) bool { return declared.Name == tool.Name }) {
				tools = append(slices.Clip(tools), tool)
			}
		}
	}
	if len(kept) == len(blocks) {
		return raw, tools, nil
	}
	content, err := json.Marshal(kept)
	return content, tools, err
}

func anthropicRole(role string) (aistudio.Role, error) {
	switch role {
	case "user":
		return aistudio.RoleUser, nil
	case "assistant":
		return aistudio.RoleAssistant, nil
	default:
		return "", fmt.Errorf("unsupported message role %q", role)
	}
}

type anthropicPartBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Signature string          `json:"signature"`
	Source    jsonSlice       `json:"source"`
	Title     string          `json:"title"`
	Context   string          `json:"context"`
	FileID    string          `json:"file_id"`
}

// anthropicParts 转换消息块并保留工具调用的思考签名；块解码失败时先转换其前的块，再返回该块的解码错误
func anthropicParts(raw json.RawMessage) ([]aistudio.Part, error) {
	if text, ok := jsonscan.String(raw); ok || string(raw) == "null" {
		if text == "" {
			return nil, nil
		}
		return []aistudio.Part{{Text: text}}, nil
	}
	var blocks []anthropicPartBlock
	decodeErr := jsonscan.Unmarshal(raw, &blocks)
	if decodeErr != nil {
		var rawBlocks []json.RawMessage
		if err := json.Unmarshal(raw, &rawBlocks); err != nil {
			return nil, fmt.Errorf("content must be a string or block array")
		}
		blocks = make([]anthropicPartBlock, 0, len(rawBlocks))
		for _, rawBlock := range rawBlocks {
			var block anthropicPartBlock
			if decodeErr = json.Unmarshal(rawBlock, &block); decodeErr != nil {
				break
			}
			blocks = append(blocks, block)
		}
	}
	parts := make([]aistudio.Part, 0, len(blocks))
	pendingSignature := ""
	flushPendingSignature := func() {
		if pendingSignature == "" {
			return
		}
		parts = append(parts, aistudio.Part{ThoughtSignature: pendingSignature})
		pendingSignature = ""
	}
	for index := range blocks {
		block := blocks[index]
		blocks[index] = anthropicPartBlock{}
		switch block.Type {
		case "text":
			if block.Text == "" {
				continue
			}
			flushPendingSignature()
			parts = append(parts, aistudio.Part{Text: block.Text})
		case "thinking":
			flushPendingSignature()
			pendingSignature = block.Signature
		case "redacted_thinking":
			flushPendingSignature()
			if block.Data == "" {
				return nil, fmt.Errorf("redacted_thinking data is required")
			}
			pendingSignature = block.Data
		case "image", "document":
			flushPendingSignature()
			if !rawJSONConfigured(json.RawMessage(block.Source)) {
				return nil, fmt.Errorf("%s source is required", block.Type)
			}
			var source struct {
				Type      string          `json:"type"`
				MediaType string          `json:"media_type"`
				Data      jsonSlice       `json:"data"`
				URL       string          `json:"url"`
				FileID    string          `json:"file_id"`
				Content   json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(block.Source, &source); err != nil {
				return nil, fmt.Errorf("%s source: %w", block.Type, err)
			}
			block.Source = nil
			if block.Context != "" {
				parts = append(parts, aistudio.Part{Text: block.Context})
			}
			switch source.Type {
			case "base64":
				rawData, err := source.Data.stringBytes()
				source.Data = nil
				if err != nil {
					return nil, fmt.Errorf("%s source data: %w", block.Type, err)
				}
				data, err := decodeBase64Bytes(rawData)
				if err != nil {
					return nil, fmt.Errorf("%s source data: %w", block.Type, err)
				}
				if len(data) == 0 {
					return nil, fmt.Errorf("%s source data must not be empty", block.Type)
				}
				mediaType, data := normalizeImagePayload(attachmentMIME(source.MediaType, block.Title, data), data)
				parts = append(parts, aistudio.Part{InlineData: aistudio.NewBlob(mediaType, data), DisplayName: block.Title})
			case "url":
				if media, ok := aistudio.ExternalMediaForURL(source.URL); ok {
					parts = append(parts, aistudio.Part{ExternalMedia: media, DisplayName: block.Title})
				} else {
					if strings.TrimSpace(source.URL) == "" {
						return nil, fmt.Errorf("%s source URL is required", block.Type)
					}
					parts = append(parts, aistudio.Part{File: &aistudio.FileRef{ID: strings.TrimSpace(source.URL), MIME: source.MediaType}})
				}
			case "text":
				if source.Data.hasString() {
					var text string
					if err := json.Unmarshal(source.Data, &text); err != nil {
						return nil, fmt.Errorf("%s source: %w", block.Type, err)
					}
					if text != "" {
						parts = append(parts, aistudio.Part{Text: text})
					}
				}
			case "content":
				nested, err := anthropicParts(source.Content)
				if err != nil {
					return nil, fmt.Errorf("%s source content: %w", block.Type, err)
				}
				parts = append(parts, nested...)
			case "file":
				parts = append(parts, aistudio.Part{File: &aistudio.FileRef{ID: source.FileID}})
			default:
				return nil, fmt.Errorf("unsupported source type %q", source.Type)
			}
		case "tool_use":
			input := block.Input
			if len(input) == 0 {
				input = json.RawMessage(`{}`)
			}
			parts = append(parts, aistudio.Part{FunctionCall: &aistudio.FunctionCall{
				ID: block.ID, Name: block.Name, Arguments: input, ThoughtSignature: pendingSignature,
			}})
			pendingSignature = ""
		case "tool_result":
			flushPendingSignature()
			content, media, err := functionResultParts(block.Content, block.IsError, anthropicParts)
			if err != nil {
				return nil, fmt.Errorf("tool_result: %w", err)
			}
			parts = append(parts, aistudio.Part{FunctionResult: &aistudio.FunctionResult{
				ID: block.ToolUseID, Content: content,
			}})
			parts = append(parts, media...)
		case "search_result":
			flushPendingSignature()
			var source string
			_ = json.Unmarshal(block.Source, &source)
			nested, err := anthropicParts(block.Content)
			if err != nil {
				return nil, fmt.Errorf("search_result content: %w", err)
			}
			parts = append(parts, aistudio.Part{Text: "Search result: " + block.Title + "\n" + source})
			parts = append(parts, nested...)
		case "server_tool_use", "mcp_tool_use":
			if block.Type == "server_tool_use" && block.Name == "code_execution" {
				var input struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(block.Input, &input); err != nil {
					return nil, fmt.Errorf("server_tool_use input: %w", err)
				}
				parts = append(parts, aistudio.Part{ExecutableCode: &aistudio.ExecutableCode{
					ID: strings.TrimPrefix(block.ID, "srvtoolu_"), Language: "PYTHON", Code: input.Code,
				}, ThoughtSignature: pendingSignature})
				pendingSignature = ""
				continue
			}
			flushPendingSignature()
			parts = append(parts, aistudio.Part{Text: "Server tool call " + block.Name + ": " + string(block.Input)})
		case "web_fetch_tool_result":
			flushPendingSignature()
			var result struct {
				URL       string          `json:"url"`
				ErrorCode string          `json:"error_code"`
				Content   json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(block.Content, &result); err != nil {
				return nil, fmt.Errorf("web_fetch_tool_result content: %w", err)
			}
			if result.ErrorCode != "" {
				parts = append(parts, aistudio.Part{Text: "Web fetch failed: " + result.ErrorCode})
			} else {
				document, err := anthropicParts(json.RawMessage("[" + string(result.Content) + "]"))
				if err != nil {
					return nil, fmt.Errorf("web_fetch_tool_result content: %w", err)
				}
				parts = append(parts, aistudio.Part{Text: "Web fetch: " + result.URL})
				parts = append(parts, document...)
			}
		case "code_execution_tool_result":
			var content struct {
				Type       string `json:"type"`
				Stdout     string `json:"stdout"`
				Stderr     string `json:"stderr"`
				ReturnCode int    `json:"return_code"`
				ErrorCode  string `json:"error_code"`
			}
			if err := json.Unmarshal(block.Content, &content); err != nil {
				return nil, fmt.Errorf("code_execution_tool_result content: %w", err)
			}
			result := &aistudio.CodeExecutionResult{ID: strings.TrimPrefix(block.ToolUseID, "srvtoolu_"), Outcome: "OUTCOME_OK", Output: content.Stdout}
			switch {
			case content.Type == "code_execution_tool_result_error" && content.ErrorCode == "execution_time_exceeded":
				result.Outcome, result.Output = "OUTCOME_DEADLINE_EXCEEDED", ""
			case content.Type == "code_execution_tool_result_error":
				result.Outcome, result.Output = "OUTCOME_FAILED", content.ErrorCode
			case content.ReturnCode != 0:
				result.Outcome, result.Output = "OUTCOME_FAILED", content.Stderr+content.Stdout
			}
			parts = append(parts, aistudio.Part{CodeExecutionResult: result, ThoughtSignature: pendingSignature})
			pendingSignature = ""
		case "bash_code_execution_tool_result", "text_editor_code_execution_tool_result", "tool_search_tool_result", "advisor_tool_result", "mcp_tool_result":
			flushPendingSignature()
			parts = append(parts, aistudio.Part{Text: "Server tool result " + block.Type + ": " + string(block.Content)})
		case "container_upload":
			flushPendingSignature()
			parts = append(parts, aistudio.Part{File: &aistudio.FileRef{ID: block.FileID}})
		default:
			return nil, fmt.Errorf("unsupported content block type %q", block.Type)
		}
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	flushPendingSignature()
	return parts, nil
}

func mapAnthropicTools(tools []anthropicTool, choice json.RawMessage) (aistudio.Tools, error) {
	config, err := anthropicToolChoice(choice)
	if err != nil {
		return aistudio.Tools{}, err
	}
	var mapped aistudio.Tools
	// chosen 是 tool_choice 指定的 server tool 对应的 Google 工具
	chosen := ""
	server := func(tool anthropicTool, google string) {
		mapped.Google = appendUnique(mapped.Google, google)
		if len(config.AllowedFunctionNames) == 1 && config.AllowedFunctionNames[0] == tool.Name {
			chosen = google
		}
	}
	for _, tool := range tools {
		typeName := strings.ToLower(tool.Type)
		switch {
		case strings.HasPrefix(typeName, "web_search_"):
			search, err := mapSearchOptions("", tool.UserLocation, nil)
			if err != nil {
				return aistudio.Tools{}, err
			}
			if search.AllowedDomains, err = anthropicDomains(tool.AllowedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_search allowed_domains: %w", err)
			}
			if search.BlockedDomains, err = anthropicDomains(tool.BlockedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_search blocked_domains: %w", err)
			}
			mapped.GoogleSearch = search
			server(tool, "google_search")
		case typeName == "image_search":
			server(tool, "image_search")
		case strings.HasPrefix(typeName, "web_fetch_"):
			var fetch aistudio.URLContextOptions
			var err error
			if fetch.AllowedDomains, err = anthropicDomains(tool.AllowedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_fetch allowed_domains: %w", err)
			}
			if fetch.BlockedDomains, err = anthropicDomains(tool.BlockedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_fetch blocked_domains: %w", err)
			}
			if len(fetch.AllowedDomains) > 0 || len(fetch.BlockedDomains) > 0 {
				mapped.URLContext = &fetch
			}
			server(tool, "url_context")
		case strings.HasPrefix(typeName, "code_execution_"):
			server(tool, "code_execution")
		case strings.HasPrefix(typeName, "tool_search_tool_"), strings.HasPrefix(typeName, "advisor_"), strings.Contains(typeName, "toolset"):
		case strings.HasPrefix(typeName, "bash_"), strings.HasPrefix(typeName, "text_editor_"), strings.HasPrefix(typeName, "memory_"), strings.HasPrefix(typeName, "computer_"):
			declaration, err := anthropicClientTool(tool, typeName)
			if err != nil {
				return aistudio.Tools{}, err
			}
			mapped.Functions = append(mapped.Functions, declaration)
		case typeName == "url_context":
			server(tool, "url_context")
		case typeName == "google_maps":
			server(tool, "google_maps")
		case typeName == "", typeName == "custom":
			if tool.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("tool name is required")
			}
			var strict bool
			if raw := tool.Strict; rawJSONConfigured(raw) {
				if err := json.Unmarshal(raw, &strict); err != nil {
					return aistudio.Tools{}, fmt.Errorf("tool strict must be a boolean")
				}
			}
			parameters := tool.InputSchema
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			mapped.Functions = append(mapped.Functions, aistudio.FunctionDeclaration{
				Name: tool.Name, Description: tool.Description, Parameters: parameters, Strict: strict,
			})
		default:
			return aistudio.Tools{}, fmt.Errorf("unsupported tool type %q", tool.Type)
		}
	}
	if chosen != "" {
		config.AllowedFunctionNames, mapped.Functions, mapped.Google = nil, nil, []string{chosen}
		if chosen != "google_search" {
			mapped.GoogleSearch = nil
		}
		if chosen != "url_context" {
			mapped.URLContext = nil
		}
	}
	mapped.ToolConfig = config
	return mapped, nil
}

// anthropicMCPServers 将 mcp_servers 映射为上游直连的 MCP 服务器列表
// authorization_token 写为 Bearer 授权头
// 被 mcp_toolset 引用的服务器按 default_config 与 configs 过滤工具，其余按 tool_configuration 处理
func anthropicMCPServers(servers []anthropicMCPServer, tools []anthropicTool) ([]aistudio.MCPServer, error) {
	type toolConfig struct {
		Enabled *bool `json:"enabled"`
	}
	var toolsets map[string]anthropicTool
	for _, tool := range tools {
		if tool.Type != "mcp_toolset" {
			continue
		}
		var name string
		if err := json.Unmarshal(tool.MCPServerName, &name); err != nil || name == "" {
			return nil, fmt.Errorf("mcp_toolset requires mcp_server_name")
		}
		if !slices.ContainsFunc(servers, func(server anthropicMCPServer) bool { return server.Name == name }) {
			return nil, fmt.Errorf("mcp_toolset references unknown MCP server %q", name)
		}
		if toolsets == nil {
			toolsets = make(map[string]anthropicTool)
		}
		toolsets[name] = tool
	}
	if len(servers) == 0 {
		return nil, nil
	}
	mapped := make([]aistudio.MCPServer, 0, len(servers))
	for _, server := range servers {
		if server.Type != "url" || server.Name == "" || server.URL == "" {
			return nil, fmt.Errorf("mcp_servers entries require type url, name and url")
		}
		entry := aistudio.MCPServer{Name: server.Name, URL: server.URL}
		if server.AuthorizationToken != "" {
			entry.Headers = map[string]string{"Authorization": "Bearer " + server.AuthorizationToken}
		}
		if toolset, ok := toolsets[server.Name]; ok {
			var defaults toolConfig
			var configs map[string]toolConfig
			if rawJSONConfigured(toolset.DefaultConfig) {
				if err := json.Unmarshal(toolset.DefaultConfig, &defaults); err != nil {
					return nil, fmt.Errorf("mcp_toolset default_config: %w", err)
				}
			}
			if rawJSONConfigured(toolset.Configs) {
				if err := json.Unmarshal(toolset.Configs, &configs); err != nil {
					return nil, fmt.Errorf("mcp_toolset configs: %w", err)
				}
			}
			enabled := defaults.Enabled == nil || *defaults.Enabled
			for name, config := range configs {
				switch {
				case config.Enabled == nil || *config.Enabled == enabled:
				case enabled:
					entry.DisabledTools = append(entry.DisabledTools, name)
				default:
					entry.AllowedTools = append(entry.AllowedTools, name)
				}
			}
			if !enabled && len(entry.AllowedTools) == 0 {
				continue
			}
			slices.Sort(entry.AllowedTools)
		} else if config := server.ToolConfiguration; config != nil {
			if config.Enabled != nil && !*config.Enabled {
				continue
			}
			entry.AllowedTools = config.AllowedTools
		}
		mapped = append(mapped, entry)
	}
	return mapped, nil
}

// anthropicServerToolNames 返回 server tool 的规定名字到客户端声明名字的映射，只含两者不同的
func anthropicServerToolNames(tools []anthropicTool) map[string]string {
	names := map[string]string{}
	for _, tool := range tools {
		for _, name := range []string{"web_search", "web_fetch", "code_execution"} {
			if strings.HasPrefix(strings.ToLower(tool.Type), name+"_") && tool.Name != "" && tool.Name != name {
				names[name] = tool.Name
			}
		}
	}
	return names
}

func anthropicDomains(raw json.RawMessage) ([]string, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	var domains []string
	if err := json.Unmarshal(raw, &domains); err != nil {
		return nil, fmt.Errorf("must be an array of strings")
	}
	return domains, nil
}

// anthropicClientTool 将 Anthropic 定义的客户端工具映射为固定参数的函数声明
func anthropicClientTool(tool anthropicTool, typeName string) (aistudio.FunctionDeclaration, error) {
	if tool.Name == "" {
		return aistudio.FunctionDeclaration{}, fmt.Errorf("tool name is required")
	}
	declaration := aistudio.FunctionDeclaration{Name: tool.Name}
	switch {
	case strings.HasPrefix(typeName, "bash_"):
		declaration.Description = "Run a shell command in a persistent bash session. Set restart to true to restart the session."
		declaration.Parameters = json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"restart":{"type":"boolean"}}}`)
	case strings.HasPrefix(typeName, "text_editor_"):
		commands := `"view","create","str_replace","insert"`
		if typeName == "text_editor_20241022" || typeName == "text_editor_20250124" {
			commands += `,"undo_edit"`
		}
		declaration.Description = "View, create and edit text files. view reads a file or lists a directory, create writes file_text, str_replace replaces old_str with new_str, insert adds insert_text after insert_line."
		declaration.Parameters = json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","enum":[` + commands + `]},"path":{"type":"string"},"file_text":{"type":"string"},"old_str":{"type":"string"},"new_str":{"type":"string"},"insert_line":{"type":"integer"},"insert_text":{"type":"string"},"view_range":{"type":"array","items":{"type":"integer"}}},"required":["command","path"]}`)
	case strings.HasPrefix(typeName, "computer_"):
		var width, height int64
		if json.Unmarshal(tool.DisplayWidthPx, &width) != nil || json.Unmarshal(tool.DisplayHeightPx, &height) != nil {
			return aistudio.FunctionDeclaration{}, fmt.Errorf("tool type %q requires integer display_width_px and display_height_px", tool.Type)
		}
		var zoom bool
		_ = json.Unmarshal(tool.EnableZoom, &zoom)
		declaration.Description, declaration.Parameters = anthropicComputerTool(typeName, width, height, zoom)
	default:
		declaration.Description = "Read and write persistent memory files in the /memories directory. view reads a file or lists a directory, create writes file_text, str_replace replaces old_str with new_str, insert adds insert_text after insert_line, delete removes path, rename moves old_path to new_path."
		declaration.Parameters = json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","enum":["view","create","str_replace","insert","delete","rename"]},"path":{"type":"string"},"file_text":{"type":"string"},"old_str":{"type":"string"},"new_str":{"type":"string"},"insert_line":{"type":"integer"},"insert_text":{"type":"string"},"view_range":{"type":"array","items":{"type":"integer"}},"old_path":{"type":"string"},"new_path":{"type":"string"}},"required":["command"]}`)
	}
	return declaration, nil
}

// anthropicComputerTool 返回 computer 工具的函数说明与参数 Schema
// computer_20241022 仅含十个基础动作，后续版本追加点击坐标与修饰键、滚动、按住与等待；enable_zoom 为真时追加 zoom
func anthropicComputerTool(typeName string, width, height int64, zoom bool) (string, json.RawMessage) {
	actions := []string{"key", "type", "mouse_move", "left_click", "left_click_drag", "right_click", "middle_click", "double_click", "screenshot", "cursor_position"}
	point := map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 2, "maxItems": 2}
	properties := map[string]any{"coordinate": point, "start_coordinate": point, "text": map[string]any{"type": "string"}}
	description := fmt.Sprintf("Use a mouse and keyboard to interact with a computer and take screenshots. The screen is %dx%d pixels; coordinate and start_coordinate are [x, y] pixel positions from the top-left corner. screenshot captures the screen, cursor_position reports the cursor position, mouse_move moves the cursor to coordinate, left_click_drag drags from start_coordinate to coordinate, type types text, key presses the key or key combination in text such as Return or ctrl+s.", width, height)
	if typeName == "computer_20241022" {
		description += " left_click, right_click, middle_click and double_click click at the current cursor position."
	} else {
		actions = append(actions, "triple_click", "left_mouse_down", "left_mouse_up", "scroll", "hold_key", "wait")
		properties["scroll_direction"] = map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}}
		properties["scroll_amount"] = map[string]any{"type": "integer"}
		properties["duration"] = map[string]any{"type": "number"}
		properties["key"] = map[string]any{"type": "string"}
		description += " left_click, right_click, middle_click, double_click and triple_click click at coordinate or at the current cursor position while holding the modifier keys in key, left_mouse_down and left_mouse_up press and release the left button at the cursor, scroll turns the wheel scroll_amount clicks in scroll_direction at coordinate while holding the modifier keys in text, hold_key holds the key in text for duration seconds, wait pauses for duration seconds."
	}
	if zoom {
		actions = append(actions, "zoom")
		properties["region"] = map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 4, "maxItems": 4}
		description += " zoom shows region [x0, y0, x1, y1] of the screen at full resolution."
	}
	properties["action"] = map[string]any{"type": "string", "enum": actions}
	parameters, _ := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": []string{"action"}})
	return description, parameters
}

func anthropicToolChoice(raw json.RawMessage) (aistudio.ToolConfig, error) {
	if !rawJSONConfigured(raw) {
		return aistudio.ToolConfig{Mode: "auto"}, nil
	}
	var choice struct {
		Type            string `json:"type"`
		Name            string `json:"name"`
		DisableParallel *bool  `json:"disable_parallel_tool_use"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil {
		return aistudio.ToolConfig{}, fmt.Errorf("invalid tool_choice: %w", err)
	}
	config := aistudio.ToolConfig{}
	if choice.DisableParallel != nil {
		parallel := !*choice.DisableParallel
		config.ParallelCalls = &parallel
	}
	switch choice.Type {
	case "auto":
		config.Mode = "auto"
	case "none":
		config.Mode = "none"
	case "any":
		config.Mode = "required"
	case "tool":
		if choice.Name == "" {
			return aistudio.ToolConfig{}, fmt.Errorf("tool_choice name is required")
		}
		config.Mode, config.AllowedFunctionNames = "required", []string{choice.Name}
	default:
		return aistudio.ToolConfig{}, fmt.Errorf("unsupported tool_choice type %q", choice.Type)
	}
	return config, nil
}
