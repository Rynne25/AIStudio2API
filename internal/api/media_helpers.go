package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"unsafe"
)

// jsonSlice 在反序列化时直接切片引用输入 JSON 缓冲，调用方不得修改底层字节
type jsonSlice []byte

func (slice *jsonSlice) UnmarshalJSON(data []byte) error {
	*slice = data
	return nil
}

func (slice jsonSlice) hasValue() bool {
	trimmed := bytes.TrimSpace(slice)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// hasString 判断字段是否含非空字符串；非字符串值也返回 true，留给后续解码报类型错误
func (slice jsonSlice) hasString() bool {
	trimmed := bytes.TrimSpace(slice)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`))
}

// stringBytes 返回 JSON 字符串的内容字节，不含反斜杠转义时零拷贝切片返回，null 返回 nil
func (slice jsonSlice) stringBytes() ([]byte, error) {
	trimmed := bytes.TrimSpace(slice)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' && bytes.IndexByte(trimmed[1:len(trimmed)-1], '\\') < 0 {
		return trimmed[1 : len(trimmed)-1], nil
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return nil, err
	}
	return []byte(value), nil
}

// decodeBase64Bytes 解码标准/URL Base64（支持有/无填充与 Data URL 前缀），标准 4 字节对齐输入优先走 base64simd
func decodeBase64Bytes(raw []byte) ([]byte, error) {
	raw = bytes.TrimSpace(raw)
	if bytes.HasPrefix(raw, []byte("data:")) {
		if idx := bytes.IndexByte(raw, ','); idx != -1 {
			raw = raw[idx+1:]
		}
	}
	if len(raw) == 0 {
		return []byte{}, nil
	}
	isURL := false
	if index := bytes.IndexAny(raw, "+/-_"); index >= 0 && (raw[index] == '-' || raw[index] == '_') {
		isURL = true
	}
	if !isURL && len(raw)&3 == 0 {
		dst := make([]byte, base64simd.DecodedLen(len(raw)))
		if n, err := base64simd.Decode(dst, raw); err == nil {
			return dst[:n], nil
		}
	}
	encoding := base64.StdEncoding
	if isURL {
		encoding = base64.URLEncoding
	}
	if !bytes.HasSuffix(raw, []byte("=")) {
		encoding = encoding.WithPadding(base64.NoPadding)
	}
	dst := make([]byte, encoding.DecodedLen(len(raw)))
	n, err := encoding.Decode(dst, raw)
	if err != nil {
		return nil, err
	}
	return dst[:n], nil
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if len(s) == 0 {
		return []byte{}, nil
	}
	return decodeBase64Bytes(unsafe.Slice(unsafe.StringData(s), len(s)))
}

// lazyBlobThreshold 是启用惰性 Base64 解码的最小 Base64 字节数（64 KiB，约 48 KiB 原始数据）
const lazyBlobThreshold = 64 * 1024

// decodePreValidatedBlob 封装已通过 base64simd.Validate 校验的标准 Base64 负载
// 仅解码前 684 字节（513 字节原文）识别 MIME；无需本地转码时延迟解码，否则全量解码并转码
func decodePreValidatedBlob(mime, displayName string, raw []byte) (*aistudio.Blob, error) {
	headB64Len := min(len(raw)&^3, 684)
	var head [516]byte
	n, _ := base64simd.Decode(head[:], raw[:headB64Len])
	sample := head[:n]
	resolved := attachmentMIME(mime, displayName, sample)
	if !needsImageTranscode(resolved, sample) {
		return aistudio.NewLazyBlob(resolved, raw), nil
	}
	dst := make([]byte, base64simd.DecodedLen(len(raw)))
	dn, _ := base64simd.Decode(dst, raw)
	mimeType, normalized := normalizeImagePayload(resolved, dst[:dn])
	if len(normalized) == dn && mimeType == resolved {
		return aistudio.NewBlobWithBase64(mimeType, normalized, raw), nil
	}
	return aistudio.NewBlob(mimeType, normalized), nil
}

// decodeInlineBlob 解析内联 Base64 或 Data URL 附件并规范化图片负载
// 超过 lazyBlobThreshold 且通过标准 Base64 校验时走延迟解码快路径，需本地转码的图片仍全量解码
func decodeInlineBlob(mime, displayName string, raw []byte) (*aistudio.Blob, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		if idx := bytes.IndexByte(trimmed, ','); idx != -1 {
			trimmed = trimmed[idx+1:]
		}
	}
	if len(trimmed) > lazyBlobThreshold && base64simd.Validate(trimmed) {
		return decodePreValidatedBlob(mime, displayName, trimmed)
	}
	data, err := decodeBase64Bytes(trimmed)
	if err != nil {
		return nil, err
	}
	resolved := attachmentMIME(mime, displayName, data)
	mimeType, normalized := normalizeImagePayload(resolved, data)
	if len(normalized) == len(data) && mimeType == resolved && len(trimmed) > 0 && base64simd.Validate(trimmed) {
		return aistudio.NewBlobWithBase64(mimeType, normalized, trimmed), nil
	}
	return aistudio.NewBlob(mimeType, normalized), nil
}

// normalizeImagePayload 规范化上游 GenerateContent 不直接接受的图片负载
// GIF 首帧按逻辑画布原尺寸画在白底上转为质量 92 的 JPEG（与官网一致），其余不接受格式转为 PNG 或提取内嵌 JPEG 预览
func normalizeImagePayload(mimeType string, data []byte) (string, []byte) {
	lowerMIME := canonicalImageMIME(mimeType)
	if lowerMIME == "image/gif" || (len(data) >= 3 && string(data[:3]) == "GIF") {
		if frame, config, ok := decodeGIFFrame(data); ok {
			if encoded, err := gifJPEG(frame, config); err == nil {
				return "image/jpeg", encoded
			}
		}
	}
	if convertedMIME, converted, ok := transcodeExtraImage(lowerMIME, data); ok {
		return convertedMIME, converted
	}
	return lowerMIME, data
}

// gifJPEG 将首帧按逻辑画布原尺寸画在白底上，编码为质量 92 的 JPEG
func gifJPEG(frame *image.Paletted, config image.Config) ([]byte, error) {
	canvas := image.NewRGBA(image.Rect(0, 0, config.Width, config.Height))
	draw.Draw(canvas, canvas.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 92}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeGIFFrame 解码 GIF 的首帧与逻辑画布配置，画布尺寸超出 maxDecodedImagePixels 上限时返回 false
func decodeGIFFrame(data []byte) (*image.Paletted, image.Config, bool) {
	config, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validImageDimensions(config.Width, config.Height) {
		return nil, image.Config{}, false
	}
	img, err := gif.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, image.Config{}, false
	}
	return img.(*image.Paletted), config, true
}
