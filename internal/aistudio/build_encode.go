package aistudio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// buildProxyStreamedMethod 表示 Build 应用流式代理 RPC
const buildProxyStreamedMethod = "ProxyStreamedCall"

// buildProxyUnaryMethod 表示 Build 应用单次代理 RPC
const buildProxyUnaryMethod = "ProxyUnaryCall"

// buildProofField 表示 ProxyRequest 中 WAA proof 的 protobuf field
const buildProofField = 3

// buildThinkingLevels 把 thinking level 枚举换算为 Gemini API 名称
var buildThinkingLevels = map[int64]string{1: "LOW", 2: "MEDIUM", 3: "HIGH", 4: "MINIMAL", 5: "EXTRA_HIGH"}

// buildModelDefaults 返回 Build 独有模型按目录推导的生成默认值
func buildModelDefaults(model Model) GenerationDefaults {
	thinking := model.Capabilities["thinking"]
	return GenerationDefaults{
		MaxOutputTokens:          model.OutputTokenLimit,
		MaxOutputTokensSupported: model.OutputTokenLimit > 0,
		Thinking:                 thinking,
		ThinkingLevel:            thinking,
	}
}

// EncodeBuildGenerateRequest 编码 Build 代理的 Gemini API 路径与请求体，见 docs/build.md「9.4 Gemini API 请求映射」
// unary 为 true 时走 :generateContent，否则走 :streamGenerateContent
func EncodeBuildGenerateRequest(request GenerateRequest, defaults GenerationDefaults, imageRoute bool, unary bool) (string, []byte, error) {
	model := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if model == "" {
		return "", nil, fmt.Errorf("Build 请求缺少模型")
	}
	contents, err := encodeBuildContents(request.Contents)
	if err != nil {
		return "", nil, err
	}
	if len(contents) == 0 {
		return "", nil, fmt.Errorf("GenerateContent contents 不能为空")
	}
	body := map[string]any{"contents": contents}
	if system := buildSystemInstruction(request.System); system != nil {
		body["systemInstruction"] = system
	}
	tools, err := encodeBuildTools(request.Tools)
	if err != nil {
		return "", nil, err
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	toolConfig := map[string]any{}
	if len(tools) > 0 && serverSideInvocations(request.Tools, imageRoute) {
		toolConfig["includeServerSideToolInvocations"] = true
	}
	if retrieval := request.Tools.ToolConfig.Retrieval; len(tools) > 0 && retrieval != nil {
		config := map[string]any{}
		if retrieval.Latitude != nil && retrieval.Longitude != nil {
			config["latLng"] = map[string]any{"latitude": *retrieval.Latitude, "longitude": *retrieval.Longitude}
		}
		if retrieval.LanguageCode != "" {
			config["languageCode"] = retrieval.LanguageCode
		}
		toolConfig["retrievalConfig"] = config
	}
	mode := request.Tools.ToolConfig.Mode
	if len(request.Tools.Functions) > 0 && mode != "none" {
		calling := map[string]any{"mode": "AUTO"}
		if mode == "required" {
			calling["mode"] = "ANY"
		} else if mode == "validated" || slices.ContainsFunc(request.Tools.Functions, func(value FunctionDeclaration) bool { return value.Strict }) {
			calling["mode"] = "VALIDATED"
		}
		if mode == "required" && len(request.Tools.ToolConfig.AllowedFunctionNames) > 0 {
			calling["allowedFunctionNames"] = request.Tools.ToolConfig.AllowedFunctionNames
		}
		if mode != "" && mode != "auto" || calling["mode"] != "AUTO" || len(request.Tools.ToolConfig.AllowedFunctionNames) > 0 {
			toolConfig["functionCallingConfig"] = calling
		}
	}
	if len(toolConfig) > 0 {
		body["toolConfig"] = toolConfig
	}
	config, err := encodeBuildGenerationConfig(request.Config, defaults)
	if err != nil {
		return "", nil, err
	}
	if len(config) > 0 {
		body["generationConfig"] = config
	}
	safety, err := resolveSafetySettings(request.SafetySettings, imageRoute)
	if err != nil {
		return "", nil, err
	}
	if len(safety) > 0 {
		settings := make([]any, 0, len(safety))
		for _, setting := range safety {
			settings = append(settings, map[string]any{"category": setting.Category, "threshold": setting.Threshold})
		}
		body["safetySettings"] = settings
	}
	if tier := strings.ToLower(strings.TrimSpace(request.ServiceTier)); tier != "" && tier != "unspecified" {
		body["serviceTier"] = "SERVICE_TIER_" + strings.ToUpper(tier)
	}
	if request.Store != nil {
		body["store"] = *request.Store
	}
	if len(request.Labels) > 0 {
		body["labels"] = request.Labels
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", nil, fmt.Errorf("编码 Build 请求: %w", err)
	}
	if unary {
		return "/v1beta/models/" + model + ":generateContent", encoded, nil
	}
	return "/v1beta/models/" + model + ":streamGenerateContent", encoded, nil
}

// buildSystemInstruction 返回每段系统指令一个 Part 的 systemInstruction，没有系统指令时为 nil
func buildSystemInstruction(system []string) map[string]any {
	if strings.TrimSpace(SystemText(system)) == "" {
		return nil
	}
	parts := make([]any, 0, len(system))
	for _, text := range system {
		parts = append(parts, map[string]any{"text": text})
	}
	return map[string]any{"parts": parts}
}

// EncodeBuildProxyRequest 编码代理外层，见 docs/build.md「9.2 代理 RPC 与 WAA」
// ProxyStreamedCall 为 [路径, 请求体, WAA proof]，ProxyUnaryCall 追加 "POST"；返回正文与 proof 占位起始字节
func EncodeBuildProxyRequest(path string, body []byte, unary bool) ([]byte, int, error) {
	if unary {
		return marshalWAAArray([]any{path, string(body), nil, http.MethodPost}, buildProofField)
	}
	return marshalWAAArray([]any{path, string(body), nil}, buildProofField)
}

// buildUsesUnary 判断模型是否需要订阅权益，需要时经 ProxyUnaryCall 单次代理调用
func buildUsesUnary(model Model) bool {
	return len(model.AccessModes) > 0 && !modelAllowedByTier(model, BenefitTierFree)
}

// buildBindingPrompt 从 Build 代理请求体取出 WAA binding：路径与请求体以空格连接
func buildBindingPrompt(body []byte) (string, error) {
	var wire []any
	if err := json.Unmarshal(body, &wire); err != nil || len(wire) < 2 {
		return "", fmt.Errorf("Build 代理请求不是 [路径, 请求体] 数组")
	}
	path, pathOK := wire[0].(string)
	request, requestOK := wire[1].(string)
	if !pathOK || !requestOK {
		return "", fmt.Errorf("Build 代理请求路径或请求体不是字符串")
	}
	return path + " " + request, nil
}

func encodeBuildContents(contents []Content) ([]any, error) {
	linked, err := linkedContents(contents)
	if err != nil {
		return nil, err
	}
	wire := make([]any, 0, len(linked))
	for index, content := range linked {
		if len(content.Parts) == 0 {
			continue
		}
		role := "user"
		switch content.Role {
		case RoleUser, RoleTool:
		case RoleAssistant:
			role = "model"
		default:
			return nil, fmt.Errorf("未知 content role %q", content.Role)
		}
		parts := make([]any, 0, len(content.Parts))
		for partIndex, part := range content.Parts {
			encoded, err := encodeBuildPart(part)
			if err != nil {
				return nil, fmt.Errorf("编码 content %d part %d: %w", index, partIndex, err)
			}
			parts = append(parts, encoded)
		}
		wire = append(wire, map[string]any{"role": role, "parts": parts})
	}
	return wire, nil
}

func encodeBuildPart(part Part) (map[string]any, error) {
	wire := map[string]any{}
	signature := part.ThoughtSignature
	switch {
	case part.Text != "":
		wire["text"] = part.Text
		if metadata := part.SpeechMetadata; metadata != nil && (metadata.Speaker != "" || metadata.Style != "") {
			speech := map[string]any{}
			if metadata.Speaker != "" {
				speech["speaker"] = metadata.Speaker
			}
			if metadata.Style != "" {
				speech["style"] = metadata.Style
			}
			wire["speechMetadata"] = speech
		}
		if part.Thought {
			wire["thought"] = true
		}
	case part.InlineData != nil:
		if part.InlineData.MIME == "" || part.InlineData.Empty() {
			return nil, fmt.Errorf("inline data 缺少 MIME 或数据")
		}
		inline := map[string]any{"mimeType": part.InlineData.MIME, "data": BlobBase64JSON{blob: part.InlineData}}
		if part.DisplayName != "" {
			inline["displayName"] = part.DisplayName
		}
		wire["inlineData"] = inline
	case part.ExternalMedia != nil:
		if part.ExternalMedia.MIME == "" || part.ExternalMedia.URL == "" {
			return nil, fmt.Errorf("外部媒体缺少 MIME 或 URL")
		}
		file := map[string]any{"mimeType": part.ExternalMedia.MIME, "fileUri": part.ExternalMedia.URL}
		if part.DisplayName != "" {
			file["displayName"] = part.DisplayName
		}
		wire["fileData"] = file
	case part.File != nil:
		return nil, fmt.Errorf("Build 通道不接受 Drive 文件引用")
	case part.FunctionCall != nil:
		if err := validateFunctionCall(part.FunctionCall); err != nil {
			return nil, err
		}
		arguments, err := buildJSONObject(part.FunctionCall.Arguments)
		if err != nil {
			return nil, fmt.Errorf("function call arguments: %w", err)
		}
		call := map[string]any{"name": part.FunctionCall.Name, "args": arguments}
		if part.FunctionCall.ID != "" {
			call["id"] = part.FunctionCall.ID
		}
		wire["functionCall"] = call
		if signature == "" {
			signature = part.FunctionCall.ThoughtSignature
		}
		if signature == "" {
			// 上游校验历史函数调用的思考签名，缺失时写入官网约定跳过校验的占位串
			signature = "skip_thought_signature_validator"
		}
	case part.FunctionResult != nil:
		response, err := buildJSONObject(part.FunctionResult.Content)
		if err != nil {
			return nil, fmt.Errorf("function result content: %w", err)
		}
		result := map[string]any{"name": part.FunctionResult.Name, "response": response}
		if part.FunctionResult.ID != "" {
			result["id"] = part.FunctionResult.ID
		}
		wire["functionResponse"] = result
	case part.ExecutableCode != nil:
		wire["executableCode"] = part.ExecutableCode
	case part.CodeExecutionResult != nil:
		wire["codeExecutionResult"] = part.CodeExecutionResult
	case part.ToolCall != nil:
		wire["toolCall"] = buildServerToolStep(part.ToolCall, "args")
	case part.ToolResponse != nil:
		wire["toolResponse"] = buildServerToolStep(part.ToolResponse, "response")
	case signature != "":
		wire["text"] = ""
	default:
		return nil, fmt.Errorf("part 必须且只能设置一种内容")
	}
	if signature != "" {
		wire["thoughtSignature"] = signature
	}
	if video := part.VideoMetadata; video != nil {
		metadata := map[string]any{}
		if video.StartOffset != "" {
			metadata["startOffset"] = video.StartOffset
		}
		if video.EndOffset != "" {
			metadata["endOffset"] = video.EndOffset
		}
		if video.FPS != nil {
			metadata["fps"] = *video.FPS
		}
		wire["videoMetadata"] = metadata
	}
	if part.MediaProcessing != "" {
		wire["mediaProcessing"] = part.MediaProcessing
	}
	if part.MediaResolution != "" {
		wire["mediaResolution"] = map[string]any{"level": part.MediaResolution}
	}
	return wire, nil
}

// buildServerToolStep 编码服务端工具的 toolCall 或 toolResponse，payload 为 args 或 response
func buildServerToolStep(step *ServerToolStep, payload string) map[string]any {
	value := map[string]any{"id": step.ID}
	if step.Type != "" {
		value["toolType"] = step.Type
	}
	if payload == "args" && step.Name != "" {
		value["toolName"] = step.Name
	}
	if len(step.Data) != 0 {
		value[payload] = step.Data
	}
	return value
}

// buildJSONObject 把 JSON 值转成 Gemini API Struct，非对象值放在 result 字段
func buildJSONObject(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	var value any
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return nil, err
	}
	if object, ok := value.(map[string]any); ok {
		return object, nil
	}
	return map[string]any{"result": value}, nil
}

func encodeBuildTools(tools Tools) ([]any, error) {
	switch tools.ToolConfig.Mode {
	case "none":
		return nil, nil
	case "", "auto", "required", "validated":
	default:
		return nil, fmt.Errorf("未知 tool choice %q", tools.ToolConfig.Mode)
	}
	var wire []any
	if len(tools.Functions) > 0 {
		declarations := make([]any, 0, len(tools.Functions))
		for index, declaration := range tools.Functions {
			if declaration.Name == "" {
				return nil, fmt.Errorf("function declaration %d 缺少名称", index)
			}
			encoded := map[string]any{"name": declaration.Name}
			if declaration.Description != "" {
				encoded["description"] = declaration.Description
			}
			behavior, _, err := functionBehavior(declaration)
			if err != nil {
				return nil, fmt.Errorf("function declaration %d: %w", index, err)
			}
			if behavior != "" {
				encoded["behavior"] = behavior
			}
			if len(bytes.TrimSpace(declaration.Parameters)) > 0 {
				parameters, err := normalizeFunctionParameters(declaration.Parameters)
				if err != nil {
					return nil, fmt.Errorf("function declaration %d parameters: %w", index, err)
				}
				encoded["parametersJsonSchema"] = parameters
			}
			if len(bytes.TrimSpace(declaration.Response)) > 0 {
				response, err := normalizeFunctionParameters(declaration.Response)
				if err != nil {
					return nil, fmt.Errorf("function declaration %d response: %w", index, err)
				}
				encoded["responseJsonSchema"] = response
			}
			declarations = append(declarations, encoded)
		}
		wire = append(wire, map[string]any{"functionDeclarations": declarations})
	}
	search := GoogleSearchOptions{}
	searchRequested := tools.GoogleSearch != nil
	if tools.GoogleSearch != nil {
		search = *tools.GoogleSearch
	}
	for _, name := range tools.Google {
		switch name {
		case "google_search", "image_search":
			searchRequested = true
			search.WebSearch = search.WebSearch || name == "google_search"
			search.ImageSearch = search.ImageSearch || name == "image_search"
		case "code_execution":
			wire = append(wire, map[string]any{"codeExecution": map[string]any{}})
		case "url_context":
			wire = append(wire, map[string]any{"urlContext": map[string]any{}})
		case "google_maps":
			maps := map[string]any{}
			if tools.MapsWidget {
				maps["enableWidget"] = true
			}
			wire = append(wire, map[string]any{"googleMaps": maps})
		default:
			return nil, fmt.Errorf("未知 Google tool %q", name)
		}
	}
	if computer := tools.ComputerUse; computer != nil {
		options := map[string]any{}
		if computer.Environment != "" {
			options["environment"] = computer.Environment
		}
		if len(computer.ExcludedPredefinedFunctions) > 0 {
			options["excludedPredefinedFunctions"] = computer.ExcludedPredefinedFunctions
		}
		if len(computer.DisabledSafetyPolicies) > 0 {
			options["disabledSafetyPolicies"] = computer.DisabledSafetyPolicies
		}
		if computer.EnablePromptInjectionDetection {
			options["enablePromptInjectionDetection"] = true
		}
		wire = append(wire, map[string]any{"computerUse": options})
	}
	if len(tools.MCPServers) > 0 {
		servers := make([]any, 0, len(tools.MCPServers))
		for _, server := range tools.MCPServers {
			transport := map[string]any{"url": server.URL}
			if len(server.Headers) > 0 {
				transport["headers"] = server.Headers
			}
			if server.Timeout != "" {
				transport["timeout"] = server.Timeout
			}
			if server.SSEReadTimeout != "" {
				transport["sseReadTimeout"] = server.SSEReadTimeout
			}
			if server.TerminateOnClose != nil {
				transport["terminateOnClose"] = *server.TerminateOnClose
			}
			servers = append(servers, map[string]any{"name": server.Name, "streamableHttpTransport": transport})
		}
		wire = append(wire, map[string]any{"mcpServers": servers})
	}
	if len(tools.FileSearch) > 0 {
		wire = append(wire, map[string]any{"fileSearch": tools.FileSearch})
	}
	if searchRequested {
		options := map[string]any{}
		if search.ImageSearch {
			types := map[string]any{"imageSearch": map[string]any{}}
			if search.WebSearch {
				types["webSearch"] = map[string]any{}
			}
			options["searchTypes"] = types
		}
		if search.TimeRange != nil {
			timeRange := map[string]any{}
			if !search.TimeRange.StartTime.IsZero() {
				timeRange["startTime"] = search.TimeRange.StartTime.UTC().Format(time.RFC3339)
			}
			if !search.TimeRange.EndTime.IsZero() {
				timeRange["endTime"] = search.TimeRange.EndTime.UTC().Format(time.RFC3339)
			}
			options["timeRangeFilter"] = timeRange
		}
		wire = append(wire, map[string]any{"googleSearch": options})
	}
	return wire, nil
}

// encodeBuildGenerationConfig 把有效生成配置编码为 Gemini API generationConfig
func encodeBuildGenerationConfig(config GenerationConfig, defaults GenerationDefaults) (map[string]any, error) {
	defaults.ContinuedOutputTokens = 0
	settings, err := resolveGenerationSettings(config, defaults)
	if err != nil {
		return nil, err
	}
	encoded := map[string]any{}
	if len(config.StopSequences) > 0 {
		encoded["stopSequences"] = config.StopSequences
	}
	if settings.maxOutput != nil {
		encoded["maxOutputTokens"] = *settings.maxOutput
	}
	if settings.temperature != nil {
		encoded["temperature"] = *settings.temperature
	}
	if settings.topP != nil {
		encoded["topP"] = *settings.topP
	}
	if settings.topK != nil {
		encoded["topK"] = *settings.topK
	}
	if config.Seed != nil {
		encoded["seed"] = *config.Seed
	}
	if config.ResponseMIMEType != "" {
		encoded["responseMimeType"] = config.ResponseMIMEType
	}
	if settings.mediaResolution != nil {
		encoded["mediaResolution"] = strings.ToUpper(strings.TrimSpace(config.MediaResolution))
	}
	if len(config.ResponseSchema) > 0 && settings.responseSchema != nil {
		encoded["responseSchema"] = settings.responseSchema
	}
	if len(config.ResponseSchema) == 0 && len(config.ResponseJSONSchema) > 0 {
		delete(encoded, "responseMimeType")
		encoded["responseFormat"] = map[string]any{"text": map[string]any{"mimeType": "APPLICATION_JSON", "schema": config.ResponseJSONSchema}}
	}
	if transcription := config.TranscriptionConfig; transcription != nil {
		encoded["audioTranscriptionConfig"] = buildTranscriptionConfig(*transcription)
	}
	if config.EnhancedCivicAnswers {
		encoded["enableEnhancedCivicAnswers"] = true
	}
	if config.ResponseModalities != nil {
		modalities := make([]string, 0, len(config.ResponseModalities))
		for _, modality := range config.ResponseModalities {
			modalities = append(modalities, strings.ToUpper(strings.TrimSpace(string(modality))))
		}
		encoded["responseModalities"] = modalities
	}
	if image := settings.image; image != nil {
		imageConfig := map[string]any{}
		if image.AspectRatio != "" {
			imageConfig["aspectRatio"] = image.AspectRatio
		}
		if image.ImageSize != "" {
			imageConfig["imageSize"] = image.ImageSize
		}
		encoded["imageConfig"] = imageConfig
	}
	if speech := config.SpeechConfig; speech != nil {
		voice := func(name, id string) map[string]any {
			if name = strings.TrimSpace(name); name != "" {
				return map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": name}}
			}
			return map[string]any{"voice": strings.TrimSpace(id)}
		}
		speechConfig := map[string]any{}
		if strings.TrimSpace(speech.VoiceName) != "" || strings.TrimSpace(speech.Voice) != "" {
			speechConfig["voiceConfig"] = voice(speech.VoiceName, speech.Voice)
		}
		if speech.LanguageCode != "" {
			speechConfig["languageCode"] = speech.LanguageCode
		}
		if len(speech.Speakers) > 0 {
			speakers := make([]any, 0, len(speech.Speakers))
			for _, speaker := range speech.Speakers {
				speakers = append(speakers, map[string]any{"speaker": speaker.Speaker, "voiceConfig": voice(speaker.VoiceName, speaker.Voice)})
			}
			speechConfig["multiSpeakerVoiceConfig"] = map[string]any{"speakerVoiceConfigs": speakers}
		}
		encoded["speechConfig"] = speechConfig
	}
	if thinking := settings.thinking; thinking != nil {
		thinkingConfig := map[string]any{"includeThoughts": !config.HideThinking}
		if thinking.budget != nil {
			thinkingConfig["thinkingBudget"] = *thinking.budget
		}
		if thinking.level != nil {
			if name, ok := buildThinkingLevels[*thinking.level]; ok {
				thinkingConfig["thinkingLevel"] = name
			}
		}
		encoded["thinkingConfig"] = thinkingConfig
	}
	return encoded, nil
}

// buildResponse 表示 Gemini API GenerateContentResponse 的已接入字段
