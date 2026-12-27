package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func (request geminiRequest) toGenerateRequest(id string, model string) (aistudio.GenerateRequest, error) {
	imageOutput, err := request.GenerationConfig.imageFormat()
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	return request.toGenerateRequestWithImage(id, model, imageOutput)
}

func (request geminiRequest) toGenerateRequestWithImage(id string, model string, imageOutput *outputImageFormat) (aistudio.GenerateRequest, error) {
	if err := request.GenerationConfig.validate(); err != nil {
		return aistudio.GenerateRequest{}, err
	}
	var system []string
	var systemMedia []aistudio.Part
	if request.SystemInstruction != nil {
		parts, _, err := mapGeminiParts(request.SystemInstruction.Parts)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("systemInstruction: %w", err)
		}
		texts, media, err := geminiSystemParts(parts)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("systemInstruction: %w", err)
		}
		system, systemMedia = texts, media
	}
	contents := make([]aistudio.Content, 0, len(request.Contents))
	var reminders []aistudio.Part
	for _, content := range request.Contents {
		parts, hasResult, err := mapGeminiParts(content.Parts)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if len(parts) == 0 {
			continue
		}
		if content.Role == "system" || content.Role == "developer" {
			texts, media, err := geminiSystemParts(parts)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("%s content: %w", content.Role, err)
			}
			systemMedia = append(systemMedia, media...)
			if len(contents) == 0 {
				if len(texts) > 0 {
					joined := strings.Join(texts, "\n")
					if len(system) > 0 {
						joined = "\n" + joined
					}
					system = append(system, joined)
				}
			} else if len(texts) > 0 {
				reminders = addSystemReminder(contents, reminders, strings.Join(texts, "\n"))
			}
			continue
		}
		role, err := geminiRole(content.Role)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if hasResult {
			role = aistudio.RoleTool
		}
		contents, reminders = appendWithReminders(contents, aistudio.Content{Role: role, Parts: parts}, reminders)
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	contents = prependSystemMedia(contents, systemMedia)
	tools, err := mapGeminiTools(request.Tools, request.ToolConfig)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	config := aistudio.GenerationConfig{
		Temperature:          request.GenerationConfig.Temperature,
		TopP:                 request.GenerationConfig.TopP,
		TopK:                 request.GenerationConfig.TopK,
		MaxOutputTokens:      request.GenerationConfig.MaxOutputTokens,
		StopSequences:        normalizeStopSequences(request.GenerationConfig.StopSequences),
		ResponseMIMEType:     request.GenerationConfig.ResponseMIMEType,
		ResponseSchema:       request.GenerationConfig.ResponseSchema,
		ResponseJSONSchema:   request.GenerationConfig.ResponseJSONSchema,
		Seed:                 request.GenerationConfig.Seed,
		MediaResolution:      request.GenerationConfig.MediaResolution,
		EnhancedCivicAnswers: request.GenerationConfig.EnhancedCivic,
	}
	config.ResponseModalities, err = mapGeminiResponseModalities(request.GenerationConfig.ResponseModalities)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if image := request.GenerationConfig.ImageConfig; image != nil {
		task, err := normalizeImageTask(image.Task)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("generationConfig.imageConfig: %w", err)
		}
		config.ImageConfig = &aistudio.ImageConfig{AspectRatio: image.AspectRatio, ImageSize: image.ImageSize, Task: task}
		if config.ImageConfig.Background, err = imageBackground(image.Background); err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("generationConfig.imageConfig: %w", err)
		}
	}
	if imageOutput != nil && (imageOutput.MIME == "image/png" || imageOutput.MIME == "image/jpeg") {
		if config.ImageConfig == nil {
			config.ImageConfig = &aistudio.ImageConfig{}
		}
		config.ImageConfig.OutputMIME = imageOutput.MIME
	}
	config.SpeechConfig, err = mapGeminiSpeechConfig(request.GenerationConfig.SpeechConfig)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	config.TranscriptionConfig = mapGeminiTranscriptionConfig(request.GenerationConfig.TranscriptionConfig)
	for _, format := range request.GenerationConfig.ResponseFormat {
		if text := format.Text; text != nil {
			if text.MIMEType != "" {
				config.ResponseMIMEType = geminiResponseFormatValue(text.MIMEType)
			}
			if len(text.Schema) > 0 {
				config.ResponseJSONSchema = text.Schema
			}
		}
		if image := format.Image; image != nil {
			if config.ImageConfig == nil {
				config.ImageConfig = &aistudio.ImageConfig{}
			}
			if value := geminiResponseFormatValue(image.AspectRatio); value != "" {
				config.ImageConfig.AspectRatio = value
			}
			if value := geminiResponseFormatValue(image.ImageSize); value != "" {
				config.ImageConfig.ImageSize = value
			}
			background, err := imageBackground(image.Background)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("generationConfig.responseFormat.image: %w", err)
			}
			if background != "" {
				config.ImageConfig.Background = background
			}
		}
		if video := format.Video; video != nil {
			seconds, err := videoDurationSeconds(video.Duration)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("generationConfig.responseFormat.video: %w", err)
			}
			config.VideoConfig = &aistudio.VideoConfig{AspectRatio: geminiResponseFormatValue(video.AspectRatio), DurationSeconds: seconds, Resolution: video.Resolution}
		}
	}
	for _, name := range request.GenerationConfig.ResponseModalities {
		if strings.EqualFold(strings.TrimSpace(name), "VIDEO") && config.VideoConfig == nil {
			config.VideoConfig = &aistudio.VideoConfig{}
		}
	}
	if video := request.GenerationConfig.VideoConfig; video != nil && video.Task != "" {
		if config.VideoConfig == nil {
			config.VideoConfig = &aistudio.VideoConfig{}
		}
		config.VideoConfig.Task = video.Task
	}
	config.HideThinking = true
	if request.GenerationConfig.ThinkingConfig != nil {
		// thinkingBudget -1 为动态思考，使用模型默认思考设置
		if budget := request.GenerationConfig.ThinkingConfig.ThinkingBudget; budget == nil || *budget != -1 {
			config.ThinkingBudget = budget
		}
		config.ReasoningEffort = request.GenerationConfig.ThinkingConfig.ThinkingLevel
		config.HideThinking = !request.GenerationConfig.ThinkingConfig.IncludeThoughts
	}
	safety := make([]aistudio.SafetySetting, 0, len(request.SafetySettings))
	for _, setting := range request.SafetySettings {
		safety = append(safety, aistudio.SafetySetting{Category: setting.Category, Threshold: setting.Threshold})
	}
	return aistudio.GenerateRequest{
		ID: id, Model: model, System: system, Contents: contents, Config: config, Tools: tools,
		SafetySettings: safety, ServiceTier: request.ServiceTier, Store: request.Store, Labels: request.Labels,
		KeepAbnormalFinish: true,
	}, nil
}

// geminiAudioMIMETypes 为 responseFormat.audio.mimeType 枚举名对应的输出 MIME
var geminiAudioMIMETypes = map[string]string{
	"AUDIO_MP3": "audio/mp3", "AUDIO_OGG_OPUS": "audio/ogg_opus", "AUDIO_L16": "audio/l16",
	"AUDIO_WAV": "audio/wav", "AUDIO_ALAW": "audio/alaw", "AUDIO_MULAW": "audio/mulaw",
}

// audioFormat 返回 responseFormat.audio 指定的音频输出格式，未指定 MIME 时为 WAV，没有音频格式时为 nil
func (config geminiGenerationConfig) audioFormat() (*outputAudioFormat, error) {
	for _, format := range config.ResponseFormat {
		if audio := format.Audio; audio != nil {
			mimeType := "audio/wav"
			if name := strings.ToUpper(strings.TrimSpace(audio.MIMEType)); name != "" && name != "MIME_TYPE_UNSPECIFIED" {
				var ok bool
				if mimeType, ok = geminiAudioMIMETypes[name]; !ok {
					return nil, fmt.Errorf("generationConfig.responseFormat.audio.mimeType %q is not supported", audio.MIMEType)
				}
			}
			if err := validateAudioFormat(audio.SampleRate, audio.BitRate); err != nil {
				return nil, fmt.Errorf("generationConfig.responseFormat.audio %w", err)
			}
			return &outputAudioFormat{MIME: mimeType, SampleRate: audio.SampleRate, BitRate: audio.BitRate}, nil
		}
	}
	return nil, nil
}

// geminiDelivery 记录 responseFormat 中以文件 URI 交付的输出媒体
type geminiDelivery struct {
	image, audio bool
}

func (config geminiGenerationConfig) delivery() geminiDelivery {
	var delivery geminiDelivery
	for _, format := range config.ResponseFormat {
		delivery.image = delivery.image || format.Image != nil && strings.EqualFold(format.Image.Delivery, "URI")
		delivery.audio = delivery.audio || format.Audio != nil && strings.EqualFold(format.Audio.Delivery, "URI")
	}
	return delivery
}

func (delivery geminiDelivery) uri(mime string) bool {
	return delivery.image && strings.HasPrefix(mime, "image/") || delivery.audio && strings.HasPrefix(mime, "audio/")
}

// parseGeminiImageOutputMIME 解析图片输出 MIME 枚举或标准类型名
func parseGeminiImageOutputMIME(raw string, field string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "mime_type_unspecified":
		return "", nil
	case "image_png", "image/png":
		return "image/png", nil
	case "image_jpeg", "image/jpeg":
		return "image/jpeg", nil
	case "image_webp", "image/webp":
		return "image/webp", nil
	}
	return "", fmt.Errorf("%s %q is not supported", field, raw)
}

// imageFormat 合并 imageConfig、imageOutputOptions 与 responseFormat.image 的图片格式与压缩率，后者覆盖前者
func (config geminiGenerationConfig) imageFormat() (*outputImageFormat, error) {
	var out outputImageFormat
	applyOption := func(mimeRaw string, quality *int, mimeField, qualityField string) error {
		if mimeRaw != "" {
			mimeType, err := parseGeminiImageOutputMIME(mimeRaw, mimeField)
			if err != nil {
				return err
			}
			out.MIME = mimeType
		}
		if quality != nil {
			if *quality < 0 || *quality > 100 {
				return fmt.Errorf("%s must be between 0 and 100", qualityField)
			}
			value := *quality
			out.Compression = &value
		}
		return nil
	}
	if image := config.ImageConfig; image != nil {
		if err := applyOption(image.OutputMIMEType, image.OutputCompressionQuality,
			"generationConfig.imageConfig.outputMimeType", "generationConfig.imageConfig.outputCompressionQuality"); err != nil {
			return nil, err
		}
		if opts := image.ImageOutputOptions; opts != nil {
			if err := applyOption(opts.MIMEType, opts.CompressionQuality,
				"generationConfig.imageConfig.imageOutputOptions.mimeType", "generationConfig.imageConfig.imageOutputOptions.compressionQuality"); err != nil {
				return nil, err
			}
		}
	}
	for _, format := range config.ResponseFormat {
		if format.Image == nil || format.Image.MIMEType == "" {
			continue
		}
		mimeType, err := parseGeminiImageOutputMIME(format.Image.MIMEType, "generationConfig.responseFormat.image.mimeType")
		if err != nil {
			return nil, err
		}
		if mimeType != "" {
			out.MIME = mimeType
		}
	}
	if out.MIME == "" && out.Compression == nil {
		return nil, nil
	}
	return &out, nil
}

// geminiOutputOptions 是生成响应的输出选项：引用的显式缓存、音频与图片输出格式，以及以文件 URI 交付的媒体
type geminiOutputOptions struct {
	cache    *geminiCache
	audio    *outputAudioFormat
	image    *outputImageFormat
	delivery geminiDelivery
}

// deliverMedia 把以文件 URI 交付的输出媒体上传为文件，事件改为指向该文件的 fileData
func (s *server) deliverMedia(ctx context.Context, delivery geminiDelivery, event aistudio.Event) (aistudio.Event, error) {
	media := event.InlineData
	if event.Kind != aistudio.EventMedia || media == nil || !delivery.uri(media.MIME) {
		return event, nil
	}
	service, ok := s.service.(aistudio.FileService)
	if !ok {
		return event, errors.New("file upload is unavailable")
	}
	share := false
	metadata, err := uploadGeminiFile(ctx, service, "", event.ResponseID, media.MIME, bytes.NewReader(media.Bytes()), &share)
	if err != nil {
		return event, err
	}
	event.InlineData = nil
	event.ExternalMedia = &aistudio.ExternalMedia{MIME: metadata.MIME, URL: geminiFilesURIPrefix + geminiPublicFileID(metadata)}
	return event, nil
}

const geminiMaxCandidates = 8

func (config geminiGenerationConfig) validate() error {
	if config.CandidateCount != nil && (*config.CandidateCount < 0 || *config.CandidateCount > geminiMaxCandidates) {
		return fmt.Errorf("generationConfig.candidateCount must be between 1 and %d", geminiMaxCandidates)
	}
	return nil
}

// candidates 返回请求的候选数，省略或为 0 时为 1
func (config geminiGenerationConfig) candidates() int {
	if config.CandidateCount == nil || *config.CandidateCount == 0 {
		return 1
	}
	return int(*config.CandidateCount)
}

func mapGeminiTranscriptionConfig(input *geminiTranscriptionConfig) *aistudio.TranscriptionConfig {
	if input == nil {
		return nil
	}
	config := &aistudio.TranscriptionConfig{
		WordTimestamps: input.WordTimestamp, SpeakerLabels: input.Diarization, LanguageCodes: input.LanguageCodes,
		CustomVocabulary: input.CustomVocabulary, AdaptationPhrases: input.AdaptationPhrases,
		LanguageAuto: input.LanguageAuto != nil, SmartTranscription: strings.EqualFold(input.Mode, "SMART"),
		SourceText: input.SourceText,
	}
	if input.LanguageHints != nil {
		config.LanguageHints = input.LanguageHints.LanguageCodes
	}
	return config
}

func mapGeminiResponseModalities(input []string) ([]aistudio.ResponseModality, error) {
	if input == nil {
		return nil, nil
	}
	modalities := make([]aistudio.ResponseModality, 0, len(input))
	for _, raw := range input {
		modality := aistudio.ResponseModality(strings.ToUpper(strings.TrimSpace(raw)))
		switch modality {
		case aistudio.ResponseModalityText, aistudio.ResponseModalityImage, aistudio.ResponseModalityAudio:
			modalities = append(modalities, modality)
		case "MODALITY_UNSPECIFIED", "VIDEO":
		default:
			return nil, fmt.Errorf("unsupported response modality %q", raw)
		}
	}
	if len(modalities) == 0 && len(input) > 0 {
		return nil, nil
	}
	return modalities, nil
}

func mapGeminiSpeechConfig(input *geminiSpeechConfig) (*aistudio.SpeechConfig, error) {
	if input == nil {
		return nil, nil
	}
	if input.VoiceConfig != nil && input.MultiSpeakerVoiceConfig != nil {
		return nil, fmt.Errorf("speechConfig cannot contain both voiceConfig and multiSpeakerVoiceConfig")
	}
	config := &aistudio.SpeechConfig{LanguageCode: strings.TrimSpace(input.LanguageCode)}
	if input.VoiceConfig != nil {
		config.VoiceName, config.Voice = input.VoiceConfig.voices()
	}
	if input.MultiSpeakerVoiceConfig != nil {
		config.Mode = input.MultiSpeakerVoiceConfig.Mode
		for index, speaker := range input.MultiSpeakerVoiceConfig.SpeakerVoiceConfigs {
			name, voice := speaker.VoiceConfig.voices()
			if strings.TrimSpace(speaker.Speaker) == "" || name == "" && voice == "" {
				return nil, fmt.Errorf("speechConfig.multiSpeakerVoiceConfig.speakerVoiceConfigs[%d] requires speaker and voiceName or voice", index)
			}
			config.Speakers = append(config.Speakers, aistudio.SpeakerVoiceConfig{Speaker: speaker.Speaker, VoiceName: name, Voice: voice})
		}
	}
	return config, nil
}

func geminiRole(role string) (aistudio.Role, error) {
	switch role {
	case "", "user":
		return aistudio.RoleUser, nil
	case "model", "assistant":
		return aistudio.RoleAssistant, nil
	case "function", "tool":
		return aistudio.RoleTool, nil
	default:
		return "", fmt.Errorf("unsupported content role %q", role)
	}
}

func mapGeminiParts(input []geminiPart) ([]aistudio.Part, bool, error) {
	parts := make([]aistudio.Part, 0, len(input))
	hasResult := false
	for index, part := range input {
		variants := 0
		if part.Text != nil {
			variants++
		}
		inline := part.InlineData
		if inline != nil {
			variants++
		}
		file := part.FileData
		if file != nil {
			variants++
		}
		if part.FunctionCall != nil {
			variants++
		}
		if part.FunctionResponse != nil {
			variants++
		}
		if part.ExecutableCode != nil {
			variants++
		}
		if part.CodeExecutionResult != nil {
			variants++
		}
		if part.ToolCall != nil {
			variants++
		}
		if part.ToolResponse != nil {
			variants++
		}
		media := part.media()
		roleNote := ""
		if part.ImageMetadata != nil {
			var err error
			if roleNote, err = imageRoleInstruction(part.ImageMetadata.ReferenceType); err != nil {
				return nil, false, fmt.Errorf("parts[%d].imageMetadata: %w", index, err)
			}
		}
		if variants == 0 {
			if part.ThoughtSignature != "" {
				parts = append(parts, aistudio.Part{ThoughtSignature: part.ThoughtSignature})
			}
			continue
		}
		if variants > 1 {
			return nil, false, fmt.Errorf("parts[%d] must contain exactly one data field", index)
		}
		switch {
		case inline != nil:
			mime := inline.MIMEType
			if mime == "" || (!inline.preValidated && !inline.Data.hasString()) {
				return nil, false, fmt.Errorf("inlineData requires mimeType and data")
			}
			var raw []byte
			if inline.preValidated {
				raw = inline.Data
			} else {
				var err error
				raw, err = inline.Data.stringBytes()
				if err != nil {
					return nil, false, fmt.Errorf("inlineData.data: %w", err)
				}
			}
			if len(raw) == 0 {
				return nil, false, fmt.Errorf("inlineData requires mimeType and data")
			}
			var blob *aistudio.Blob
			var err error
			if inline.preValidated {
				blob, err = decodePreValidatedBlob(mime, inline.DisplayName, raw)
			} else {
				blob, err = decodeInlineBlob(mime, inline.DisplayName, raw)
			}
			if err != nil {
				return nil, false, fmt.Errorf("inlineData.data: %w", err)
			}
			inline.Data = nil
			media.InlineData, media.DisplayName = blob, inline.DisplayName
			parts = append(parts, media)
			if roleNote != "" {
				parts = append(parts, aistudio.Part{Text: roleNote})
			}
		case file != nil:
			uri := file.FileURI
			if uri == "" {
				return nil, false, fmt.Errorf("fileData requires fileUri")
			}
			if driveID, ok := geminiUploadedFileID(uri); ok {
				uri = driveID
			}
			if external, ok := aistudio.ExternalMediaForURL(uri); ok {
				media.ExternalMedia, media.DisplayName = external, file.DisplayName
			} else {
				media.File = &aistudio.FileRef{ID: uri, Name: file.DisplayName, MIME: file.MIMEType}
			}
			parts = append(parts, media)
			if roleNote != "" {
				parts = append(parts, aistudio.Part{Text: roleNote})
			}
		case part.FunctionCall != nil:
			if part.FunctionCall.Name == "" {
				return nil, false, fmt.Errorf("functionCall requires name")
			}
			arguments, err := geminiJSONObject(part.FunctionCall.Args, "functionCall.args")
			if err != nil {
				return nil, false, err
			}
			parts = append(parts, aistudio.Part{
				FunctionCall: &aistudio.FunctionCall{
					ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Arguments: arguments, ThoughtSignature: part.ThoughtSignature,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
		case part.FunctionResponse != nil:
			response, err := geminiJSONObject(part.FunctionResponse.Response, "functionResponse.response")
			if err != nil {
				return nil, false, err
			}
			media, _, err := mapGeminiParts(part.FunctionResponse.Parts)
			if err != nil {
				return nil, false, fmt.Errorf("functionResponse.parts: %w", err)
			}
			parts = append(parts, aistudio.Part{
				FunctionResult: &aistudio.FunctionResult{
					ID: part.FunctionResponse.ID, Name: part.FunctionResponse.Name, Content: response,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
			parts = append(parts, media...)
			hasResult = true
		case part.ToolCall != nil:
			parts = append(parts, aistudio.Part{ToolCall: part.ToolCall.step(part.ToolCall.Args), ThoughtSignature: part.ThoughtSignature})
		case part.ToolResponse != nil:
			parts = append(parts, aistudio.Part{ToolResponse: part.ToolResponse.step(part.ToolResponse.Response), ThoughtSignature: part.ThoughtSignature})
		case part.ExecutableCode != nil:
			parts = append(parts, aistudio.Part{ExecutableCode: part.ExecutableCode, ThoughtSignature: part.ThoughtSignature})
		case part.CodeExecutionResult != nil:
			parts = append(parts, aistudio.Part{CodeExecutionResult: part.CodeExecutionResult, ThoughtSignature: part.ThoughtSignature})
		default:
			if part.Thought || *part.Text == "" {
				if part.ThoughtSignature != "" {
					parts = append(parts, aistudio.Part{ThoughtSignature: part.ThoughtSignature})
				}
				continue
			}
			parts = append(parts, aistudio.Part{Text: *part.Text, ThoughtSignature: part.ThoughtSignature, SpeechMetadata: part.speechMetadata()})
		}
	}
	return parts, hasResult, nil
}

func geminiJSONObject(raw json.RawMessage, field string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if value := bytes.TrimSpace(raw); len(value) == 0 || value[0] != '{' {
		return nil, fmt.Errorf("%s must be an object", field)
	}
	return raw, nil
}

func mapGeminiGoogleSearch(raw json.RawMessage) (*aistudio.GoogleSearchOptions, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	var config struct {
		SearchTypes *struct {
			WebSearch   json.RawMessage `json:"webSearch"`
			ImageSearch json.RawMessage `json:"imageSearch"`
		} `json:"searchTypes"`
		TimeRangeFilter *struct {
			StartTime string `json:"startTime"`
			EndTime   string `json:"endTime"`
		} `json:"timeRangeFilter"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("googleSearch must be an object")
	}
	options := &aistudio.GoogleSearchOptions{}
	if config.SearchTypes == nil {
		options.WebSearch = true
	} else {
		options.WebSearch = rawJSONConfigured(config.SearchTypes.WebSearch)
		options.ImageSearch = rawJSONConfigured(config.SearchTypes.ImageSearch)
		if !options.WebSearch && !options.ImageSearch {
			options.WebSearch = true
		}
	}
	if config.TimeRangeFilter != nil {
		timeRange := &aistudio.GoogleSearchTimeRange{}
		if config.TimeRangeFilter.StartTime != "" {
			value, err := time.Parse(time.RFC3339Nano, config.TimeRangeFilter.StartTime)
			if err != nil {
				return nil, fmt.Errorf("googleSearch.timeRangeFilter.startTime: %w", err)
			}
			timeRange.StartTime = value
		}
		if config.TimeRangeFilter.EndTime != "" {
			value, err := time.Parse(time.RFC3339Nano, config.TimeRangeFilter.EndTime)
			if err != nil {
				return nil, fmt.Errorf("googleSearch.timeRangeFilter.endTime: %w", err)
			}
			timeRange.EndTime = value
		}
		options.TimeRange = timeRange
	}
	return options, nil
}

func mapGeminiTools(groups []geminiToolGroup, config geminiToolConfig) (aistudio.Tools, error) {
	var mapped aistudio.Tools
	for _, group := range groups {
		for _, declaration := range group.FunctionDeclarations {
			if declaration.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("function declaration name is required")
			}
			parameters := declaration.Parameters
			if len(declaration.ParametersJSONSchema) > 0 {
				parameters = declaration.ParametersJSONSchema
			}
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			response := declaration.Response
			if len(declaration.ResponseJSONSchema) > 0 {
				response = declaration.ResponseJSONSchema
			}
			mapped.Functions = append(mapped.Functions, aistudio.FunctionDeclaration{
				Name: declaration.Name, Description: declaration.Description, Parameters: parameters, Response: response,
			})
		}
		search, err := mapGeminiGoogleSearch(group.GoogleSearch)
		if err != nil {
			return aistudio.Tools{}, err
		}
		if search != nil {
			if search.WebSearch {
				mapped.Google = appendUnique(mapped.Google, "google_search")
			}
			if search.ImageSearch {
				mapped.Google = appendUnique(mapped.Google, "image_search")
			}
			if mapped.GoogleSearch == nil {
				mapped.GoogleSearch = search
			} else {
				mapped.GoogleSearch.WebSearch = mapped.GoogleSearch.WebSearch || search.WebSearch
				mapped.GoogleSearch.ImageSearch = mapped.GoogleSearch.ImageSearch || search.ImageSearch
				if search.TimeRange != nil {
					mapped.GoogleSearch.TimeRange = search.TimeRange
				}
			}
		}
		if rawJSONConfigured(group.GoogleSearchRetrieval) {
			mapped.Google = appendUnique(mapped.Google, "google_search")
		}
		if rawJSONConfigured(group.URLContext) {
			mapped.Google = appendUnique(mapped.Google, "url_context")
		}
		if rawJSONConfigured(group.CodeExecution) {
			mapped.Google = appendUnique(mapped.Google, "code_execution")
		}
		if rawJSONConfigured(group.GoogleMaps) {
			mapped.Google = appendUnique(mapped.Google, "google_maps")
			var maps struct {
				EnableWidget bool `json:"enableWidget"`
			}
			if err := json.Unmarshal(group.GoogleMaps, &maps); err != nil {
				return aistudio.Tools{}, fmt.Errorf("googleMaps: %w", err)
			}
			mapped.MapsWidget = mapped.MapsWidget || maps.EnableWidget
		}
		if rawJSONConfigured(group.ImageSearch) {
			mapped.Google = appendUnique(mapped.Google, "image_search")
		}
		if computer := group.ComputerUse; computer != nil {
			mapped.ComputerUse = &aistudio.ComputerUse{
				Environment: computer.Environment, ExcludedPredefinedFunctions: computer.ExcludedPredefinedFunctions,
				DisabledSafetyPolicies: computer.DisabledSafetyPolicies, EnablePromptInjectionDetection: computer.EnablePromptInjectionDetection,
			}
		}
		for _, server := range group.MCPServers {
			mapped.MCPServers = append(mapped.MCPServers, aistudio.MCPServer{
				Name: server.Name, URL: server.Transport.URL, Headers: server.Transport.Headers, Timeout: server.Transport.Timeout,
				SSEReadTimeout: server.Transport.SSEReadTimeout, TerminateOnClose: server.Transport.TerminateOnClose,
			})
		}
		if rawJSONConfigured(group.FileSearch) {
			mapped.FileSearch = group.FileSearch
		}
	}
	var toolConfig aistudio.ToolConfig
	toolConfig.AllowedFunctionNames = config.FunctionCallingConfig.AllowedFunctionNames
	toolConfig.ServerSideInvocations = config.IncludeServerSideToolInvocations
	if retrieval := config.RetrievalConfig; retrieval != nil {
		toolConfig.Retrieval = &aistudio.RetrievalConfig{LanguageCode: retrieval.LanguageCode}
		if retrieval.LatLng != nil {
			toolConfig.Retrieval.Latitude, toolConfig.Retrieval.Longitude = retrieval.LatLng.Latitude, retrieval.LatLng.Longitude
		}
	}
	switch strings.ToUpper(config.FunctionCallingConfig.Mode) {
	case "", "AUTO", "MODE_UNSPECIFIED":
		toolConfig.Mode = "auto"
	case "ANY":
		toolConfig.Mode = "required"
	case "VALIDATED":
		toolConfig.Mode = "validated"
	case "NONE":
		mapped.Functions, mapped.ComputerUse = nil, nil
		if len(mapped.Google) == 0 && mapped.GoogleSearch == nil && len(mapped.MCPServers) == 0 && len(mapped.FileSearch) == 0 {
			toolConfig.Mode = "none"
		} else {
			toolConfig.Mode = "auto"
		}
	default:
		return aistudio.Tools{}, fmt.Errorf("unsupported functionCallingConfig mode %q", config.FunctionCallingConfig.Mode)
	}
	mapped.ToolConfig = toolConfig
	return mapped, nil
}
