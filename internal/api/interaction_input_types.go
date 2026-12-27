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
type interactionRequest struct {
	Model string `json:"model"`
	Agent string `json:"agent"`
	// AgentConfig 是 agent 的运行配置，Antigravity 为所用模型与 token 上限，Deep Research 为思考摘要、可视化与协作规划
	AgentConfig *interactionAgentConfig `json:"agent_config"`
	// Environment 是 agent 的远程环境配置对象，或已有环境的 ID
	Environment json.RawMessage            `json:"environment"`
	Input       json.RawMessage            `json:"input"`
	System      string                     `json:"system_instruction"`
	Stream      bool                       `json:"stream"`
	Background  bool                       `json:"background"`
	Store       *bool                      `json:"store"`
	PreviousID  string                     `json:"previous_interaction_id"`
	Formats     json.RawMessage            `json:"response_format"`
	MIME        string                     `json:"response_mime_type"`
	Modalities  []string                   `json:"response_modalities"`
	Safety      []interactionSafetySetting `json:"safety_settings"`
	Tools       []interactionTool          `json:"tools"`
	// CachedContent 是显式缓存的资源名
	CachedContent string            `json:"cached_content"`
	ServiceTier   string            `json:"service_tier"`
	Labels        map[string]string `json:"labels"`
	// WebhookConfig 是后台交互结束时接收事件的地址
	WebhookConfig *interactionWebhookConfig `json:"webhook_config"`
	Generation    struct {
		Temperature       *float64        `json:"temperature"`
		TopP              *float64        `json:"top_p"`
		TopK              *int            `json:"top_k"`
		MaxOutputTokens   *int64          `json:"max_output_tokens"`
		Seed              *int64          `json:"seed"`
		StopSequences     []string        `json:"stop_sequences"`
		ThinkingLevel     string          `json:"thinking_level"`
		ThinkingSummaries string          `json:"thinking_summaries"`
		Speech            json.RawMessage `json:"speech_config"`
		ToolChoice        json.RawMessage `json:"tool_choice"`
		Image             *struct {
			AspectRatio string `json:"aspect_ratio"`
			ImageSize   string `json:"image_size"`
			Background  string `json:"background"`
			Task        string `json:"task"`
		} `json:"image_config"`
		Video *struct {
			Task string `json:"task"`
		} `json:"video_config"`
		Transcription *interactionTranscriptionConfig `json:"transcription_config"`
	} `json:"generation_config"`
	// stream 是后台交互的事件记录，下标加一即 event_id
	stream *streamLog
	cache  *geminiCache
	// inputSteps 为请求进入生成前提前提取的输入步骤，提取后即清空 Input
	inputSteps []json.RawMessage
	// toolSteps 是本次输入中带工具增删的 system_input 步骤
	toolSteps []json.RawMessage
}

// interactionAgentConfig 是公开请求的 agent_config，max_total_tokens 按官方 REST 为字符串，也接受数字
type interactionAgentConfig struct {
	Type                  string      `json:"type"`
	Model                 string      `json:"model"`
	MaxTotalTokens        json.Number `json:"max_total_tokens"`
	ThinkingSummaries     string      `json:"thinking_summaries"`
	Visualization         string      `json:"visualization"`
	CollaborativePlanning bool        `json:"collaborative_planning"`
}

// config 校验 agent_config 的取值并转为生成请求的 agent 配置，type 与 agent 是否一致在找到 agent 后核对
func (config interactionAgentConfig) config() (*aistudio.AgentConfig, error) {
	if config.ThinkingSummaries != "" && config.ThinkingSummaries != "auto" && config.ThinkingSummaries != "none" {
		return nil, fmt.Errorf("agent_config.thinking_summaries must be auto or none")
	}
	if config.Visualization != "" && config.Visualization != "auto" && config.Visualization != "off" {
		return nil, fmt.Errorf("agent_config.visualization must be auto or off")
	}
	result := &aistudio.AgentConfig{Type: config.Type, Model: config.Model, ThinkingSummaries: config.ThinkingSummaries, Visualization: config.Visualization, CollaborativePlanning: config.CollaborativePlanning}
	if config.MaxTotalTokens != "" {
		tokens, err := config.MaxTotalTokens.Int64()
		if err != nil || tokens <= 0 {
			return nil, fmt.Errorf("agent_config.max_total_tokens must be a positive integer")
		}
		result.MaxTotalTokens = tokens
	}
	return result, nil
}

// interactionEnvironment 是公开请求的 environment 对象
type interactionEnvironment struct {
	Type          string                       `json:"type"`
	Sources       []aistudio.EnvironmentSource `json:"sources"`
	Network       json.RawMessage              `json:"network"`
	EnvironmentID string                       `json:"environment_id"`
}

// interactionEgressRule 是 network.allowlist 的一条规则
type interactionEgressRule struct {
	Domain     string            `json:"domain"`
	Transform  map[string]string `json:"transform"`
	Credential string            `json:"credential"`
}

// agentEnvironment 把 environment 转为生成请求的 agent 环境：字符串为已有环境 ID，对象为远程环境的源、出站白名单与要更新的环境 ID
func agentEnvironment(raw json.RawMessage) (*aistudio.AgentEnvironment, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var id string
	if json.Unmarshal(raw, &id) == nil {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("environment must be a non-empty environment ID")
		}
		return &aistudio.AgentEnvironment{ID: strings.TrimSpace(id)}, nil
	}
	var config interactionEnvironment
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("environment must be an object or an environment ID: %w", err)
	}
	if config.Type != "" && config.Type != "remote" {
		return nil, fmt.Errorf("environment.type must be remote")
	}
	environment := &aistudio.AgentEnvironment{ID: strings.TrimSpace(config.EnvironmentID), Sources: config.Sources}
	if len(config.Network) == 0 || string(config.Network) == "null" {
		return environment, nil
	}
	var disabled string
	if json.Unmarshal(config.Network, &disabled) == nil {
		if disabled != "disabled" {
			return nil, fmt.Errorf("environment.network must be disabled or an allowlist object")
		}
		environment.NetworkDisabled = true
		return environment, nil
	}
	var network struct {
		Allowlist json.RawMessage `json:"allowlist"`
	}
	if err := json.Unmarshal(config.Network, &network); err != nil {
		return nil, fmt.Errorf("environment.network must be disabled or an allowlist object: %w", err)
	}
	if json.Unmarshal(network.Allowlist, &disabled) == nil {
		if disabled != "disabled" {
			return nil, fmt.Errorf("environment.network.allowlist must be disabled or an array of rules")
		}
		environment.NetworkDisabled = true
		return environment, nil
	}
	var rules []interactionEgressRule
	if err := json.Unmarshal(network.Allowlist, &rules); err != nil {
		return nil, fmt.Errorf("environment.network.allowlist must be disabled or an array of rules: %w", err)
	}
	for index, rule := range rules {
		if strings.TrimSpace(rule.Domain) == "" {
			return nil, fmt.Errorf("environment.network.allowlist[%d].domain is required", index)
		}
		environment.Allowlist = append(environment.Allowlist, aistudio.EgressRule{Domain: strings.TrimSpace(rule.Domain), Headers: rule.Transform, Credential: rule.Credential})
	}
	return environment, nil
}

// interactionTool 表示 Interactions 工具声明，在 Responses 工具字段之外带有内置工具的设置
type interactionTool struct {
	responsesTool
	SearchTypes                    []string          `json:"search_types"`
	EnableWidget                   bool              `json:"enable_widget"`
	Latitude                       *float64          `json:"latitude"`
	Longitude                      *float64          `json:"longitude"`
	Environment                    string            `json:"environment"`
	ExcludedPredefinedFunctions    []string          `json:"excluded_predefined_functions"`
	DisabledSafetyPolicies         []string          `json:"disabled_safety_policies"`
	EnablePromptInjectionDetection bool              `json:"enable_prompt_injection_detection"`
	URL                            string            `json:"url"`
	Headers                        map[string]string `json:"headers"`
	AllowedTools                   []struct {
		Tools []string `json:"tools"`
	} `json:"allowed_tools"`
	FileSearchStoreNames []string `json:"file_search_store_names"`
	MetadataFilter       string   `json:"metadata_filter"`
	TopK                 *int     `json:"top_k"`
}

type interactionTranscriptionConfig struct {
	AdaptationPhrases      []string        `json:"adaptation_phrases"`
	CustomVocabulary       []string        `json:"custom_vocabulary"`
	DiarizationMode        string          `json:"diarization_mode"`
	LanguageCodes          []string        `json:"language_codes"`
	LanguageHints          []string        `json:"language_hints"`
	Mode                   json.RawMessage `json:"mode"`
	TimestampGranularities []string        `json:"timestamp_granularities"`
}

// config 返回转录配置，mode 接受 "smart"/"verbatim" 或带嵌套配置的对象
func (config interactionTranscriptionConfig) config() (*aistudio.TranscriptionConfig, error) {
	mode := ""
	granularities := slices.Clone(config.TimestampGranularities)
	diarizationMode := config.DiarizationMode
	sourceText := ""
	if rawJSONConfigured(config.Mode) && json.Unmarshal(config.Mode, &mode) != nil {
		var object struct {
			Type                   string   `json:"type"`
			TimestampGranularities []string `json:"timestamp_granularities"`
			DiarizationMode        string   `json:"diarization_mode"`
			SourceText             string   `json:"source_text"`
		}
		if err := json.Unmarshal(config.Mode, &object); err != nil {
			return nil, fmt.Errorf("transcription_config.mode: %w", err)
		}
		mode = object.Type
		granularities = append(granularities, object.TimestampGranularities...)
		diarizationMode = cmp.Or(object.DiarizationMode, diarizationMode)
		sourceText = object.SourceText
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	return &aistudio.TranscriptionConfig{
		WordTimestamps: slices.Contains(granularities, "word"), SpeakerLabels: strings.EqualFold(diarizationMode, "speaker"),
		CustomVocabulary: config.CustomVocabulary, LanguageCodes: config.LanguageCodes,
		SmartTranscription: mode == "smart",
		AdaptationPhrases:  config.AdaptationPhrases, LanguageHints: config.LanguageHints,
		SourceText: sourceText,
	}, nil
}

// interactionSafetySetting 表示 Interactions 的安全类别与拦截阈值，取值为小写枚举名
type interactionSafetySetting struct {
	Type      string `json:"type"`
	Threshold string `json:"threshold"`
}

// interactionFormat 表示文本、图片、音频与视频的返回配置
type interactionFormat struct {
	Type        string          `json:"type"`
	MIME        string          `json:"mime_type"`
	Schema      json.RawMessage `json:"schema"`
	SampleRate  int             `json:"sample_rate"`
	BitRate     int             `json:"bit_rate"`
	AspectRatio string          `json:"aspect_ratio"`
	ImageSize   string          `json:"image_size"`
	Background  string          `json:"background"`
	Duration    string          `json:"duration"`
	Resolution  string          `json:"resolution"`
}

// interactionInput 表示输入内容块或执行步骤
type interactionInput struct {
	Type        string             `json:"type"`
	Text        *string            `json:"text"`
	Data        jsonSlice          `json:"data"`
	URI         string             `json:"uri"`
	MIME        string             `json:"mime_type"`
	Processing  json.RawMessage    `json:"processing"`
	Content     []interactionInput `json:"content"`
	ID          string             `json:"id"`
	CallID      string             `json:"call_id"`
	Name        string             `json:"name"`
	SampleRate  int                `json:"sample_rate"`
	Channels    int                `json:"channels"`
	Resolution  string             `json:"resolution"`
	Arguments   json.RawMessage    `json:"arguments"`
	Result      json.RawMessage    `json:"result"`
	IsError     bool               `json:"is_error"`
	Signature   string             `json:"signature"`
	SearchType  string             `json:"search_type"`
	ServerName  string             `json:"server_name"`
	Annotations []struct {
		Type          string `json:"type"`
		Speaker       string `json:"speaker"`
		Style         string `json:"style"`
		ReferenceType string `json:"reference_type"`
	} `json:"annotations"`
	// RemovedTools 与 AddedTools 是 system_input 步骤撤下与加入的工具
	RemovedTools []interactionTool `json:"removed_tools"`
	AddedTools   []interactionTool `json:"added_tools"`
}

func interactionContentParts(raw json.RawMessage) ([]aistudio.Part, error) {
	var contents []interactionInput
	if err := json.Unmarshal(raw, &contents); err != nil {
		return nil, err
	}
	var parts []aistudio.Part
	for _, content := range contents {
		converted, err := content.parts()
		if err != nil {
			return nil, err
		}
		parts = append(parts, converted...)
	}
	return parts, nil
}

// interactionList 解析协议中的单对象或数组联合字段
func interactionList[T any](raw json.RawMessage) ([]T, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	var values []T
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		err := json.Unmarshal(raw, &values)
		return values, err
	}
	var item T
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, err
	}
	return []T{item}, nil
}

// toGenerateRequest 将 Interactions 请求转换为统一生成请求，合并 response_format 与旧输出字段
