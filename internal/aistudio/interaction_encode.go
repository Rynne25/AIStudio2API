package aistudio

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"
)

var interactionThinkingLevels = map[int64]int64{4: 1, 1: 2, 2: 3, 3: 4, 5: 5}

// interactionCancelTimeout 是取消后台任务的期限，包含等待账户请求槽位的时间
const interactionCancelTimeout = time.Minute

// 对齐官网 GetInteractionStream 退避重连参数：
// 1s -> 2s -> 4s -> 8s -> 16s -> 30s 上限，75%–100% 抖动；RPC 码 4 与 16 的重连合计最多 3 次，码 16 只在该次取流持续满 1 分钟后失败时重连；
// 建流 403 短竞态单独限制次数避免确定性权限错误长时间空等
var (
	interactionStreamMaxRetries                = 5
	interactionStreamMaxDeadlineAuthRetries    = 3
	interactionStreamUnauthenticatedRetryAfter = time.Minute
	interactionStreamMaxForbiddenRetries       = 3
	interactionStreamRetryBase                 = time.Second
	interactionStreamRetryCap                  = 30 * time.Second
	interactionStreamRetryJitter               = func() float64 { return 0.75 + 0.25*rand.Float64() }
)

// 对齐官网 CancelInteraction 遇 RPC 码 5（NOT_FOUND）时自首次发送起 2 秒内的重试窗口与退避参数
var (
	interactionCancelRetryWindow = 2 * time.Second
	interactionCancelRetryBase   = time.Second
	interactionCancelRetryCap    = 8 * time.Second
)

// interactionTerminalError 标记云端 Interaction 已进入终态（failed / cancelled），
// 避免同任务重连或对已结束的任务再发送 CancelInteraction
type interactionTerminalError struct {
	err *RPCError
}

func (e *interactionTerminalError) Error() string { return e.err.Error() }

func (e *interactionTerminalError) Unwrap() error { return e.err }

func unwrapInteractionTerminalError(err error) (error, bool) {
	var terminal *interactionTerminalError
	if errors.As(err, &terminal) {
		return terminal.err, true
	}
	return err, false
}

// interactionMediaMIME 按 content delta 索引（1 图片、2 音频、3 PDF、4 视频）定义 MIME 枚举与缺省类型
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
var interactionMediaMIME = map[int]interactionMIME{
	1: {codes: map[int64]string{1: "image/png", 2: "image/jpeg", 3: "image/webp", 4: "image/heic", 5: "image/heif", 7: "image/gif", 8: "image/bmp", 9: "image/tiff"}, unlisted: "image/jpeg"},
	2: {codes: map[int64]string{1: "audio/wav", 2: "audio/mp3", 3: "audio/aiff", 4: "audio/aac", 5: "audio/ogg", 6: "audio/flac", 7: "audio/mpeg", 8: "audio/m4a", 9: "audio/l16", 10: "audio/s16le", 11: "audio/opus", 12: "audio/alaw", 13: "audio/mulaw"}, unlisted: "audio/wav"},
	3: {codes: map[int64]string{1: "application/pdf"}, unlisted: "application/pdf"},
	4: {codes: map[int64]string{1: "video/mp4", 2: "video/mpeg", 3: "video/mpg", 4: "video/mov", 5: "video/avi", 6: "video/x-flv", 7: "video/webm", 8: "video/wmv", 9: "video/3gpp"}, unlisted: "video/mp4"},
}

// interactionImageCode 返回内联图片的 MIME 枚举，MIME 不在图片枚举表中时返回 false
func interactionImageCode(mime string) (int64, bool) {
	lower := strings.ToLower(strings.TrimSpace(mime))
	for code, value := range interactionMediaMIME[1].codes {
		if value == lower {
			return code, true
		}
	}
	return 0, false
}

// interactionInline 表示附件经 Interaction 模型路径与官网一样以内联数据发送：图片枚举表中的图片，以及模型轮中回放的音频
func interactionInline(role Role, mime string) bool {
	_, ok := interactionImageCode(mime)
	return ok || role == RoleAssistant && strings.HasPrefix(strings.ToLower(mime), "audio/")
}

// interactionOfficeMIME 是上游内联文档接受的 Office 与 OpenDocument 类型
var interactionOfficeMIME = map[string]bool{
	"application/hwp":                                 true,
	"application/hwp+zip":                             true,
	"application/msword":                              true,
	"application/vnd.ms-excel":                        true,
	"application/vnd.ms-powerpoint":                   true,
	"application/vnd.oasis.opendocument.presentation": true,
	"application/vnd.oasis.opendocument.spreadsheet":  true,
	"application/vnd.oasis.opendocument.text":         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template":   true,
}

// interactionMediaType 返回附件内联时在 Content 中的数组下标、MIME 枚举，以及没有枚举的文档写出的 MIME
// 枚举表没有的图片、音频与视频写该类缺省枚举，由上游按内容识别；上游只接受部分文本子类型，文本类都写 text/plain；ok 为 false 时上游不接受内联
func interactionMediaType(mime string) (field int, code int64, document string, ok bool) {
	if field, code, ok = interactionMediaCode(mime); ok {
		return field, code, "", true
	}
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	major, _, _ := strings.Cut(base, "/")
	switch {
	case major == "image":
		field = 1
	case major == "audio":
		field = 2
	case major == "video":
		field = 4
	case interactionOfficeMIME[base]:
		return 3, 0, base, true
	case major == "text" || base == "application/json" || base == "application/x-ipynb+json":
		return 3, 0, "text/plain", true
	default:
		return 0, 0, "", false
	}
	_, code, _ = interactionMediaCode(interactionMediaMIME[field].unlisted)
	return field, code, "", true
}

// interactionMedia 把内联附件编码为 Content：图片、音频、文档与视频依次位于 field 2 至 5，值为 MIME 枚举与 Base64 数据，音频另在 field 7、没有枚举的文档另在 field 6 写 MIME
func interactionMedia(blob *Blob) ([]any, error) {
	field, code, document, ok := interactionMediaType(blob.MIME)
	if !ok {
		return nil, fmt.Errorf("不支持的 MIME 类型 %q", blob.MIME)
	}
	media := []any{zeroNil(code), BlobBase64JSON{blob: blob}}
	switch {
	case field == 2:
		media = append(media, nil, nil, nil, nil, blob.MIME)
	case document != "":
		media = append(media, nil, nil, nil, document)
	}
	content := make([]any, field+1)
	content[field] = media
	return content, nil
}

// setInteractionResolution 把输入分辨率写入图片与视频内容块的 field 4，其他内容块没有分辨率
func setInteractionResolution(content []any, value string) error {
	resolution, err := encodeMediaResolution(value)
	field := len(content) - 1
	if err != nil || resolution == nil || field != 1 && field != 4 {
		return err
	}
	content[field] = setWireField(content[field].([]any), 3, resolution)
	return nil
}

// inheritMediaResolution 把请求级输入分辨率写到没有单独设置的附件上，用于没有请求级字段的 Interaction 模型
func inheritMediaResolution(contents []Content, resolution string) []Content {
	if resolution == "" {
		return contents
	}
	contents = slices.Clone(contents)
	for index := range contents {
		contents[index].Parts = slices.Clone(contents[index].Parts)
		for number := range contents[index].Parts {
			if part := &contents[index].Parts[number]; part.InlineData != nil {
				part.MediaResolution = cmp.Or(part.MediaResolution, resolution)
			}
		}
	}
	return contents
}

// interactionMIME 是一类媒体的 MIME 枚举与枚举缺省或不在表中时的 MIME
type interactionMIME struct {
	codes    map[int64]string
	unlisted string
}

// interactionStatusHTTP 把流尾 google.rpc 状态码换算为 HTTP 状态
var interactionStatusHTTP = map[int64]int{
	3: http.StatusBadRequest, 4: http.StatusGatewayTimeout, 5: http.StatusNotFound, 7: http.StatusForbidden,
	8: http.StatusTooManyRequests, 9: http.StatusBadRequest, 13: http.StatusInternalServerError,
	14: http.StatusServiceUnavailable, 16: http.StatusUnauthorized,
}

// interactionVideoAspectRatios 是 Interaction 视频输出格式的宽高比枚举
var interactionVideoAspectRatios = map[string]int64{"16:9": 1, "9:16": 2}

// interactionVideoResolutions 是 Interaction 视频输出格式的分辨率枚举
var interactionVideoResolutions = map[string]int64{"360p": 1, "720p": 2, "1080p": 3, "4k": 4}

// interactionVideoTasks 是 Interaction 视频任务枚举，名称取 Interactions API video_config.task
var interactionVideoTasks = map[string]int64{"text_to_video": 1, "image_to_video": 2, "reference_to_video": 3, "edit": 4, "extend": 5}

// thinkingLevelCode 把目录中保存的思考档位名称换算回 ListModels 数值码
func thinkingLevelCode(name string) int64 {
	for code, label := range buildThinkingLevels {
		if strings.EqualFold(label, strings.TrimSpace(name)) {
			return code
		}
	}
	return 0
}

// modelGenerationDefaults 从 Model 还原 Interaction 编码所需的生成默认值
func modelGenerationDefaults(model Model) GenerationDefaults {
	defaults := GenerationDefaults{
		MaxOutputTokens:          model.OutputTokenLimit,
		MaxOutputTokensSupported: model.Capabilities["capability_code_64"],
		Temperature:              model.Temperature,
		TopP:                     model.TopP,
		TopK:                     model.TopK,
		Thinking:                 model.Capabilities["thinking"],
		ThinkingBudget:           model.Capabilities["thinking_budget"],
		ThinkingLevel:            model.Capabilities["thinking_level"],
		DefaultThinkingLevel:     2,
		ImageRoute:               model.Capabilities["image_route"],
		OutputResolution:         model.Capabilities["output_resolution"],
		EnhancedCivicAnswers:     model.Capabilities["capability_code_18"],
		InteractionStream:        model.Capabilities["interaction_stream"],
		InteractionTask:          model.Capabilities["interaction_task"],
		InteractionAgent:         model.Capabilities["interaction_agent"],
		InteractionModel:         model.Capabilities["interaction_model"],
		VideoOutput:              model.Capabilities["secondary_capability_code_14"] && model.Capabilities["chat_model"],
	}
	if code := thinkingLevelCode(model.DefaultThinkingLevel); code > 0 {
		defaults.DefaultThinkingLevel = code
	}
	for _, name := range model.ThinkingLevels {
		if code := thinkingLevelCode(name); code > 0 {
			defaults.ThinkingLevels = append(defaults.ThinkingLevels, code)
		}
	}
	if resolutions := model.CapabilityOptions["video_output_resolutions"]; len(resolutions) > 0 {
		defaults.VideoResolution = resolutions[0]
	}
	return defaults
}

// encodeInteractionRequestParts 编码 CreateInteractionStream 与 CreateInteraction 请求，返回正文、WAA proof 偏移与绑定内容
// 按 route.Target 写入模型（field 18）或 agent（field 19），按 route.Method 选择流式或后台任务信封；含 4 KiB 以上 Base64 附件时正文分段返回，proof 位置为段下标
func encodeInteractionRequestParts(request GenerateRequest, model Model, defaults GenerationDefaults, route InteractionRouting) ([]byte, int, [][]byte, int, []Content, error) {
	wire, binding, err := buildInteractionRequestWire(request, model, defaults, route)
	if err != nil {
		return nil, 0, nil, -1, nil, err
	}
	if hasLargeRawBase64(request.Contents) {
		parts, proofPart, err := marshalWAAArrayParts(wire, 5)
		return nil, 0, parts, proofPart, binding, err
	}
	body, proofAt, err := marshalWAAArray(wire, 5)
	return body, proofAt, nil, -1, binding, err
}

// buildInteractionRequestWire 构造外层信封 [streamFlag, 1, taskFlag, interaction, waaProof, 1]
// 流式模式 field 1=1 且 field 3=nil，后台任务模式 field 1=nil 且 field 3=1；field 5（idx 4）留空供填入 WAA proof
func buildInteractionRequestWire(request GenerateRequest, model Model, defaults GenerationDefaults, route InteractionRouting) ([]any, []Content, error) {
	streamFlag, taskFlag := any(nil), any(int64(1))
	if route.IsStream() {
		streamFlag, taskFlag = int64(1), nil
	}
	if route.IsAgent() {
		interaction, binding, err := encodeAgentInteraction(request, model)
		if err != nil {
			return nil, nil, err
		}
		return []any{streamFlag, int64(1), taskFlag, interaction, nil, int64(1)}, binding, nil
	}
	interaction, binding, err := encodeModelInteraction(request, model, defaults)
	if err != nil {
		return nil, nil, err
	}
	// 官网音乐页的外层 field 2 为空
	second := any(int64(1))
	if model.Capabilities["music_route"] {
		second = nil
	}
	return []any{streamFlag, second, taskFlag, interaction, nil, int64(1)}, binding, nil
}

// encodeModelInteraction 编码 ListModels field 79 kind == 2 模型目标的 Interaction 正文
// 模型目标写入 field 18（idx 17）并保留多轮历史，响应格式写入 field 54/55，视频聊天模型另写 config field 25（idx 24）
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func encodeModelInteraction(request GenerateRequest, model Model, defaults GenerationDefaults) ([]any, []Content, error) {
	if request.AgentConfig != nil {
		return nil, nil, fmt.Errorf("模型 %s 不接受 agent_config", request.Model)
	}
	contents := request.Contents
	var priorCallNames map[string]string
	continued := request.PreviousInteractionID != ""
	if continued {
		// 续接上游 interaction 时只发送最后一个模型轮之后的新输入与工具结果，保留前序调用名供结果补齐
		priorCallNames = functionCallNames(request.Contents)
		contents = AgentInput(request.Contents, true)
	}
	functionNames, _ := buildFunctionNameMap(request.Tools.Functions, request.Contents)
	system := request.systemWithFunctionNames(functionNames)
	if model.Capabilities["music_route"] {
		contents, system = promptWithSystem(contents, system), nil
	}
	contents, inputResolution := modelMediaSettings(contents, request.Config.MediaResolution, defaults)
	if defaults.PartMediaResolution {
		contents = inheritMediaResolution(contents, inputResolution)
	}
	nativeTools := model.Capabilities["function_declarations"]
	steps, binding, hasModelTurn, err := encodeInteractionStepsWithNames(contents, nativeTools, continued, priorCallNames, functionNames)
	if err != nil {
		return nil, nil, err
	}
	level, err := interactionThinkingLevel(request.Config, defaults)
	if err != nil {
		return nil, nil, err
	}
	requested := positiveSetting(request.Config.MaxOutputTokens)
	var maxOutput int64
	if defaults.MaxOutputTokensSupported && (defaults.MaxOutputTokens > 0 || requested != nil) {
		maxOutput = defaults.MaxOutputTokens
		if requested != nil {
			maxOutput = *requested
		}
		if defaults.MaxOutputTokens > 0 && maxOutput > defaults.MaxOutputTokens {
			maxOutput = defaults.MaxOutputTokens
		}
	}
	isVideo := defaults.VideoOutput || defaults.VideoResolution != "" || (model.Capabilities["secondary_capability_code_14"] && model.Capabilities["chat_model"])
	var video []any
	var task int64
	if isVideo {
		video, task, err = interactionVideoFormat(request.Config.VideoConfig, defaults.VideoResolution)
		if err != nil {
			return nil, nil, err
		}
	}
	// GenerationConfig：按能力码写入 idx 0 温度、1 topP、2 seed、5 思考档位、6 思考摘要、7 输出上限、12 图像、22 转写、24 视频任务
	config := make([]any, 25)
	if model.Capabilities["capability_code_62"] {
		if temperature := cmp.Or(cappedSetting(request.Config.Temperature, 2), defaults.Temperature); temperature != nil {
			config[0] = *temperature
		}
	}
	if model.Capabilities["capability_code_23"] {
		if topP := cmp.Or(cappedSetting(request.Config.TopP, 1), defaults.TopP); topP != nil {
			config[1] = *topP
		}
	}
	if request.Config.Seed != nil {
		config[2] = *request.Config.Seed
	}
	if level != 0 {
		config[5] = level
	}
	if defaults.Thinking || defaults.ThinkingLevel || len(defaults.ThinkingLevels) > 0 {
		config[6] = int64(1)
	}
	if maxOutput > 0 {
		config[7] = maxOutput
	}
	var image ImageConfig
	if request.Config.ImageConfig != nil {
		image = *request.Config.ImageConfig
	}
	aspect := ""
	if model.Capabilities["aspect_ratio"] && !isVideo {
		aspect = strings.TrimSpace(image.AspectRatio)
	}
	resolution := ""
	if model.Capabilities["output_resolution"] {
		switch resolution = strings.TrimSpace(image.ImageSize); {
		case strings.EqualFold(resolution, "auto"):
			resolution = ""
		case resolution == "" && !isVideo:
			resolution = defaults.DefaultImageSize
		}
	}
	// ImageConfig：宽高比、分辨率与任务（upscale=1、svg_layering=2）
	imageConfig := []any{emptyNil(aspect), emptyNil(resolution), nil, nil, nil}
	if taskCode, ok := imageTasks[image.Task]; ok {
		imageConfig[4] = taskCode
	}
	if imageConfig = trimWireNil(imageConfig); len(imageConfig) > 0 {
		config[12] = imageConfig
	}
	transcription, err := encodeInteractionTranscription(request.Config.TranscriptionConfig)
	if err != nil {
		return nil, nil, err
	}
	if len(transcription) > 0 {
		config[22] = transcription
	}
	if isVideo && (!hasModelTurn || task != 0) {
		config[24] = []any{}
		if task != 0 {
			config[24] = []any{task}
		}
	}
	config = trimWireNil(config)

	responseMIME := strings.TrimSpace(request.Config.ResponseMIMEType)
	var textFormat []any
	if schema := request.Config.responseSchema(); len(schema) > 0 {
		if _, err := encodeResponseSchema(schema); err != nil {
			return nil, nil, fmt.Errorf("response schema: %w", err)
		}
		if responseMIME == "" {
			responseMIME = "application/json"
		}
		schemaRaw := schema
		if len(request.Config.ResponseSchema) > 0 {
			schemaRaw, err = normalizeInteractionSchema(schema)
			if err != nil {
				return nil, nil, fmt.Errorf("response schema: %w", err)
			}
		}
		if strings.EqualFold(responseMIME, "application/json") && bytes.HasPrefix(bytes.TrimSpace(schemaRaw), []byte("{")) {
			schemaStruct, err := encodeWireStructJSON(schemaRaw)
			if err != nil {
				return nil, nil, fmt.Errorf("response schema: %w", err)
			}
			textFormat = []any{int64(1), schemaStruct}
		} else {
			system = append(slices.Clone(system), describedSchema("", schema))
			if mimeCode := interactionTextMIMEType(responseMIME); mimeCode != 0 {
				textFormat = []any{mimeCode}
			}
		}
	} else if mimeCode := interactionTextMIMEType(responseMIME); mimeCode != 0 {
		textFormat = []any{mimeCode}
	}
	var tools []any
	if !isVideo && request.Tools.ToolConfig.Mode != "none" {
		tools, err = interactionToolsWithNames(request.Tools, model, false, functionNames)
		if err != nil {
			return nil, nil, err
		}
	}
	var modalities []int64
	if len(request.Config.ResponseModalities) > 0 || model.Capabilities["music_route"] {
		modalities, err = encodeResponseModalities(EffectiveResponseModalities(request.Config.ResponseModalities, model))
		if err != nil {
			return nil, nil, err
		}
	}

	interaction := make([]any, 55)
	if text := strings.TrimSpace(SystemText(system)); text != "" {
		interaction[6] = text
	}
	if len(tools) > 0 {
		interaction[7] = tools
	}
	if len(modalities) > 0 {
		interaction[13] = modalities
	}
	if request.PreviousInteractionID != "" {
		interaction[16] = request.PreviousInteractionID
	}
	target := []any{wireModelName(request.Model)}
	if len(config) > 0 {
		target = append(target, config)
	}
	interaction[17] = target
	interaction[26] = []any{steps}
	// field 54 (ResponseFormatList)：文本格式写 field 2，视频输出聊天模型非编辑任务写 field 4
	var formats []any
	if len(textFormat) > 0 {
		formats = append(formats, []any{nil, textFormat})
	}
	if isVideo && task != interactionVideoTasks["edit"] && interactionVideoFormatNonEmpty(video) {
		formats = append(formats, []any{nil, nil, nil, video})
	}
	// ImageResponseFormat：field 1 为 MIME（1=JPEG、2=PNG），field 6 为背景枚举
	// 仅有图片格式时置于 field 55（idx 54），另有其他格式时并入 field 54（idx 53）列表
	imageFormat := make([]any, 6)
	switch image.OutputMIME {
	case "image/jpeg":
		imageFormat[0] = int64(1)
	case "image/png":
		imageFormat[0] = int64(2)
	}
	if background, ok := imageBackgrounds[image.Background]; ok && defaults.ImageBackground {
		imageFormat[5] = background
	}
	if imageFormat = trimWireNil(imageFormat); len(imageFormat) > 0 && !isVideo {
		format := []any{nil, nil, imageFormat}
		if len(formats) == 0 {
			interaction[54] = format
		} else {
			formats = append(formats, format)
		}
	}
	if len(formats) > 0 {
		interaction[53] = []any{formats}
	}
	return trimWireNil(interaction), binding, nil
}

// promptWithSystem 把系统指令文本写在第一个用户轮的开头，供不接受系统指令的音乐模型使用
func promptWithSystem(contents []Content, system []string) []Content {
	text := strings.TrimSpace(SystemText(system))
	index := slices.IndexFunc(contents, func(content Content) bool { return content.Role == RoleUser })
	if text == "" || index < 0 {
		return contents
	}
	contents = slices.Clone(contents)
	parts := slices.Clone(contents[index].Parts)
	if first := slices.IndexFunc(parts, func(part Part) bool { return part.Text != "" && !part.Thought }); first >= 0 {
		parts[first].Text = text + "\n\n" + parts[first].Text
	} else {
		parts = append([]Part{{Text: text}}, parts...)
	}
	contents[index].Parts = parts
	return contents
}

// interactionTextMIMEType 将文本响应 MIME 映射为 TextResponseFormat.mimeType 枚举（1 JSON、2 纯文本）
func interactionTextMIMEType(mime string) int64 {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "application/json":
		return 1
	case "text/plain":
		return 2
	default:
		return 0
	}
}

// normalizeInteractionSchema 清理 OpenAPI Schema 空值与整数写法，并复用 validationSchema 转换大写类型名与 nullable
func normalizeInteractionSchema(raw json.RawMessage) (json.RawMessage, error) {
	cleaned, err := cleanSchemaInput(raw, true)
	if err != nil {
		return nil, err
	}
	return json.Marshal(validationSchema(decodeSchemaValue(cleaned)))
}

// encodeAgentInteraction 编码 ListModels field 79 kind == 1 agent 目标的 Interaction 正文（写入 field 19）
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func encodeAgentInteraction(request GenerateRequest, model Model) ([]any, []Content, error) {
	agent := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	// kind 是该 agent 的 agent_config 类型：带默认模型的 agent 为 antigravity，其余为 deep-research
	kind := "deep-research"
	if model.AgentModel != "" {
		kind = "antigravity"
	}
	if config := request.AgentConfig; config != nil && config.Type != kind {
		return nil, nil, fmt.Errorf("agent_config.type %q 与 agent %s 不匹配，应为 %q", config.Type, agent, kind)
	}
	continued := request.PreviousInteractionID != ""
	steps, binding, _, err := encodeInteractionSteps(AgentInput(request.Contents, continued), false, continued, nil)
	if err != nil {
		return nil, nil, err
	}
	tools, err := interactionTools(request.Tools, model, true)
	if err != nil {
		return nil, nil, err
	}
	interaction := make([]any, 27)
	if system := strings.TrimSpace(SystemText(request.System)); system != "" {
		interaction[6] = system
	}
	if len(tools) > 0 {
		interaction[7] = tools
	}
	// field 17 为续接的上一轮 interaction ID
	if request.PreviousInteractionID != "" {
		interaction[16] = request.PreviousInteractionID
	}
	// field 19 为 agent 目标：field 1 agent 名称，Deep Research 的 field 3 为 agent 配置
	target := []any{agent, nil, deepResearchConfig(request.AgentConfig)}
	if model.AgentModel != "" {
		// Antigravity：field 12 为所选模型与 token 上限
		target = target[:1]
		if config := request.AgentConfig; config != nil && (config.Model != "" || config.MaxTotalTokens > 0) {
			antigravity := make([]any, 7)
			if config.Model != "" {
				antigravity[0] = strings.TrimPrefix(config.Model, "models/")
			}
			if config.MaxTotalTokens > 0 {
				antigravity[6] = config.MaxTotalTokens
			}
			target = append(target, make([]any, 11)...)
			target[11] = antigravity
		}
	}
	if request.Environment != nil || model.AgentModel != "" {
		if err := setInteractionEnvironment(interaction, request.Environment); err != nil {
			return nil, nil, err
		}
	}
	interaction[18] = target
	interaction[26] = []any{steps}
	return interaction, binding, nil
}

func interactionVideoFormatNonEmpty(format []any) bool {
	for _, item := range format {
		if item != nil {
			return true
		}
	}
	return false
}

// interactionVideoFormat 编码 VideoResponseFormat（idx 3 宽高比、4 时长的秒数与纳秒余数、5 分辨率）并返回任务枚举
// 宽高比与分辨率取最接近的上游枚举，未设置分辨率时取模型默认分辨率
func interactionVideoFormat(config *VideoConfig, resolution string) ([]any, int64, error) {
	format := []any{nil, nil, nil, nil, nil, nil}
	if value, ok := interactionVideoResolutions[resolution]; ok {
		format[5] = value
	}
	if config == nil {
		return format, 0, nil
	}
	if config.AspectRatio != "" {
		ratio, ok := AspectRatioLog(config.AspectRatio)
		if !ok {
			return nil, 0, fmt.Errorf("无法解析视频宽高比 %q", config.AspectRatio)
		}
		format[3] = interactionVideoAspectRatios[NearestOption(ratio, slices.Collect(maps.Keys(interactionVideoAspectRatios)), AspectRatioLog)]
	}
	if config.DurationSeconds < 0 {
		return nil, 0, fmt.Errorf("视频时长不能为负数")
	}
	if nanos := int64(math.Round(config.DurationSeconds * 1e9)); nanos%1e9 != 0 {
		format[4] = []any{nanos / 1e9, nanos % 1e9}
	} else if nanos > 0 {
		format[4] = []any{nanos / 1e9}
	}
	if config.Resolution != "" {
		height, ok := videoResolutionHeight(config.Resolution)
		if !ok {
			return nil, 0, fmt.Errorf("无法解析视频分辨率 %q", config.Resolution)
		}
		format[5] = interactionVideoResolutions[NearestOption(height, slices.Collect(maps.Keys(interactionVideoResolutions)), videoResolutionHeight)]
	}
	if config.Task == "" {
		return format, 0, nil
	}
	task, ok := interactionVideoTasks[strings.ToLower(config.Task)]
	if !ok {
		return nil, 0, fmt.Errorf("video task 必须是 text_to_video、image_to_video、reference_to_video、edit 或 extend")
	}
	return format, task, nil
}

// functionCallNames 收集对话中带 ID 的函数调用名称，供带 previous_interaction_id 续接时补齐工具结果名称
