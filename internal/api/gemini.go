package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

func (s *server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	models = s.searchModels(models)
	page, next, err := geminiPage(r.URL.Query(), models, 50, 1000)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	data := make([]map[string]any, 0, len(page))
	for _, model := range page {
		data = append(data, geminiModelObject(model))
	}
	response := map[string]any{"models": data}
	if next != "" {
		response["nextPageToken"] = next
	}
	writeJSON(w, http.StatusOK, officialOrder("gemini", response))
}

// geminiPage 按 pageSize 与 pageToken 分页切片，返回当前页与下一页起始偏移令牌
// pageSize 为 0 时取 defaultSize、上限为 maxSize
func geminiPage[T any](query url.Values, items []T, defaultSize int, maxSize int) ([]T, string, error) {
	size, offset := defaultSize, 0
	if value := firstQueryValue(query, "pageSize", "page_size"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return nil, "", fmt.Errorf("invalid pageSize %q", value)
		}
		if parsed > 0 {
			size = min(parsed, maxSize)
		}
	}
	if token := firstQueryValue(query, "pageToken", "page_token"); token != "" {
		parsed, err := strconv.Atoi(token)
		if err != nil || parsed < 0 || parsed > len(items) {
			return nil, "", fmt.Errorf("invalid pageToken %q", token)
		}
		offset = parsed
	}
	end := min(offset+size, len(items))
	if end < len(items) {
		return items[offset:end], strconv.Itoa(end), nil
	}
	return items[offset:end], "", nil
}

func (s *server) handleGeminiModel(w http.ResponseWriter, r *http.Request) {
	modelID := r.PathValue("model")
	if _, operation, ok := strings.Cut(modelID, "/operations/"); ok {
		r.SetPathValue("operation", operation)
		s.handleGeminiVideoOperation(w, r)
		return
	}
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	if model, ok := LookupPublicModel(s.searchModels(models), modelID); ok {
		writeJSON(w, http.StatusOK, officialOrder("gemini", geminiModelObject(model)))
		return
	}
	writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("model %q is unavailable", modelID))
}

// geminiServedMethods 是本服务以 Gemini API 形式提供的模型方法
var geminiServedMethods = []string{"generateContent", "countTokens", "createCachedContent", "embedContent", "batchEmbedContents", "predict", "predictLongRunning", "createDecision", "bidiGenerateContent"}

func geminiModelObject(model aistudio.Model) map[string]any {
	methods := make([]string, 0, len(model.Methods))
	for _, method := range model.Methods {
		if slices.Contains(geminiServedMethods, method) {
			methods = append(methods, method)
		}
	}
	item := map[string]any{
		"name":                       "models/" + model.ID,
		"baseModelId":                model.ID,
		"displayName":                model.Name,
		"description":                model.Description,
		"supportedGenerationMethods": methods,
		"inputTokenLimit":            model.InputTokenLimit,
		"outputTokenLimit":           model.OutputTokenLimit,
	}
	if model.Version != "" {
		item["version"] = model.Version
	}
	if model.Stage != "" {
		item["modelStage"] = model.Stage
	}
	if model.Temperature != nil {
		item["temperature"] = *model.Temperature
	}
	if model.MaxTemperature != nil {
		item["maxTemperature"] = *model.MaxTemperature
	}
	if model.TopP != nil {
		item["topP"] = *model.TopP
	}
	if model.TopK != nil {
		item["topK"] = *model.TopK
	}
	if model.Capabilities["thinking"] {
		item["thinking"] = true
	}
	if len(model.ThinkingLevels) > 0 {
		item["thinkingLevels"] = model.ThinkingLevels
		item["defaultThinkingLevel"] = model.DefaultThinkingLevel
	}
	if len(model.Capabilities) > 0 {
		item["capabilities"] = model.Capabilities
	}
	if len(model.CapabilityOptions) > 0 {
		item["capabilityOptions"] = model.CapabilityOptions
	}
	if len(model.AccessModes) > 0 {
		item["accessModes"] = model.AccessModes
	}
	if len(model.Channels) > 0 {
		item["channels"] = model.Channels
	}
	if model.Paid {
		item["paid"] = true
	}
	return item
}

func (s *server) handleGeminiAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	separator := strings.LastIndex(action, ":")
	if separator < 1 {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "expected models/{model}:{method}")
		return
	}
	model := strings.TrimPrefix(action[:separator], "models/")
	method := action[separator+1:]
	switch method {
	case "predictLongRunning":
		s.handleGeminiVideoCreate(w, r, model)
		return
	case "predict":
		s.handleGeminiPredict(w, r, model)
		return
	case "embedContent", "batchEmbedContents":
		s.handleGeminiEmbed(w, r, model, method == "batchEmbedContents")
		return
	}
	var request geminiRequest
	if err := decodeGeminiJSON(r, &request); err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	if method == "countTokens" && request.GenerateContentRequest != nil {
		request = *request.GenerateContentRequest
	}
	imageFormat, err := request.GenerationConfig.imageFormat()
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	generateRequest, err := request.toGenerateRequestWithImage(newID("resp"), model, imageFormat)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	request.Contents, request.SystemInstruction = nil, nil
	cache, ok := s.applyGeminiCache(w, request.CachedContent, &generateRequest)
	if !ok {
		return
	}
	if err := resolveGeminiFileNames(r.Context(), s.service, generateRequest.Contents); err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	switch method {
	case "countTokens", "generateContent", "streamGenerateContent":
	default:
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unknown method: "+method)
		return
	}
	if err := inlineRemoteMedia(r.Context(), generateRequest.Contents); err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		}
		return
	}
	if method == "countTokens" {
		s.handleGeminiCountTokens(w, r, generateRequest, cache)
		return
	}
	audio, err := request.GenerationConfig.audioFormat()
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	s.handleGeminiGenerate(w, r, generateRequest, method == "streamGenerateContent", request.GenerationConfig.candidates(), geminiOutputOptions{
		cache: cache, audio: audio, image: imageFormat, delivery: request.GenerationConfig.delivery(),
	})
}

// decodeGeminiJSON 读取请求体并按 proto3 JSON 规则规范化字段名后解码到 target
// target 为 *geminiRequest 且请求体不小于 128 KiB 时，先经 jsonscan 摘出大 Base64 载荷再反序列化
func decodeGeminiJSON(r *http.Request, target any) error {
	body, err := readRequestBody(r, 8<<20)
	if err != nil {
		return err
	}
	if req, ok := target.(*geminiRequest); ok && len(body) >= 128<<10 {
		if stripped, blobs, extracted := jsonscan.ExtractLargeBase64Field(body, "data", lazyBlobThreshold+1, largeBase64MarkerPrefix); extracted {
			if normalized, normErr := geminiCamelKeys(stripped); normErr == nil {
				var local geminiRequest
				if jsonscan.Unmarshal(normalized, &local) == nil {
					if restoreGeminiBlobs(&local, blobs) {
						*req = local
						return nil
					}
				}
			}
		}
	}
	if geminiKeysCamel(body) && jsonscan.Unmarshal(body, target) == nil {
		return nil
	}
	body, err = geminiCamelKeys(body)
	if err == nil {
		err = json.Unmarshal(body, target)
	}
	return err
}

const largeBase64MarkerPrefix = `"__aisb64_`

// restoreGeminiBlobs 将占位符还原到 InlineData.Data 并标记 preValidated（含 FunctionResponse.Parts）
// 存在未匹配占位符时返回 false，由调用方回退到常规 JSON 解码
func restoreGeminiBlobs(req *geminiRequest, blobs [][]byte) bool {
	if req == nil {
		return true
	}
	used := 0
	var restoreParts func(parts []geminiPart) bool
	restoreParts = func(parts []geminiPart) bool {
		for pi := range parts {
			if inline := parts[pi].InlineData; inline != nil && bytes.HasPrefix(inline.Data, []byte(largeBase64MarkerPrefix)) && bytes.HasSuffix(inline.Data, []byte(`__"`)) {
				idxBytes := inline.Data[len(largeBase64MarkerPrefix) : len(inline.Data)-3]
				idx, err := strconv.Atoi(string(idxBytes))
				if err != nil || idx < 0 || idx >= len(blobs) {
					return false
				}
				inline.Data = blobs[idx]
				inline.preValidated = true
				used++
			}
			if resp := parts[pi].FunctionResponse; resp != nil && len(resp.Parts) > 0 {
				if !restoreParts(resp.Parts) {
					return false
				}
			}
		}
		return true
	}
	var restoreRequest func(r *geminiRequest) bool
	restoreRequest = func(r *geminiRequest) bool {
		if r == nil {
			return true
		}
		for ci := range r.Contents {
			if !restoreParts(r.Contents[ci].Parts) {
				return false
			}
		}
		if r.SystemInstruction != nil && !restoreParts(r.SystemInstruction.Parts) {
			return false
		}
		if r.GenerateContentRequest != nil && !restoreRequest(r.GenerateContentRequest) {
			return false
		}
		return true
	}
	return restoreRequest(req) && used == len(blobs)
}

// geminiFilesAPIURI 返回 URI 是否指向 Gemini Files API 的文件资源
func geminiFilesAPIURI(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && strings.EqualFold(parsed.Hostname(), "generativelanguage.googleapis.com") && strings.Contains(parsed.Path, "/files/")
}

// geminiOpaqueFields 为取值是自由 JSON 的字段，其中的键名属于用户数据
var geminiOpaqueFields = map[string]bool{
	"args": true, "response": true, "parameters": true, "parametersJsonSchema": true,
	"responseSchema": true, "responseJsonSchema": true, "partMetadata": true, "schema": true, "labels": true, "headers": true,
}

// geminiCamelKeys 按 proto3 JSON 规则把各层消息字段名转为 lowerCamelCase，同层两种写法并存时保留驼峰字段，自由 JSON 字段的取值原样保留
func geminiCamelKeys(raw []byte) ([]byte, error) {
	value := bytes.TrimSpace(raw)
	if len(value) == 0 || value[0] != '{' && value[0] != '[' {
		return raw, nil
	}
	if geminiKeysCamel(value) && json.Valid(value) {
		return raw, nil
	}
	decoder := jsontext.NewDecoder(bytes.NewBuffer(value), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	output, err := writeGeminiCamelKeys(make([]byte, 0, len(value)), decoder, false)
	if _, end := decoder.ReadToken(); err != nil || end != io.EOF {
		return nil, cmp.Or(geminiSyntaxError(value), err)
	}
	return output, nil
}

// geminiSyntaxError 按根值的成员名与各成员值逐个读取 value，返回其中的语法错误或根值之后的多余内容，都没有时返回 nil
func geminiSyntaxError(value []byte) error {
	decoder := jsontext.NewDecoder(bytes.NewBuffer(value), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	open, err := decoder.ReadToken()
	closing := jsontext.Kind(']')
	if open.Kind() == '{' {
		closing = '}'
	}
	for err == nil && decoder.PeekKind() != closing {
		if open.Kind() == '{' {
			_, err = decoder.ReadToken()
		}
		if err == nil {
			_, err = decoder.ReadValue()
		}
	}
	if err == nil {
		_, err = decoder.ReadToken()
	}
	if err == nil {
		if _, end := decoder.ReadToken(); end != io.EOF {
			err = cmp.Or(end, errors.New("unexpected data after top-level value"))
		}
	}
	return err
}

// writeGeminiCamelKeys 从 decoder 读取下一个 JSON 值并追加到 output，opaque 为真或非容器值按原字节写出
// 对象与数组内各层消息键名转为 lowerCamelCase，同层同时存在驼峰与下划线写法时丢弃改名后的字段
func writeGeminiCamelKeys(output []byte, decoder *jsontext.Decoder, opaque bool) ([]byte, error) {
	kind := decoder.PeekKind()
	if opaque || kind != '{' && kind != '[' {
		value, err := decoder.ReadValue()
		return append(output, value...), err
	}
	if _, err := decoder.ReadToken(); err != nil {
		return output, err
	}
	if kind == '[' {
		output = append(output, '[')
		for index := 0; decoder.PeekKind() != ']'; index++ {
			if index > 0 {
				output = append(output, ',')
			}
			var err error
			if output, err = writeGeminiCamelKeys(output, decoder, false); err != nil {
				return output, err
			}
		}
		_, err := decoder.ReadToken()
		return append(output, ']'), err
	}
	// member 是已写出的字段：name 为转换后的字段名，renamed 表示原名不同，start 与 end 为它在 output 中连同前导逗号的位置
	type member struct {
		name       string
		renamed    bool
		start, end int
	}
	var buffer [8]member
	members := buffer[:0]
	open := len(output)
	output = append(output, '{')
	for decoder.PeekKind() != '}' {
		token, err := decoder.ReadToken()
		if err != nil {
			return output, err
		}
		key := token.String()
		name := geminiJSONName(key)
		start := len(output)
		if len(members) > 0 {
			output = append(output, ',')
		}
		if output, err = jsontext.AppendQuote(output, name); err != nil {
			return output, err
		}
		if output, err = writeGeminiCamelKeys(append(output, ':'), decoder, geminiOpaqueFields[name]); err != nil {
			return output, err
		}
		members = append(members, member{name: name, renamed: name != key, start: start, end: len(output)})
	}
	if _, err := decoder.ReadToken(); err != nil {
		return output, err
	}
	for index := len(members) - 1; index >= 0; index-- {
		if field := members[index]; field.renamed && slices.ContainsFunc(members, func(other member) bool { return !other.renamed && other.name == field.name }) {
			output = slices.Delete(output, field.start, field.end)
		}
	}
	if len(output) > open+1 && output[open+1] == ',' {
		output = slices.Delete(output, open+1, open+2)
	}
	return append(output, '}'), nil
}

// geminiKeysCamel 判断各层消息字段名是否都已是 lowerCamelCase，不看自由 JSON 字段的取值
// 名字带转义时按不是处理；raw 不是合法 JSON 时结果没有意义
func geminiKeysCamel(raw []byte) bool {
	// opaque 是自由 JSON 取值内尚未闭合的括号数，pending 表示接下来是自由 JSON 字段的取值
	opaque, pending := 0, false
	for pos := 0; pos < len(raw); pos++ {
		switch raw[pos] {
		case '{', '[':
			if pending || opaque > 0 {
				opaque, pending = opaque+1, false
			}
		case '}', ']':
			opaque, pending = max(opaque-1, 0), false
		case ',':
			pending = false
		case '"':
			end, ok := jsonscan.StringEnd(raw, pos+1)
			if !ok {
				return false
			}
			name := raw[pos+1 : end]
			pos = end
			if pending || opaque > 0 {
				continue
			}
			for end++; end < len(raw) && raw[end] <= ' '; end++ {
			}
			if end == len(raw) || raw[end] != ':' {
				continue
			}
			if bytes.ContainsAny(name, `_\`) {
				return false
			}
			pending = geminiOpaqueFields[string(name)]
		}
	}
	return true
}

// geminiJSONName 返回 proto 字段名对应的 JSON 名
func geminiJSONName(name string) string {
	if !strings.Contains(name, "_") {
		return name
	}
	var builder strings.Builder
	upper := false
	for _, char := range name {
		if char == '_' {
			upper = true
			continue
		}
		if upper {
			char, upper = unicode.ToUpper(char), false
		}
		builder.WriteRune(char)
	}
	return builder.String()
}

// geminiSystemParts 把系统指令中的 part 分为指令文本与移到首个 user 轮开头的媒体，函数调用与结果转录为文本
func geminiSystemParts(parts []aistudio.Part) ([]string, []aistudio.Part, error) {
	var texts []string
	var media []aistudio.Part
	for _, part := range parts {
		switch {
		case part.FunctionCall != nil || part.FunctionResult != nil:
			transcript, err := aistudio.ToolPartTranscript(part)
			if err != nil {
				return nil, nil, err
			}
			texts = append(texts, transcript)
		case part.Text != "":
			texts = append(texts, part.Text)
		case part.InlineData != nil || part.File != nil || part.ExternalMedia != nil:
			media = append(media, part)
		}
	}
	return texts, media, nil
}
