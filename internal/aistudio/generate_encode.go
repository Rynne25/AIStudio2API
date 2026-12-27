package aistudio

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
	"slices"
	"strconv"
	"strings"
)

var errStopSequenceMatched = errors.New("stop sequence matched")

// regenerations 是上游以函数调用格式错误、意外的工具调用或响应格式异常结束、流中断或流尾 5xx 错误且客户端没有收到内容时重新生成的次数上限
const regenerations = 3

type tokenCountResult struct {
	count TokenCount
	err   error
}

// encodeGenerateContentPrepared 编码 GenerateContent 请求数组，返回正文与 WAA proof（field 5）起始字节偏移
// 含 4 KiB 以上 Base64 附件时正文分段返回，proof 位置为段下标
func encodeGenerateContentPrepared(request GenerateRequest, defaults GenerationDefaults, runtime RequestContext) ([]byte, int, [][]byte, int, *GenerateBodyMeta, error) {
	wire, err := buildGenerateContentWire(request, defaults, runtime)
	if err != nil {
		return nil, 0, nil, -1, nil, err
	}
	if hasLargeRawBase64(request.Contents) {
		parts, proofPart, err := marshalWAAArrayParts(wire, 5)
		if err != nil {
			return nil, 0, nil, -1, nil, err
		}
		return nil, 0, parts, proofPart, buildGenerateBodyMeta(request, wire, nil), nil
	}
	body, proofAt, err := marshalWAAArray(wire, 5)
	if err != nil {
		return nil, 0, nil, -1, nil, err
	}
	var turns []json.RawMessage
	if fields, ok := jsonscan.SplitArray(body); ok {
		turns, _ = jsonscan.SplitArray(fields[1])
	}
	return body, proofAt, nil, -1, buildGenerateBodyMeta(request, wire, turns), nil
}

// buildGenerateContentWire 构造 GenerateContent 请求数组，末尾至少保留到 idx 4（field 5）供填入 WAA proof
// 字段映射：idx 0 模型、1 contents、2 safety、3 generationConfig、4 WAA proof、5 system、6 tools
// idx 10 非续写标志(1)、11 turnToken、13 toolConfig、16 continuationToken
// 依据见 docs/protocol.md「4. ListModels、CountTokens 与 GenerateContent 请求」
func buildGenerateContentWire(request GenerateRequest, defaults GenerationDefaults, runtime RequestContext) ([]any, error) {
	functionNames, _ := buildFunctionNameMap(request.Tools.Functions, request.Contents)
	tools, explicitTools, err := encodeRequestedToolsWithNames(request.Tools, functionNames)
	if err != nil {
		return nil, err
	}
	request.Contents, request.Config.MediaResolution = modelMediaSettings(request.Contents, request.Config.MediaResolution, defaults)
	contents, err := encodeContentsWithNames(request.Contents, functionNames)
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 {
		return nil, fmt.Errorf("GenerateContent contents 不能为空")
	}
	config, err := encodeGenerationConfig(request.Config, defaults)
	if err != nil {
		return nil, err
	}
	if len(config) > 8 && config[8] != nil && responseSchemaBeyondPlayground(request.Config, config[8].([]any)) {
		config[7], config[8] = "application/json", nil
		config = trimWireNil(config)
		request.System = append(slices.Clone(request.System), describedSchema("", request.Config.responseSchema()))
	}
	if defaults.ContinuedOutputTokens > 0 {
		config = continueGenerationConfig(config, request.continuationRound, continuationStep(request, defaults))
	}
	serverSideTools := explicitTools && playgroundServerSteps(request.Tools, defaults.ImageRoute)
	if !explicitTools && defaults.OutputResolution {
		// 可设置分辨率模型的默认扩展工具字段
		tools, explicitTools = []any{[]any{nil, nil, nil, []any{nil, []any{}}}}, true
	}
	var retrieval []any
	if len(tools) > 0 {
		timezone := ""
		if slices.ContainsFunc(tools, groundingTool) {
			timezone = runtime.Timezone
		}
		retrieval = encodeRetrievalConfig(request.Tools.ToolConfig.Retrieval, timezone)
	}
	length := 11
	if request.turnToken != "" {
		length = 12
	}
	if retrieval != nil || serverSideTools {
		length = 14
	}
	if request.continuationToken != "" {
		length = 17
	}
	wire := make([]any, length)
	wire[0] = wireModelName(request.Model)
	wire[1] = contents
	safety, err := resolveSafetySettings(request.SafetySettings, defaults.ImageRoute)
	if err != nil {
		return nil, err
	}
	if len(safety) > 0 {
		wire[2] = encodeSafetySettings(safety)
	}
	wire[3] = config
	if len(request.System) > 0 {
		wire[5] = encodeSystemInstruction(request.systemWithFunctionNames(functionNames))
	}
	if len(tools) > 0 {
		wire[6] = tools
	}
	if defaults.ContinuedOutputTokens == 0 {
		wire[10] = int64(1)
	}
	if request.turnToken != "" {
		wire[11] = request.turnToken
	}
	if retrieval != nil || serverSideTools {
		toolConfig := []any{retrieval}
		if serverSideTools {
			// 客户端要求或内置工具与函数调用同时使用时开启 include_server_side_tool_invocations
			toolConfig = append(toolConfig, nil, true)
		}
		wire[13] = toolConfig
	}
	if request.continuationToken != "" {
		wire[16] = request.continuationToken
	}
	for len(wire) > 5 && wire[len(wire)-1] == nil {
		wire = wire[:len(wire)-1]
	}
	return wire, nil
}

// groundingTool 判断编码后的工具是 Google 搜索或地图检索工具，账户时区只随这两类工具发送
func groundingTool(tool any) bool {
	fields, _ := tool.([]any)
	return len(fields) > 3 && fields[3] != nil || len(fields) > 10 && fields[10] != nil
}

// encodeRetrievalConfig 编码 ToolConfig.retrieval_config：用户坐标、语言代码与时区，都未设置时为 nil
func encodeRetrievalConfig(config *RetrievalConfig, timezone string) []any {
	wire := []any{nil, nil, nil}
	if config != nil && config.Latitude != nil && config.Longitude != nil {
		wire[0] = []any{*config.Latitude, *config.Longitude}
	}
	if config != nil && config.LanguageCode != "" {
		wire[1] = config.LanguageCode
	}
	if timezone != "" {
		wire[2] = timezone
	}
	if wire[0] == nil && wire[1] == nil && wire[2] == nil {
		return nil
	}
	return wire
}

// officialContinuationStep 是官网前端自动续写每轮累加的输出 token 数，依据见 docs/protocol.md「自动续写」
const officialContinuationStep int64 = 32768

// continuationStep 返回自动续写每轮累加的输出 token 数：设置了长输出每轮上限时取设置值，否则按官网
func continuationStep(request GenerateRequest, _ GenerationDefaults) int64 {
	if request.continuationStep > 0 {
		return request.continuationStep
	}
	return officialContinuationStep
}

// continueGenerationConfig 为自动续写模型写入 field 46 续写标志，并将 field 4 换算为第 round 轮累计上限，step 为每轮累加的输出 token 数
func continueGenerationConfig(config []any, round int, step int64) []any {
	for len(config) < 46 {
		config = append(config, nil)
	}
	config[45] = int64(1)
	if total, ok := config[3].(int64); ok {
		config[3] = min(total, int64(round+1)*step)
	}
	return config
}

// responseSchema 返回请求的结构化输出约束，OpenAPI Schema 优先
func (config GenerationConfig) responseSchema() json.RawMessage {
	if len(config.ResponseSchema) > 0 {
		return config.ResponseSchema
	}
	return config.ResponseJSONSchema
}

// generationSettings 是按模型默认值校验并补齐后的有效生成配置，Playground 与 Build 各自由它直接编码
type generationSettings struct {
	maxOutput       *int64
	temperature     *float64
	topP            *float64
	topK            *int
	responseSchema  map[string]any
	modalities      []int64
	speech          []any
	transcription   []any
	mediaResolution any
	image           *ImageConfig
	thinking        *thinkingSettings
}

// thinkingSettings 是有效的思考设置：level 为支持思考档位的模型使用的档位，budget 为思考预算
type thinkingSettings struct {
	level  *int64
	budget *int64
}

// positiveSetting 返回客户端给出的上限类参数，0 与负数与没有设置相同
func positiveSetting[T int | int64](value *T) *T {
	if value == nil || *value <= 0 {
		return nil
	}
	return value
}

// cappedSetting 返回客户端给出的采样参数，负数与没有设置相同，超过上限时取上限
func cappedSetting(value *float64, limit float64) *float64 {
	if value == nil || *value < 0 {
		return nil
	}
	capped := min(*value, limit)
	return &capped
}

// resolveGenerationSettings 校验生成配置并按模型默认值计算输出上限、采样参数、思考档位与预算和默认图片尺寸
func resolveGenerationSettings(config GenerationConfig, defaults GenerationDefaults) (generationSettings, error) {
	var settings generationSettings
	var err error
	if schema := config.responseSchema(); len(schema) > 0 {
		settings.responseSchema, err = encodeResponseSchema(schema)
		if err != nil {
			return settings, fmt.Errorf("response schema: %w", err)
		}
	}
	thinkingLevel := defaults.DefaultThinkingLevel
	effort := normalizedReasoningEffort(config.ReasoningEffort)
	hasReasoningEffort := effort != ""
	thinkingBudget := config.ThinkingBudget
	if parsed, ok, err := parseReasoningEffortLevel(effort, 5); err != nil {
		return settings, err
	} else if ok {
		thinkingLevel = parsed
		if effort == "none" && !defaults.ThinkingLevel && defaults.ThinkingBudget && thinkingBudget == nil {
			zero := int64(0)
			thinkingBudget = &zero
		}
	}
	if hasReasoningEffort && defaults.ThinkingLevel {
		thinkingLevel = closestSupportedThinkingLevel(thinkingLevel, defaults.ThinkingLevels)
	}
	if !defaults.ThinkingLevel {
		hasReasoningEffort = false
	}
	if thinkingBudget != nil && !defaults.ThinkingBudget {
		if defaults.ThinkingLevel && !hasReasoningEffort {
			thinkingLevel = closestSupportedThinkingLevel(thinkingLevelForBudget(*thinkingBudget), defaults.ThinkingLevels)
		}
		thinkingBudget = nil
	}
	limit := max(defaults.MaxOutputTokens, defaults.ContinuedOutputTokens)
	requested := positiveSetting(config.MaxOutputTokens)
	if speech := config.SpeechConfig != nil; speech && requested != nil || !speech && defaults.MaxOutputTokensSupported {
		if limit <= 0 {
			return settings, fmt.Errorf("模型目录缺少有效 output token limit")
		}
		maxOutput := limit
		if requested != nil {
			maxOutput = min(*requested, limit)
		}
		settings.maxOutput = &maxOutput
	}
	settings.temperature = cmp.Or(cappedSetting(config.Temperature, 2), defaults.Temperature)
	settings.topP = cmp.Or(cappedSetting(config.TopP, 1), defaults.TopP)
	settings.topK = cmp.Or(positiveSetting(config.TopK), defaults.TopK)
	if settings.modalities, err = encodeResponseModalities(config.ResponseModalities); err != nil {
		return settings, err
	}
	var image ImageConfig
	if config.ImageConfig != nil {
		image = ImageConfig{AspectRatio: strings.TrimSpace(config.ImageConfig.AspectRatio), ImageSize: strings.TrimSpace(config.ImageConfig.ImageSize), Task: config.ImageConfig.Task}
		if defaults.ImageBackground {
			image.Background = config.ImageConfig.Background
		}
	}
	switch {
	case strings.EqualFold(image.ImageSize, "auto"):
		image.ImageSize = ""
	case image.ImageSize == "" && defaults.OutputResolution:
		image.ImageSize = cmp.Or(defaults.DefaultImageSize, "1K")
	}
	if image != (ImageConfig{}) {
		settings.image = &image
	}
	if settings.speech, err = encodeSpeechConfig(config.SpeechConfig); err != nil {
		return settings, err
	}
	if settings.transcription, err = encodeTranscriptionConfig(config.TranscriptionConfig); err != nil {
		return settings, err
	}
	if settings.mediaResolution, err = encodeMediaResolution(config.MediaResolution); err != nil {
		return settings, err
	}
	if defaults.Thinking || defaults.ThinkingBudget || defaults.ThinkingLevel || thinkingBudget != nil || hasReasoningEffort {
		settings.thinking = &thinkingSettings{budget: thinkingBudget}
		if defaults.ThinkingLevel {
			settings.thinking.level = &thinkingLevel
		}
	}
	return settings, nil
}

// encodeGenerationConfig 将有效生成配置编码为 Playground GenerationConfig 数组
// 字段映射：idx 1 stopSequences、3 maxOutput、4 temperature、5 topP、6 topK、7 responseMimeType
// idx 8 responseSchema、13 enhancedCivicAnswers、14 modalities、15 speech、16 thinking
// idx 17 mediaResolution、18 seed、26 image、31 transcription
// 依据见 docs/protocol.md「4. ListModels、CountTokens 与 GenerateContent 请求」
func encodeGenerationConfig(config GenerationConfig, defaults GenerationDefaults) ([]any, error) {
	settings, err := resolveGenerationSettings(config, defaults)
	if err != nil {
		return nil, err
	}
	image := encodeImageConfig(settings.image)
	length := 14
	if settings.modalities != nil {
		length = 15
	}
	if settings.speech != nil {
		length = 16
	}
	if settings.thinking != nil {
		length = max(length, 17)
	}
	if settings.mediaResolution != nil {
		length = max(length, 18)
	}
	if config.Seed != nil {
		length = max(length, 19)
	}
	if image != nil {
		length = 27
	}
	if settings.transcription != nil {
		length = 32
	}
	wire := make([]any, length)
	if len(config.StopSequences) > 0 {
		wire[1] = append([]string(nil), config.StopSequences...)
	}
	if settings.maxOutput != nil {
		wire[3] = *settings.maxOutput
	}
	if settings.temperature != nil {
		wire[4] = *settings.temperature
	}
	if settings.topP != nil {
		wire[5] = *settings.topP
	}
	if settings.topK != nil {
		wire[6] = *settings.topK
	}
	if config.ResponseMIMEType != "" {
		wire[7] = config.ResponseMIMEType
	}
	if settings.responseSchema != nil {
		wire[8] = playgroundSchema(settings.responseSchema, true, true)
	}
	if defaults.EnhancedCivicAnswers && !slices.Contains(settings.modalities, int64(3)) {
		wire[13] = int64(1)
	}
	if settings.modalities != nil {
		wire[14] = settings.modalities
	}
	if settings.speech != nil {
		wire[15] = settings.speech
	}
	if thinking := settings.thinking; thinking != nil {
		value := []any{int64(1)}
		if thinking.level != nil {
			value = []any{int64(1), nil, nil, generateThinkingLevel(*thinking.level)}
		}
		if thinking.budget != nil {
			if len(value) < 2 {
				value = append(value, nil)
			}
			value[1] = *thinking.budget
		}
		wire[16] = value
	}
	if settings.mediaResolution != nil {
		wire[17] = settings.mediaResolution
	}
	if config.Seed != nil {
		wire[18] = *config.Seed
	}
	if image != nil {
		wire[26] = image
	}
	if settings.transcription != nil {
		wire[31] = settings.transcription
	}
	return trimWireNil(wire), nil
}

// thinkingLevelsByEffort 按强度升序排列内部思考档位编号（minimal=4、low=1、medium=2、high=3、extra_high=5）
var thinkingLevelsByEffort = []int64{4, 1, 2, 3, 5}

// generateThinkingLevel 将 ListModels 思考档位转为请求编号（仅 Extra High 由 5 映为 6）
// 见 docs/protocol.md「GenerateContent」
func generateThinkingLevel(level int64) int64 {
	if level == 5 {
		return 6
	}
	return level
}

// normalizedReasoningEffort 把各协议的思考强度归一为小写，未设置时为空
func normalizedReasoningEffort(value string) string {
	effort := strings.ToLower(strings.TrimSpace(value))
	if effort == "thinking_level_unspecified" {
		return ""
	}
	return effort
}

// ApplyModelSuffix 把模型名末尾的 (思考设置) 写入生成参数并返回去掉后缀的模型 ID，后缀优先于请求体中的思考参数
func ApplyModelSuffix(model string, config GenerationConfig) (string, GenerationConfig, error) {
	open := strings.LastIndex(model, "(")
	if open < 0 || !strings.HasSuffix(model, ")") {
		return model, config, nil
	}
	value := strings.ToLower(strings.TrimSpace(model[open+1 : len(model)-1]))
	model = strings.TrimSpace(model[:open])
	switch value {
	case "auto", "-1":
		config.ReasoningEffort, config.ThinkingBudget = "", nil
	case "none", "minimal", "low", "medium", "high", "xhigh", "extra_high", "max":
		config.ReasoningEffort, config.ThinkingBudget = value, nil
	default:
		budget, err := strconv.ParseInt(value, 10, 64)
		if err != nil || budget < 0 {
			return model, config, fmt.Errorf("%w: 模型名后缀 (%s) 必须是 none、auto、minimal、low、medium、high、xhigh、extra_high、max 或非负整数思考预算", ErrInvalidArgument, value)
		}
		config.ReasoningEffort, config.ThinkingBudget = "", &budget
	}
	return model, config, nil
}

// thinkingLevelForBudget 按思考预算阈值换算档位：<=0→4(minimal)、<=1024→1(low)、<=8192→2(medium)、其余→3(high)
func thinkingLevelForBudget(budget int64) int64 {
	switch {
	case budget <= 0:
		return 4
	case budget <= 1024:
		return 1
	case budget <= 8192:
		return 2
	default:
		return 3
	}
}

func closestSupportedThinkingLevel(requested int64, supported []int64) int64 {
	requestedRank := slices.Index(thinkingLevelsByEffort, requested)
	if requestedRank < 0 || len(supported) == 0 || slices.Contains(supported, requested) {
		return requested
	}
	for distance := 1; distance < len(thinkingLevelsByEffort); distance++ {
		lower := requestedRank - distance
		if lower >= 0 && slices.Contains(supported, thinkingLevelsByEffort[lower]) {
			return thinkingLevelsByEffort[lower]
		}
		upper := requestedRank + distance
		if upper < len(thinkingLevelsByEffort) && slices.Contains(supported, thinkingLevelsByEffort[upper]) {
			return thinkingLevelsByEffort[upper]
		}
	}
	return requested
}

// encodeResponseModalities 将响应模态编码为 wire 枚举（1=TEXT、2=IMAGE、3=AUDIO），图文同时启用时输出 [2, 1]
func encodeResponseModalities(modalities []ResponseModality) ([]int64, error) {
	if modalities == nil {
		return nil, nil
	}
	hasText := false
	hasImage := false
	hasAudio := false
	for _, modality := range modalities {
		switch modality {
		case ResponseModalityText:
			hasText = true
		case ResponseModalityImage:
			hasImage = true
		case ResponseModalityAudio:
			hasAudio = true
		default:
			return nil, fmt.Errorf("response modality %q 不受支持", modality)
		}
	}
	if hasAudio && (hasText || hasImage) {
		return nil, fmt.Errorf("AUDIO 不能和其他 response modality 同时使用")
	}
	switch {
	case hasAudio:
		return []int64{3}, nil
	case hasImage && hasText:
		return []int64{2, 1}, nil
	case hasImage:
		return []int64{2}, nil
	case hasText:
		return []int64{1}, nil
	default:
		return []int64{}, nil
	}
}

// imageBackgrounds 是 ImageConfig.background 的枚举值
var imageBackgrounds = map[string]int64{"auto": 1, "transparent": 2, "opaque": 3}

// imageTasks 是 ImageConfig.task 的 wire 枚举值
var imageTasks = map[string]int64{"upscale": 1, "svg_layering": 2}

// encodeImageConfig 编码 GenerationConfig field 27 的 ImageConfig：宽高比、分辨率、背景与任务，都为空时为 nil
func encodeImageConfig(config *ImageConfig) []any {
	if config == nil {
		return nil
	}
	wire := []any{emptyNil(config.AspectRatio), emptyNil(config.ImageSize), nil, nil}
	if background, ok := imageBackgrounds[config.Background]; ok {
		wire[2] = background
	}
	if task, ok := imageTasks[config.Task]; ok {
		wire[3] = task
	}
	if wire = trimWireNil(wire); len(wire) == 0 {
		return nil
	}
	return wire
}

func encodeSpeechConfig(config *SpeechConfig) ([]any, error) {
	if config == nil {
		return nil, nil
	}
	voice := encodeVoiceConfig(config.VoiceName, config.Voice)
	var wire []any
	if voice != nil {
		wire = []any{voice}
	}
	if config.LanguageCode != "" {
		wire = setWireField(wire, 1, config.LanguageCode)
	}
	if len(config.Speakers) > 0 {
		speakers := make([]any, 0, len(config.Speakers))
		for _, speaker := range config.Speakers {
			speakers = append(speakers, []any{strings.TrimSpace(speaker.Speaker), encodeVoiceConfig(speaker.VoiceName, speaker.Voice)})
		}
		multi := []any{nil, speakers}
		switch strings.ToUpper(strings.TrimSpace(config.Mode)) {
		case "":
		case "VERBATIM":
			multi = append(multi, int64(1))
		case "CONVERSATIONAL":
			multi = append(multi, int64(2))
		default:
			return nil, fmt.Errorf("speech config mode 必须是 VERBATIM 或 CONVERSATIONAL")
		}
		wire = setWireField(wire, 2, multi)
	} else if strings.TrimSpace(config.Mode) != "" {
		return nil, fmt.Errorf("speech config mode 只能用于 multi-speaker")
	}
	return wire, nil
}

// encodeVoiceConfig 编码 VoiceConfig：预置音色名写入 field 1，说话人标识写入 field 5，都为空时返回 nil
func encodeVoiceConfig(name, voice string) []any {
	if name = strings.TrimSpace(name); name != "" {
		return []any{[]any{name}}
	}
	if voice = strings.TrimSpace(voice); voice != "" {
		return []any{nil, nil, nil, nil, voice}
	}
	return nil
}

// mediaResolutions 为 Gemini API 输入媒体分辨率名与 generation config 字段 18 的编号
var mediaResolutions = map[string]int64{"MEDIA_RESOLUTION_LOW": 1, "MEDIA_RESOLUTION_MEDIUM": 2, "MEDIA_RESOLUTION_HIGH": 3, "MEDIA_RESOLUTION_ULTRA_HIGH": 4}

// encodeMediaResolution 校验输入媒体分辨率并返回 wire 编号，未设置时为 nil
func encodeMediaResolution(value string) (any, error) {
	name := strings.ToUpper(strings.TrimSpace(value))
	if name == "" || name == "MEDIA_RESOLUTION_UNSPECIFIED" {
		return nil, nil
	}
	code, ok := mediaResolutions[name]
	if !ok {
		return nil, fmt.Errorf("mediaResolution %q 不受支持", value)
	}
	return code, nil
}

// partMediaResolution 返回全部媒体 Part 共同指定的分辨率，各 Part 不一致或都未指定时为空
func partMediaResolution(contents []Content) string {
	level := ""
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.MediaResolution == "" {
				continue
			}
			if level != "" && level != part.MediaResolution {
				return ""
			}
			level = part.MediaResolution
		}
	}
	return level
}

// defaultSpeechVoice 是官网单说话人的默认声音
const defaultSpeechVoice = "Zephyr"

// applyModelMediaDefaults 按 EffectiveResponseModalities 设置输出模态，TTS 模型未设置声音时使用模型目录默认声音，目录未给出时回退默认声音
func applyModelMediaDefaults(config GenerationConfig, model Model) GenerationConfig {
	config.ResponseModalities = EffectiveResponseModalities(config.ResponseModalities, model)
	if speech := config.SpeechConfig; model.Capabilities["speech_route"] && (speech == nil || strings.TrimSpace(speech.VoiceName) == "" && strings.TrimSpace(speech.Voice) == "" && len(speech.Speakers) == 0) {
		config.SpeechConfig = &SpeechConfig{VoiceName: cmp.Or(strings.TrimSpace(model.DefaultVoice), defaultSpeechVoice)}
		if speech != nil {
			config.SpeechConfig.LanguageCode = speech.LanguageCode
		}
	}
	return config
}

// EffectiveResponseModalities 返回对模型实际生效的输出模态：未指定时为媒体模型的默认模态，指定时去掉模型不能生成的模态，与模型能力没有交集时保持原样
func EffectiveResponseModalities(modalities []ResponseModality, model Model) []ResponseModality {
	supported := []ResponseModality{ResponseModalityText}
	switch {
	case model.Capabilities["speech_route"], model.Capabilities["music_route"]:
		supported = []ResponseModality{ResponseModalityAudio}
	case model.Capabilities["image_route"]:
		supported = []ResponseModality{ResponseModalityImage, ResponseModalityText}
	}
	if modalities == nil {
		if !slices.Equal(supported, []ResponseModality{ResponseModalityText}) {
			return supported
		}
		return nil
	}
	kept := make([]ResponseModality, 0, len(modalities))
	matched := false
	for _, modality := range modalities {
		switch name := ResponseModality(strings.ToUpper(strings.TrimSpace(string(modality)))); {
		case slices.Contains(supported, name):
			matched = true
		case name == ResponseModalityText || name == ResponseModalityImage || name == ResponseModalityAudio:
			continue
		}
		kept = append(kept, modality)
	}
	if matched {
		return kept
	}
	return modalities
}

// applySpeechTranscript 按 TTS 模型的要求整理台词与说话人配置
func applySpeechTranscript(contents []Content, model Model, speech *SpeechConfig) ([]Content, *SpeechConfig) {
	if !model.Capabilities["speech_route"] || speech == nil {
		return contents, speech
	}
	if model.Capabilities["speech_metadata"] {
		return SplitSpeakerSegments(contents, speech, model)
	}
	result := foldSpeechMetadata(contents)
	for contentIndex, content := range result {
		parts := append([]Part(nil), content.Parts...)
		for partIndex, part := range parts {
			text := strings.TrimSpace(part.Text)
			if text == "" || strings.HasPrefix(text, "## Transcript:") {
				continue
			}
			parts[partIndex].Text = "## Transcript:\n" + text
			result[contentIndex].Parts = parts
			return result, speech
		}
	}
	return result, speech
}

// foldSpeechMetadata 将分段说话人与风格拼回台词文本，供不支持 speech_metadata 的 TTS 模型使用
func foldSpeechMetadata(contents []Content) []Content {
	result := append([]Content(nil), contents...)
	for contentIndex, content := range result {
		if !slices.ContainsFunc(content.Parts, func(part Part) bool { return part.SpeechMetadata != nil }) {
			continue
		}
		parts := append([]Part(nil), content.Parts...)
		for index, part := range parts {
			if part.SpeechMetadata == nil {
				continue
			}
			if part.SpeechMetadata.Speaker != "" {
				part.Text = part.SpeechMetadata.Speaker + ": " + part.Text
			}
			if part.SpeechMetadata.Style != "" {
				part.Text = part.SpeechMetadata.Style + "\n\n" + part.Text
			}
			part.SpeechMetadata = nil
			parts[index] = part
		}
		result[contentIndex].Parts = parts
	}
	return result
}

// validateGenerateRequest 用各账户已载入的模型条目校验请求，任一条目接受即通过，目录未载入时交给生成路径
