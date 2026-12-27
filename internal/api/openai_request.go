package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

// mergeLegacyFunctions 把旧式 functions 与 function_call 并入 tools 与 tool_choice，旧式函数每轮最多一个调用
func (request *chatRequest) mergeLegacyFunctions() error {
	for _, raw := range request.Functions {
		tool := openAITool{Type: "function", legacy: true}
		if err := json.Unmarshal(raw, &tool.Function); err != nil {
			return fmt.Errorf("functions: %w", err)
		}
		request.Tools = append(request.Tools, tool)
	}
	if len(request.ToolChoice) == 0 && len(request.FunctionCall) > 0 {
		request.ToolChoice = request.FunctionCall
		var call struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(request.FunctionCall, &call) == nil && call.Name != "" {
			request.ToolChoice, _ = json.Marshal(map[string]any{"type": "function", "function": map[string]string{"name": call.Name}})
		}
	}
	if len(request.Functions) > 0 {
		single := false
		request.ParallelToolCalls = &single
	}
	return nil
}

func (request chatRequest) toGenerateRequest(id string) (aistudio.GenerateRequest, error) {
	var system []string
	contents := make([]aistudio.Content, 0, len(request.Messages))
	var reminders []aistudio.Part
	for _, message := range request.Messages {
		if message.Role == "system" || message.Role == "developer" {
			text, err := openAITextContent(message.Content)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("%s message: %w", message.Role, err)
			}
			if message.Name != "" && text != "" {
				text = message.Name + ": " + text
			}
			if text != "" {
				if len(contents) == 0 {
					system = append(system, text)
				} else {
					reminders = addSystemReminder(contents, reminders, text)
				}
			}
			continue
		}
		content, err := chatMessageContent(message)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if len(content.Parts) == 0 {
			continue
		}
		contents, reminders = appendWithReminders(contents, content, reminders)
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	tools, err := mapOpenAITools(request.Tools, request.ToolChoice)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if rawJSONConfigured(request.WebSearchOptions) {
		var options struct {
			SearchContextSize string          `json:"search_context_size"`
			UserLocation      json.RawMessage `json:"user_location"`
		}
		if err := json.Unmarshal(request.WebSearchOptions, &options); err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("web_search_options must be an object")
		}
		tools.GoogleSearch, err = mapSearchOptions(options.SearchContextSize, options.UserLocation, nil)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		tools.Google = appendUnique(tools.Google, "google_search")
	}
	tools.ToolConfig.ParallelCalls = request.ParallelToolCalls
	config, err := request.generationConfig()
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	return aistudio.GenerateRequest{
		ID:          id,
		Model:       request.Model,
		System:      systemSegments(strings.Join(system, "\n")),
		Contents:    contents,
		Config:      config,
		Tools:       tools,
		ServiceTier: openAIServiceTier(request.ServiceTier),
	}, nil
}

func chatMessageContent(message chatMessage) (aistudio.Content, error) {
	role, err := openAIRole(message.Role)
	if err != nil {
		return aistudio.Content{}, err
	}
	if role == aistudio.RoleTool {
		content, media, err := functionResultParts(message.Content, false, openAIContentParts)
		if err != nil {
			return aistudio.Content{}, fmt.Errorf("tool message content: %w", err)
		}
		return aistudio.Content{Role: role, Parts: append([]aistudio.Part{{FunctionResult: &aistudio.FunctionResult{
			ID:      message.ToolCallID,
			Name:    message.Name,
			Content: content,
		}}}, media...)}, nil
	}
	parts, err := openAIContentParts(message.Content)
	if err != nil {
		return aistudio.Content{}, fmt.Errorf("%s message content: %w", message.Role, err)
	}
	if role == aistudio.RoleAssistant {
		if message.Refusal != "" {
			parts = append(parts, aistudio.Part{Text: message.Refusal})
		}
		if message.Audio != nil {
			if message.audioReply == nil {
				return aistudio.Content{}, fmt.Errorf("assistant message audio %q was not found", message.Audio.ID)
			}
			parts = append(slices.Clone(message.audioReply), parts...)
		}
	}
	if message.Name != "" {
		if index := slices.IndexFunc(parts, func(part aistudio.Part) bool { return part.Text != "" }); index >= 0 {
			parts[index].Text = message.Name + ": " + parts[index].Text
		}
	}
	for _, call := range message.ToolCalls {
		functionCall := aistudio.FunctionCall{ID: call.ID, ThoughtSignature: call.ExtraContent.Google.ThoughtSignature}
		switch call.Type {
		case "", "function":
			functionCall.Name = call.Function.Name
			functionCall.Arguments = functionCallArguments(call.Function.Arguments)
		case "custom":
			functionCall.Name = call.Custom.Name
			functionCall.Arguments = customToolArguments(call.Custom.Input)
		default:
			return aistudio.Content{}, fmt.Errorf("unsupported tool call type %q", call.Type)
		}
		parts = append(parts, aistudio.Part{FunctionCall: &functionCall})
	}
	if message.FunctionCall != nil {
		parts = append(parts, aistudio.Part{FunctionCall: &aistudio.FunctionCall{
			Name: message.FunctionCall.Name, Arguments: functionCallArguments(message.FunctionCall.Arguments),
		}})
	}
	return aistudio.Content{Role: role, Parts: parts}, nil
}

func openAIRole(role string) (aistudio.Role, error) {
	switch role {
	case "user":
		return aistudio.RoleUser, nil
	case "assistant":
		return aistudio.RoleAssistant, nil
	case "tool", "function":
		return aistudio.RoleTool, nil
	default:
		return "", fmt.Errorf("unsupported message role %q", role)
	}
}

func openAITextContent(raw json.RawMessage) (string, error) {
	parts, err := openAIContentParts(raw)
	if err != nil {
		return "", err
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Text == "" && (part.InlineData != nil || part.File != nil) {
			return "", fmt.Errorf("system content must be text")
		}
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

// openAIContentParts 转换文本与媒体并省略空文本占位
func openAIContentParts(raw json.RawMessage) ([]aistudio.Part, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	if raw[0] == '"' {
		text, _ := jsonscan.String(raw)
		if text == "" {
			return nil, nil
		}
		return []aistudio.Part{{Text: text}}, nil
	}
	var blocks []openAIBlock
	if raw[0] != '[' {
		return nil, fmt.Errorf("content must be a string or array")
	}
	if jsonscan.Unmarshal(raw, &blocks) != nil {
		return nil, json.Unmarshal(raw, &blocks)
	}
	parts := make([]aistudio.Part, 0, len(blocks))
	for index := range blocks {
		part, err := openAIContentPart(blocks[index])
		blocks[index] = openAIBlock{}
		if err != nil {
			return nil, err
		}
		if part == (aistudio.Part{}) {
			continue
		}
		parts = append(parts, part)
	}
	return parts, nil
}

// openAIDetailResolutions 为 OpenAI 图片与文件 detail 对应的 Gemini 媒体分辨率，auto 由上游决定
var openAIDetailResolutions = map[string]string{"low": "MEDIA_RESOLUTION_LOW", "high": "MEDIA_RESOLUTION_HIGH", "original": "MEDIA_RESOLUTION_ULTRA_HIGH"}

// openAIBlock 是 Chat 与 Responses 的内容块，image_url 与 video_url 为字符串或带 url 的对象
type openAIBlock struct {
	Type     string    `json:"type"`
	Text     string    `json:"text"`
	Refusal  string    `json:"refusal"`
	Detail   string    `json:"detail"`
	ImageURL jsonSlice `json:"image_url"`
	VideoURL jsonSlice `json:"video_url"`
	FileID   string    `json:"file_id"`
	Filename string    `json:"filename"`
	FileData jsonSlice `json:"file_data"`
	FileURL  string    `json:"file_url"`
	File     *struct {
		FileID   string    `json:"file_id"`
		Filename string    `json:"filename"`
		FileData jsonSlice `json:"file_data"`
	} `json:"file"`
	InputAudio *struct {
		Data   jsonSlice `json:"data"`
		Format string    `json:"format"`
	} `json:"input_audio"`
	Execution   string    `json:"execution"`
	VideoID     string    `json:"video_id"`
	AudioURL    jsonSlice `json:"audio_url"`
	AudioFormat *struct {
		Type       string `json:"type"`
		SampleRate int    `json:"sample_rate"`
	} `json:"format"`
}

func openAIContentPart(block openAIBlock) (aistudio.Part, error) {
	part, detail, err := openAIContentBlock(block)
	if err != nil {
		return part, err
	}
	if block.Detail == "" {
		block.Detail = detail
	}
	part.MediaResolution = openAIDetailResolutions[block.Detail]
	return part, nil
}

// openAIContentBlock 把 Chat 与 Responses 内容块映射为 Part，并在 image_url 对象含 detail 时返回它
func openAIContentBlock(block openAIBlock) (aistudio.Part, string, error) {
	switch block.Type {
	case "text", "input_text", "output_text":
		return aistudio.Part{Text: block.Text}, "", nil
	case "refusal":
		return aistudio.Part{Text: block.Refusal}, "", nil
	case "image_url", "input_image", "video_url", "input_video":
		field, rawURL := "image_url", block.ImageURL
		if block.Type == "video_url" || block.Type == "input_video" {
			field, rawURL = "video_url", block.VideoURL
		}
		if !rawURL.hasValue() && block.FileID != "" {
			return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID}}, "", nil
		}
		rawValue, detail, err := mediaURLBytes(rawURL, field)
		if err != nil {
			return aistudio.Part{}, "", err
		}
		if field != "image_url" {
			detail = ""
		}
		part, err := fileOrInlineBytes(rawValue, "")
		return part, detail, err
	case "input_video_reference":
		if block.Execution == "client" {
			return aistudio.Part{Text: fmt.Sprintf("[video video_id=%q]", block.VideoID)}, "", nil
		}
		if block.FileID == "" {
			return aistudio.Part{}, "", fmt.Errorf("input_video_reference with execution server requires file_id")
		}
		return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID}}, "", nil
	case "file", "input_file":
		if block.File != nil {
			block.FileID, block.Filename, block.FileData = block.File.FileID, block.File.Filename, block.File.FileData
		}
		if block.FileData.hasString() {
			raw, err := block.FileData.stringBytes()
			if err != nil {
				return aistudio.Part{}, "", fmt.Errorf("file_data: %w", err)
			}
			part, err := fileDataBytes(raw, block.Filename)
			return part, "", err
		}
		if block.FileID == "" {
			block.FileID = block.FileURL
		}
		return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID, Name: block.Filename}}, "", nil
	case "input_audio":
		if block.InputAudio == nil && (block.FileID != "" || block.AudioURL.hasValue()) {
			return responsesAudioPart(block)
		}
		if block.InputAudio == nil {
			return aistudio.Part{}, "", fmt.Errorf("input_audio is required")
		}
		raw, err := block.InputAudio.Data.stringBytes()
		if err != nil {
			return aistudio.Part{}, "", fmt.Errorf("input_audio.data: %w", err)
		}
		data, err := decodeBase64Bytes(raw)
		if err != nil {
			return aistudio.Part{}, "", fmt.Errorf("input_audio.data: %w", err)
		}
		return aistudio.Part{InlineData: aistudio.NewBlob(audioMIME(block.InputAudio.Format), data)}, "", nil
	default:
		return aistudio.Part{}, "", fmt.Errorf("unsupported content type %q", block.Type)
	}
}

// mediaURLBytes 读取 image_url 或 video_url 的字符串值或对象 url 字段，对象含 detail 时一并返回
func mediaURLBytes(raw jsonSlice, field string) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, "", fmt.Errorf("%s must contain url", field)
	}
	if trimmed[0] == '"' {
		value, err := jsonSlice(trimmed).stringBytes()
		if err != nil || len(value) == 0 {
			return nil, "", fmt.Errorf("%s must contain url", field)
		}
		return value, "", nil
	}
	if trimmed[0] == '{' {
		var object struct {
			URL    jsonSlice `json:"url"`
			Detail string    `json:"detail"`
		}
		if json.Unmarshal(trimmed, &object) == nil {
			if value, err := object.URL.stringBytes(); err == nil && len(value) > 0 {
				return value, object.Detail, nil
			}
		}
	}
	return nil, "", fmt.Errorf("%s must contain url", field)
}

// fileOrInlineBytes 解析 data URL、外部媒体链接或普通文件引用
func fileOrInlineBytes(raw []byte, name string) (aistudio.Part, error) {
	if !bytes.HasPrefix(raw, []byte("data:")) {
		value := string(raw)
		if media, ok := aistudio.ExternalMediaForURL(value); ok {
			return aistudio.Part{ExternalMedia: media, DisplayName: name}, nil
		}
		return aistudio.Part{File: &aistudio.FileRef{ID: value, Name: name}}, nil
	}
	metadata, encoded, ok := bytes.Cut(raw[len("data:"):], []byte(","))
	if !ok {
		return aistudio.Part{}, fmt.Errorf("data URL must contain a comma")
	}
	var data []byte
	if mediaType, isBase64 := bytes.CutSuffix(metadata, []byte(";base64")); isBase64 {
		decoded, err := decodeBase64Bytes(encoded)
		if err != nil {
			return aistudio.Part{}, fmt.Errorf("data URL: %w", err)
		}
		metadata, data = mediaType, decoded
	} else if bytes.EqualFold(bytes.TrimSpace(metadata), []byte("base64")) {
		decoded, err := decodeBase64Bytes(encoded)
		if err != nil {
			return aistudio.Part{}, fmt.Errorf("data URL: %w", err)
		}
		metadata, data = nil, decoded
	} else {
		decoded, err := url.PathUnescape(string(encoded))
		if err != nil {
			return aistudio.Part{}, fmt.Errorf("data URL: %w", err)
		}
		data = []byte(decoded)
	}
	if len(data) == 0 {
		return aistudio.Part{}, fmt.Errorf("data URL must not be empty")
	}
	mediaType, _, _ := mime.ParseMediaType(string(metadata))
	mimeType, data := normalizeImagePayload(attachmentMIME(mediaType, name, data), data)
	return aistudio.Part{InlineData: aistudio.NewBlob(mimeType, data), DisplayName: name}, nil
}

func fileDataBytes(raw []byte, name string) (aistudio.Part, error) {
	if bytes.HasPrefix(raw, []byte("data:")) {
		return fileOrInlineBytes(raw, name)
	}
	data, err := decodeBase64Bytes(raw)
	if err != nil {
		return aistudio.Part{}, fmt.Errorf("file_data: %w", err)
	}
	if len(data) == 0 {
		return aistudio.Part{}, fmt.Errorf("file_data must not be empty")
	}
	mimeType, data := normalizeImagePayload(attachmentMIME("", name, data), data)
	return aistudio.Part{InlineData: aistudio.NewBlob(mimeType, data), DisplayName: name}, nil
}

func fileOrInlinePart(value string, name string) (aistudio.Part, error) {
	return fileOrInlineBytes([]byte(value), name)
}

// detectMediaType 返回不带参数的 MIME：先查图片魔数与 http.DetectContentType
// 仍为 application/octet-stream 时再依次按 FLAC 头、MPEG 音频帧头与扩展名判断
func detectMediaType(name string, data []byte) string {
	if imageMIME := detectBinaryImageMIME(data, "", name); imageMIME != "" {
		return imageMIME
	}
	detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	switch {
	case detected == "application/ogg":
		return "audio/ogg"
	case detected == "audio/wave":
		return "audio/wav"
	case detected != "application/octet-stream":
		return canonicalImageMIME(detected)
	case bytes.HasPrefix(data, []byte("fLaC")):
		return "audio/flac"
	case len(data) >= 2 && data[0] == 0xff && data[1]&0xe0 == 0xe0 && data[1]&0x06 != 0:
		return "audio/mpeg"
	}
	extension := strings.ToLower(path.Ext(name))
	if mediaType := imageExtensionTypes[extension]; mediaType != "" {
		return mediaType
	}
	if mediaType := audioExtensionTypes[extension]; mediaType != "" {
		return mediaType
	}
	if mediaType, _, err := mime.ParseMediaType(mime.TypeByExtension(extension)); err == nil {
		return canonicalImageMIME(mediaType)
	}
	return detected
}

// responsesAudioPart 把 Responses 以 audio_url（base64 data URL）或 file_id 给出的音频输入映射为 Part，format 为 audio/pcm 时按 sample_rate 写成单声道 L16
func responsesAudioPart(block openAIBlock) (aistudio.Part, string, error) {
	var mime string
	if format := block.AudioFormat; format != nil {
		mime = format.Type
		if mime == "audio/pcm" {
			if format.SampleRate == 0 {
				return aistudio.Part{}, "", fmt.Errorf("format.sample_rate is required for audio/pcm")
			}
			mime = fmt.Sprintf("audio/l16;rate=%d;channels=1", format.SampleRate)
		}
	}
	if block.FileID != "" {
		return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID, MIME: mime}}, "", nil
	}
	raw, err := block.AudioURL.stringBytes()
	if err != nil {
		return aistudio.Part{}, "", fmt.Errorf("audio_url: %w", err)
	}
	part, err := fileOrInlineBytes(raw, "")
	if err != nil {
		return aistudio.Part{}, "", fmt.Errorf("audio_url: %w", err)
	}
	switch {
	case mime == "":
	case part.InlineData != nil:
		part.InlineData = aistudio.NewBlob(mime, part.InlineData.Data)
	case part.File != nil:
		part.File.MIME = mime
	}
	return part, "", nil
}

func audioMIME(format string) string {
	switch strings.ToLower(format) {
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "wav":
		return "audio/wav"
	case "m4a":
		return "audio/mp4"
	case "aif":
		return "audio/aiff"
	case "oga":
		return "audio/ogg"
	case "pcm", "pcm16", "l16":
		return "audio/l16"
	default:
		return "audio/" + strings.ToLower(format)
	}
}

func mapOpenAITools(tools []openAITool, choice json.RawMessage) (aistudio.Tools, error) {
	var mapped aistudio.Tools
	for _, tool := range tools {
		if google := googleToolName(tool.Type); google != "" {
			mapped.Google = appendUnique(mapped.Google, google)
			continue
		}
		switch tool.Type {
		case "function":
			if tool.Function.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("function tool name is required")
			}
			parameters := tool.Function.Parameters
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			mapped.Functions = append(mapped.Functions, aistudio.FunctionDeclaration{
				Name:        tool.Function.Name,
				Description: tool.Function.Description,
				Parameters:  parameters,
				Strict:      tool.Function.Strict != nil && *tool.Function.Strict,
			})
		case "custom":
			if tool.Custom.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("custom tool name is required")
			}
			mapped.Functions = append(mapped.Functions, customToolDeclaration(tool.Custom.Name, tool.Custom.Description, tool.Custom.Format))
		default:
			return aistudio.Tools{}, fmt.Errorf("unsupported tool type %q", tool.Type)
		}
	}
	config, allowed, err := openAIToolChoice(choice)
	if err != nil {
		return aistudio.Tools{}, err
	}
	if allowed != nil {
		mapped = restrictAllowedTools(mapped, allowed)
	}
	mapped.ToolConfig = config
	return mapped, nil
}

// openAIToolChoice 转换 tool_choice，allowed_tools、托管工具与 MCP 另外返回允许的工具引用
func openAIToolChoice(raw json.RawMessage) (aistudio.ToolConfig, []toolReference, error) {
	if !rawJSONConfigured(raw) {
		return aistudio.ToolConfig{Mode: "auto"}, nil, nil
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err == nil {
		switch mode {
		case "auto", "none", "required":
			return aistudio.ToolConfig{Mode: mode}, nil, nil
		default:
			return aistudio.ToolConfig{}, nil, fmt.Errorf("unsupported tool_choice %q", mode)
		}
	}
	var object struct {
		toolReference
		Mode         string          `json:"mode"`
		Tools        []toolReference `json:"tools"`
		AllowedTools *struct {
			Mode  string          `json:"mode"`
			Tools []toolReference `json:"tools"`
		} `json:"allowed_tools"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return aistudio.ToolConfig{}, nil, fmt.Errorf("invalid tool_choice: %w", err)
	}
	switch object.Type {
	case "allowed_tools":
		if object.AllowedTools != nil {
			object.Mode, object.Tools = object.AllowedTools.Mode, object.AllowedTools.Tools
		}
		if object.Mode != "auto" && object.Mode != "required" {
			return aistudio.ToolConfig{}, nil, fmt.Errorf("allowed_tools mode must be auto or required")
		}
		config := aistudio.ToolConfig{Mode: object.Mode}
		for _, tool := range object.Tools {
			config.AllowedFunctionNames = append(config.AllowedFunctionNames, tool.functionNames()...)
		}
		return config, append([]toolReference{}, object.Tools...), nil
	case "mcp":
		return aistudio.ToolConfig{Mode: "required"}, []toolReference{object.toolReference}, nil
	case "file_search", "image_generation", "programmatic_tool_calling", "tool_search":
		return aistudio.ToolConfig{Mode: "auto"}, nil, nil
	}
	if hostedGoogleTools[object.Type] != "" {
		return aistudio.ToolConfig{Mode: "required"}, []toolReference{object.toolReference}, nil
	}
	if name := object.functionName(); name != "" {
		return aistudio.ToolConfig{Mode: "required", AllowedFunctionNames: []string{name}}, nil, nil
	}
	if object.Type == "function" || object.Type == "custom" {
		return aistudio.ToolConfig{}, nil, fmt.Errorf("named tool_choice requires a name")
	}
	return aistudio.ToolConfig{}, nil, fmt.Errorf("unsupported tool_choice type %q", object.Type)
}

// googleToolName 返回 Chat 工具类型对应的 Google 工具，不是 Google 工具时为空；类型取 OpenAI 名称或 Gemini API 的 snake_case、camelCase 名称
func googleToolName(kind string) string {
	switch strings.ReplaceAll(strings.ToLower(kind), "_", "") {
	case "googlesearch":
		return "google_search"
	case "codeexecution":
		return "code_execution"
	case "urlcontext":
		return "url_context"
	case "googlemaps":
		return "google_maps"
	}
	return hostedGoogleTools[kind]
}

var hostedGoogleTools = map[string]string{
	"web_search": "google_search", "web_search_2025_08_26": "google_search", "web_search_preview": "google_search",
	"web_search_preview_2025_03_11": "google_search", "code_interpreter": "code_execution", "url_context": "url_context",
	"google_maps": "google_maps", "image_search": "image_search",
}

// restrictAllowedTools 只保留 allowed 引用的函数、托管 Google 工具与 MCP 服务器
// 同一 MCP 服务器仅出现带工具名的引用时，只允许这些工具
func restrictAllowedTools(tools aistudio.Tools, allowed []toolReference) aistudio.Tools {
	names, google := make(map[string]bool), make(map[string]bool)
	for _, reference := range allowed {
		if functions := reference.functionNames(); len(functions) > 0 {
			for _, name := range functions {
				names[name] = true
			}
		} else if tool := hostedGoogleTools[reference.Type]; tool != "" {
			google[tool] = true
		}
	}
	tools.Functions = slices.DeleteFunc(tools.Functions, func(declaration aistudio.FunctionDeclaration) bool { return !names[declaration.Name] })
	tools.Google = slices.DeleteFunc(tools.Google, func(tool string) bool { return !google[tool] })
	if !google["google_search"] {
		tools.GoogleSearch = nil
	}
	servers := allowedMCPServers(allowed)
	kept := make([]aistudio.MCPServer, 0, len(tools.MCPServers))
	for _, server := range tools.MCPServers {
		if server, ok := restrictMCPServer(server, servers); ok {
			kept = append(kept, server)
		}
	}
	tools.MCPServers = kept
	return tools
}

// restrictMCPServer 按 tool_choice 限定的 MCP 服务器与工具名裁剪 server
// 与 server.AllowedTools 取交集；服务器不被允许或交集为空时返回 false
func restrictMCPServer(server aistudio.MCPServer, restricted map[string][]string) (aistudio.MCPServer, bool) {
	names, ok := restricted[server.Name]
	if !ok {
		return server, false
	}
	if names != nil {
		if server.AllowedTools == nil {
			server.AllowedTools = names
		} else {
			var common []string
			for _, name := range server.AllowedTools {
				if slices.Contains(names, name) {
					common = appendUnique(common, name)
				}
			}
			if len(common) == 0 {
				return server, false
			}
			server.AllowedTools = common
		}
	}
	if server.AllowedTools != nil && len(server.AllowedTools) == 0 {
		return server, false
	}
	return server, true
}

// allowedMCPServers 返回引用中限定的 MCP 服务器标签与工具名，工具名为 nil 表示该服务器的全部工具
func allowedMCPServers(allowed []toolReference) map[string][]string {
	servers := make(map[string][]string)
	for _, reference := range allowed {
		if reference.Type != "mcp" {
			continue
		}
		if names, seen := servers[reference.ServerLabel]; reference.Name == "" {
			servers[reference.ServerLabel] = nil
		} else if !seen || names != nil {
			servers[reference.ServerLabel] = appendUnique(names, reference.Name)
		}
	}
	return servers
}

// toolReference 是 tool_choice 与 allowed_tools 中对单个工具的引用
type toolReference struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Namespace   string `json:"namespace"`
	ServerLabel string `json:"server_label"`
	Function    *struct {
		Name string `json:"name"`
	} `json:"function"`
	Custom *struct {
		Name string `json:"name"`
	} `json:"custom"`
}

// functionName 返回引用对应的声明函数名，客户端执行工具使用固定函数名，托管工具返回空串
func (reference toolReference) functionName() string {
	switch reference.Type {
	case "function", "custom":
		name := reference.Name
		if reference.Function != nil {
			name = reference.Function.Name
		}
		if reference.Custom != nil {
			name = reference.Custom.Name
		}
		if name != "" {
			name = namespacedName(reference.Namespace, name)
		}
		return name
	case "local_shell", "shell", "apply_patch", "video_read":
		return reference.Type
	case "computer", "computer_use", "computer_use_preview":
		return "computer"
	}
	return ""
}

// functionNames 返回引用对应的全部声明函数名，客户端 video_read 工具声明为 video_metadata 与 video_read 两个函数
func (reference toolReference) functionNames() []string {
	switch name := reference.functionName(); {
	case name == "":
		return nil
	case name == "video_read":
		return []string{"video_metadata", "video_read"}
	default:
		return []string{name}
	}
}

// openAIServiceTier 把 OpenAI service_tier 转为 Gemini 服务等级，auto、default 与 scale 使用上游默认等级
func openAIServiceTier(tier string) string {
	if tier == "flex" || tier == "priority" {
		return tier
	}
	return ""
}

// openAIResponseServiceTier 返回响应的 service_tier：上游用量报告 flex 或 priority 时取该等级，其余为 default
func openAIResponseServiceTier(usage *aistudio.Usage) string {
	if usage != nil && usage.Details != nil {
		if tier := strings.ToLower(usage.Details.ServiceTier); tier == "flex" || tier == "priority" {
			return tier
		}
	}
	return "default"
}

func appendUnique(values []string, value string) []string {
	for _, current := range values {
		if current == value {
			return values
		}
	}
	return append(values, value)
}

func (request chatRequest) generationConfig() (aistudio.GenerationConfig, error) {
	if request.N != nil && (*request.N < 1 || *request.N > maxChatChoices) {
		return aistudio.GenerationConfig{}, fmt.Errorf("n must be between 1 and %d", maxChatChoices)
	}
	config := aistudio.GenerationConfig{
		Temperature:     request.Temperature,
		TopP:            request.TopP,
		TopK:            request.TopK,
		ReasoningEffort: request.ReasoningEffort,
		Seed:            request.Seed,
	}
	if request.MaxCompletionTokens != nil {
		config.MaxOutputTokens = request.MaxCompletionTokens
	} else {
		config.MaxOutputTokens = request.MaxTokens
	}
	format, voice, err := request.audioOutput()
	if err != nil {
		return config, err
	}
	if format != "" {
		config.ResponseModalities = []aistudio.ResponseModality{aistudio.ResponseModalityAudio}
		if voice != "" {
			config.SpeechConfig = &aistudio.SpeechConfig{VoiceName: voice}
		}
	}
	stop, err := decodeStopSequences(request.Stop)
	if err != nil {
		return config, err
	}
	config.StopSequences = stop
	if rawJSONConfigured(request.Reasoning) {
		var reasoning struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(request.Reasoning, &reasoning); err != nil {
			return config, fmt.Errorf("invalid reasoning: %w", err)
		}
		if reasoning.Effort != "" {
			config.ReasoningEffort = reasoning.Effort
		}
	}
	if thinking := request.ExtraBody.Google.ThinkingConfig; thinking != nil {
		if thinking.ThinkingLevel != "" {
			config.ReasoningEffort = thinking.ThinkingLevel
		}
		// thinking_budget -1 为动态思考，使用模型默认思考设置
		if thinking.ThinkingBudget != nil && *thinking.ThinkingBudget != -1 {
			config.ThinkingBudget = thinking.ThinkingBudget
		}
		if thinking.IncludeThoughts != nil {
			config.HideThinking = !*thinking.IncludeThoughts
		}
	}
	if rawJSONConfigured(request.ResponseFormat) {
		var format struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Description string          `json:"description"`
				Schema      json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		}
		if err := json.Unmarshal(request.ResponseFormat, &format); err != nil {
			return config, fmt.Errorf("invalid response_format: %w", err)
		}
		switch format.Type {
		case "json_object":
			config.ResponseMIMEType = "application/json"
		case "json_schema":
			config.ResponseMIMEType = "application/json"
			schema, err := describedSchema(format.JSONSchema.Schema, format.JSONSchema.Description)
			if err != nil {
				return config, fmt.Errorf("invalid response_format json_schema: %w", err)
			}
			config.ResponseJSONSchema = schema
		case "", "text":
		default:
			return config, fmt.Errorf("unsupported response_format type %q", format.Type)
		}
	}
	return config, nil
}

func decodeStopSequences(raw json.RawMessage) ([]string, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return normalizeStopSequences([]string{single}), nil
	}
	var multiple []string
	if err := json.Unmarshal(raw, &multiple); err != nil {
		return nil, fmt.Errorf("stop must be a string or string array")
	}
	return normalizeStopSequences(multiple), nil
}

// describedSchema 把结构化输出格式的 description 写入 JSON Schema 顶层 description
// Schema 自带 description 时空行接在其后，未提供 Schema 时只含 description
func describedSchema(schema json.RawMessage, description string) (json.RawMessage, error) {
	if description == "" {
		return schema, nil
	}
	object := map[string]json.RawMessage{}
	if rawJSONConfigured(schema) {
		if err := json.Unmarshal(schema, &object); err != nil {
			return nil, err
		}
	}
	var own string
	if raw, ok := object["description"]; ok && json.Unmarshal(raw, &own) == nil && own != "" {
		description += "\n\n" + own
	}
	object["description"], _ = json.Marshal(description)
	return json.Marshal(object)
}

func systemSegments(text string) []string {
	if text == "" {
		return nil
	}
	return []string{text}
}

func normalizeStopSequences(values []string) []string {
	var normalized []string
	for _, value := range values {
		if value != "" {
			normalized = append(normalized, value)
		}
	}
	return normalized
}
