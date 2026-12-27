package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"image"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type openAIImageRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	Quality        string `json:"quality"`
	Background     string `json:"background"`
	Complexity     string `json:"complexity"`
	ResponseFormat string `json:"response_format"`
	Stream         bool   `json:"stream"`
	// OutputFormat 与 OutputCompression 是输出图片的编码与 JPEG、WebP 压缩级别
	OutputFormat      string `json:"output_format"`
	OutputCompression *int   `json:"output_compression"`
	// FrameCount 与 FrameDurationMs 是 GIF 动图的帧数（2-16，默认 9）与每帧时长（毫秒，默认 200）
	FrameCount      *int `json:"frame_count"`
	FrameDurationMs *int `json:"frame_duration_ms"`
	// SafetyIdentifier 与 User 是调用方的终端用户标识，响应回传其中非空的一个
	SafetyIdentifier string `json:"safety_identifier"`
	User             string `json:"user"`
}

type openAISpeechRequest struct {
	Model          string          `json:"model"`
	Input          string          `json:"input"`
	Voice          json.RawMessage `json:"voice"`
	ResponseFormat string          `json:"response_format"`
	Speed          float64         `json:"speed"`
	Instructions   string          `json:"instructions"`
	// StreamFormat 为 sse 时以 speech.audio.delta 与 speech.audio.done 事件输出，省略或为 audio 时返回音频文件
	StreamFormat string `json:"stream_format"`
}

func (s *server) handleOpenAIImages(w http.ResponseWriter, r *http.Request) {
	var request openAIImageRequest
	if err := decodeJSON(r, &request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.writeOpenAIImages(w, r, request, nil, "image_generation")
}

// writeOpenAIImages 按 n 生成图片并写入 OpenAI 图像响应，inputs 作为前置参考图与说明拼入提示词
// 流式模式下每张结果图发送一条 <event>.completed 事件
func (s *server) writeOpenAIImages(w http.ResponseWriter, r *http.Request, request openAIImageRequest, inputs []aistudio.Part, event string) {
	if strings.TrimSpace(request.Prompt) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "prompt is required")
		return
	}
	if request.N == 0 {
		request.N = 1
	}
	if request.N < 1 || request.N > maxImageCount {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("n must be between 1 and %d", maxImageCount))
		return
	}
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	if request.Model == "" {
		request.Model = defaultCatalogModel(models, func(model aistudio.Model) bool {
			return model.Capabilities["image_route"] && slices.Contains(model.Methods, "generateContent")
		})
	}
	if request.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	if !request.Stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	search := s.prepareSearch(aistudio.GenerateRequest{Model: request.Model})
	model, _ := LookupPublicModel(models, search.Model)
	imageConfig, err := openAIImageConfig(request.Size, request.Quality, request.Background, request.OutputFormat, model)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	target, _ := openAIImageSize(request.Size)
	format, compression, err := openAIImageEncoding(request.OutputFormat, request.OutputCompression)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	gifFrames, gifDelayCS, err := openAIGIFOptions(format, request.FrameCount, request.FrameDurationMs)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	promptText := request.Prompt
	if format == "image/gif" {
		promptText += "\n\n" + gifAnimationInstruction(gifFrames)
	}
	var stream *streamKeepalive
	if request.Stream {
		stream = keepStreamAlive(w, sseHeartbeat)
		defer stream.stop()
	}
	// streamed 在流式响应头已由心跳写出时以 SSE 错误事件写出 err 并返回 true
	streamed := func(err error) bool {
		if stream == nil || !stream.stop() {
			return false
		}
		writeOpenAISSEError(stream, err)
		return true
	}
	created := time.Now().Unix()
	// convert 把一次生成的图片转换为响应项，返回最后一张图片的尺寸与背景
	convert := func(result generationResult) (items []map[string]any, size image.Point, background string, err error) {
		appendImage := func(media aistudio.Blob, itemSize image.Point, itemBackground string) {
			size, background = itemSize, itemBackground
			item := map[string]any{}
			if request.Stream {
				item["type"] = event + ".completed"
				item["b64_json"] = aistudio.Base64JSON(&media)
				item["created_at"] = created
				item["output_format"] = openAIImageFormatName(format)
				item["size"], item["quality"], item["background"] = fmt.Sprintf("%dx%d", size.X, size.Y), openAIImageQuality(request.Quality, imageConfig, size), background
				item["usage"] = openAIImageUsage(result.usage)
				if identifier := cmp.Or(request.SafetyIdentifier, request.User); identifier != "" {
					item["safety_identifier"] = identifier
				}
			} else if request.ResponseFormat == "url" {
				encoded := string(media.RawBase64())
				if encoded == "" {
					encoded = base64simd.EncodeToString(media.Bytes())
				}
				item["url"] = "data:" + media.MIME + ";base64," + encoded
			} else {
				item["b64_json"] = aistudio.Base64JSON(&media)
			}
			if result.text.Len() > 0 {
				item["revised_prompt"] = result.text.String()
			}
			items = append(items, item)
		}
		if format == "image/gif" {
			var frames []aistudio.Blob
			for _, media := range result.media {
				if strings.HasPrefix(media.MIME, "image/") {
					frames = append(frames, media)
				}
			}
			if len(frames) > 0 {
				if len(frames) < gifFrames {
					recordShortGIFFrames(r.Context(), gifFrames, len(frames))
				}
				anim, itemSize, err := encodeAnimatedGIF(frames, target, gifDelayCS)
				if err != nil {
					return nil, size, background, err
				}
				appendImage(anim, itemSize, openAIImageBackground(frames[0].MIME, format))
			}
		} else {
			hasSVG := format == "image/svg+xml" && slices.ContainsFunc(result.media, func(item aistudio.Blob) bool {
				return strings.EqualFold(item.MIME, "image/svg+xml")
			})
			for _, media := range result.media {
				if !strings.HasPrefix(media.MIME, "image/") {
					continue
				}
				isSVG := strings.EqualFold(media.MIME, "image/svg+xml")
				if hasSVG && !isSVG {
					continue
				}
				bg := openAIImageBackground(media.MIME, format)
				var itemSize image.Point
				if isSVG {
					itemSize = svgDimensions(media.Bytes())
					if itemSize == (image.Point{}) {
						itemSize = target
					}
				} else {
					media, itemSize, err = fitImage(media, target, format, compression)
					if err != nil {
						return nil, size, background, err
					}
				}
				appendImage(media, itemSize, bg)
			}
		}
		if len(items) == 0 {
			message := "AI Studio did not return an image"
			if reason := result.finishReason; reason != "" && reason != "stop" {
				message += ": finish reason " + reason
			}
			return nil, size, background, errors.New(message)
		}
		return items, size, background, nil
	}
	// mu 保护 outputs、convertErr 与流式输出，并使图片逐张转换，同时只有一张解码后的图片在内存中
	var mu sync.Mutex
	var convertErr error
	type imageOutput struct {
		items      []map[string]any
		size       image.Point
		background string
	}
	outputs := make([]imageOutput, request.N)
	results, err := s.generateImages(r.Context(), aistudio.GenerateRequest{
		Unary: true,
		Model: search.Model,
		Tools: search.Tools,
		Contents: []aistudio.Content{{
			Role: aistudio.RoleUser, Parts: append(inputs, aistudio.Part{Text: promptText}),
		}},
		Config: aistudio.GenerationConfig{
			ResponseModalities: []aistudio.ResponseModality{aistudio.ResponseModalityImage, aistudio.ResponseModalityText},
			ReasoningEffort:    request.Complexity,
			ImageConfig:        imageConfig,
		},
	}, request.N, request.Stream, func(index int, result generationResult) error {
		mu.Lock()
		defer mu.Unlock()
		items, size, background, err := convert(result)
		if err != nil {
			convertErr = cmp.Or(convertErr, err)
			return err
		}
		if stream == nil {
			outputs[index] = imageOutput{items: items, size: size, background: background}
			return nil
		}
		if err := stream.open(); err != nil {
			return err
		}
		for _, item := range items {
			if err := writeSSE(stream, item["type"].(string), officialOrder("openai", item)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		switch {
		case !shouldWriteRequestError(r, err) || streamed(err):
		case err == convertErr:
			writeOpenAIFailure(w, http.StatusBadGateway, "upstream_error", err)
		default:
			writeOpenAIRequestError(w, err)
		}
		return
	}
	if request.Stream {
		return
	}
	data := make([]map[string]any, 0, len(outputs))
	usages := make([]*aistudio.Usage, 0, len(results))
	for index, output := range outputs {
		data = append(data, output.items...)
		usages = append(usages, results[index].usage)
	}
	last := outputs[len(outputs)-1]
	body := map[string]any{
		"created": created, "data": data, "background": last.background, "output_format": openAIImageFormatName(format),
		"quality": openAIImageQuality(request.Quality, imageConfig, last.size), "size": fmt.Sprintf("%dx%d", last.size.X, last.size.Y), "usage": openAIImageUsage(usages...),
	}
	if identifier := cmp.Or(request.SafetyIdentifier, request.User); identifier != "" {
		body["safety_identifier"] = identifier
	}
	writeJSON(w, http.StatusOK, officialOrder("openai", body))
}

// maxImageCount 是 OpenAI Images n 的上限
const maxImageCount = 10

// generateImages 按 count 并发生成图片并按序返回结果，每次生成结束时在各自的协程中调用 finish
// 任一生成或 finish 失败时返回首个错误；partial 为 true 时已发往上游的其余生成照常完成并调用 finish，否则取消其余生成
func (s *server) generateImages(ctx context.Context, request aistudio.GenerateRequest, count int, partial bool, finish func(int, generationResult) error) ([]generationResult, error) {
	request.ID = newID("image")
	images := s.startChatChoices(ctx, request, count, false)
	defer images.cancel()
	images.partial = partial && count > 1
	if err := images.err; err != nil {
		images.settle(ctx)
		return nil, err
	}
	results, err := images.run(func(index int, stream eventStream) (generationResult, error) {
		result, err := collectStreamEvents(images.ctx, stream, nil, false)
		if err == nil {
			err = finish(index, result)
			result.media, result.events = nil, nil
		}
		return result, err
	})
	images.settle(ctx)
	images.record(ctx, results)
	return results, err
}

func defaultCatalogModel(models []aistudio.Model, match func(aistudio.Model) bool) string {
	for _, model := range models {
		if match(model) {
			return model.ID
		}
	}
	return ""
}
