package aistudio

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// modelStages 是 ListModels field 23 的模型阶段码对应的 Gemini API ModelStage 枚举名
type GenerationDefaults struct {
	MaxOutputTokens int64
	// MaxOutputTokensSupported 表示 ListModels 能力码含 64（请求可发送 maxOutputTokens）
	MaxOutputTokensSupported bool
	Temperature              *float64
	TopP                     *float64
	TopK                     *int
	Thinking                 bool
	ThinkingBudget           bool
	ThinkingLevel            bool
	DefaultThinkingLevel     int64
	ThinkingLevels           []int64
	// ImageRoute 表示图像生成模型（官网 GenerateContent 走扩展约束）
	ImageRoute bool
	// OutputResolution 表示支持输出分辨率（官网会带 imageConfig 与扩展槽位）
	OutputResolution bool
	// DefaultImageSize 是官网未改动分辨率时为该模型发送的分辨率（ListModels field 91），目录没有给出时为空
	DefaultImageSize string
	// ImageBackground 表示支持指定图片背景（能力码 102）
	ImageBackground bool
	// PartMediaResolution 表示可按附件设置输入分辨率（能力码 108）
	PartMediaResolution bool
	// AutoMediaProcessing 表示视频处理方式可取 AUTO（能力码 107）
	AutoMediaProcessing bool
	// AgenticVideo 表示视频处理方式可取 AGENTIC（能力码 69）
	AgenticVideo bool
	// DefaultMediaProcessing 是官网未改动视频设置时发送的视频处理方式，官网不发送时为空
	DefaultMediaProcessing string
	// EnhancedCivicAnswers 表示 ListModels 能力码含 18（官网 GenerateContent 在非音频模态下写 config[13]=1）
	EnhancedCivicAnswers bool
	// InteractionStream 表示官网经 CreateInteractionStream 生成的模型
	InteractionStream bool
	// InteractionTask 表示官网经 CreateInteraction 创建后台任务、经 GetInteractionStream 读取结果的模型
	InteractionTask bool
	// InteractionAgent 表示 field 79 kind == 1 的 agent 目标
	InteractionAgent bool
	// InteractionModel 表示 field 79 kind == 2 的模型目标
	InteractionModel bool
	// VideoOutput 表示具备次能力码 14 与 chat_model 的视频输出聊天模型（官网 _.rl）
	VideoOutput bool
	// VideoResolution 为视频输出分辨率选项中的第一项，Interaction 视频输出格式的默认分辨率
	VideoResolution string
	// ContinuedOutputTokens 表示自动续写模型的输出总上限，其他模型为 0
	ContinuedOutputTokens int64
}

type modelEntry struct {
	model    Model
	defaults GenerationDefaults
}

type modelCatalog struct {
	models  []Model
	entries map[string]modelEntry
	// shared 保持弱引用共享核心存活，直到该目录不再被任何账户持有
	shared *sharedCatalog
	// source 是解析出该目录的 ListModels 响应 JSON，仅在落盘到 catalog.json 之前暂存
	source json.RawMessage
	// bundle 是载入该目录的官网页面的前端主程序地址
	bundle string
	// defaultModel 是页面默认模型开关 45863024 的短模型名（不含 models/ 前缀）
	defaultModel string
}

// catalogInterner 在单次 parseModelCatalog 内复用重复字符串、音色列表与语言列表，解析结束后即释放
type catalogInterner struct {
	strs      map[string]string
	voices    map[string][]VoiceDetail
	languages map[string][]Language
	names     map[string][]string
}

func newCatalogInterner() *catalogInterner {
	return &catalogInterner{
		strs:      make(map[string]string, 256),
		voices:    make(map[string][]VoiceDetail, 8),
		languages: make(map[string][]Language, 8),
		names:     make(map[string][]string, 16),
	}
}

func (in *catalogInterner) str(s string) string {
	if s == "" || in == nil {
		return s
	}
	if cached, ok := in.strs[s]; ok {
		return cached
	}
	in.strs[s] = s
	return s
}

func concatSlices[T any](a, b []T) []T {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]T, len(a)+len(b))
	copy(out, a)
	copy(out[len(a):], b)
	return out
}

// ParseModels 解码 ListModels 的数组协议
func ParseModels(source io.Reader) ([]Model, error) {
	catalog, err := parseModelCatalog(source)
	if err != nil {
		return nil, err
	}
	return cloneModels(catalog.models), nil
}

func parseModelCatalog(source io.Reader) (modelCatalog, error) {
	raw, err := io.ReadAll(newSparseJSONReader(source))
	if err != nil {
		return modelCatalog{}, fmt.Errorf("读取 ListModels: %w", err)
	}
	return parseModelCatalogBytes(raw, true)
}

// parseModelCatalogBytes 解析已规范化的 ListModels JSON 字节；keepSource 为真时暂留 source 供落盘
func parseModelCatalogBytes(raw []byte, keepSource bool) (modelCatalog, error) {
	key := sha256.Sum256(raw)
	if shared, ok := lookupSharedModelCatalog(key); ok {
		catalog := modelCatalog{models: shared.models, entries: shared.entries, shared: shared}
		if keepSource {
			catalog.source = raw
		}
		return catalog, nil
	}
	root, err := rawArray(raw, "$", raw)
	if err != nil {
		return modelCatalog{}, withMethod(err, "ListModels")
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return modelCatalog{}, &ProtocolEvidenceError{Method: "ListModels", Path: "$[0]", Detail: "缺少模型列表", Raw: raw}
	}
	rows, err := rawArray(root[0], "$[0]", raw)
	if err != nil {
		return modelCatalog{}, withMethod(err, "ListModels")
	}
	intern := newCatalogInterner()
	shared := &sharedCatalog{
		models:  make([]Model, 0, len(rows)),
		entries: make(map[string]modelEntry, len(rows)),
	}
	for index, rowRaw := range rows {
		entry, err := decodeModelRow(rowRaw, index, intern)
		if err != nil {
			return modelCatalog{}, err
		}
		if _, exists := shared.entries[entry.model.ID]; exists {
			return modelCatalog{}, &ProtocolEvidenceError{Method: "ListModels", Path: fmt.Sprintf("$[0][%d][0]", index), Detail: "模型 ID 重复", Raw: rowRaw}
		}
		shared.models = append(shared.models, entry.model)
		shared.entries[entry.model.ID] = entry
	}
	for _, base := range shared.models {
		if !base.Capabilities["code_assistant"] {
			continue
		}
		entry := assistantModelEntry(shared.entries[base.ID])
		if _, exists := shared.entries[entry.model.ID]; exists {
			continue
		}
		shared.models = append(shared.models, entry.model)
		shared.entries[entry.model.ID] = entry
	}
	shared = storeSharedModelCatalog(key, shared)
	catalog := modelCatalog{models: shared.models, entries: shared.entries, shared: shared}
	if keepSource {
		catalog.source = raw
	}
	return catalog, nil
}

// decodeModelRow 解析 ListModels 单行模型（索引 = field-1），见 docs/protocol.md「ListModels」
// 主要槽位：0 ID、2 version、3 displayName、4 description、5/6 token 上限、7 methods、22 stage、
// 27 maxTemperature、38 details、47 toolCompatibility、64/74/81 能力码、65..68 音色与语言、
// 71 thinking、77 paid、78 interactionConfig、82 accessModes、88 defaultVoice、90 defaultImageSize
func decodeModelRow(raw json.RawMessage, rowIndex int, intern *catalogInterner) (modelEntry, error) {
	path := fmt.Sprintf("$[0][%d]", rowIndex)
	row, err := rawArray(raw, path, raw)
	if err != nil {
		return modelEntry{}, withMethod(err, "ListModels")
	}
	wireName, err := requiredStringField(row, 0, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	displayName, err := requiredStringField(row, 3, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	version, err := optionalStringField(row, 2, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	description, err := optionalStringField(row, 4, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	inputLimit, err := optionalIntField(row, 5, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	outputLimit, err := optionalIntField(row, 6, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	methods, err := stringSliceField(row, 7, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	for i := range methods {
		methods[i] = intern.str(methods[i])
	}
	methods = unionOrdered(nil, methods)
	capabilityCodes, err := intSliceField(row, 64, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	secondaryCodes, err := intSliceField(row, 74, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	capabilities := make(map[string]bool)
	for _, code := range capabilityCodes {
		name, known := capabilityNames[code]
		if known {
			capabilities[name] = true
		}
		capabilities[intern.str("capability_code_"+strconv.FormatInt(code, 10))] = true
	}
	for _, code := range secondaryCodes {
		capabilities[intern.str("secondary_capability_code_"+strconv.FormatInt(code, 10))] = true
	}
	// field 82 是官网新建对话时默认开启的设置与工具的能力码
	defaultCodes, err := intSliceField(row, 81, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	for _, code := range defaultCodes {
		capabilities[intern.str("default_capability_code_"+strconv.FormatInt(code, 10))] = true
	}
	accessModes, err := intSliceField(row, 82, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	paidCode, err := optionalIntField(row, 77, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	stageCode, err := optionalIntField(row, 22, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	options, err := decodeCapabilityOptions(row, path, raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	voices, err := decodeVoiceDetails(rawAt(row, 66), path+"[66]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	liveVoices, err := decodeVoiceDetails(rawAt(row, 65), path+"[65]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	languages, err := decodeLanguages(rawAt(row, 67), path+"[67]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	transcribeLanguages, err := decodeLanguages(rawAt(row, 68), path+"[68]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	languages = concatSlices(languages, transcribeLanguages)
	defaultVoice, err := decodeDefaultVoice(rawAt(row, 88), path+"[88]", raw, liveVoices, capabilities["speech_translation"], capabilities["speech_route"])
	if err != nil {
		return modelEntry{}, err
	}
	defaultVoice = intern.str(defaultVoice)
	id := strings.TrimPrefix(wireName, "models/")
	if id == "" {
		return modelEntry{}, &ProtocolEvidenceError{Method: "ListModels", Path: path + "[0]", Detail: "模型 ID 为空", Raw: raw}
	}
	model := Model{
		ID:                id,
		Name:              displayName,
		Description:       intern.str(description),
		Version:           intern.str(version),
		Stage:             modelStageName(stageCode),
		Methods:           methods,
		InputTokenLimit:   inputLimit,
		OutputTokenLimit:  outputLimit,
		Capabilities:      capabilities,
		CapabilityOptions: options,
		VoiceDetails:      concatSlices(voices, liveVoices),
		DefaultVoice:      defaultVoice,
		Languages:         languages,
		AccessModes:       accessModes,
		Paid:              paidCode == 2,
	}
	routing, agentModel, err := decodeInteractionField79(rawAt(row, 78), path+"[78]", raw)
	if err != nil {
		return modelEntry{}, err
	}
	if routing.IsInteraction() {
		capabilities["interactions_api"] = true
	}
	if routing.IsStream() {
		capabilities["interaction_stream"] = true
	}
	if routing.IsTask() {
		capabilities["interaction_task"] = true
	}
	if routing.IsAgent() {
		capabilities["interaction_agent"] = true
		model.AgentModel = agentModel
	}
	if routing.IsModel() {
		capabilities["interaction_model"] = true
	}
	if LiveInteractionModel(model) && !slices.Contains(model.Methods, "bidiGenerateContent") {
		// 官网 Live 页经 createInteractionBidiStream 提供这类模型，目录不列方法；服务以标准 Live 端点提供
		model.Methods = append(slices.Clip(model.Methods), "bidiGenerateContent")
	}
	defaults, err := decodeGenerationDefaults(row, path, raw, capabilities, routing)
	if err != nil {
		return modelEntry{}, err
	}
	if capabilities["output_continuation"] {
		defaults.ContinuedOutputTokens = inputLimit
	}
	model.Temperature, model.TopP, model.TopK = defaults.Temperature, defaults.TopP, defaults.TopK
	if field := rawAt(row, 27); !isJSONNull(field) {
		value, err := rawFloat64(field, path+"[27]", raw)
		if err != nil {
			return modelEntry{}, withMethod(err, "ListModels")
		}
		model.MaxTemperature = &value
	}
	compatibility, err := decodeToolCompatibility(rawAt(row, 47), path+"[47]", raw)
	if err != nil {
		return modelEntry{}, err
	}
	model.ToolCompatibility = compatibility
	if model.Details, err = decodeModelDetails(rawAt(row, 38), path+"[38]", raw); err != nil {
		return modelEntry{}, err
	}
	if defaults.ThinkingLevel {
		for _, level := range defaults.ThinkingLevels {
			if name, ok := buildThinkingLevels[level]; ok {
				model.ThinkingLevels = append(model.ThinkingLevels, name)
			}
		}
		model.DefaultThinkingLevel = buildThinkingLevels[defaults.DefaultThinkingLevel]
	}
	if defaults.ThinkingBudget {
		if model.ThinkingBudget, err = decodeThinkingBudget(rawAt(row, 71), path+"[71]", raw); err != nil {
			return modelEntry{}, err
		}
	}
	return modelEntry{model: model, defaults: defaults}, nil
}

// decodeThinkingBudget 解析 field 72 的思考预算：field 1 默认值、2 上限、3 下限、4 能否关闭思考
func decodeThinkingBudget(value json.RawMessage, path string, evidence json.RawMessage) (*ThinkingBudget, error) {
	if isJSONNull(value) {
		return nil, nil
	}
	message, err := rawArray(value, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	budget := &ThinkingBudget{}
	for index, target := range []**int64{&budget.Default, &budget.Max, &budget.Min} {
		if field := rawAt(message, index); !isJSONNull(field) {
			number, err := rawInt64(field, fmt.Sprintf("%s[%d]", path, index), evidence)
			if err != nil {
				return nil, withMethod(err, "ListModels")
			}
			*target = &number
		}
	}
	if field := rawAt(message, 3); !isJSONNull(field) {
		flag, err := rawInt64(field, path+"[3]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		disable := flag != 0
		budget.CanDisable = &disable
	}
	return budget, nil
}

// toolNames 是 ListModels field 48 工具兼容对中的工具编号
var toolNames = map[int64]string{
	1: "code_execution", 2: "function_declarations", 3: "structured_output", 5: "google_search",
	6: "url_context", 7: "image_search", 8: "google_maps",
}

// decodeToolCompatibility 解析 field 48 的工具兼容对，未知编号写为 tool_<N>
func decodeToolCompatibility(value json.RawMessage, path string, evidence json.RawMessage) ([][2]string, error) {
	if isJSONNull(value) {
		return nil, nil
	}
	message, err := rawArray(value, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	if isJSONNull(rawAt(message, 0)) {
		return nil, nil
	}
	pairs, err := rawArray(rawAt(message, 0), path+"[0]", evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	name := func(code int64) string {
		if known, ok := toolNames[code]; ok {
			return known
		}
		return "tool_" + strconv.FormatInt(code, 10)
	}
	result := make([][2]string, 0, len(pairs))
	for index, pair := range pairs {
		pairPath := fmt.Sprintf("%s[0][%d]", path, index)
		fields, err := rawArray(pair, pairPath, evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		first, err := optionalIntField(fields, 0, pairPath, evidence)
		if err != nil {
			return nil, err
		}
		second, err := optionalIntField(fields, 1, pairPath, evidence)
		if err != nil {
			return nil, err
		}
		result = append(result, [2]string{name(first), name(second)})
	}
	return result, nil
}
