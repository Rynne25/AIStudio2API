package api

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"image"
	"image/jpeg"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

func (s *server) handleOpenAISpeech(w http.ResponseWriter, r *http.Request) {
	var request openAISpeechRequest
	if err := decodeJSON(r, &request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Model == "" || strings.TrimSpace(request.Input) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model and input are required")
		return
	}
	voice, err := openAIVoice(request.Voice)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Speed != 0 && (request.Speed < 0.25 || request.Speed > 4) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "speed must be between 0.25 and 4.0")
		return
	}
	format := strings.ToLower(strings.TrimSpace(request.ResponseFormat))
	if format == "" {
		format = "mp3"
	}
	if err := speechFormatError(format); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	streamFormat := strings.TrimSpace(request.StreamFormat)
	if streamFormat != "" && streamFormat != "audio" && streamFormat != "sse" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "stream_format must be audio or sse")
		return
	}
	part := aistudio.Part{Text: strings.TrimSpace(request.Input)}
	style := strings.TrimSpace(request.Instructions)
	if request.Speed != 0 && request.Speed != 1 {
		style = strings.TrimSpace(fmt.Sprintf("%s Speak at %g times the normal speaking rate.", style, request.Speed))
	}
	if style != "" {
		part.SpeechMetadata = &aistudio.SpeechMetadata{Style: style}
	}
	encoder := &speechEncoder{format: format}
	events, err := s.generate(r.Context(), aistudio.GenerateRequest{
		ID:    newID("speech"),
		Unary: streamFormat != "sse" && !encoder.streams(),
		Model: request.Model,
		Contents: []aistudio.Content{{
			Role: aistudio.RoleUser, Parts: []aistudio.Part{part},
		}},
		Config: aistudio.GenerationConfig{
			ResponseModalities: []aistudio.ResponseModality{aistudio.ResponseModalityAudio},
			SpeechConfig:       &aistudio.SpeechConfig{VoiceName: voice},
		},
	})
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	if streamFormat == "sse" {
		streamSpeech(w, r, events, encoder)
		return
	}
	writeSpeech(w, r, events, encoder)
}

// writeSpeech 把编码后的音频作为响应正文，已能确定的部分收到即写出
// 写出首段后出错时直接断开连接，客户端据此得知音频不完整
func writeSpeech(w http.ResponseWriter, r *http.Request, events <-chan aistudio.Event, encoder *speechEncoder) {
	started := false
	var encodeErr error
	_, err := collectStreamEvents(r.Context(), eventStream{ch: events}, func(event aistudio.Event) error {
		if !audioEvent(event) {
			return nil
		}
		data, err := encoder.write(*event.InlineData)
		if err != nil || len(data) == 0 {
			encodeErr = err
			return err
		}
		if !started {
			started = true
			w.Header().Set("Content-Type", encoder.contentType)
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		return flushResponse(w)
	}, true)
	var rest []byte
	if err == nil {
		rest, err = encoder.close()
		encodeErr = err
	}
	switch {
	case err != nil && started:
		SetAccessLogError(r.Context(), err)
		if connection, _, hijackErr := http.NewResponseController(w).Hijack(); hijackErr == nil {
			_ = connection.Close()
		}
		return
	case encodeErr != nil:
		writeOpenAIFailure(w, http.StatusBadGateway, "upstream_error", err)
		return
	case err != nil:
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	case !started:
		w.Header().Set("Content-Type", encoder.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(rest)))
	}
	_, _ = w.Write(rest)
}

// streamSpeech 以 speech.audio.delta 写出编码后的音频，已能确定的部分收到即写出，最后写出带用量的 speech.audio.done
func streamSpeech(w http.ResponseWriter, r *http.Request, events <-chan aistudio.Event, encoder *speechEncoder) {
	stream, err := openStream(w, sseHeartbeat)
	defer stream.stop()
	if err != nil {
		return
	}
	w = stream
	delta := func(audio string) error {
		if audio == "" {
			return nil
		}
		return writeSSE(w, "", map[string]any{"type": "speech.audio.delta", "audio": audio})
	}
	result, err := collectStreamEvents(r.Context(), eventStream{ch: events}, func(event aistudio.Event) error {
		if !audioEvent(event) {
			return nil
		}
		audio, err := encoder.writeBase64(*event.InlineData)
		if err != nil {
			return err
		}
		return delta(audio)
	}, true)
	if err == nil {
		var audio string
		if audio, err = encoder.closeBase64(); err == nil {
			err = delta(audio)
		}
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAISSEError(w, err)
		}
		return
	}
	usage := aistudio.Usage{}
	if result.usage != nil {
		usage = *result.usage
	}
	_ = writeSSE(w, "", map[string]any{"type": "speech.audio.done", "usage": map[string]any{
		"input_tokens": usage.InputTokens, "output_tokens": usage.OutputTokens, "total_tokens": usage.TotalTokens,
	}})
}

func speechFormatError(format string) error {
	if _, ok := audioContentTypes[format]; ok || format == "wav" || format == "pcm" {
		return nil
	}
	return fmt.Errorf("response_format must be mp3, opus, aac, flac, wav or pcm")
}

// outputImageFormat 是响应层要求的图片输出格式与压缩率，Compression 为 nil 表示默认质量
type outputImageFormat struct {
	MIME        string
	Compression *int
}

// convertImageEvent 按目标格式与压缩率转换非 SVG 图片事件，原生编码已一致且未指定压缩率时原样返回
func convertImageEvent(event aistudio.Event, format outputImageFormat) (aistudio.Event, error) {
	media := event.InlineData
	if event.Kind != aistudio.EventMedia || media == nil || !strings.HasPrefix(media.MIME, "image/") || strings.EqualFold(media.MIME, "image/svg+xml") {
		return event, nil
	}
	target := format.MIME
	if target == "" {
		if format.Compression == nil || (!strings.HasPrefix(media.MIME, "image/jpeg") && !strings.HasPrefix(media.MIME, "image/webp")) {
			return event, nil
		}
		target = media.MIME
	}
	if strings.HasPrefix(media.MIME, target) && (format.Compression == nil || target == "image/png") {
		return event, nil
	}
	quality := jpeg.DefaultQuality
	if format.Compression != nil {
		quality = *format.Compression
	}
	converted, _, err := fitImage(*media, image.Point{}, target, quality)
	if err != nil {
		return event, err
	}
	event.InlineData = &converted
	return event, nil
}

func audioEvent(event aistudio.Event) bool {
	return event.Kind == aistudio.EventMedia && event.InlineData != nil && strings.HasPrefix(event.InlineData.MIME, "audio/")
}

func joinedAudio(values []aistudio.Blob) (aistudio.Blob, error) {
	var joined aistudio.Blob
	for _, media := range values {
		if strings.HasPrefix(strings.ToLower(media.MIME), "audio/wav") || strings.HasPrefix(strings.ToLower(media.MIME), "audio/x-wav") {
			var err error
			media, err = wavPCM(media)
			if err != nil {
				return aistudio.Blob{}, err
			}
		}
		if !strings.HasPrefix(media.MIME, "audio/") {
			continue
		}
		if joined.MIME == "" {
			joined.MIME = media.MIME
		}
		if joined.MIME != media.MIME {
			return aistudio.Blob{}, fmt.Errorf("AI Studio returned multiple audio formats")
		}
		joined.Data = append(joined.Data, media.Bytes()...)
	}
	if len(joined.Data) == 0 {
		return aistudio.Blob{}, fmt.Errorf("AI Studio did not return audio")
	}
	return joined, nil
}

func encodeSpeechResponse(media aistudio.Blob, format string) ([]byte, string, error) {
	baseType, _, err := mime.ParseMediaType(media.MIME)
	if err != nil {
		return nil, "", fmt.Errorf("AI Studio returned invalid audio MIME %q", media.MIME)
	}
	switch {
	case format == "wav" && (baseType == "audio/wav" || baseType == "audio/x-wav"):
		return media.Bytes(), "audio/wav", nil
	case format == "mp3" && baseType == "audio/mpeg":
		return media.Bytes(), "audio/mpeg", nil
	case format == "pcm" && baseType != "audio/wav" && baseType != "audio/x-wav" && baseType != "audio/mpeg":
		return media.Bytes(), media.MIME, nil
	}
	audio, err := mediaPCM(media)
	if err != nil {
		return nil, "", err
	}
	switch format {
	case "pcm":
		return audio.Data, fmt.Sprintf("audio/l16;rate=%d;channels=%d", audio.SampleRate, audio.Channels), nil
	case "wav":
		return pcmWAV(audio.Data, audio.SampleRate, audio.Channels), "audio/wav", nil
	}
	data, _, err := encodeAudio(audio, audioOutput{Format: format})
	return data, audioContentTypes[format], err
}

// pcmWAV 为 16 位小端 PCM 数据封装标准 44 字节 RIFF WAVE 头（音频格式 1、位深 16）
func pcmWAV(pcm []byte, sampleRate int, channels int) []byte {
	buffer := bytes.NewBuffer(make([]byte, 0, 44+len(pcm)))
	buffer.WriteString("RIFF")
	_ = binary.Write(buffer, binary.LittleEndian, uint32(36+len(pcm)))
	buffer.WriteString("WAVEfmt ")
	_ = binary.Write(buffer, binary.LittleEndian, uint32(16))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(1))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(channels))
	_ = binary.Write(buffer, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buffer, binary.LittleEndian, uint32(sampleRate*channels*2))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(channels*2))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(16))
	buffer.WriteString("data")
	_ = binary.Write(buffer, binary.LittleEndian, uint32(len(pcm)))
	buffer.Write(pcm)
	return buffer.Bytes()
}

// wavPCM 提取 RIFF WAVE 的 PCM16 数据并保留采样率与声道
func wavPCM(media aistudio.Blob) (aistudio.Blob, error) {
	data := media.Bytes()
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return aistudio.Blob{}, fmt.Errorf("AI Studio returned invalid WAV audio")
	}
	end := uint64(binary.LittleEndian.Uint32(data[4:8])) + 8
	if end > uint64(len(data)) || end < 12 {
		return aistudio.Blob{}, fmt.Errorf("AI Studio returned truncated WAV audio")
	}
	var pcm []byte
	var rate uint32
	var channels uint16
	for offset := uint64(12); offset+8 <= end; {
		kind := string(data[offset : offset+4])
		size := uint64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		start := offset + 8
		if size > end-start {
			return aistudio.Blob{}, fmt.Errorf("AI Studio returned a truncated WAV chunk")
		}
		chunk := data[start : start+size]
		switch kind {
		case "fmt ":
			if len(chunk) < 16 || binary.LittleEndian.Uint16(chunk[:2]) != 1 || binary.LittleEndian.Uint16(chunk[14:16]) != 16 {
				return aistudio.Blob{}, fmt.Errorf("AI Studio WAV audio must use PCM16")
			}
			channels = binary.LittleEndian.Uint16(chunk[2:4])
			rate = binary.LittleEndian.Uint32(chunk[4:8])
		case "data":
			pcm = append(pcm, chunk...)
		}
		offset = start + size + size%2
	}
	if rate == 0 || channels == 0 || len(pcm) == 0 || len(pcm)%(int(channels)*2) != 0 {
		return aistudio.Blob{}, fmt.Errorf("AI Studio WAV audio is missing valid PCM data or format")
	}
	return aistudio.Blob{MIME: fmt.Sprintf("audio/l16;rate=%d;channels=%d", rate, channels), Data: pcm}, nil
}
