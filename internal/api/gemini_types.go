package api

import (
	"encoding/json"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type geminiRequest struct {
	Contents          []geminiContent        `json:"contents"`
	SystemInstruction *geminiContent         `json:"systemInstruction"`
	GenerationConfig  geminiGenerationConfig `json:"generationConfig"`
	Tools             []geminiToolGroup      `json:"tools"`
	ToolConfig        geminiToolConfig       `json:"toolConfig"`
	SafetySettings    []geminiSafetySetting  `json:"safetySettings"`
	CachedContent     string                 `json:"cachedContent"`
	ServiceTier       string                 `json:"serviceTier"`
	Store             *bool                  `json:"store"`
	Labels            map[string]string      `json:"labels"`
	// GenerateContentRequest 为 countTokens 携带的完整生成请求
	GenerateContentRequest *geminiRequest `json:"generateContentRequest"`
}

type geminiSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

type geminiBlobPart struct {
	MIMEType    string    `json:"mimeType"`
	Data        jsonSlice `json:"data"`
	DisplayName string    `json:"displayName"`
	// preValidated 为 true 时 Data 直接指向已通过 base64simd.Validate 的裸 Base64 字节（不含外层 JSON 引号）
	preValidated bool
}

type geminiFilePart struct {
	MIMEType    string `json:"mimeType"`
	FileURI     string `json:"fileUri"`
	DisplayName string `json:"displayName"`
}

type geminiPart struct {
	Text             *string         `json:"text"`
	Thought          bool            `json:"thought"`
	ThoughtSignature string          `json:"thoughtSignature"`
	InlineData       *geminiBlobPart `json:"inlineData"`
	FileData         *geminiFilePart `json:"fileData"`
	FunctionCall     *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Response json.RawMessage `json:"response"`
		Parts    []geminiPart    `json:"parts"`
	} `json:"functionResponse"`
	ExecutableCode      *aistudio.ExecutableCode      `json:"executableCode"`
	CodeExecutionResult *aistudio.CodeExecutionResult `json:"codeExecutionResult"`
	SpeechMetadata      *aistudio.SpeechMetadata      `json:"speechMetadata"`
	ImageMetadata       *geminiImageMetadata          `json:"imageMetadata"`
	VideoMetadata       *geminiVideoMetadata          `json:"videoMetadata"`
	DocumentMetadata    *geminiDocumentMetadata       `json:"documentMetadata"`
	SpreadsheetMetadata *geminiSpreadsheetMetadata    `json:"spreadsheetMetadata"`
	AudioMetadata       *geminiAudioMetadata          `json:"audioMetadata"`
	MediaProcessing     string                        `json:"mediaProcessing"`
	ToolCall            *geminiToolStep               `json:"toolCall"`
	ToolResponse        *geminiToolStep               `json:"toolResponse"`
	MediaResolution     *geminiMediaResolution        `json:"mediaResolution"`
}

type geminiMediaResolution struct {
	Level string `json:"level"`
}

// geminiImageMetadata 为 Part.imageMetadata 的参考图角色标注
type geminiImageMetadata struct {
	ReferenceType string `json:"referenceType"`
}

// geminiVideoMetadata 为 Part.videoMetadata 的截取起止与采样帧率
type geminiVideoMetadata struct {
	StartOffset string   `json:"startOffset"`
	EndOffset   string   `json:"endOffset"`
	FPS         *float64 `json:"fps"`
}

// geminiDocumentMetadata 为 Part.documentMetadata 的页码范围与内容层
type geminiDocumentMetadata struct {
	StartPage     int64    `json:"startPage"`
	EndPage       int64    `json:"endPage"`
	ContentLayers []string `json:"contentLayers"`
}

// geminiSpreadsheetMetadata 为 Part.spreadsheetMetadata 的单元格范围、工作表序号与内容层
type geminiSpreadsheetMetadata struct {
	VisibleCells  string   `json:"visibleCells"`
	SheetIndex    int64    `json:"sheetIndex"`
	ContentLayers []string `json:"contentLayers"`
}

// geminiAudioMetadata 为 Part.audioMetadata 的截取起止
type geminiAudioMetadata struct {
	StartOffset string `json:"startOffset"`
	EndOffset   string `json:"endOffset"`
}

// media 返回带该 Part 媒体设置与思考签名、尚未写入媒体内容的内部 Part
func (p geminiPart) media() aistudio.Part {
	media := aistudio.Part{
		ThoughtSignature: p.ThoughtSignature, MediaProcessing: p.MediaProcessing,
		VideoMetadata: (*aistudio.VideoMetadata)(p.VideoMetadata), DocumentMetadata: (*aistudio.DocumentMetadata)(p.DocumentMetadata),
		SpreadsheetMetadata: (*aistudio.SpreadsheetMetadata)(p.SpreadsheetMetadata), AudioMetadata: (*aistudio.AudioMetadata)(p.AudioMetadata),
	}
	if p.MediaResolution != nil {
		media.MediaResolution = p.MediaResolution.Level
	}
	return media
}

// geminiToolStep 为 Part.toolCall 与 Part.toolResponse 的服务端工具步骤
type geminiToolStep struct {
	ID       string          `json:"id"`
	ToolType string          `json:"toolType"`
	ToolName string          `json:"toolName"`
	Args     json.RawMessage `json:"args"`
	Response json.RawMessage `json:"response"`
}

func (step geminiToolStep) step(payload json.RawMessage) *aistudio.ServerToolStep {
	return &aistudio.ServerToolStep{ID: step.ID, Type: step.ToolType, Name: step.ToolName, Data: payload}
}

func (p geminiPart) speechMetadata() *aistudio.SpeechMetadata {
	metadata := p.SpeechMetadata
	if metadata == nil || strings.TrimSpace(metadata.Speaker) == "" && strings.TrimSpace(metadata.Style) == "" {
		return nil
	}
	return &aistudio.SpeechMetadata{Speaker: strings.TrimSpace(metadata.Speaker), Style: strings.TrimSpace(metadata.Style)}
}

type geminiGenerationConfig struct {
	Temperature         *float64                   `json:"temperature"`
	TopP                *float64                   `json:"topP"`
	TopK                *int                       `json:"topK"`
	CandidateCount      *int64                     `json:"candidateCount"`
	MaxOutputTokens     *int64                     `json:"maxOutputTokens"`
	StopSequences       []string                   `json:"stopSequences"`
	ResponseMIMEType    string                     `json:"responseMimeType"`
	ResponseSchema      json.RawMessage            `json:"responseSchema"`
	ResponseJSONSchema  json.RawMessage            `json:"responseJsonSchema"`
	ResponseFormat      geminiResponseFormats      `json:"responseFormat"`
	ResponseModalities  []string                   `json:"responseModalities"`
	ImageConfig         *geminiImageConfig         `json:"imageConfig"`
	VideoConfig         *geminiVideoConfig         `json:"videoConfig"`
	SpeechConfig        *geminiSpeechConfig        `json:"speechConfig"`
	TranscriptionConfig *geminiTranscriptionConfig `json:"audioTranscriptionConfig"`
	EnhancedCivic       bool                       `json:"enableEnhancedCivicAnswers"`
	Seed                *int64                     `json:"seed"`
	MediaResolution     string                     `json:"mediaResolution"`
	ThinkingConfig      *struct {
		ThinkingBudget  *int64 `json:"thinkingBudget"`
		ThinkingLevel   string `json:"thinkingLevel"`
		IncludeThoughts bool   `json:"includeThoughts"`
	} `json:"thinkingConfig"`
}

type geminiTranscriptionConfig struct {
	LanguageCodes     []string  `json:"languageCodes"`
	CustomVocabulary  []string  `json:"customVocabulary"`
	AdaptationPhrases []string  `json:"adaptationPhrases"`
	WordTimestamp     bool      `json:"wordTimestamp"`
	Diarization       bool      `json:"diarization"`
	LanguageAuto      *struct{} `json:"languageAuto"`
	LanguageHints     *struct {
		LanguageCodes []string `json:"languageCodes"`
	} `json:"languageHints"`
	Mode       string `json:"mode"`
	SourceText string `json:"sourceText"`
}

type geminiImageOutputOptions struct {
	MIMEType           string `json:"mimeType"`
	CompressionQuality *int   `json:"compressionQuality"`
}

type geminiImageConfig struct {
	Task                     string                    `json:"task"`
	AspectRatio              string                    `json:"aspectRatio"`
	ImageSize                string                    `json:"imageSize"`
	Background               string                    `json:"background"`
	OutputMIMEType           string                    `json:"outputMimeType"`
	OutputCompressionQuality *int                      `json:"outputCompressionQuality"`
	ImageOutputOptions       *geminiImageOutputOptions `json:"imageOutputOptions"`
}

type geminiImageResponseFormat struct {
	MIMEType    string `json:"mimeType"`
	AspectRatio string `json:"aspectRatio"`
	ImageSize   string `json:"imageSize"`
	Background  string `json:"background"`
	// Delivery 是 responseFormat.image 的交付方式，URI 时图片上传为文件
	Delivery string `json:"delivery"`
}

// geminiVideoConfig 是 generationConfig.videoConfig 扩展字段，task 沿用 Interactions 的 video_config.task
type geminiVideoConfig struct {
	Task string `json:"task"`
}

type geminiResponseFormat struct {
	Text *struct {
		MIMEType string          `json:"mimeType"`
		Schema   json.RawMessage `json:"schema"`
	} `json:"text"`
	Image *geminiImageResponseFormat `json:"image"`
	Audio *struct {
		MIMEType   string `json:"mimeType"`
		SampleRate int    `json:"sampleRate"`
		BitRate    int    `json:"bitRate"`
		Delivery   string `json:"delivery"`
	} `json:"audio"`
	Video *struct {
		AspectRatio string `json:"aspectRatio"`
		Duration    string `json:"duration"`
		Resolution  string `json:"resolution"`
	} `json:"video"`
}

// geminiResponseFormats 为 generationConfig.responseFormat，REST 写法为单个对象，SDK 写法为数组
type geminiResponseFormats []geminiResponseFormat

func (formats *geminiResponseFormats) UnmarshalJSON(data []byte) error {
	if data[0] == '{' {
		var format geminiResponseFormat
		if err := json.Unmarshal(data, &format); err != nil {
			return err
		}
		*formats = geminiResponseFormats{format}
		return nil
	}
	return json.Unmarshal(data, (*[]geminiResponseFormat)(formats))
}

// geminiResponseFormatValues 为 responseFormat 枚举名对应的上游取值
var geminiResponseFormatValues = map[string]string{
	"APPLICATION_JSON":                "application/json",
	"TEXT_PLAIN":                      "text/plain",
	"ASPECT_RATIO_ONE_BY_ONE":         "1:1",
	"ASPECT_RATIO_TWO_BY_THREE":       "2:3",
	"ASPECT_RATIO_THREE_BY_TWO":       "3:2",
	"ASPECT_RATIO_THREE_BY_FOUR":      "3:4",
	"ASPECT_RATIO_FOUR_BY_THREE":      "4:3",
	"ASPECT_RATIO_FOUR_BY_FIVE":       "4:5",
	"ASPECT_RATIO_FIVE_BY_FOUR":       "5:4",
	"ASPECT_RATIO_NINE_BY_SIXTEEN":    "9:16",
	"ASPECT_RATIO_SIXTEEN_BY_NINE":    "16:9",
	"ASPECT_RATIO_TWENTY_ONE_BY_NINE": "21:9",
	"ASPECT_RATIO_ONE_BY_EIGHT":       "1:8",
	"ASPECT_RATIO_EIGHT_BY_ONE":       "8:1",
	"ASPECT_RATIO_ONE_BY_FOUR":        "1:4",
	"ASPECT_RATIO_FOUR_BY_ONE":        "4:1",
	"IMAGE_SIZE_FIVE_TWELVE":          "512",
	"IMAGE_SIZE_ONE_K":                "1K",
	"IMAGE_SIZE_TWO_K":                "2K",
	"IMAGE_SIZE_FOUR_K":               "4K",
	"IMAGE_SIZE_EIGHT_K":              "8K",
}

func geminiResponseFormatValue(value string) string {
	if mapped, ok := geminiResponseFormatValues[value]; ok {
		return mapped
	}
	return value
}

type geminiVoiceConfig struct {
	PrebuiltVoiceConfig *struct {
		VoiceName string `json:"voiceName"`
	} `json:"prebuiltVoiceConfig"`
	Voice string `json:"voice"`
}

// voices 依次返回 prebuiltVoiceConfig.voiceName 与自定义 voice
func (config geminiVoiceConfig) voices() (string, string) {
	name := ""
	if config.PrebuiltVoiceConfig != nil {
		name = strings.TrimSpace(config.PrebuiltVoiceConfig.VoiceName)
	}
	return name, strings.TrimSpace(config.Voice)
}

type geminiSpeakerVoiceConfig struct {
	Speaker     string            `json:"speaker"`
	VoiceConfig geminiVoiceConfig `json:"voiceConfig"`
}

type geminiSpeechConfig struct {
	VoiceConfig             *geminiVoiceConfig `json:"voiceConfig"`
	LanguageCode            string             `json:"languageCode"`
	MultiSpeakerVoiceConfig *struct {
		Mode                string                     `json:"mode"`
		SpeakerVoiceConfigs []geminiSpeakerVoiceConfig `json:"speakerVoiceConfigs"`
	} `json:"multiSpeakerVoiceConfig"`
}

type geminiToolGroup struct {
	FunctionDeclarations []struct {
		Name                 string          `json:"name"`
		Description          string          `json:"description"`
		Parameters           json.RawMessage `json:"parameters"`
		ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
		Response             json.RawMessage `json:"response"`
		ResponseJSONSchema   json.RawMessage `json:"responseJsonSchema"`
	} `json:"functionDeclarations"`
	GoogleSearch          json.RawMessage `json:"googleSearch"`
	GoogleSearchRetrieval json.RawMessage `json:"googleSearchRetrieval"`
	URLContext            json.RawMessage `json:"urlContext"`
	CodeExecution         json.RawMessage `json:"codeExecution"`
	GoogleMaps            json.RawMessage `json:"googleMaps"`
	ImageSearch           json.RawMessage `json:"imageSearch"`
	ComputerUse           *struct {
		Environment                    string   `json:"environment"`
		ExcludedPredefinedFunctions    []string `json:"excludedPredefinedFunctions"`
		DisabledSafetyPolicies         []string `json:"disabledSafetyPolicies"`
		EnablePromptInjectionDetection bool     `json:"enablePromptInjectionDetection"`
	} `json:"computerUse"`
	MCPServers []struct {
		Name      string `json:"name"`
		Transport struct {
			URL              string            `json:"url"`
			Headers          map[string]string `json:"headers"`
			Timeout          string            `json:"timeout"`
			SSEReadTimeout   string            `json:"sseReadTimeout"`
			TerminateOnClose *bool             `json:"terminateOnClose"`
		} `json:"streamableHttpTransport"`
	} `json:"mcpServers"`
	FileSearch json.RawMessage `json:"fileSearch"`
}

type geminiToolConfig struct {
	FunctionCallingConfig struct {
		Mode                 string   `json:"mode"`
		AllowedFunctionNames []string `json:"allowedFunctionNames"`
	} `json:"functionCallingConfig"`
	IncludeServerSideToolInvocations bool `json:"includeServerSideToolInvocations"`
	RetrievalConfig                  *struct {
		LatLng *struct {
			Latitude  *float64 `json:"latitude"`
			Longitude *float64 `json:"longitude"`
		} `json:"latLng"`
		LanguageCode string `json:"languageCode"`
	} `json:"retrievalConfig"`
}
