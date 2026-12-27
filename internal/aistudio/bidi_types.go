package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// BidiMode 区分 Gemini Live 与 Robotics Streaming 的独立会话配置
type BidiMode string

const (
	// BidiModeLive 表示音频输出的 Gemini Live 会话
	BidiModeLive BidiMode = "live"
	// BidiModeRobotics 表示文本输出的 Robotics Streaming 会话
	BidiModeRobotics BidiMode = "robotics"
)

// bidiVariant 表示按模型能力选择的 Live setup 形态
type bidiVariant int

const (
	bidiVariantUnknown bidiVariant = iota
	bidiVariantConversation
	bidiVariantTranslation
	bidiVariantTranscription
)

// BidiTranslationConfig 表示实时翻译模型的目标语言
type BidiTranslationConfig struct {
	TargetLanguageCode string `json:"target_language_code"`
	EchoTargetLanguage bool   `json:"echo_target_language,omitempty"`
}

// BidiTranscriptionConfig 表示实时转录模型的输入转录参数
type BidiTranscriptionConfig struct {
	LanguageCodes    []string `json:"language_codes,omitempty"`
	CustomVocabulary []string `json:"custom_vocabulary,omitempty"`
	Smart            bool     `json:"smart,omitempty"`
	SourceText       string   `json:"source_text,omitempty"`
	WordTimestamps   bool     `json:"word_timestamps,omitempty"`
	SpeakerLabels    bool     `json:"speaker_labels,omitempty"`
}

// BidiAutomaticActivityDetection 表示实时输入的自动语音活动检测参数
// 约束：StartOfSpeechSensitivity 与 EndOfSpeechSensitivity 取 0（默认）、1（高）或 2（低）
// PrefixPaddingMS 与 SilenceDurationMS 单位为毫秒
type BidiAutomaticActivityDetection struct {
	Disabled                 bool   `json:"disabled,omitempty"`
	StartOfSpeechSensitivity int64  `json:"start_of_speech_sensitivity,omitempty"`
	PrefixPaddingMS          *int64 `json:"prefix_padding_ms,omitempty"`
	EndOfSpeechSensitivity   int64  `json:"end_of_speech_sensitivity,omitempty"`
	SilenceDurationMS        *int64 `json:"silence_duration_ms,omitempty"`
}

// BidiContextWindow 表示 Live 会话的滑动上下文窗口，上下文达到 TriggerTokens 时缩减到 TargetTokens
type BidiContextWindow struct {
	TriggerTokens int64 `json:"trigger_tokens"`
	TargetTokens  int64 `json:"target_tokens"`
}

// bidiMediaResolutions 是 Live setup 媒体分辨率的取值与上游编号
var bidiMediaResolutions = map[string]int64{"low": 1, "medium": 2, "high": 3}

// bidiThinkingLevels 是 Live setup 思考档位的取值与上游编号
var bidiThinkingLevels = map[string]int64{"low": 1, "medium": 2, "high": 3, "minimal": 4}

// bidiSpeechConfig 编码 SpeechConfig：[voiceConfig, language?]
// voice_ 与 voicekey_ 开头的自定义音色写 VoiceConfig field 5，其余为预置音色；仅 language 时返回 [null, language]
func bidiSpeechConfig(voice, language string) []any {
	voice = strings.TrimPrefix(voice, "voices/")
	var config []any
	if voice != "" {
		voiceConfig := []any{[]any{voice}}
		if strings.HasPrefix(voice, "voice_") || strings.HasPrefix(voice, "voicekey_") {
			voiceConfig = []any{nil, nil, nil, nil, voice}
		}
		config = []any{voiceConfig}
	}
	if language != "" {
		if config == nil {
			config = []any{nil}
		}
		config = append(config, language)
	}
	return config
}

// BidiRequest 定义一条双向实时会话
// 约束：ActivityHandling 取 0（不发送）、1（开始活动打断）或 2（不打断）
// TurnCoverage 取 0（不发送）、1（只含活动）、2（含全部输入）或 3（含音频活动与全部视频）
type BidiRequest struct {
	Model string
	Mode  BidiMode
	// OutputModality 表示 Live 会话输出 audio 或 text
	OutputModality    string
	Translation       *BidiTranslationConfig
	Transcription     *BidiTranscriptionConfig
	Tools             []FunctionDeclaration
	SystemInstruction string
	Voice             string
	// LanguageCode 是对话模型的语音 BCP-47 语言代码
	LanguageCode                      string
	MediaResolution                   string
	ThinkingLevel                     string
	ContextWindow                     *BidiContextWindow
	AutomaticActivityDetection        *BidiAutomaticActivityDetection
	ActivityHandling                  int64
	InterimTranscriptTimestampEnabled bool
	GoogleSearch                      bool
	ProactiveAudio                    bool
	ProactiveVideo                    bool
	AffectiveDialog                   bool
	TurnCoverage                      int64
	SessionResumption                 bool
	AccountID                         string
	AllowedAccountIDs                 []string
	SessionToken                      string
	ModelAccessScope                  string
	RecoverWAARuntime                 func(context.Context, string, error) (bool, error)
	ObserveWAARuntime                 func(string, uint64)
	ObserveModelAccessChange          func()
	ObserveAccountFailure             func(string, error)
	generationDefaults                GenerationDefaults
	defaultVoice                      string
	capabilities                      map[string]bool
	variant                           bidiVariant
	method                            string
	// interaction 表示模型的 Live 会话走 createInteractionBidiStream，duplex 表示全双工模型（目录能力码 99）
	interaction bool
	duplex      bool
}

// bidiVariantFor 按模型能力选择 Live setup 形态
func bidiVariantFor(model Model) bidiVariant {
	switch {
	case model.Capabilities["speech_translation"]:
		return bidiVariantTranslation
	case model.Capabilities["transcription_output"]:
		return bidiVariantTranscription
	default:
		return bidiVariantConversation
	}
}

// validateLiveVariant 核对输出模态、翻译与转录参数是否符合模型形态
func validateLiveVariant(request BidiRequest) error {
	output := strings.ToLower(strings.TrimSpace(request.OutputModality))
	if output != "" && output != "audio" && output != "text" {
		return fmt.Errorf("%w: live output modality %q 不可用", ErrInvalidArgument, request.OutputModality)
	}
	if _, ok := bidiMediaResolutions[request.MediaResolution]; request.MediaResolution != "" && !ok {
		return fmt.Errorf("%w: media_resolution 必须是 low、medium 或 high", ErrInvalidArgument)
	}
	if _, ok := bidiThinkingLevels[request.ThinkingLevel]; request.ThinkingLevel != "" && !ok {
		return fmt.Errorf("%w: thinking_level 必须是 minimal、low、medium 或 high", ErrInvalidArgument)
	}
	if request.variant == bidiVariantUnknown {
		return nil
	}
	if request.variant != bidiVariantTranslation && request.Translation != nil {
		return fmt.Errorf("%w: 模型 %s 不支持 translation", ErrInvalidArgument, request.Model)
	}
	if request.variant != bidiVariantTranscription && request.Transcription != nil {
		return fmt.Errorf("%w: 模型 %s 不支持 transcription", ErrInvalidArgument, request.Model)
	}
	if request.variant != bidiVariantConversation && (len(request.Tools) > 0 || request.GoogleSearch) {
		return fmt.Errorf("%w: 模型 %s 不支持 tools", ErrInvalidArgument, request.Model)
	}
	if request.variant == bidiVariantTranslation && (request.MediaResolution != "" || request.ThinkingLevel != "" || request.ContextWindow != nil ||
		request.ProactiveAudio || request.ProactiveVideo || request.AffectiveDialog || request.TurnCoverage != 0) {
		return fmt.Errorf("%w: 模型 %s 不支持 media_resolution、thinking_level、context_window_compression、proactive_audio、proactive_video、enable_affective_dialog 与 turn_coverage", ErrInvalidArgument, request.Model)
	}
	if request.variant == bidiVariantTranscription && (request.ThinkingLevel != "" ||
		request.ProactiveAudio || request.ProactiveVideo || request.AffectiveDialog || request.TurnCoverage != 0) {
		return fmt.Errorf("%w: 模型 %s 不支持 thinking_level、proactive_audio、proactive_video、enable_affective_dialog 与 turn_coverage", ErrInvalidArgument, request.Model)
	}
	if request.variant == bidiVariantTranscription && request.Voice != "" {
		return fmt.Errorf("%w: 模型 %s 不支持 voice", ErrInvalidArgument, request.Model)
	}
	if request.variant != bidiVariantConversation && strings.TrimSpace(request.LanguageCode) != "" {
		return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, request.Model, "language_code")
	}
	if request.variant == bidiVariantConversation && request.capabilities != nil {
		// 官网只在目录带有对应能力码的模型上提供这些设置：39 情感对话、40 主动音频、72 主动视频，46 与 56 都没有时才有轮次覆盖范围
		for _, setting := range []struct {
			enabled   bool
			name      string
			supported bool
		}{
			{request.AffectiveDialog, "enable_affective_dialog", request.capabilities["capability_code_39"]},
			{request.ProactiveAudio, "proactive_audio", request.capabilities["capability_code_40"]},
			{request.ProactiveVideo, "proactive_video", request.capabilities["capability_code_72"]},
			{request.TurnCoverage != 0, "turn_coverage", !request.capabilities["capability_code_46"] && !request.capabilities["capability_code_56"]},
		} {
			if setting.enabled && !setting.supported {
				return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, request.Model, setting.name)
			}
		}
	}
	switch request.variant {
	case bidiVariantTranslation:
		if output == "text" {
			return fmt.Errorf("%w: 模型 %s 的 output_modalities 必须是 [audio]", ErrInvalidArgument, request.Model)
		}
		if request.Translation == nil || strings.TrimSpace(request.Translation.TargetLanguageCode) == "" {
			return fmt.Errorf("%w: 模型 %s 需要 translation.target_language_code", ErrInvalidArgument, request.Model)
		}
	case bidiVariantTranscription:
		if output != "" && output != "text" {
			return fmt.Errorf("%w: 模型 %s 的 output_modalities 必须是 [text]", ErrInvalidArgument, request.Model)
		}
	default:
		if output == "text" {
			return fmt.Errorf("%w: 模型 %s 的 output_modalities 必须是 [audio]", ErrInvalidArgument, request.Model)
		}
	}
	return nil
}

// BidiEventKind 表示双向实时协议事件
type BidiEventKind string

const (
	// BidiEventSetupComplete 表示上游已接受会话配置
	BidiEventSetupComplete BidiEventKind = "setup_complete"
	// BidiEventText 表示模型文本增量
	BidiEventText BidiEventKind = "text"
	// BidiEventThought 表示模型思考文本增量
	BidiEventThought BidiEventKind = "thought"
	// BidiEventMedia 表示模型媒体增量
	BidiEventMedia BidiEventKind = "media"
	// BidiEventGrounding 表示搜索来源元数据
	BidiEventGrounding BidiEventKind = "grounding"
	// BidiEventInputTranscription 表示输入转写增量
	BidiEventInputTranscription BidiEventKind = "input_transcription"
	// BidiEventOutputTranscription 表示输出转写增量
	BidiEventOutputTranscription BidiEventKind = "output_transcription"
	// BidiEventInterimInputTranscription 表示实时转录模型当前累计的临时输入转写
	BidiEventInterimInputTranscription BidiEventKind = "interim_input_transcription"
	// BidiEventGenerationComplete 表示当前生成已完成
	BidiEventGenerationComplete BidiEventKind = "generation_complete"
	// BidiEventTurnComplete 表示当前对话轮次已完成
	BidiEventTurnComplete BidiEventKind = "turn_complete"
	// BidiEventInterrupted 表示当前模型输出被打断
	BidiEventInterrupted BidiEventKind = "interrupted"
	// BidiEventToolCall 表示模型发起函数调用
	BidiEventToolCall BidiEventKind = "tool_call"
	// BidiEventToolCallCancellation 表示模型取消尚未完成的函数调用
	BidiEventToolCallCancellation BidiEventKind = "tool_call_cancellation"
	// BidiEventSessionResumption 表示上游更新恢复令牌
	BidiEventSessionResumption BidiEventKind = "session_resumption"
	// BidiEventGoAway 表示上游要求结束当前连接
	BidiEventGoAway BidiEventKind = "go_away"
	// BidiEventUsage 表示上游返回用量字段
	BidiEventUsage BidiEventKind = "usage"
	// BidiEventProvider 表示已保留的未归一化上游字段
	BidiEventProvider BidiEventKind = "provider"
	// BidiEventClosed 表示 WebChannel 已结束
	BidiEventClosed BidiEventKind = "closed"
	// BidiEventError 表示双向实时协议错误
	BidiEventError BidiEventKind = "error"
)

// BidiTranscription 保存实时转写字段，DurationMS 单位为毫秒
type BidiTranscription struct {
	Text         string `json:"text"`
	Finished     bool   `json:"finished,omitempty"`
	DurationMS   int64  `json:"duration_ms,omitempty"`
	LanguageCode string `json:"language_code,omitempty"`
	// SegmentID 是 Interactions Live 转写的片段 ID，同一片段的转写增量 ID 相同
	SegmentID string `json:"-"`
}

// BidiEvent 保存按上游顺序输出的实时事件
type BidiEvent struct {
	Kind          BidiEventKind      `json:"kind"`
	Text          string             `json:"text,omitempty"`
	Media         *Blob              `json:"media,omitempty"`
	Grounding     *GroundingMetadata `json:"grounding,omitempty"`
	Transcription *BidiTranscription `json:"transcription,omitempty"`
	ToolCall      *FunctionCall      `json:"tool_call,omitempty"`
	ToolCallIDs   []string           `json:"tool_call_ids,omitempty"`
	SessionToken  string             `json:"session_token,omitempty"`
	Resumable     bool               `json:"resumable,omitempty"`
	// TimeLeft 是 go_away 通知的剩余连接时长，格式为 protobuf JSON Duration 字符串
	TimeLeft string          `json:"time_left,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
	Err      error           `json:"-"`
}

// EncodeBidiSetupRequest 编码 Live 或 Robotics 的 setup 帧，见 docs/protocol.md「Live 与 Robotics WebSocket」
// 外层为 [..., proof(field 6), setup(field 7)]；setup 槽位：0 model、1 generationConfig、2 system、
// 3 tools、5 realtimeInputConfig、6 sessionResumption、7 contextWindow、9/10 input/outputTranscription、
