package api

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec"
	jpegdecode "github.com/Mag1cFall/AIStudio2API/internal/imagecodec/jpeg"
	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec/libwebp"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"log/slog"
	"math"
	"strconv"
	"strings"
)

// openAIImageAspectRatios 为模型目录未列出宽高比时的候选宽高比
var openAIImageAspectRatios = []string{"1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9"}

// imageBackground 校验图片背景取值并转为小写的 auto、opaque 或 transparent，接受 Gemini 的 BACKGROUND_ 前缀，空值原样返回
func imageBackground(value string) (string, error) {
	switch value = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "background_"); value {
	case "", "auto", "opaque", "transparent":
		return value, nil
	}
	return "", fmt.Errorf("background must be auto, opaque or transparent")
}

// openAIImageBackground 返回响应中的 background：上游以 PNG 返回的图片带透明通道，输出编码保留它时为 transparent，其余为 opaque
func openAIImageBackground(upstreamMIME, outputMIME string) string {
	if strings.HasPrefix(upstreamMIME, "image/png") && outputMIME != "image/jpeg" {
		return "transparent"
	}
	return "opaque"
}

// openAIImageConfig 将 OpenAI 图片参数映射为上游 ImageConfig
// 支持自定义像素尺寸的模型在 size 位于 [256, 4096] 且为 64 倍数、且未被 quality 提高分辨率时直传 WxH
// output_format 为 svg 时开启 svg_layering，为 gif 且未指定 size 与 quality 时默认分辨率 1K
func openAIImageConfig(size string, quality string, background string, outputFormat string, model aistudio.Model) (*aistudio.ImageConfig, error) {
	config := &aistudio.ImageConfig{}
	target, err := openAIImageSize(size)
	if err != nil {
		return nil, err
	}
	if config.Background, err = imageBackground(background); err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(outputFormat)) {
	case "svg":
		config.Task = "svg_layering"
	case "png":
		config.OutputMIME = "image/png"
	case "jpeg", "jpg":
		if config.Background != "transparent" {
			config.OutputMIME = "image/jpeg"
		}
	}
	options := model.CapabilityOptions
	resolutions := options["image_output_resolutions"]
	var requested string
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "", "auto":
	case "low", "standard":
		requested = "1K"
	case "medium", "hd":
		requested = "2K"
	case "high", "xhigh", "max":
		requested = "4K"
	default:
		return nil, fmt.Errorf("quality must be auto, low, medium, high, xhigh, max, standard or hd")
	}
	if requested == "" && target == (image.Point{}) && strings.EqualFold(strings.TrimSpace(outputFormat), "gif") {
		requested = "1K"
	}
	if requested != "" && len(resolutions) > 0 {
		pixels, _ := imageResolutionPixels(requested)
		requested = aistudio.NearestOption(pixels, resolutions, imageResolutionPixels)
	}
	customSize := target != (image.Point{}) &&
		(model.Capabilities["capability_code_102"] || model.Capabilities["capability_code_103"]) &&
		target.X >= 256 && target.Y >= 256 && target.X <= 4096 && target.Y <= 4096 &&
		target.X%64 == 0 && target.Y%64 == 0
	if target != (image.Point{}) {
		requestedPixels, _ := imageResolutionPixels(requested)
		if customSize && requestedPixels <= math.Sqrt(float64(target.X)*float64(target.Y)) {
			config.ImageSize = fmt.Sprintf("%dx%d", target.X, target.Y)
		} else {
			ratios := options["image_aspect_ratios"]
			if len(ratios) == 0 {
				ratios = openAIImageAspectRatios
			}
			config.AspectRatio = aistudio.NearestOption(math.Log(float64(target.X))-math.Log(float64(target.Y)), ratios, aistudio.AspectRatioLog)
			config.ImageSize = imageResolutionCovering(math.Sqrt(float64(target.X)*float64(target.Y)), resolutions)
		}
	}
	if requested != "" && !strings.Contains(config.ImageSize, "x") {
		current, _ := imageResolutionPixels(config.ImageSize)
		if pixels, _ := imageResolutionPixels(requested); pixels > current {
			config.ImageSize = requested
		}
	}
	if *config == (aistudio.ImageConfig{}) {
		return nil, nil
	}
	return config, nil
}

// openAIImageSize 解析 OpenAI size 的 WIDTHxHEIGHT，auto 或省略时为零
func openAIImageSize(size string) (image.Point, error) {
	size = strings.ToLower(strings.TrimSpace(size))
	if size == "" || size == "auto" {
		return image.Point{}, nil
	}
	widthText, heightText, ok := strings.Cut(size, "x")
	width, widthErr := strconv.Atoi(widthText)
	height, heightErr := strconv.Atoi(heightText)
	if !ok || widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return image.Point{}, fmt.Errorf("size must be auto or WIDTHxHEIGHT")
	}
	return image.Pt(width, height), nil
}

// imageResolutionCovering 返回分辨率选项中边长不小于 edge 的最小一档，edge 超过全部选项时返回最大一档，没有选项时为空
func imageResolutionCovering(edge float64, resolutions []string) string {
	covering, coveringPixels := "", math.Inf(1)
	largest, largestPixels := "", 0.0
	for _, option := range resolutions {
		pixels, ok := imageResolutionPixels(option)
		switch {
		case !ok:
		case pixels >= edge && pixels < coveringPixels:
			covering, coveringPixels = option, pixels
		case pixels > largestPixels:
			largest, largestPixels = option, pixels
		}
	}
	return cmp.Or(covering, largest)
}

// openAIImageQuality 计算响应的 quality：请求的 low/medium/high/xhigh/max 原样返回
// 其余情况按配置分辨率（未指定或为 WxH 时按输出总像素 >8M/>2M 分档）映射为 high、medium 或 low
func openAIImageQuality(quality string, config *aistudio.ImageConfig, size image.Point) string {
	switch quality = strings.ToLower(strings.TrimSpace(quality)); quality {
	case "low", "medium", "high", "xhigh", "max":
		return quality
	}
	resolution := ""
	if config != nil {
		resolution = config.ImageSize
	}
	if pixels := size.X * size.Y; resolution == "" || strings.EqualFold(resolution, "auto") || strings.Contains(resolution, "x") {
		switch {
		case pixels > 8<<20:
			resolution = "4K"
		case pixels > 2<<20:
			resolution = "2K"
		}
	}
	switch resolution {
	case "4K", "8K":
		return "high"
	case "2K":
		return "medium"
	}
	return "low"
}

// openAIImageEncoding 解析 output_format 为 MIME、output_compression 为 JPEG/WebP 质量（默认 PNG、100）
func openAIImageEncoding(format string, compression *int) (string, int, error) {
	quality := 100
	if compression != nil {
		if *compression < 0 || *compression > 100 {
			return "", 0, fmt.Errorf("output_compression must be between 0 and 100")
		}
		quality = *compression
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "png":
		return "image/png", quality, nil
	case "jpeg", "jpg":
		return "image/jpeg", quality, nil
	case "webp":
		return "image/webp", quality, nil
	case "gif":
		return "image/gif", quality, nil
	case "svg":
		return "image/svg+xml", quality, nil
	}
	return "", 0, fmt.Errorf("output_format must be png, jpeg, webp, gif or svg")
}

// openAIGIFOptions 校验并返回 GIF 帧数（2-16，默认 9）与帧间隔（单位 10 ms）
// frame_duration_ms 默认 200 ms，按 10 ms 四舍五入并限制在 [1, 65535]
func openAIGIFOptions(format string, frameCount, frameDurationMs *int) (int, int, error) {
	if frameCount != nil && (*frameCount < 2 || *frameCount > 16) {
		return 0, 0, fmt.Errorf("frame_count must be between 2 and 16")
	}
	if frameDurationMs != nil && *frameDurationMs <= 0 {
		return 0, 0, fmt.Errorf("frame_duration_ms must be positive")
	}
	if format != "image/gif" {
		return 0, 0, nil
	}
	count := 9
	if frameCount != nil {
		count = *frameCount
	}
	durationMs := 200
	if frameDurationMs != nil {
		durationMs = *frameDurationMs
	}
	delayCS := min(max((durationMs+5)/10, 1), 65535)
	return count, delayCS, nil
}

func gifAnimationInstruction(count int) string {
	return fmt.Sprintf("Generate a %d-frame looping animation as %d separate images in this single response (one image per frame, identical framing, background, and size).", count, count)
}

func recordShortGIFFrames(ctx context.Context, requested, returned int) {
	detail := fmt.Sprintf("请求 %d 帧，上游返回 %d 帧", requested, returned)
	slog.Warn(detail, "requested", requested, "returned", returned)
	if ctx != nil {
		SetAccessLogTrailingError(ctx, errors.New(detail))
	}
}

// encodeAnimatedGIF 把单次响应中的一帧或多帧图片统一尺寸并合成为 GIF89a（多帧循环），带透明像素时保留透明索引
func encodeAnimatedGIF(frames []aistudio.Blob, size image.Point, delayCS int) (aistudio.Blob, image.Point, error) {
	decoded := make([]image.Image, 0, len(frames))
	var canvas image.Point
	transparent := false
	for _, frame := range frames {
		img, err := decodeImage(frame.Bytes())
		if err != nil {
			return aistudio.Blob{}, image.Point{}, fmt.Errorf("decode %s frame: %w", frame.MIME, err)
		}
		if canvas == (image.Point{}) {
			bounds := img.Bounds().Size()
			if size != (image.Point{}) && bounds.X >= size.X && bounds.Y >= size.Y {
				canvas = size
			} else {
				canvas = bounds
			}
		}
		if img.Bounds().Size() != canvas {
			img = coverImage(img, canvas)
		}
		if !transparent {
			transparent = imageHasTransparency(img)
		}
		decoded = append(decoded, img)
	}
	pal := color.Palette(palette.Plan9)
	disposal := byte(gif.DisposalNone)
	if transparent {
		pal = make(color.Palette, 256)
		copy(pal[:255], palette.Plan9[:255])
		pal[255] = color.RGBA{}
		disposal = gif.DisposalBackground
	}
	rect := image.Rect(0, 0, canvas.X, canvas.Y)
	anim := gif.GIF{
		Image:     make([]*image.Paletted, len(decoded)),
		Delay:     make([]int, len(decoded)),
		Disposal:  make([]byte, len(decoded)),
		LoopCount: 0,
		Config:    image.Config{ColorModel: pal, Width: canvas.X, Height: canvas.Y},
	}
	for i, img := range decoded {
		p := image.NewPaletted(rect, pal)
		if transparent {
			opaquePal := pal[:255]
			draw.FloydSteinberg.Draw(p, rect, img, img.Bounds().Min)
			bounds := img.Bounds()
			for y := 0; y < canvas.Y; y++ {
				for x := 0; x < canvas.X; x++ {
					_, _, _, a := img.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
					if a < 0x8000 {
						p.SetColorIndex(x, y, 255)
					} else if p.ColorIndexAt(x, y) == 255 {
						p.SetColorIndex(x, y, uint8(opaquePal.Index(img.At(bounds.Min.X+x, bounds.Min.Y+y))))
					}
				}
			}
		} else {
			draw.FloydSteinberg.Draw(p, rect, img, img.Bounds().Min)
		}
		anim.Image[i] = p
		if len(decoded) > 1 {
			anim.Delay[i] = delayCS
			anim.Disposal[i] = disposal
		}
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &anim); err != nil {
		return aistudio.Blob{}, image.Point{}, fmt.Errorf("encode animated gif: %w", err)
	}
	return aistudio.Blob{MIME: "image/gif", Data: buf.Bytes()}, canvas, nil
}

func imageHasTransparency(img image.Image) bool {
	if opaque, ok := img.(interface{ Opaque() bool }); ok {
		return !opaque.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a < 0xffff {
				return true
			}
		}
	}
	return false
}

func openAIImageFormatName(mimeType string) string {
	if strings.EqualFold(mimeType, "image/svg+xml") {
		return "svg"
	}
	return strings.TrimPrefix(mimeType, "image/")
}

// openAIImageUsage 合计上游用量为 OpenAI 图片用量，输入与输出的图片与文本 token 取上游按模态细分的 IMAGE 与 TEXT 计数
func openAIImageUsage(usages ...*aistudio.Usage) map[string]any {
	var input, output, total, inputText, inputImages, outputText, outputImages int64
	for _, usage := range usages {
		if usage == nil {
			continue
		}
		input += usage.InputTokens
		output += usage.OutputTokens
		total += usage.TotalTokens
		if usage.Details != nil {
			inputText += modalityTokens(usage.Details.PromptTokensDetails, "TEXT")
			inputImages += modalityTokens(usage.Details.PromptTokensDetails, "IMAGE")
			outputText += modalityTokens(usage.Details.CandidatesTokensDetails, "TEXT")
			outputImages += modalityTokens(usage.Details.CandidatesTokensDetails, "IMAGE")
		}
	}
	return map[string]any{
		"input_tokens":          input,
		"input_tokens_details":  map[string]any{"image_tokens": inputImages, "text_tokens": inputText},
		"output_tokens":         output,
		"output_tokens_details": map[string]any{"image_tokens": outputImages, "text_tokens": outputText},
		"total_tokens":          total,
	}
}

// imageConfig 只读图片头，返回宽高与颜色模型
func imageConfig(raw []byte) (image.Config, error) {
	if libwebp.IsWebP(raw) {
		return libwebp.DecodeConfigBytes(raw)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(raw))
	return config, err
}

// fitImage 把图片居中裁切缩放为 size 并编码为 mimeType，返回实际尺寸；size 为零或图片任一边小于 size 时保持原尺寸，不放大
func fitImage(media aistudio.Blob, size image.Point, mimeType string, compression int) (aistudio.Blob, image.Point, error) {
	raw := media.Bytes()
	config, err := imageConfig(raw)
	if err != nil {
		return media, image.Point{}, fmt.Errorf("decode %s output: %w", media.MIME, err)
	}
	bounds := image.Pt(config.Width, config.Height)
	resize := size != (image.Point{}) && bounds != size && bounds.X >= size.X && bounds.Y >= size.Y
	if !resize && media.MIME == mimeType && (mimeType == "image/png" || compression == 100) {
		return media, bounds, nil
	}
	decoded, err := decodeImage(raw)
	if err != nil {
		return media, image.Point{}, fmt.Errorf("decode %s output: %w", media.MIME, err)
	}
	if resize {
		decoded = coverImage(decoded, size)
	}
	encoded, err := encodeImage(decoded, mimeType, compression)
	if err != nil {
		return media, image.Point{}, fmt.Errorf("convert %s output to %s: %w", media.MIME, mimeType, err)
	}
	return aistudio.Blob{MIME: mimeType, Data: encoded}, decoded.Bounds().Size(), nil
}

// decodeImage 以 imagecodec/jpeg 解码 JPEG、libwebp 解码 WebP，其余格式经 image.Decode 解码
func decodeImage(data []byte) (image.Image, error) {
	if bytes.HasPrefix(data, []byte("\xff\xd8")) {
		return jpegdecode.Decode(data)
	}
	if libwebp.IsWebP(data) {
		return libwebp.DecodeBytes(data)
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	return decoded, err
}

// coverImage 从图片中央取与 size 同宽高比的最大区域，缩放为 size
func coverImage(source image.Image, size image.Point) image.Image {
	crop := source.Bounds()
	if crop.Dx()*size.Y > crop.Dy()*size.X {
		width := crop.Dy() * size.X / size.Y
		crop.Min.X += (crop.Dx() - width) / 2
		crop.Max.X = crop.Min.X + width
	} else {
		height := crop.Dx() * size.Y / size.X
		crop.Min.Y += (crop.Dy() - height) / 2
		crop.Max.Y = crop.Min.Y + height
	}
	return imagecodec.Scale(source, crop, size)
}

// encodeImage 将图片编码为 PNG、JPEG 或 WebP；quality 用于 JPEG/WebP，YCbCr 转 PNG 前先转为 RGBA
func encodeImage(img image.Image, mimeType string, quality int) ([]byte, error) {
	var encoded bytes.Buffer
	var err error
	switch mimeType {
	case "image/jpeg":
		err = jpeg.Encode(&encoded, img, &jpeg.Options{Quality: quality})
	case "image/webp":
		err = libwebp.Encode(&encoded, img, quality)
	default:
		if ycbcr, ok := img.(*image.YCbCr); ok {
			img = imagecodec.YCbCrToRGBA(ycbcr)
		}
		err = imagecodec.EncodePNG(&encoded, img)
	}
	return encoded.Bytes(), err
}

// imageResolutionPixels 返回 512、1K 等图片分辨率的长边像素
func imageResolutionPixels(value string) (float64, bool) {
	value = strings.ToUpper(strings.TrimSpace(value))
	scale := 1
	if strings.HasSuffix(value, "K") {
		scale = 1024
	}
	number, err := strconv.Atoi(strings.TrimSuffix(value, "K"))
	if err != nil || number <= 0 {
		return 0, false
	}
	return float64(number * scale), true
}
