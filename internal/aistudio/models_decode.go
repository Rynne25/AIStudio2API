package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
)

// modelStages 是 ListModels field 23 的模型阶段码对应的 Gemini API ModelStage 枚举名
func decodeCapabilityOptions(row []json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) (map[string][]string, error) {
	options := make(map[string][]string)
	aliases, err := decodeAliases(rawAt(row, 56), path+"[56]", evidence)
	if err != nil {
		return nil, err
	}
	appendOption(options, "aliases", aliases)
	voices, err := decodeFirstStrings(rawAt(row, 66), path+"[66]", evidence, intern)
	if err != nil {
		return nil, err
	}
	liveVoices, err := decodeFirstStrings(rawAt(row, 65), path+"[65]", evidence, intern)
	if err != nil {
		return nil, err
	}
	appendOption(options, "voices", concatSlices(voices, liveVoices))
	languages, err := decodeFirstStrings(rawAt(row, 67), path+"[67]", evidence, intern)
	if err != nil {
		return nil, err
	}
	transcribeLanguages, err := decodeFirstStrings(rawAt(row, 68), path+"[68]", evidence, intern)
	if err != nil {
		return nil, err
	}
	appendOption(options, "languages", concatSlices(languages, transcribeLanguages))
	imageRatios, err := decodeMappedCodes(rawAt(row, 75), path+"[75]", evidence, aspectRatios)
	if err != nil {
		return nil, err
	}
	appendOption(options, "image_aspect_ratios", imageRatios)
	imageSizes, err := decodeMappedCodes(rawAt(row, 76), path+"[76]", evidence, imageResolutions)
	if err != nil {
		return nil, err
	}
	appendOption(options, "image_output_resolutions", imageSizes)
	videoRaw := rawAt(row, 70)
	if !isJSONNull(videoRaw) {
		video, err := rawArray(videoRaw, path+"[70]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		ratios, err := decodeMappedCodes(rawAt(video, 4), path+"[70][4]", evidence, aspectRatios)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_aspect_ratios", ratios)
		durations, err := decodeMappedCodes(rawAt(video, 5), path+"[70][5]", evidence, videoDurations)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_durations_seconds", durations)
		resolutions, err := decodeMappedCodes(rawAt(video, 9), path+"[70][9]", evidence, videoResolutions)
		if err != nil {
			return nil, err
		}
		selectable, err := decodeMappedCodes(rawAt(video, 7), path+"[70][7]", evidence, map[int64]string{3: "resolution"})
		if err != nil {
			return nil, err
		}
		if len(resolutions) == 0 && len(selectable) > 0 {
			// 视频能力含编号 3 而未列出分辨率时，官网提供 720p、1080p、4k
			resolutions = []string{"720p", "1080p", "4k"}
		}
		appendOption(options, "video_output_resolutions", resolutions)
		inputs, err := decodeMappedCodes(rawAt(video, 7), path+"[70][7]", evidence, videoInputs)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_inputs", inputs)
		// field 70[10] 为时长滑块的下限、上限、步长与默认值，记为 名称=秒数
		durationRange, err := decodeMappedCodes(rawAt(video, 10), path+"[70][10]", evidence, nil)
		if err != nil {
			return nil, err
		}
		for index, name := range []string{"min", "max", "step", "default"} {
			if index < len(durationRange) {
				durationRange[index] = name + "=" + durationRange[index]
			}
		}
		appendOption(options, "video_duration_range", durationRange)
		frameRates, err := decodeMappedCodes(rawAt(video, 11), path+"[70][11]", evidence, videoFrameRates)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_frame_rates", frameRates)
	}
	tasks, err := decodeMappedCodes(rawAt(row, 84), path+"[84]", evidence, videoTasks)
	if err != nil {
		return nil, err
	}
	appendOption(options, "video_tasks", tasks)
	if len(options) == 0 {
		return nil, nil
	}
	return options, nil
}

// defaultMediaProcessing 按官网取视频的默认处理方式：默认开启的能力码含 107 为 AUTO，含 69 为 AGENTIC，两种都支持而都不默认开启时为 STATIC，其余模型不发送
func defaultMediaProcessing(capabilities map[string]bool) string {
	auto, agentic := capabilities["capability_code_107"], capabilities["agentic_video"]
	switch {
	case auto && capabilities["default_capability_code_107"]:
		return "AUTO"
	case agentic && capabilities["default_capability_code_69"]:
		return "AGENTIC"
	case auto && agentic:
		return "STATIC"
	}
	return ""
}

// decodeGenerationDefaults 从 ListModels 行提取生成默认值：6 maxOutput、8..10 temp/topP/topK、
// 70[9] 默认视频分辨率、71[5..6] 默认与可选思考档位、90 默认图片分辨率
func decodeGenerationDefaults(row []json.RawMessage, path string, evidence json.RawMessage, capabilities map[string]bool, routing InteractionRouting) (GenerationDefaults, error) {
	defaults := GenerationDefaults{
		Thinking: capabilities["thinking"], ThinkingBudget: capabilities["thinking_budget"],
		ThinkingLevel: capabilities["thinking_level"], DefaultThinkingLevel: 2,
		ImageRoute: capabilities["image_route"], OutputResolution: capabilities["output_resolution"], ImageBackground: capabilities["capability_code_102"],
		PartMediaResolution: capabilities["capability_code_108"], AutoMediaProcessing: capabilities["capability_code_107"],
		AgenticVideo: capabilities["agentic_video"], DefaultMediaProcessing: defaultMediaProcessing(capabilities),
		EnhancedCivicAnswers: capabilities["capability_code_18"], MaxOutputTokensSupported: capabilities["capability_code_64"],
		InteractionStream: routing.IsStream(), InteractionTask: routing.IsTask(),
		InteractionAgent: routing.IsAgent(), InteractionModel: routing.IsModel(),
		VideoOutput: capabilities["secondary_capability_code_14"] && capabilities["chat_model"],
	}
	maxOutput, err := optionalIntField(row, 6, path, evidence)
	if err != nil {
		return GenerationDefaults{}, err
	}
	defaults.MaxOutputTokens = maxOutput
	imageSize, err := optionalIntField(row, 90, path, evidence)
	if err != nil {
		return GenerationDefaults{}, err
	}
	defaults.DefaultImageSize = imageResolutions[imageSize]
	if raw := rawAt(row, 8); !isJSONNull(raw) {
		value, err := rawFloat64(raw, path+"[8]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		defaults.Temperature = &value
	}
	if raw := rawAt(row, 9); !isJSONNull(raw) {
		value, err := rawFloat64(raw, path+"[9]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		defaults.TopP = &value
	}
	if raw := rawAt(row, 10); !isJSONNull(raw) {
		value, err := rawInt64(raw, path+"[10]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		converted := int(value)
		defaults.TopK = &converted
	}
	if video := rawAt(row, 70); !isJSONNull(video) {
		items, err := rawArray(video, path+"[70]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		resolutions, err := decodeMappedCodes(rawAt(items, 9), path+"[70][9]", evidence, videoResolutions)
		if err != nil {
			return GenerationDefaults{}, err
		}
		if len(resolutions) > 0 {
			defaults.VideoResolution = resolutions[0]
		}
	}
	if raw := rawAt(row, 71); !isJSONNull(raw) {
		thinking, err := rawArray(raw, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		level, err := optionalIntField(thinking, 5, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, err
		}
		if level > 0 {
			defaults.DefaultThinkingLevel = level
		}
		levels, err := intSliceField(thinking, 6, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, err
		}
		defaults.ThinkingLevels = levels
	}
	return defaults, nil
}

// loadModels 以账户会话页面最近一次载入时的 ListModels 响应载入账户目录
func (c *Client) loadModels(ctx context.Context, accountID string) (modelCatalog, error) {
	if _, _, err := c.loadPageCatalog(ctx, accountID, false); err != nil {
		return modelCatalog{}, err
	}
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return c.catalogs[accountID], nil
}

// setModelCatalog 采用账户目录缓存恢复的 ListModels 目录
func (c *Client) setModelCatalog(accountID string, catalog modelCatalog) {
	c.catalogMu.Lock()
	c.catalogs[accountID] = catalog
	c.catalogMu.Unlock()
}

// accountModels 返回账户当前目录中的模型
func (c *Client) accountModels(accountID string) []Model {
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return cloneModels(c.catalogs[accountID].models)
}

// modelCatalogSource 返回账户最近一次 ListModels 的响应 JSON
func (c *Client) modelCatalogSource(accountID string) json.RawMessage {
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return c.catalogs[accountID].source
}

// clearModelCatalogSource 清除已落盘账户目录的原始 ListModels 响应字节，避免闲置常驻内存
func (c *Client) clearModelCatalogSource(accountID string) {
	c.catalogMu.Lock()
	if catalog, ok := c.catalogs[accountID]; ok && len(catalog.source) > 0 {
		catalog.source = nil
		c.catalogs[accountID] = catalog
	}
	c.catalogMu.Unlock()
}

// modelCatalogDefaultModel 返回账户最近一次页面载入下发的默认对话模型短名（不含 models/ 前缀）
func (c *Client) modelCatalogDefaultModel(accountID string) string {
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return c.catalogs[accountID].defaultModel
}

func (c *Client) modelEntry(ctx context.Context, accountID string, modelID string) (modelEntry, error) {
	normalized := strings.TrimPrefix(modelID, "models/")
	c.catalogMu.RLock()
	catalog, found := c.catalogs[accountID]
	entry, exists := catalog.lookup(normalized)
	c.catalogMu.RUnlock()
	if found && exists {
		return entry, nil
	}
	catalog, err := c.loadModels(ctx, accountID)
	if err != nil {
		return modelEntry{}, err
	}
	entry, exists = catalog.lookup(normalized)
	if !exists {
		return modelEntry{}, fmt.Errorf("%w: %s", ErrModelNotFound, normalized)
	}
	return entry, nil
}

func (catalog modelCatalog) lookup(modelID string) (modelEntry, bool) {
	if entry, exists := catalog.entries[modelID]; exists {
		return entry, true
	}
	for _, model := range catalog.models {
		if modelMatchesID(model, modelID) {
			return catalog.entries[model.ID], true
		}
	}
	return modelEntry{}, false
}

func requiredStringField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (string, error) {
	value, err := optionalStringField(row, index, path, evidence)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", &ProtocolEvidenceError{Method: "ListModels", Path: fmt.Sprintf("%s[%d]", path, index), Detail: "必需字符串为空", Raw: evidence}
	}
	return value, nil
}

// optionalField 用 read 解码 row 中下标为 index 的字段，字段缺失或为 null 时返回零值，path 为 row 的路径
func optionalField[T any](row []json.RawMessage, index int, path string, evidence json.RawMessage, read func(json.RawMessage, string, json.RawMessage) (T, error)) (T, error) {
	raw := rawAt(row, index)
	if isJSONNull(raw) {
		var zero T
		return zero, nil
	}
	return read(raw, path+"["+strconv.Itoa(index)+"]", evidence)
}

func optionalStringField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (string, error) {
	value, err := optionalField(row, index, path, evidence, rawString)
	return value, withMethod(err, "ListModels")
}

func optionalIntField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (int64, error) {
	value, err := optionalField(row, index, path, evidence, rawInt64)
	return value, withMethod(err, "ListModels")
}

// sliceField 用 read 逐项解码 row 中下标为 index 的数组字段，字段缺失或为 null 时返回 nil
func sliceField[T any](row []json.RawMessage, index int, path string, evidence json.RawMessage, read func(json.RawMessage, string, json.RawMessage) (T, error)) ([]T, error) {
	items, err := optionalField(row, index, path, evidence, rawArray)
	if err != nil || items == nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]T, 0, len(items))
	for itemIndex, item := range items {
		value, err := read(item, fmt.Sprintf("%s[%d][%d]", path, index, itemIndex), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		values = append(values, value)
	}
	return values, nil
}

func stringSliceField(row []json.RawMessage, index int, path string, evidence json.RawMessage) ([]string, error) {
	return sliceField(row, index, path, evidence, rawString)
}

func intSliceField(row []json.RawMessage, index int, path string, evidence json.RawMessage) ([]int64, error) {
	return sliceField(row, index, path, evidence, rawInt64)
}

func decodeAliases(raw json.RawMessage, path string, evidence json.RawMessage) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	if len(items) > 0 && len(items[0]) > 0 && items[0][0] == '"' {
		name, err := rawString(items[0], path+"[0]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		return []string{strings.TrimPrefix(name, "models/")}, nil
	}
	aliases := make([]string, 0, len(items))
	for index, item := range items {
		pair, err := rawArray(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if len(pair) == 0 {
			continue
		}
		name, err := rawString(pair[0], fmt.Sprintf("%s[%d][0]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		aliases = append(aliases, strings.TrimPrefix(name, "models/"))
	}
	return aliases, nil
}

// decodeVoiceDetails 读取 field 67（TTS）或 field 66（Live）的音色介绍：名称、试听地址、音高、描述列表、语言、口音、性别、特质与用途
func decodeVoiceDetails(raw json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) ([]VoiceDetail, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if intern != nil {
		if cached, ok := intern.voices[string(raw)]; ok {
			return cached, nil
		}
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	voices := make([]VoiceDetail, 0, len(items))
	for index, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		row, err := rawArray(item, itemPath, evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		text := func(field int) (string, error) {
			value := rawAt(row, field)
			if isJSONNull(value) {
				return "", nil
			}
			result, err := rawString(value, fmt.Sprintf("%s[%d]", itemPath, field), evidence)
			return intern.str(result), withMethod(err, "ListModels")
		}
		var voice VoiceDetail
		if voice.Name, err = text(0); err != nil {
			return nil, err
		}
		if voice.SampleURL, err = text(1); err != nil {
			return nil, err
		}
		if voice.Pitch, err = text(2); err != nil {
			return nil, err
		}
		if voice.Name == "" {
			continue
		}
		if descriptions := rawAt(row, 3); !isJSONNull(descriptions) {
			list, err := rawArray(descriptions, itemPath+"[3]", evidence)
			if err != nil {
				return nil, withMethod(err, "ListModels")
			}
			voice.Descriptions = make([]string, 0, len(list))
			for position, entry := range list {
				description, err := rawString(entry, fmt.Sprintf("%s[3][%d]", itemPath, position), evidence)
				if err != nil {
					return nil, withMethod(err, "ListModels")
				}
				voice.Descriptions = append(voice.Descriptions, intern.str(description))
			}
		}
		if voice.Locale, err = text(4); err != nil {
			return nil, err
		}
		if voice.Accent, err = text(5); err != nil {
			return nil, err
		}
		if voice.Gender, err = text(6); err != nil {
			return nil, err
		}
		if voice.Trait, err = text(7); err != nil {
			return nil, err
		}
		if voice.UseCase, err = text(8); err != nil {
			return nil, err
		}
		voices = append(voices, voice)
	}
	if intern != nil {
		intern.voices[string(raw)] = voices
	}
	return voices, nil
}

// decodeDefaultVoice 返回 Live 或 TTS 模型的默认音色（ListModels field 89）
// Live 取第一项（缺失时对话模型取 Live 音色首项，翻译模型返回空），TTS 取第二项（缺失返回空）
func decodeDefaultVoice(raw json.RawMessage, path string, evidence json.RawMessage, liveVoices []VoiceDetail, translation, speech bool) (string, error) {
	if len(liveVoices) == 0 && !speech {
		return "", nil
	}
	if !isJSONNull(raw) {
		defaults, err := rawArray(raw, path, evidence)
		if err != nil {
			return "", withMethod(err, "ListModels")
		}
		index := 0
		if len(liveVoices) == 0 {
			index = 1
		}
		if name := rawAt(defaults, index); !isJSONNull(name) {
			value, err := rawString(name, fmt.Sprintf("%s[%d]", path, index), evidence)
			return value, withMethod(err, "ListModels")
		}
	}
	if len(liveVoices) == 0 || translation {
		return "", nil
	}
	return liveVoices[0].Name, nil
}

// decodeLanguages 解析 ListModels field 68 的 [语言代码, 显示名] 列表
func decodeLanguages(raw json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) ([]Language, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if intern != nil {
		if cached, ok := intern.languages[string(raw)]; ok {
			return cached, nil
		}
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	languages := make([]Language, 0, len(items))
	for index, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		row, err := rawArray(item, itemPath, evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		var language Language
		if value := rawAt(row, 0); !isJSONNull(value) {
			if language.Code, err = rawString(value, itemPath+"[0]", evidence); err != nil {
				return nil, withMethod(err, "ListModels")
			}
			language.Code = intern.str(language.Code)
		}
		if value := rawAt(row, 1); !isJSONNull(value) {
			if language.Name, err = rawString(value, itemPath+"[1]", evidence); err != nil {
				return nil, withMethod(err, "ListModels")
			}
			language.Name = intern.str(language.Name)
		}
		if language.Code != "" {
			languages = append(languages, language)
		}
	}
	if intern != nil {
		intern.languages[string(raw)] = languages
	}
	return languages, nil
}

func decodeFirstStrings(raw json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if intern != nil {
		if cached, ok := intern.names[string(raw)]; ok {
			return cached, nil
		}
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]string, 0, len(items))
	for index, item := range items {
		row, err := rawArray(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if len(row) == 0 || isJSONNull(row[0]) {
			continue
		}
		value, err := rawString(row[0], fmt.Sprintf("%s[%d][0]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		values = append(values, intern.str(value))
	}
	if intern != nil {
		intern.names[string(raw)] = values
	}
	return values, nil
}

// decodeMappedCodes 把枚举数组按 mapping 换成名称，mapping 为 nil 时保留数值
func decodeMappedCodes(raw json.RawMessage, path string, evidence json.RawMessage, mapping map[int64]string) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]string, 0, len(items))
	for index, item := range items {
		code, err := rawInt64(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if mapping == nil {
			values = append(values, strconv.FormatInt(code, 10))
		} else if value, exists := mapping[code]; exists {
			values = append(values, value)
		}
	}
	return values, nil
}

func appendOption(options map[string][]string, key string, values []string) {
	if len(values) > 0 {
		options[key] = values
	}
}

// cloneModel 返回与 model 不共享方法、能力与选项切片和映射的副本
func cloneModel(model Model) Model {
	result := model
	result.Methods = append([]string{}, model.Methods...)
	result.AccessModes = append([]int64(nil), model.AccessModes...)
	result.ThinkingLevels = append([]string(nil), model.ThinkingLevels...)
	result.ToolCompatibility = append([][2]string(nil), model.ToolCompatibility...)
	result.Capabilities = maps.Clone(model.Capabilities)
	if model.CapabilityOptions != nil {
		result.CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
		for key, value := range model.CapabilityOptions {
			result.CapabilityOptions[key] = append([]string(nil), value...)
		}
	}
	return result
}

func cloneModels(models []Model) []Model {
	result := make([]Model, len(models))
	for index, model := range models {
		result[index] = cloneModel(model)
	}
	return result
}

func withMethod(err error, method string) error {
	if evidence, ok := err.(*ProtocolEvidenceError); ok {
		copy := *evidence
		copy.Method = method
		return &copy
	}
	return err
}
