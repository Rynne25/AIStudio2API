package aistudio

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// modelStages 是 ListModels field 23 的模型阶段码对应的 Gemini API ModelStage 枚举名
var modelStages = []string{"", "UNSTABLE_EXPERIMENTAL", "EXPERIMENTAL", "PREVIEW", "STABLE", "LEGACY", "DEPRECATED", "RETIRED"}

// modelStageName 返回模型阶段码的枚举名，0 为未设置，未知码保留数值
func modelStageName(code int64) string {
	if code >= 0 && code < int64(len(modelStages)) {
		return modelStages[code]
	}
	return strconv.FormatInt(code, 10)
}

// capabilityNames 映射 ListModels field 65（row[64]）主能力码，见 docs/protocol.md「ListModels」
var capabilityNames = map[int64]string{
	1:  "chat_model",
	9:  "code_execution",
	10: "function_declarations",
	12: "google_search",
	13: "browse",
	20: "video_route",
	21: "image_route",
	25: "thinking",
	26: "live_route",
	35: "thinking_budget",
	37: "speech_route",
	43: "media_resolution",
	46: "speech_translation",
	47: "aspect_ratio",
	48: "code_assistant",
	49: "output_resolution",
	52: "thinking_level",
	53: "music_route",
	54: "image_search",
	58: "google_maps",
	59: "thinking_summaries",
	69: "agentic_video",
	74: "transcription_word_timestamps",
	76: "transcription_language_codes",
	77: "transcription_output",
	80: "transcription_speaker_labels",
	81: "transcription_custom_vocabulary",
	84: "transcription_smart",
	85: "speech_metadata",
	91: "output_continuation",
}

var aspectRatios = map[int64]string{
	1: "1:1", 2: "9:16", 3: "16:9", 4: "3:4", 5: "4:3",
	6: "3:2", 7: "2:3", 8: "5:4", 9: "4:5", 10: "21:9",
	11: "9:21", 12: "1:4", 13: "4:1", 14: "1:8", 15: "8:1",
}

var imageResolutions = map[int64]string{1: "1K", 2: "2K", 3: "4K", 4: "512", 5: "8K"}
var videoDurations = map[int64]string{1: "5", 2: "6", 3: "7", 4: "8", 5: "4"}
var videoResolutions = map[int64]string{1: "720p", 2: "1080p", 3: "4k", 4: "368p", 5: "360p"}
var videoFrameRates = map[int64]string{1: "24fps"}
var videoTasks = map[int64]string{1: "text_to_video", 2: "image_to_video", 3: "reference_to_video", 4: "edit", 5: "extend"}

// videoInputs 为视频能力 field 70[7] 中的输入方式编号，4 为起始帧与尾帧，5 为参考图
var videoInputs = map[int64]string{4: "frames", 5: "reference_images"}

// InteractionMethod 表示模型经 ListModels field 79 选定的生成接口
type InteractionMethod string

const (
	// InteractionMethodGenerateContent 表示走普通 GenerateContent 接口
	InteractionMethodGenerateContent InteractionMethod = "GenerateContent"
	// InteractionMethodCreateInteractionStream 表示走非后台 CreateInteractionStream 接口
	InteractionMethodCreateInteractionStream InteractionMethod = "CreateInteractionStream"
	// InteractionMethodCreateInteraction 表示走后台 CreateInteraction 与 GetInteractionStream 接口
	InteractionMethodCreateInteraction InteractionMethod = "CreateInteraction"
)

// InteractionTarget 表示 Interaction 请求中目标写入模型槽位还是 agent 槽位
type InteractionTarget string

const (
	// InteractionTargetNone 表示不走 Interactions API
	InteractionTargetNone InteractionTarget = ""
	// InteractionTargetModel 表示模型目标（field 79 kind == 2，写 interaction field 18）
	InteractionTargetModel InteractionTarget = "model"
	// InteractionTargetAgent 表示 agent 目标（field 79 kind == 1，写 interaction field 19）
	InteractionTargetAgent InteractionTarget = "agent"
)

// InteractionRouting 是由 ListModels field 79 换算出的生成接口与目标位置
type InteractionRouting struct {
	Method InteractionMethod
	Target InteractionTarget
}

// IsInteraction 表示模型经 Interactions API 生成
func (r InteractionRouting) IsInteraction() bool {
	return r.Method == InteractionMethodCreateInteractionStream || r.Method == InteractionMethodCreateInteraction
}

// IsStream 表示模型经 CreateInteractionStream 生成
func (r InteractionRouting) IsStream() bool {
	return r.Method == InteractionMethodCreateInteractionStream
}

// IsTask 表示模型经 CreateInteraction 创建后台任务并经 GetInteractionStream 读取结果
func (r InteractionRouting) IsTask() bool {
	return r.Method == InteractionMethodCreateInteraction
}

// IsAgent 表示目标为 agent（field 79 kind == 1）
func (r InteractionRouting) IsAgent() bool {
	return r.Target == InteractionTargetAgent
}

// IsModel 表示目标为模型（field 79 kind == 2）
func (r InteractionRouting) IsModel() bool {
	return r.Target == InteractionTargetModel
}

// ResolveInteractionRouting 按官网 _.Ol/_.Pl/Rl/_.Sl 谓词换算 ListModels field 79 的 kind 与 background
// kind=1 为 agent、kind=2 为模型，其余走 GenerateContent；见 docs/protocol.md「ListModels」
func ResolveInteractionRouting(kind int64, background bool) InteractionRouting {
	agent := kind == 1
	interaction := agent || kind == 2
	if !interaction {
		return InteractionRouting{Method: InteractionMethodGenerateContent}
	}
	target := InteractionTargetModel
	if agent {
		target = InteractionTargetAgent
	}
	if !background {
		return InteractionRouting{Method: InteractionMethodCreateInteractionStream, Target: target}
	}
	return InteractionRouting{Method: InteractionMethodCreateInteraction, Target: target}
}

// interactionRouting 返回模型在指定通道上的 Interaction 选路，全部选路判断统一经由 ResolveInteractionRouting
func interactionRouting(model Model, defaults GenerationDefaults, channel Channel) InteractionRouting {
	if channel == ChannelBuild {
		return ResolveInteractionRouting(0, false)
	}
	var kind int64
	switch {
	case model.Capabilities["interaction_agent"] || defaults.InteractionAgent:
		kind = 1
	case model.Capabilities["interaction_model"] || defaults.InteractionModel:
		kind = 2
	case model.Capabilities["interaction_stream"] || defaults.InteractionStream:
		kind = 2
	case model.Capabilities["interaction_task"] || defaults.InteractionTask:
		kind = 1
	}
	background := model.Capabilities["interaction_task"] || defaults.InteractionTask
	// 语音模型通过 GenerateContent 发送音色与朗读风格，并取得带采样率的 PCM，与官网语音页一致，见 docs/protocol.md「ListModels」
	if kind == 2 && !background && model.Capabilities["speech_route"] && slices.Contains(model.Methods, "generateContent") {
		return ResolveInteractionRouting(0, false)
	}
	return ResolveInteractionRouting(kind, background)
}

// decodeInteractionField79 解析 ListModels field 79（2 background、3 kind、5 agentModel）
// 经 ResolveInteractionRouting 换算接口与目标位置
func decodeInteractionField79(config json.RawMessage, path string, evidence json.RawMessage) (InteractionRouting, string, error) {
	if isJSONNull(config) {
		return ResolveInteractionRouting(0, false), "", nil
	}
	interaction, err := rawArray(config, path, evidence)
	if err != nil {
		return InteractionRouting{}, "", withMethod(err, "ListModels")
	}
	background, err := optionalField(interaction, 2, path, evidence, rawBool)
	if err != nil {
		return InteractionRouting{}, "", withMethod(err, "ListModels")
	}
	kind, err := optionalIntField(interaction, 3, path, evidence)
	if err != nil {
		return InteractionRouting{}, "", err
	}
	agentModel := ""
	if value := rawAt(interaction, 5); !isJSONNull(value) {
		rawModel, err := rawString(value, path+"[5]", evidence)
		if err != nil {
			return InteractionRouting{}, "", withMethod(err, "ListModels")
		}
		agentModel = strings.TrimPrefix(rawModel, "models/")
	}
	return ResolveInteractionRouting(kind, background), agentModel, nil
}

// GenerationDefaults 保存 ListModels 返回的生成默认值
