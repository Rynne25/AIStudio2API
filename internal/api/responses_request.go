package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func responsesInputItems(input splitInput, responseID string) []storedItem {
	items := input.items
	fromArray := input.array
	if !fromArray {
		var text string
		if json.Unmarshal(input.raw, &text) != nil {
			return nil
		}
		encoded, _ := json.Marshal(map[string]string{"role": "user", "content": text})
		items = []json.RawMessage{encoded}
	}
	stored := make([]storedItem, 0, len(items))
	for index, rawItem := range items {
		var itemType, itemID, itemRole, itemStatus string
		var itemContent json.RawMessage
		var haveParsed bool
		if fromArray && input.parsedOK[index] {
			p := input.parsed[index]
			itemType, itemID, itemRole, itemStatus, itemContent = p.Type, p.ID, p.Role, p.Status, json.RawMessage(p.Content)
			haveParsed = true
		}
		if haveParsed && itemID != "" && itemType != "" {
			if itemType != "message" {
				stored = append(stored, storedItem{ID: itemID, Raw: rawItem})
				continue
			}
			trimmedContent := bytes.TrimSpace(itemContent)
			if itemStatus != "" && (len(trimmedContent) == 0 || trimmedContent[0] != '"') {
				stored = append(stored, storedItem{ID: itemID, Raw: rawItem})
				continue
			}
		}
		var item map[string]json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil {
			continue
		}
		if !haveParsed {
			var head struct {
				Type    string          `json:"type"`
				ID      string          `json:"id"`
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(rawItem, &head) != nil {
				continue
			}
			itemType, itemID, itemRole, itemContent = head.Type, head.ID, head.Role, head.Content
		}
		if itemType == "" || itemType == "message" {
			item["type"] = json.RawMessage(`"message"`)
			trimmedContent := bytes.TrimSpace(itemContent)
			if len(trimmedContent) >= 2 && trimmedContent[0] == '"' {
				if !bytes.ContainsAny(trimmedContent, "<>&") {
					var buf []byte
					if itemRole == "assistant" {
						buf = make([]byte, 0, len(trimmedContent)+68)
						buf = append(buf, `[{"annotations":[],"logprobs":[],"text":`...)
						buf = append(buf, trimmedContent...)
						buf = append(buf, `,"type":"output_text"}]`...)
					} else {
						buf = make([]byte, 0, len(trimmedContent)+32)
						buf = append(buf, `[{"text":`...)
						buf = append(buf, trimmedContent...)
						buf = append(buf, `,"type":"input_text"}]`...)
					}
					item["content"] = buf
				} else {
					var content string
					if json.Unmarshal(trimmedContent, &content) == nil {
						part := map[string]any{"type": "input_text", "text": content}
						if itemRole == "assistant" {
							part = map[string]any{"type": "output_text", "text": content, "annotations": []any{}, "logprobs": []any{}}
						}
						item["content"], _ = json.Marshal([]any{part})
					}
				}
			}
			if _, exists := item["status"]; !exists {
				item["status"] = json.RawMessage(`"completed"`)
			}
		}
		if itemID == "" {
			prefix := "item"
			if itemType == "" || itemType == "message" {
				prefix = "msg"
			}
			itemID = prefix + "_" + responseID + "_" + strconv.Itoa(index)
			item["id"] = strconv.AppendQuote(nil, itemID)
		}
		encoded, _ := json.Marshal(item)
		stored = append(stored, storedItem{ID: itemID, Raw: encoded})
	}
	return stored
}

func responseHistoryOutput(result generationResult) aistudio.Content {
	var output aistudio.Output
	for _, event := range result.events {
		output.Add(event)
	}
	return output.History()
}

func (request responsesRequest) toGenerateRequest(id string) (aistudio.GenerateRequest, []string, error) {
	switch request.Truncation {
	case "", "disabled", "auto":
	default:
		return aistudio.GenerateRequest{}, nil, fmt.Errorf("unsupported truncation %q", request.Truncation)
	}
	input := request.inputItems()
	contents, inlineInstructions, err := responsesContentsWithHistory(input, request.hasHistory)
	if err != nil {
		return aistudio.GenerateRequest{}, nil, err
	}
	instructions := request.instructions(inlineInstructions)
	declared, configuredEffort := responsesInputConfig(request.Tools, input)
	tools, err := mapResponsesTools(declared, request.ToolChoice)
	if err != nil {
		return aistudio.GenerateRequest{}, nil, err
	}
	if request.MaxToolCalls != nil && (len(tools.Google) > 0 || len(tools.MCPServers) > 0) {
		instructions = append(instructions, fmt.Sprintf("Make at most %d built-in tool calls in this response.", *request.MaxToolCalls))
	}
	var files []aistudio.Part
	for _, tool := range request.Tools {
		if tool.Type != "code_interpreter" {
			continue
		}
		ids, err := responsesContainerFiles(tool.Container)
		if err != nil {
			return aistudio.GenerateRequest{}, nil, err
		}
		for _, id := range ids {
			files = append(files, aistudio.Part{File: &aistudio.FileRef{ID: id}})
		}
	}
	if len(files) > 0 {
		index := len(contents) - 1
		for index >= 0 && contents[index].Role != aistudio.RoleUser {
			index--
		}
		if index < 0 {
			contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: files})
		} else {
			contents[index].Parts = append(contents[index].Parts, files...)
		}
	}
	tools.ToolConfig.ParallelCalls = request.ParallelToolCalls
	config := aistudio.GenerationConfig{
		Temperature:     request.Temperature,
		TopP:            request.TopP,
		MaxOutputTokens: request.MaxOutputTokens,
		HideThinking:    true,
	}
	if rawJSONConfigured(request.Reasoning) {
		var reasoning struct {
			Effort          string `json:"effort"`
			Summary         string `json:"summary"`
			GenerateSummary string `json:"generate_summary"`
		}
		if err := json.Unmarshal(request.Reasoning, &reasoning); err != nil {
			return aistudio.GenerateRequest{}, nil, fmt.Errorf("invalid reasoning: %w", err)
		}
		config.ReasoningEffort = reasoning.Effort
		summary := cmp.Or(reasoning.Summary, reasoning.GenerateSummary)
		config.HideThinking = summary == "" || summary == "none"
	}
	if configuredEffort != "" {
		config.ReasoningEffort = configuredEffort
	}
	if rawJSONConfigured(request.Text) {
		var text struct {
			Format struct {
				Type        string          `json:"type"`
				Description string          `json:"description"`
				Schema      json.RawMessage `json:"schema"`
			} `json:"format"`
		}
		if err := json.Unmarshal(request.Text, &text); err != nil {
			return aistudio.GenerateRequest{}, nil, fmt.Errorf("invalid text config: %w", err)
		}
		switch text.Format.Type {
		case "json_object":
			config.ResponseMIMEType = "application/json"
		case "json_schema":
			config.ResponseMIMEType = "application/json"
			schema, err := describedSchema(text.Format.Schema, text.Format.Description)
			if err != nil {
				return aistudio.GenerateRequest{}, nil, fmt.Errorf("invalid text format json_schema: %w", err)
			}
			config.ResponseJSONSchema = schema
		case "", "text":
		default:
			return aistudio.GenerateRequest{}, nil, fmt.Errorf("unsupported text format %q", text.Format.Type)
		}
	}
	return aistudio.GenerateRequest{
		ID:          id,
		Model:       request.Model,
		System:      systemSegments(strings.Join(instructions, "\n")),
		Contents:    contents,
		Config:      config,
		Tools:       tools,
		Truncate:    request.Truncation == "auto",
		ServiceTier: openAIServiceTier(request.ServiceTier),
	}, inlineInstructions, nil
}

func responsesContents(input splitInput) ([]aistudio.Content, []string, error) {
	return responsesContentsWithHistory(input, false)
}

// responsesContentsWithHistory 把 Responses 输入项转换为规范轮次与开头系统指令
// hasHistory 为真或已有对话轮次之后的 system 与 developer 消息按出现位置转为当轮提醒
func responsesContentsWithHistory(input splitInput, hasHistory bool) ([]aistudio.Content, []string, error) {
	if !input.array {
		if !rawJSONConfigured(input.raw) {
			return nil, nil, nil
		}
		var text string
		if err := json.Unmarshal(input.raw, &text); err != nil {
			return nil, nil, fmt.Errorf("input must be a string or item array")
		}
		return []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: text}}}}, nil, nil
	}
	items, heads, parsed, parsedOK := input.items, input.heads, input.parsed, input.parsedOK
	if input.hasType("compaction") {
		window, err := splitCompaction(items)
		if err != nil {
			return nil, nil, err
		}
		items = window.items()
		heads, parsed, parsedOK = parseResponsesInputItems(items)
	}
	contents := make([]aistudio.Content, 0, len(items))
	var instructions []string
	var systemMedia []aistudio.Part
	var reminders []aistudio.Part
	pendingSignature := ""
	for index, rawItem := range items {
		var item responsesInputItem
		switch kind := heads[index].Type; kind {
		case "compaction_trigger":
			if index != len(items)-1 {
				return nil, nil, fmt.Errorf("compaction_trigger must be the final input item")
			}
			continue
		case "additional_tools", "configuration_update":
			continue
		case "tool_search_call", "tool_search_output":
			var search struct {
				CallID    string          `json:"call_id"`
				Execution string          `json:"execution"`
				Status    string          `json:"status"`
				Arguments json.RawMessage `json:"arguments"`
				Tools     []responsesTool `json:"tools"`
			}
			if err := json.Unmarshal(rawItem, &search); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", kind, err)
			}
			if search.Execution != "client" {
				pendingSignature = ""
				content, err := responsesHostedItem(kind, rawItem)
				if err != nil {
					return nil, nil, fmt.Errorf("%s: %w", kind, err)
				}
				contents, reminders = appendWithReminders(contents, content, reminders)
				continue
			}
			if kind == "tool_search_call" {
				arguments := search.Arguments
				var text string
				if json.Unmarshal(arguments, &text) == nil {
					arguments = json.RawMessage(text)
				}
				contents, reminders = appendWithReminders(contents, aistudio.Content{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{FunctionCall: &aistudio.FunctionCall{
					ID: search.CallID, Name: clientToolSearch, Arguments: functionCallArguments(string(arguments)), ThoughtSignature: pendingSignature,
				}}}}, reminders)
				pendingSignature = ""
				continue
			}
			pendingSignature = ""
			names := make([]string, 0, len(search.Tools))
			for _, tool := range search.Tools {
				if tool.Type != "namespace" {
					names = append(names, tool.Name)
				}
				for _, member := range tool.Tools {
					names = append(names, namespacedName(tool.Name, member.Name))
				}
			}
			output, _ := json.Marshal(map[string]any{"status": cmp.Or(search.Status, "completed"), "tools": names})
			contents, reminders = appendWithReminders(contents, aistudio.Content{Role: aistudio.RoleTool, Parts: []aistudio.Part{{FunctionResult: &aistudio.FunctionResult{
				ID: search.CallID, Name: clientToolSearch, Content: output,
			}}}}, reminders)
			continue
		case "web_search_call", "code_interpreter_call", "image_generation_call", "file_search_call",
			"mcp_call", "mcp_list_tools", "mcp_approval_request", "mcp_approval_response", "program", "program_output",
			"clock_call", "clock_call_output", "reasoning_deadline", "current_time_reminder",
			"video_metadata_call", "video_metadata_call_output", "video_read_call", "video_read_call_output":
			if content, ok, err := clientVideoItem(kind, rawItem, pendingSignature); ok {
				if err != nil {
					return nil, nil, fmt.Errorf("%s: %w", kind, err)
				}
				contents, reminders = appendWithReminders(contents, content, reminders)
				pendingSignature = ""
				continue
			}
			pendingSignature = ""
			content, err := responsesHostedItem(kind, rawItem)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", kind, err)
			}
			contents, reminders = appendWithReminders(contents, content, reminders)
			continue
		default:
			if parsedOK[index] {
				item = parsed[index]
			} else if err := json.Unmarshal(rawItem, &item); err != nil {
				return nil, nil, fmt.Errorf("input item: %w", err)
			}
		}
		item.Name = namespacedName(item.Namespace, item.Name)
		call := aistudio.FunctionCall{ID: item.CallID, Name: item.Name, ThoughtSignature: pendingSignature}
		switch item.Type {
		case "", "message":
			pendingSignature = ""
			if item.Role == "system" || item.Role == "developer" {
				parts, err := openAIContentParts(json.RawMessage(item.Content))
				if err != nil {
					return nil, nil, fmt.Errorf("%s message: %w", item.Role, err)
				}
				var texts []string
				var media []aistudio.Part
				for _, part := range parts {
					if part.Text == "" {
						media = append(media, part)
					} else {
						texts = append(texts, part.Text)
					}
				}
				text := strings.Join(texts, "\n")
				if !hasHistory && len(contents) == 0 {
					systemMedia = append(systemMedia, media...)
					if text != "" {
						instructions = append(instructions, text)
					}
				} else {
					var mid []aistudio.Part
					if text != "" {
						mid = append(mid, aistudio.Part{Text: "<system-reminder>\n" + text + "\n</system-reminder>"})
					}
					mid = append(mid, media...)
					reminders = addSystemReminderParts(contents, reminders, mid)
				}
				continue
			}
			role, err := openAIRole(item.Role)
			if err != nil {
				return nil, nil, err
			}
			parts, err := openAIContentParts(json.RawMessage(item.Content))
			if err != nil {
				return nil, nil, err
			}
			contents, reminders = appendWithReminders(contents, aistudio.Content{Role: role, Parts: parts}, reminders)
			continue
		case "agent_message":
			pendingSignature = ""
			parts, err := agentMessageParts(json.RawMessage(item.Content))
			if err != nil {
				return nil, nil, fmt.Errorf("agent_message: %w", err)
			}
			contents, reminders = appendWithReminders(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: parts}, reminders)
			continue
		case "function_call":
			call.Arguments = functionCallArguments(item.Arguments)
		case "custom_tool_call":
			call.Arguments = customToolArguments(item.Input)
		case "local_shell_call":
			call.Name, call.Arguments = "local_shell", localShellArguments(item.Action)
		case "shell_call":
			call.Name, call.Arguments = "shell", rawObjectArguments(item.Action)
		case "apply_patch_call":
			call.Name, call.Arguments = "apply_patch", rawObjectArguments(item.Operation)
		case "computer_call":
			call.Name, call.Arguments = "computer", rawObjectArguments(item.Action)
			if rawJSONConfigured(item.Actions) {
				call.Arguments, _ = json.Marshal(map[string]json.RawMessage{"actions": item.Actions})
			}
		case "computer_call_output":
			pendingSignature = ""
			screenshot, err := computerScreenshot(item.Output)
			if err != nil {
				return nil, nil, fmt.Errorf("computer_call_output: %w", err)
			}
			contents, reminders = appendWithReminders(contents, aistudio.Content{Role: aistudio.RoleTool, Parts: append([]aistudio.Part{{FunctionResult: &aistudio.FunctionResult{
				ID: item.CallID, Name: "computer", Content: json.RawMessage(`{"type":"computer_screenshot"}`),
			}}}, screenshot...)}, reminders)
			continue
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output", "shell_call_output", "apply_patch_call_output":
			pendingSignature = ""
			if item.CallID == "" {
				item.CallID = item.ID
			}
			if item.Type == "apply_patch_call_output" {
				item.Output, _ = json.Marshal(map[string]any{"status": item.Status, "output": rawJSONValue(item.Output, nil)})
			}
			output, media, err := functionResultParts(item.Output, false, openAIContentParts)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", item.Type, err)
			}
			if item.Status == "incomplete" && item.Type != "apply_patch_call_output" {
				output, _ = json.Marshal(map[string]any{"status": item.Status, "output": rawJSONValue(output, nil)})
			}
			contents, reminders = appendWithReminders(contents, aistudio.Content{Role: aistudio.RoleTool, Parts: append([]aistudio.Part{{FunctionResult: &aistudio.FunctionResult{
				ID: item.CallID, Content: output,
			}}}, media...)}, reminders)
			continue
		case "reasoning":
			if item.EncryptedContent != "" {
				pendingSignature = item.EncryptedContent
			}
			continue
		default:
			return nil, nil, fmt.Errorf("unsupported input item type %q", item.Type)
		}
		contents, reminders = appendWithReminders(contents, aistudio.Content{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{FunctionCall: &call}}}, reminders)
		pendingSignature = ""
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	return prependSystemMedia(contents, systemMedia), instructions, nil
}

// agentMessageParts 把 Codex 智能体间消息的内容转为文本片段，encrypted_content 中是本服务模型写出的消息原文
func agentMessageParts(raw json.RawMessage) ([]aistudio.Part, error) {
	var content []struct {
		Type             string `json:"type"`
		Text             string `json:"text"`
		EncryptedContent string `json:"encrypted_content"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return nil, err
	}
	parts := make([]aistudio.Part, 0, len(content))
	for _, part := range content {
		switch part.Type {
		case "input_text":
			parts = append(parts, aistudio.Part{Text: part.Text})
		case "encrypted_content":
			parts = append(parts, aistudio.Part{Text: part.EncryptedContent})
		default:
			return nil, fmt.Errorf("unsupported content type %q", part.Type)
		}
	}
	return parts, nil
}

// responsesInputConfig 合并 declared、输入项 additional_tools 与客户端 tool_search_output 提供的工具
// 同时返回最后一个 configuration_update 指定的推理强度
func responsesInputConfig(declared []responsesTool, input splitInput) ([]responsesTool, string) {
	tools := slices.Clone(declared)
	if !input.hasType("additional_tools", "configuration_update", "tool_search_output") {
		return tools, ""
	}
	effort := ""
	for index, head := range input.heads {
		switch head.Type {
		case "additional_tools", "configuration_update", "tool_search_output":
		default:
			continue
		}
		var item struct {
			Type      string          `json:"type"`
			Execution string          `json:"execution"`
			Tools     []responsesTool `json:"tools"`
			Reasoning *struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if json.Unmarshal(input.items[index], &item) != nil {
			continue
		}
		switch item.Type {
		case "additional_tools":
			tools = append(tools, item.Tools...)
		case "tool_search_output":
			if item.Execution != "client" {
				continue
			}
			for _, tool := range item.Tools {
				tools = addFoundTool(tools, tool)
			}
		case "configuration_update":
			if item.Reasoning != nil && item.Reasoning.Effort != "" {
				effort = item.Reasoning.Effort
			}
		}
	}
	return tools, effort
}

// addFoundTool 把 tool_search 找到的工具加入 tools：已有同类同名的工具时跳过，已有同名命名空间时加入其中没有的成员
func addFoundTool(tools []responsesTool, tool responsesTool) []responsesTool {
	index := slices.IndexFunc(tools, func(found responsesTool) bool { return found.Type == tool.Type && found.Name == tool.Name })
	if index < 0 {
		return append(tools, tool)
	}
	if tool.Type != "namespace" {
		return tools
	}
	namespace := tools[index]
	namespace.Tools = slices.Clone(namespace.Tools)
	for _, member := range tool.Tools {
		if !slices.ContainsFunc(namespace.Tools, func(found responsesTool) bool { return found.Name == member.Name }) {
			namespace.Tools = append(namespace.Tools, member)
		}
	}
	tools[index] = namespace
	return tools
}

func responsesItemType(raw json.RawMessage) string {
	var head struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &head)
	return head.Type
}

// responsesHostedItem 把托管工具与 MCP 历史项转为文本摘要，生成图片保留为图片
func responsesHostedItem(kind string, raw json.RawMessage) (aistudio.Content, error) {
	var item map[string]json.RawMessage
	_ = json.Unmarshal(raw, &item)
	content := aistudio.Content{Role: aistudio.RoleAssistant}
	var media []aistudio.Part
	switch kind {
	case "image_generation_call":
		var result string
		if json.Unmarshal(item["result"], &result) == nil && result != "" {
			data, err := decodeBase64Flexible(result)
			if err != nil {
				return aistudio.Content{}, fmt.Errorf("result: %w", err)
			}
			mimeType, data := normalizeImagePayload(attachmentMIME("", "", data), data)
			media = append(media, aistudio.Part{InlineData: aistudio.NewBlob(mimeType, data)})
			delete(item, "result")
		}
	case "video_read_call_output":
		var output struct {
			Frames []struct {
				ImageURL string `json:"image_url"`
			} `json:"frames"`
			Audio *struct {
				AudioURL string `json:"audio_url"`
			} `json:"audio"`
		}
		if json.Unmarshal(item["output"], &output) == nil {
			urls := make([]string, 0, len(output.Frames)+1)
			for _, frame := range output.Frames {
				urls = append(urls, frame.ImageURL)
			}
			if output.Audio != nil {
				urls = append(urls, output.Audio.AudioURL)
			}
			for _, url := range urls {
				part, err := fileOrInlineBytes([]byte(url), "")
				if err != nil {
					return aistudio.Content{}, fmt.Errorf("output: %w", err)
				}
				media = append(media, part)
			}
			delete(item, "output")
		}
	case "mcp_approval_response":
		content.Role = aistudio.RoleUser
	}
	delete(item, "id")
	delete(item, "type")
	delete(item, "status")
	summary, _ := json.Marshal(item)
	content.Parts = append([]aistudio.Part{{Text: kind + " " + string(summary)}}, media...)
	return content, nil
}

// clientVideoItem 把 execution 为 client 的视频元数据与读取条目转成函数调用或函数结果，读取结果的帧与音频作为媒体；其余条目 ok 为 false
func clientVideoItem(kind string, raw json.RawMessage, signature string) (content aistudio.Content, ok bool, err error) {
	var item map[string]json.RawMessage
	_ = json.Unmarshal(raw, &item)
	var execution, callID string
	_ = json.Unmarshal(item["execution"], &execution)
	_ = json.Unmarshal(item["call_id"], &callID)
	if execution != "client" {
		return aistudio.Content{}, false, nil
	}
	name := strings.TrimSuffix(strings.TrimSuffix(kind, "_output"), "_call")
	if !strings.HasSuffix(kind, "_output") {
		for _, field := range []string{"id", "type", "status", "execution", "call_id"} {
			delete(item, field)
		}
		arguments, _ := json.Marshal(item)
		return aistudio.Content{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{FunctionCall: &aistudio.FunctionCall{
			ID: callID, Name: name, Arguments: arguments, ThoughtSignature: signature,
		}}}}, true, nil
	}
	output := item["output"]
	var media []aistudio.Part
	if kind == "video_read_call_output" {
		hosted, err := responsesHostedItem(kind, raw)
		if err != nil {
			return aistudio.Content{}, true, err
		}
		media = hosted.Parts[1:]
		var read map[string]json.RawMessage
		if json.Unmarshal(output, &read) == nil {
			var frames []map[string]any
			_ = json.Unmarshal(read["frames"], &frames)
			for _, frame := range frames {
				delete(frame, "image_url")
			}
			output, _ = json.Marshal(map[string]any{"frames": frames, "audio": read["audio"] != nil})
		}
	}
	if !json.Valid(output) || len(output) == 0 || output[0] != '{' {
		output, _ = json.Marshal(map[string]any{"output": rawJSONValue(output, "")})
	}
	return aistudio.Content{Role: aistudio.RoleTool, Parts: append([]aistudio.Part{{FunctionResult: &aistudio.FunctionResult{
		ID: callID, Name: name, Content: output,
	}}}, media...)}, true, nil
}

// mcpOutputText 把上游 MCP 工具结果中的文本内容拼成 mcp_call 的 output，无法解析时返回结果原文
func mcpOutputText(raw json.RawMessage) string {
	switch result := mcpToolResult(raw).(type) {
	case string:
		return result
	case []map[string]any:
		var text strings.Builder
		for _, item := range result {
			if value, ok := item["text"].(string); ok {
				text.WriteString(value)
			}
		}
		return text.String()
	}
	return string(raw)
}

// mcpCallError 在上游 MCP 结果 isError 为 true 时返回 mcp_tool_execution_error 对象，否则返回 nil
// 返回对象的 content 字段取自上游结果内容数组
func mcpCallError(raw json.RawMessage) map[string]any {
	var response struct {
		Result string `json:"call_tool_result_json"`
	}
	var result struct {
		Content json.RawMessage `json:"content"`
		IsError bool            `json:"isError"`
	}
	if json.Unmarshal(raw, &response) != nil || json.Unmarshal([]byte(response.Result), &result) != nil || !result.IsError {
		return nil
	}
	return map[string]any{"type": "mcp_tool_execution_error", "content": result.Content}
}

func computerScreenshot(raw json.RawMessage) ([]aistudio.Part, error) {
	var output struct {
		ImageURL string `json:"image_url"`
		FileID   string `json:"file_id"`
	}
	if err := json.Unmarshal(raw, &output); err != nil {
		return nil, fmt.Errorf("output: %w", err)
	}
	switch {
	case output.ImageURL != "":
		part, err := fileOrInlinePart(output.ImageURL, "")
		if err != nil {
			return nil, fmt.Errorf("output: %w", err)
		}
		return []aistudio.Part{part}, nil
	case output.FileID != "":
		return []aistudio.Part{{File: &aistudio.FileRef{ID: output.FileID}}}, nil
	}
	return nil, nil
}
