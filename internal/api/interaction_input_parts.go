package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"mime"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// interactionRequest 表示公开 Interactions 创建请求
func interactionContents(raw json.RawMessage) ([]aistudio.Content, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if strings.TrimSpace(text) == "" {
			return nil, nil
		}
		return []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: text}}}}, nil
	}
	items, err := interactionList[interactionInput](raw)
	if err != nil {
		return nil, fmt.Errorf("input: %w", err)
	}
	var contents []aistudio.Content
	var reminders []aistudio.Part
	pendingSignature := ""
	// mcpFunctions 记录按函数调用发送的 MCP 调用 ID 与函数名
	mcpFunctions := map[string]string{}
	for index := range items {
		item := items[index]
		items[index] = interactionInput{}
		role := aistudio.RoleUser
		var parts []aistudio.Part
		switch item.Type {
		case "system_input":
			texts := make([]string, 0, len(item.Content))
			for _, content := range item.Content {
				if content.Type != "text" || content.Text == nil {
					return nil, fmt.Errorf("system_input content must be text")
				}
				texts = append(texts, *content.Text)
			}
			if text := strings.Join(texts, "\n"); strings.TrimSpace(text) != "" {
				reminders = addSystemReminder(contents, reminders, text)
			}
			continue
		case "user_input", "model_output":
			if item.Type == "model_output" {
				role = aistudio.RoleAssistant
			}
			for contentIndex := range item.Content {
				content := item.Content[contentIndex]
				item.Content[contentIndex] = interactionInput{}
				mapped, mapErr := content.parts()
				if mapErr != nil {
					return nil, mapErr
				}
				parts = append(parts, mapped...)
			}
		case "function_call":
			if item.ID == "" || item.Name == "" || len(item.Arguments) == 0 {
				return nil, fmt.Errorf("function_call requires id, name and arguments")
			}
			role = aistudio.RoleAssistant
			parts = []aistudio.Part{{FunctionCall: &aistudio.FunctionCall{ID: item.ID, Name: item.Name, Arguments: item.Arguments}, ThoughtSignature: cmp.Or(item.Signature, pendingSignature)}}
			pendingSignature = ""
		case "function_result":
			if item.CallID == "" || len(item.Result) == 0 {
				return nil, fmt.Errorf("function_result requires call_id and result")
			}
			result, media, mapErr := functionResultParts(item.Result, item.IsError, interactionContentParts)
			if mapErr != nil {
				return nil, mapErr
			}
			role = aistudio.RoleTool
			parts = append([]aistudio.Part{{FunctionResult: &aistudio.FunctionResult{ID: item.CallID, Name: item.Name, Content: result}}}, media...)
		case "thought":
			role = aistudio.RoleAssistant
			if item.Signature != "" {
				pendingSignature = item.Signature
			}
		case "retrieval_call", "retrieval_result":
			continue
		default:
			if item.Type == "mcp_server_tool_call" && item.Signature == "" && pendingSignature == "" || item.Type == "mcp_server_tool_result" && mcpFunctions[item.CallID] != "" {
				role, parts, err = mcpFunctionPart(item, mcpFunctions)
				if err != nil {
					return nil, err
				}
				break
			}
			if interactionToolStepKind(item.Type) {
				role = aistudio.RoleAssistant
				mapped, mapErr := interactionToolPart(item)
				if mapErr != nil {
					return nil, mapErr
				}
				if pendingSignature != "" {
					parts = append(parts, aistudio.Part{ThoughtSignature: pendingSignature})
					pendingSignature = ""
				}
				parts = append(parts, mapped)
				break
			}
			parts, err = item.parts()
			if err != nil {
				return nil, err
			}
		}
		if len(parts) == 0 {
			continue
		}
		if pendingSignature != "" {
			if role == aistudio.RoleAssistant {
				parts[0].ThoughtSignature = pendingSignature
			} else if len(contents) > 0 && contents[len(contents)-1].Role == aistudio.RoleAssistant {
				contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, aistudio.Part{ThoughtSignature: pendingSignature})
			}
			pendingSignature = ""
		}
		if len(reminders) > 0 && role != aistudio.RoleTool {
			contents, reminders = appendWithReminders(contents, aistudio.Content{Role: role, Parts: parts}, reminders)
			continue
		}
		if len(contents) > 0 && contents[len(contents)-1].Role == role {
			contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, parts...)
		} else {
			contents = append(contents, aistudio.Content{Role: role, Parts: parts})
		}
	}
	if pendingSignature != "" && len(contents) > 0 && contents[len(contents)-1].Role == aistudio.RoleAssistant {
		contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, aistudio.Part{ThoughtSignature: pendingSignature})
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	return contents, nil
}

// parts 复用 Gemini 的文本、媒体与文件输入映射，图片带 image_metadata 标注时附带角色说明
func (content interactionInput) parts() ([]aistudio.Part, error) {
	part := geminiPart{}
	if content.Resolution != "" {
		part.MediaResolution = &geminiMediaResolution{Level: "MEDIA_RESOLUTION_" + strings.ToUpper(content.Resolution)}
	}
	if rawJSONConfigured(content.Processing) {
		var err error
		if err = part.setInteractionProcessing(content.Type, content.Processing); err != nil {
			return nil, err
		}
	}
	roleNote := ""
	for _, annotation := range content.Annotations {
		if annotation.Type != "image_metadata" {
			continue
		}
		note, err := imageRoleInstruction(annotation.ReferenceType)
		if err != nil {
			return nil, fmt.Errorf("annotations.image_metadata: %w", err)
		}
		if note != "" {
			roleNote = note
		}
	}
	appendRole := func(parts []aistudio.Part) []aistudio.Part {
		if roleNote != "" {
			return append(parts, aistudio.Part{Text: roleNote})
		}
		return parts
	}
	switch content.Type {
	case "text":
		if content.Text == nil {
			return nil, fmt.Errorf("text content requires text")
		}
		part.Text = content.Text
		for _, annotation := range content.Annotations {
			if annotation.Type == "speech_metadata" {
				part.SpeechMetadata = &aistudio.SpeechMetadata{Speaker: annotation.Speaker, Style: annotation.Style}
			}
		}
	case "image", "audio", "video", "document":
		hasData := content.Data.hasString()
		if hasData == (content.URI != "") {
			return nil, fmt.Errorf("%s content requires exactly one of data or uri", content.Type)
		}
		if hasData {
			rawData, err := content.Data.stringBytes()
			content.Data = nil
			if err != nil {
				return nil, fmt.Errorf("%s data: %w", content.Type, err)
			}
			data, err := decodeBase64Bytes(rawData)
			if err != nil {
				return nil, fmt.Errorf("%s data: %w", content.Type, err)
			}
			if len(data) == 0 {
				return nil, fmt.Errorf("%s data must not be empty", content.Type)
			}
			mimeType := content.MIME
			if mimeType == "" {
				mimeType = detectMediaType(content.Name, data)
				if mimeType == "application/octet-stream" {
					return nil, fmt.Errorf("%s content requires mime_type", content.Type)
				}
			}
			mediaType, data := normalizeImagePayload(attachmentMIME(content.audioMIME(mimeType), content.Name, data), data)
			media := part.media()
			media.InlineData, media.DisplayName = aistudio.NewBlob(mediaType, data), content.Name
			return appendRole([]aistudio.Part{media}), nil
		}
		part.FileData = &geminiFilePart{MIMEType: content.audioMIME(content.MIME), FileURI: content.URI, DisplayName: content.Name}
	default:
		return nil, fmt.Errorf("unsupported input type %q", content.Type)
	}
	parts, _, err := mapGeminiParts([]geminiPart{part})
	if err != nil {
		return nil, err
	}
	return appendRole(parts), nil
}

// audioMIME 把音频内容块的 sample_rate 与 channels 写入 MIME 参数，MIME 已带同名参数时保留原值
func (content interactionInput) audioMIME(mimeType string) string {
	if content.Type != "audio" || mimeType == "" || content.SampleRate == 0 && content.Channels == 0 {
		return mimeType
	}
	base, params, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return mimeType
	}
	if _, ok := params["rate"]; !ok && content.SampleRate > 0 {
		params["rate"] = strconv.Itoa(content.SampleRate)
	}
	if _, ok := params["channels"]; !ok && content.Channels > 0 {
		params["channels"] = strconv.Itoa(content.Channels)
	}
	return mime.FormatMediaType(base, params)
}

// interactionSpeech 转换单人声音列表与多说话人配置
func interactionSpeech(raw json.RawMessage) (*aistudio.SpeechConfig, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	type voice struct {
		Voice    string `json:"voice"`
		Speaker  string `json:"speaker"`
		Language string `json:"language"`
	}
	var config struct {
		Mode     string  `json:"mode"`
		Speakers []voice `json:"speakers"`
	}
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		if err := json.Unmarshal(raw, &config.Speakers); err != nil {
			return nil, err
		}
	} else if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	if len(config.Speakers) == 0 || len(config.Speakers) > 2 {
		return nil, fmt.Errorf("speech_config requires one or two voices")
	}
	speech := &aistudio.SpeechConfig{Mode: strings.ToUpper(config.Mode)}
	for _, speaker := range config.Speakers {
		if strings.TrimSpace(speaker.Voice) == "" {
			return nil, fmt.Errorf("speech_config voice is required")
		}
		if speaker.Language != "" {
			speech.LanguageCode = speaker.Language
		}
		if len(config.Speakers) == 1 && speaker.Speaker == "" {
			speech.VoiceName = speaker.Voice
		} else {
			if strings.TrimSpace(speaker.Speaker) == "" {
				return nil, fmt.Errorf("speech_config speaker is required for named voices")
			}
			speech.Speakers = append(speech.Speakers, aistudio.SpeakerVoiceConfig{Speaker: speaker.Speaker, VoiceName: speaker.Voice})
		}
	}
	return speech, nil
}

func (request interactionRequest) imageMIME() string {
	formats, _ := interactionList[interactionFormat](request.Formats)
	for _, format := range formats {
		if format.Type == "image" {
			return format.MIME
		}
	}
	return ""
}

// outputAudioFormat 表示 Interactions response_format 与 Gemini responseFormat.audio 的音频输出 MIME、采样率与码率
type outputAudioFormat struct {
	MIME       string
	SampleRate int
	BitRate    int
	// Default 表示请求没有指定 MIME、采样率与码率，上游的 MP3 原样输出
	Default bool
}

// outputAudioEncodings 为音频输出 MIME 对应的编码格式与返回内容的 MIME
var outputAudioEncodings = map[string]struct{ format, content string }{
	"audio/wav": {"pcm", "audio/l16"}, "audio/l16": {"pcm", "audio/l16"}, "audio/mp3": {"mp3", "audio/mp3"},
	"audio/ogg_opus": {"opus", "audio/ogg"}, "audio/alaw": {"alaw", "audio/alaw"}, "audio/mulaw": {"mulaw", "audio/mulaw"},
}

// audioFormat 返回音频输出配置，没有指定 MIME、采样率与码率时上游 MP3 原样输出，其余未指定 MIME 的音频非流式为 WAV、流式为 L16
func (request interactionRequest) audioFormat() outputAudioFormat {
	audio := outputAudioFormat{MIME: "audio/wav", Default: true}
	if request.Stream {
		audio.MIME = "audio/l16"
	}
	formats, _ := interactionList[interactionFormat](request.Formats)
	for _, format := range formats {
		if format.Type == "audio" {
			audio.SampleRate, audio.BitRate = format.SampleRate, format.BitRate
			audio.Default = format.MIME == "" && format.SampleRate == 0 && format.BitRate == 0
			if format.MIME != "" {
				audio.MIME = format.MIME
			}
		}
	}
	return audio
}

// container 返回 interactionMedia 的封装方式，WAV 封装 PCM，未指定 MIME 时 MP3 原样输出，其余格式原样输出编码结果
func (audio outputAudioFormat) container(media aistudio.Blob) string {
	if baseType, _, _ := mime.ParseMediaType(media.MIME); audio.Default && baseType == "audio/mpeg" {
		return "mp3"
	}
	if audio.MIME == "audio/wav" {
		return "wav"
	}
	return "pcm"
}

// encode 将上游 PCM/WAV/MP3 音频转换为目标编码、采样率与码率，其余 MIME 原样透传
// 编码与采样率（MP3 还须未指定码率）已一致时直接复用原字节
func (audio outputAudioFormat) encode(media aistudio.Blob) (aistudio.Blob, error) {
	baseType, _, _ := mime.ParseMediaType(media.MIME)
	if baseType != "audio/l16" && baseType != "audio/wav" && baseType != "audio/x-wav" && baseType != "audio/mpeg" || audio.Default && baseType == "audio/mpeg" {
		return media, nil
	}
	source, err := mediaPCM(media)
	if err != nil {
		return media, err
	}
	encoding := outputAudioEncodings[audio.MIME]
	sameRate := audio.SampleRate == 0 || audio.SampleRate == source.SampleRate
	switch {
	case baseType == "audio/mpeg" && encoding.format == "mp3" && sameRate && audio.BitRate == 0:
		return aistudio.Blob{MIME: fmt.Sprintf("%s;rate=%d;channels=%d", encoding.content, source.SampleRate, source.Channels), Data: media.Data}, nil
	case baseType != "audio/mpeg" && encoding.format == "pcm" && sameRate:
		return media, nil
	}
	data, encoded, err := encodeAudio(source, audioOutput{Format: encoding.format, SampleRate: audio.SampleRate, BitRate: audio.BitRate})
	return aistudio.Blob{MIME: fmt.Sprintf("%s;rate=%d;channels=%d", encoding.content, encoded.SampleRate, encoded.Channels), Data: data}, err
}

// output 把上游音频转换为请求的编码与采样率，WAV 输出封装为 RIFF WAVE
func (audio outputAudioFormat) output(media aistudio.Blob) (aistudio.Blob, error) {
	encoded, err := audio.encode(media)
	if err != nil || audio.container(encoded) != "wav" || strings.HasPrefix(encoded.MIME, "audio/wav") {
		return encoded, err
	}
	pcm, err := mediaPCM(encoded)
	if err != nil {
		return encoded, err
	}
	return aistudio.Blob{MIME: "audio/wav", Data: pcmWAV(pcm.Data, pcm.SampleRate, pcm.Channels)}, nil
}

// streams 判断音频块能否逐块输出，容器格式、重采样与 MP3 解码需要完整音频
func (audio outputAudioFormat) streams(media aistudio.Blob) bool {
	switch audio.MIME {
	case "audio/l16", "audio/alaw", "audio/mulaw":
		if baseType, _, _ := mime.ParseMediaType(media.MIME); baseType == "audio/mpeg" {
			return false
		}
		source, err := mediaPCM(media)
		return err != nil || audio.SampleRate == 0 || audio.SampleRate == source.SampleRate
	}
	return false
}

// videoDurationSeconds 把 "4s"、"4.5s" 或 "4" 形式的视频时长转为秒数，空值为 0
func videoDurationSeconds(value string) (float64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	seconds, err := strconv.ParseFloat(strings.TrimSuffix(value, "s"), 64)
	if err != nil || seconds < 0 {
		return 0, fmt.Errorf("duration %q must be a non-negative number of seconds such as \"4s\"", value)
	}
	return seconds, nil
}
