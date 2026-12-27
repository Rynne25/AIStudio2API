package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// interactionRequest 表示公开 Interactions 创建请求
func (request interactionRequest) toGenerateRequest(id string) (aistudio.GenerateRequest, error) {
	model := request.Model
	if strings.TrimSpace(model) == "" {
		model = request.Agent
	}
	generate := aistudio.GenerateRequest{
		ID: id, Model: strings.TrimPrefix(strings.TrimSpace(model), "models/"), System: systemSegments(request.System),
		ServiceTier: request.ServiceTier, Labels: request.Labels,
	}
	if generate.Model == "" {
		return generate, fmt.Errorf("model or agent is required")
	}
	var err error
	if request.AgentConfig != nil {
		if generate.AgentConfig, err = request.AgentConfig.config(); err != nil {
			return generate, err
		}
	}
	if generate.Environment, err = agentEnvironment(request.Environment); err != nil {
		return generate, err
	}
	generate.Contents, err = interactionContents(request.Input)
	if err != nil {
		return generate, err
	}
	generation := request.Generation
	generate.Config = aistudio.GenerationConfig{
		Temperature: generation.Temperature, TopP: generation.TopP, TopK: generation.TopK,
		MaxOutputTokens: generation.MaxOutputTokens, Seed: generation.Seed,
		StopSequences: normalizeStopSequences(generation.StopSequences), ReasoningEffort: generation.ThinkingLevel,
	}
	if generation.ThinkingSummaries != "" && generation.ThinkingSummaries != "auto" && generation.ThinkingSummaries != "none" {
		return generate, fmt.Errorf("thinking_summaries must be auto or none")
	}
	if generation.Transcription != nil {
		if generate.Config.TranscriptionConfig, err = generation.Transcription.config(); err != nil {
			return generate, err
		}
	}
	generate.Config.SpeechConfig, err = interactionSpeech(generation.Speech)
	if err != nil {
		return generate, err
	}
	formats, err := interactionList[json.RawMessage](request.Formats)
	if err != nil {
		return generate, fmt.Errorf("response_format: %w", err)
	}
	for _, raw := range formats {
		var format interactionFormat
		if err := json.Unmarshal(raw, &format); err != nil {
			return generate, fmt.Errorf("response_format: %w", err)
		}
		switch format.Type {
		case "text":
			generate.Config.ResponseModalities = append(generate.Config.ResponseModalities, aistudio.ResponseModalityText)
			if format.MIME != "" && format.MIME != "text/plain" && format.MIME != "application/json" {
				return generate, fmt.Errorf("text mime_type must be text/plain or application/json")
			}
			if len(format.Schema) > 0 {
				format.MIME = "application/json"
			}
			generate.Config.ResponseMIMEType = format.MIME
			generate.Config.ResponseJSONSchema = format.Schema
		case "", "object", "array", "string", "number", "integer", "boolean", "null":
			generate.Config.ResponseModalities = append(generate.Config.ResponseModalities, aistudio.ResponseModalityText)
			generate.Config.ResponseMIMEType = "application/json"
			generate.Config.ResponseJSONSchema = raw
		case "audio":
			if _, ok := outputAudioEncodings[format.MIME]; format.MIME != "" && !ok {
				return generate, fmt.Errorf("audio mime_type must be audio/wav, audio/l16, audio/mp3, audio/ogg_opus, audio/alaw or audio/mulaw")
			}
			if err := validateAudioFormat(format.SampleRate, format.BitRate); err != nil {
				return generate, fmt.Errorf("audio %w", err)
			}
			generate.Config.ResponseModalities = append(generate.Config.ResponseModalities, aistudio.ResponseModalityAudio)
		case "image":
			if format.MIME != "" && format.MIME != "image/jpeg" && format.MIME != "image/png" && format.MIME != "image/webp" {
				return generate, fmt.Errorf("image mime_type must be image/jpeg, image/png or image/webp")
			}
			background, err := imageBackground(format.Background)
			if err != nil {
				return generate, fmt.Errorf("response_format: %w", err)
			}
			generate.Config.ResponseModalities = append(generate.Config.ResponseModalities, aistudio.ResponseModalityImage)
			generate.Config.ImageConfig = &aistudio.ImageConfig{OutputMIME: format.MIME, AspectRatio: format.AspectRatio, ImageSize: format.ImageSize, Background: background}
		case "video":
			seconds, err := videoDurationSeconds(format.Duration)
			if err != nil {
				return generate, fmt.Errorf("response_format: %w", err)
			}
			generate.Config.VideoConfig = &aistudio.VideoConfig{AspectRatio: format.AspectRatio, DurationSeconds: seconds, Resolution: format.Resolution}
		default:
			return generate, fmt.Errorf("unsupported response_format type %q", format.Type)
		}
	}
	if video := generation.Video; video != nil && video.Task != "" {
		if generate.Config.VideoConfig == nil {
			generate.Config.VideoConfig = &aistudio.VideoConfig{}
		}
		generate.Config.VideoConfig.Task = video.Task
	}
	if err := request.applyOutputSettings(&generate); err != nil {
		return generate, err
	}
	tools := make([]responsesTool, 0, len(request.Tools))
	var builtin aistudio.Tools
	for _, tool := range request.Tools {
		switch tool.Type {
		case "function", "url_context":
		case "google_maps":
			builtin.MapsWidget = builtin.MapsWidget || tool.EnableWidget
			if tool.Latitude != nil && tool.Longitude != nil {
				builtin.ToolConfig.Retrieval = &aistudio.RetrievalConfig{Latitude: tool.Latitude, Longitude: tool.Longitude}
			}
		case "google_search":
			builtin.GoogleSearch = &aistudio.GoogleSearchOptions{
				WebSearch:   len(tool.SearchTypes) == 0 || slices.Contains(tool.SearchTypes, "web_search") || slices.Contains(tool.SearchTypes, "enterprise_web_search"),
				ImageSearch: slices.Contains(tool.SearchTypes, "image_search"),
			}
			continue
		case "code_execution":
			tool.Type = "code_interpreter"
		case "computer_use":
			builtin.ComputerUse = &aistudio.ComputerUse{
				Environment: "ENVIRONMENT_" + strings.ToUpper(cmp.Or(tool.Environment, "browser")), ExcludedPredefinedFunctions: tool.ExcludedPredefinedFunctions,
				DisabledSafetyPolicies: tool.DisabledSafetyPolicies, EnablePromptInjectionDetection: tool.EnablePromptInjectionDetection,
			}
			continue
		case "mcp_server":
			server := aistudio.MCPServer{Name: tool.Name, URL: tool.URL, Headers: tool.Headers}
			for _, allowed := range tool.AllowedTools {
				server.AllowedTools = append(server.AllowedTools, allowed.Tools...)
			}
			builtin.MCPServers = append(builtin.MCPServers, server)
			continue
		case "file_search":
			options := map[string]any{"fileSearchStoreNames": tool.FileSearchStoreNames}
			if tool.MetadataFilter != "" {
				options["metadataFilter"] = tool.MetadataFilter
			}
			if tool.TopK != nil {
				options["topK"] = *tool.TopK
			}
			builtin.FileSearch, _ = json.Marshal(options)
			continue
		case "retrieval":
			continue
		default:
			return generate, fmt.Errorf("unsupported interaction tool %q", tool.Type)
		}
		tools = append(tools, tool.responsesTool)
	}
	generate.Tools, err = mapResponsesTools(tools, nil)
	if err != nil {
		return generate, err
	}
	generate.Tools.Explicit = request.Tools != nil
	if search := builtin.GoogleSearch; search != nil {
		if search.WebSearch {
			generate.Tools.Google = appendUnique(generate.Tools.Google, "google_search")
		}
		if search.ImageSearch {
			generate.Tools.Google = appendUnique(generate.Tools.Google, "image_search")
		}
		generate.Tools.GoogleSearch = search
	}
	generate.Tools.MapsWidget, generate.Tools.ComputerUse = builtin.MapsWidget, builtin.ComputerUse
	generate.Tools.MCPServers, generate.Tools.FileSearch = builtin.MCPServers, builtin.FileSearch
	generate.Tools.ToolConfig, err = interactionToolChoice(generation.ToolChoice)
	generate.Tools.ToolConfig.Retrieval = builtin.ToolConfig.Retrieval
	return generate, err
}

// interactionServerSteps 表示请求含服务端执行的工具，Interactions 以步骤返回这些工具的调用与结果
func interactionServerSteps(tools aistudio.Tools) bool {
	return len(tools.Google) > 0 || len(tools.MCPServers) > 0 || len(tools.FileSearch) > 0
}

var interactionModalities = map[string]aistudio.ResponseModality{
	"text":  aistudio.ResponseModalityText,
	"image": aistudio.ResponseModalityImage,
	"audio": aistudio.ResponseModalityAudio,
}

// applyOutputSettings 映射顶层的 response_modalities、response_mime_type、safety_settings 与 generation_config.image_config
// 与 response_format 同项冲突时以 response_format 为准，且存在 response_format 时忽略 response_mime_type
func (request interactionRequest) applyOutputSettings(generate *aistudio.GenerateRequest) error {
	for _, name := range request.Modalities {
		if strings.EqualFold(name, "video") {
			if generate.Config.VideoConfig == nil {
				generate.Config.VideoConfig = &aistudio.VideoConfig{}
			}
			continue
		}
		modality, ok := interactionModalities[strings.ToLower(name)]
		if !ok {
			return fmt.Errorf("unsupported response_modalities value %q", name)
		}
		if !slices.Contains(generate.Config.ResponseModalities, modality) {
			generate.Config.ResponseModalities = append(generate.Config.ResponseModalities, modality)
		}
	}
	if request.MIME != "" && !rawJSONConfigured(request.Formats) {
		if request.MIME != "text/plain" && request.MIME != "application/json" {
			return fmt.Errorf("response_mime_type must be text/plain or application/json")
		}
		generate.Config.ResponseMIMEType = request.MIME
	}
	if image := request.Generation.Image; image != nil {
		background, err := imageBackground(image.Background)
		if err != nil {
			return fmt.Errorf("generation_config.image_config: %w", err)
		}
		task, err := normalizeImageTask(image.Task)
		if err != nil {
			return fmt.Errorf("generation_config.image_config: %w", err)
		}
		config := aistudio.ImageConfig{AspectRatio: image.AspectRatio, ImageSize: image.ImageSize, Background: background, Task: task}
		if format := generate.Config.ImageConfig; format != nil {
			config.OutputMIME = cmp.Or(format.OutputMIME, config.OutputMIME)
			config.AspectRatio = cmp.Or(format.AspectRatio, config.AspectRatio)
			config.ImageSize = cmp.Or(format.ImageSize, config.ImageSize)
			config.Background = cmp.Or(format.Background, config.Background)
		}
		generate.Config.ImageConfig = &config
	}
	for _, setting := range request.Safety {
		generate.SafetySettings = append(generate.SafetySettings, aistudio.SafetySetting{
			Category:  "HARM_CATEGORY_" + strings.ToUpper(setting.Type),
			Threshold: strings.ToUpper(setting.Threshold),
		})
	}
	return nil
}

// interactionToolChoice 将调用模式或 allowed_tools 配置映射为统一工具选择
func interactionToolChoice(raw json.RawMessage) (aistudio.ToolConfig, error) {
	if !rawJSONConfigured(raw) {
		return aistudio.ToolConfig{Mode: "auto"}, nil
	}
	var mode string
	var names []string
	if json.Unmarshal(raw, &mode) != nil {
		var config struct {
			AllowedTools struct {
				Mode  string   `json:"mode"`
				Tools []string `json:"tools"`
			} `json:"allowed_tools"`
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return aistudio.ToolConfig{}, fmt.Errorf("generation_config.tool_choice: %w", err)
		}
		mode, names = config.AllowedTools.Mode, config.AllowedTools.Tools
	}
	switch mode {
	case "", "auto":
		mode = "auto"
	case "any":
		mode = "required"
	case "none", "validated":
	default:
		return aistudio.ToolConfig{}, fmt.Errorf("unsupported generation_config.tool_choice %q", mode)
	}
	return aistudio.ToolConfig{Mode: mode, AllowedFunctionNames: names}, nil
}

// systemInputToolSteps 返回输入中带 removed_tools 或 added_tools 的 system_input 步骤
func systemInputToolSteps(raw json.RawMessage) []json.RawMessage {
	if !bytes.Contains(raw, []byte("system_input")) {
		return nil
	}
	items, _ := interactionList[json.RawMessage](raw)
	var steps []json.RawMessage
	for _, item := range items {
		var step struct {
			Type    string            `json:"type"`
			Removed []json.RawMessage `json:"removed_tools"`
			Added   []json.RawMessage `json:"added_tools"`
		}
		if json.Unmarshal(item, &step) == nil && step.Type == "system_input" && len(step.Removed)+len(step.Added) > 0 {
			steps = append(steps, item)
		}
	}
	return steps
}

// systemInputTools 按顺序应用各 system_input 步骤的工具增删：每步先删 removed_tools 再加 added_tools
// 按 (type, name) 匹配（函数与 mcp_server 以名称区分，无名工具按类唯一），重复加入时替换旧声明
func systemInputTools(tools []interactionTool, steps []json.RawMessage) []interactionTool {
	tools = slices.Clone(tools)
	for _, raw := range steps {
		var step interactionInput
		_ = json.Unmarshal(raw, &step)
		for _, removed := range slices.Concat(step.RemovedTools, step.AddedTools) {
			tools = slices.DeleteFunc(tools, func(tool interactionTool) bool {
				return tool.Type == removed.Type && tool.Name == removed.Name
			})
		}
		tools = append(tools, step.AddedTools...)
	}
	return tools
}

// interactionContents 保留输入步骤顺序并合并同一角色的内容块；system_input 的 content 按对话中途的系统消息写成 system-reminder
