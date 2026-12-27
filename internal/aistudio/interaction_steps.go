package aistudio

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

func functionCallNames(contents []Content) map[string]string {
	names := make(map[string]string)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil && part.FunctionCall.ID != "" {
				names[part.FunctionCall.ID] = part.FunctionCall.Name
			}
		}
	}
	return names
}

// encodeInteractionSteps 将规范消息编码为 Interaction input steps，并返回参与 WAA 绑定的内容
// field 1 为 user、field 2 为 model，nativeTools 为真时支持 field 4 tool_call 与 field 5 tool_result
func encodeInteractionSteps(contents []Content, nativeTools bool, continued bool, priorCallNames map[string]string) ([]any, []Content, bool, error) {
	return encodeInteractionStepsWithNames(contents, nativeTools, continued, priorCallNames, nil)
}

func encodeInteractionStepsWithNames(contents []Content, nativeTools bool, continued bool, priorCallNames map[string]string, names map[string]string) ([]any, []Content, bool, error) {
	if !nativeTools {
		var err error
		contents, err = transcribeFunctionParts(contents)
		if err != nil {
			return nil, nil, false, fmt.Errorf("Interaction 模型的 %w", err)
		}
	}
	contents, err := attachmentNotes(contents)
	if err != nil {
		return nil, nil, false, err
	}
	wire := make([]any, 0, len(contents))
	binding := make([]Content, 0, len(contents))
	hasModelTurn := false
	var currentRole bool
	var currentParts []any
	var currentHasStep bool
	flushText := func() {
		if !currentHasStep || len(currentParts) == 0 {
			currentHasStep = false
			currentParts = nil
			return
		}
		if currentRole {
			wire = append(wire, []any{nil, []any{currentParts}})
			hasModelTurn = true
		} else {
			wire = append(wire, []any{[]any{currentParts}})
		}
		currentHasStep = false
		currentParts = nil
	}
	appendTextPart := func(model bool, part any) {
		if currentHasStep && currentRole != model {
			flushText()
		}
		currentRole = model
		currentHasStep = true
		currentParts = append(currentParts, part)
	}
	var carried []any
	var carriedBinding []Part
	// callSeq 为不带 ID 的调用生成序号，pendingCalls 与 pendingCodes 是尚未收到结果的函数调用与代码执行
	callSeq := 0
	type pendingCall struct{ id, name string }
	var pendingCalls []pendingCall
	var pendingCodes []string
	for index, content := range contents {
		if content.Role != RoleUser && content.Role != RoleAssistant && content.Role != RoleTool {
			return nil, nil, false, fmt.Errorf("Interaction 模型不接受 %s 消息", content.Role)
		}
		model := content.Role == RoleAssistant
		if nativeTools && content.Role == RoleUser && !slices.ContainsFunc(content.Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			pendingCalls = nil
		}
		bindingParts := make([]Part, 0, len(content.Parts))
		if !model && len(carried) > 0 {
			for _, item := range carried {
				appendTextPart(false, item)
			}
			bindingParts = append(bindingParts, carriedBinding...)
			carried, carriedBinding = nil, nil
		}
		// signature 是本轮函数调用之前待写出的思考签名，signed 表示本轮已写出签名步骤
		signature, signed := "", false
		for _, part := range content.Parts {
			if part.Text == "" && part.ThoughtSignature != "" && part.InlineData == nil && part.File == nil && part.FunctionCall == nil && part.FunctionResult == nil &&
				part.ExecutableCode == nil && part.CodeExecutionResult == nil && part.ToolCall == nil && part.ToolResponse == nil {
				signature = part.ThoughtSignature
				continue
			}
			if part.Thought {
				if part.ThoughtSignature != "" {
					signature = part.ThoughtSignature
				}
				continue
			}
			switch {
			case nativeTools && part.FunctionCall != nil:
				flushText()
				// 函数调用历史前写出思考步骤签名（step field 3 -> field 1），本轮首个调用无签名时写占位签名
				sig := cmp.Or(part.ThoughtSignature, part.FunctionCall.ThoughtSignature, signature)
				signature = ""
				if sig == "" && !signed {
					sig = "skip_thought_signature_validator"
				}
				if sig != "" {
					wire = append(wire, []any{nil, nil, []any{sig}})
					signed = true
				}
				id := part.FunctionCall.ID
				if id == "" {
					callSeq++
					id = fmt.Sprintf("call_%d", callSeq)
				}
				pendingCalls = append(pendingCalls, pendingCall{id: id, name: part.FunctionCall.Name})
				step, err := encodeInteractionFunctionCall(part.FunctionCall, id, names)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				wire = append(wire, step)
				hasModelTurn = true
			case nativeTools && part.FunctionResult != nil:
				// 按 ID、唯一待完成调用、函数名依次匹配待完成调用
				// 无匹配时改写为文本转录，续接上游 interaction 且带函数名时保留为工具结果步骤
				id, name := part.FunctionResult.ID, part.FunctionResult.Name
				match := slices.IndexFunc(pendingCalls, func(call pendingCall) bool {
					return id != "" && call.id == id
				})
				if match < 0 && len(pendingCalls) == 1 && (name == "" || name == pendingCalls[0].name) {
					match = 0
				}
				if match < 0 && name != "" {
					match = slices.IndexFunc(pendingCalls, func(call pendingCall) bool {
						return call.name == name
					})
				}
				if match >= 0 {
					id, name = pendingCalls[match].id, cmp.Or(name, pendingCalls[match].name)
					pendingCalls = slices.Delete(pendingCalls, match, match+1)
				} else if continued {
					name = cmp.Or(name, priorCallNames[id])
				}
				if match < 0 && (!continued || name == "") {
					transcript, err := ToolPartTranscript(part)
					if err != nil {
						return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
					}
					appendTextPart(model, []any{[]any{transcript}})
					bindingParts = append(bindingParts, Part{Text: transcript})
					continue
				}
				flushText()
				if id == "" {
					callSeq++
					id = fmt.Sprintf("call_%d", callSeq)
				}
				step, err := encodeInteractionFunctionResult(part.FunctionResult, id, name, names)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				wire = append(wire, step)
			case nativeTools && part.ExecutableCode != nil:
				flushText()
				id := part.ExecutableCode.ID
				if id == "" {
					callSeq++
					id = fmt.Sprintf("code_%d", callSeq)
				}
				pendingCodes = append(pendingCodes, id)
				wire = append(wire, encodeInteractionExecutableCode(part.ExecutableCode, id))
				hasModelTurn = true
			case nativeTools && part.CodeExecutionResult != nil:
				flushText()
				id := part.CodeExecutionResult.ID
				if match := slices.Index(pendingCodes, id); match >= 0 {
					pendingCodes = slices.Delete(pendingCodes, match, match+1)
				} else if id == "" && len(pendingCodes) > 0 {
					id, pendingCodes = pendingCodes[0], pendingCodes[1:]
				}
				if id == "" {
					callSeq++
					id = fmt.Sprintf("code_%d", callSeq)
				}
				wire = append(wire, encodeInteractionCodeResult(part.CodeExecutionResult, id))
			case nativeTools && part.ToolCall != nil && part.ToolCall.Type == "GOOGLE_SEARCH_WEB":
				flushText()
				wire = append(wire, encodeInteractionServerToolCall(part.ToolCall))
				hasModelTurn = true
			case nativeTools && part.ToolResponse != nil && part.ToolResponse.Type == "GOOGLE_SEARCH_WEB":
				flushText()
				wire = append(wire, encodeInteractionServerToolResponse(part.ToolResponse))
			case part.ExecutableCode != nil || part.CodeExecutionResult != nil || part.ToolCall != nil || part.ToolResponse != nil:
				// 其余服务端工具步骤与非原生工具模型的代码执行转录为文本
				transcript, err := ToolPartTranscript(part)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				appendTextPart(model, []any{[]any{transcript}})
				bindingParts = append(bindingParts, Part{Text: transcript})
			case part.Text != "" && part.InlineData == nil && part.File == nil:
				if part.ThoughtSignature != "" {
					signature = part.ThoughtSignature
				}
				appendTextPart(model, []any{[]any{part.Text}})
				bindingParts = append(bindingParts, Part{Text: part.Text})
			case part.File != nil && strings.TrimSpace(part.File.ID) != "" && part.Text == "":
				// Content field 9 为 Drive 文件引用
				file := []any{nil, nil, nil, nil, nil, nil, nil, nil, []any{strings.TrimSpace(part.File.ID)}}
				if model {
					carried = append(carried, file)
				} else {
					appendTextPart(false, file)
				}
			case part.InlineData != nil:
				// 模型轮的 SVG 分层输出附带 PNG 预览图，跳过不编码的 SVG
				if model && strings.EqualFold(part.InlineData.MIME, "image/svg+xml") {
					continue
				}
				media, err := interactionMedia(part.InlineData)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				if err := setInteractionResolution(media, part.MediaResolution); err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				if model && strings.HasPrefix(strings.ToLower(part.InlineData.MIME), "audio/") {
					// 模型轮的音频与官网多轮一样先写思考签名步骤，再内联回放
					flushText()
					if sig := cmp.Or(part.ThoughtSignature, signature); sig != "" {
						wire = append(wire, []any{nil, nil, []any{sig}})
						signature = ""
					}
					appendTextPart(true, media)
					bindingParts = append(bindingParts, Part{InlineData: part.InlineData})
					continue
				}
				// 内联附件与官网一样以 Base64 参与 binding
				if model {
					carried = append(carried, media)
					carriedBinding = append(carriedBinding, Part{InlineData: part.InlineData})
				} else {
					appendTextPart(false, media)
					bindingParts = append(bindingParts, Part{InlineData: part.InlineData})
				}
			default:
				return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d] 只接受文本、附件与工具 part", index)
			}
		}
		if len(bindingParts) > 0 {
			binding = append(binding, Content{Role: content.Role, Parts: bindingParts})
		}
	}
	flushText()
	if len(wire) == 0 {
		return nil, nil, false, fmt.Errorf("CreateInteractionStream contents 不能为空")
	}
	return wire, binding, hasModelTurn, nil
}

// encodeInteractionFunctionCall 将函数调用编码为 step field 4（idx 3）-> field 3（idx 2）
func encodeInteractionFunctionCall(call *FunctionCall, id string, names map[string]string) ([]any, error) {
	args := map[string]any{}
	if trimmed := strings.TrimSpace(string(call.Arguments)); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return nil, fmt.Errorf("function call %q arguments: %w", call.Name, err)
		}
	}
	fn := []any{mapWireFunctionName(names, call.Name), encodeWireStruct(args)}
	return []any{nil, nil, nil, []any{id, nil, fn}}, nil
}

// encodeInteractionFunctionResult 将函数结果编码为 step field 5（idx 4）-> field 3（idx 2）
// 结果体 idx 1 为函数名，JSON 对象写入 idx 9（Struct），其余字符串写入 idx 11
func encodeInteractionFunctionResult(result *FunctionResult, id string, name string, names map[string]string) ([]any, error) {
	if name != "" {
		name = mapWireFunctionName(names, name)
	}
	gw := make([]any, 12)
	if name != "" {
		gw[1] = name
	}
	trimmed := strings.TrimSpace(string(result.Content))
	if trimmed == "" {
		gw[9] = encodeWireStruct(map[string]any{})
	} else {
		var parsed any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			switch typed := parsed.(type) {
			case map[string]any:
				gw[9] = encodeWireStruct(typed)
			case string:
				gw[11] = typed
			default:
				gw[11] = trimmed
			}
		} else {
			gw[11] = trimmed
		}
	}
	return []any{nil, nil, nil, nil, []any{id, nil, trimWireNil(gw)}}, nil
}

// encodeInteractionExecutableCode 将代码执行编码为 step field 4（idx 3）-> field 4（idx 3）
func encodeInteractionExecutableCode(code *ExecutableCode, id string) []any {
	lang := int64(0)
	if strings.EqualFold(code.Language, "python") {
		lang = 1
	}
	return []any{nil, nil, nil, []any{id, nil, nil, []any{[]any{lang, code.Code}}}}
}

// encodeInteractionCodeResult 将代码执行结果编码为 step field 5（idx 4）-> field 4（idx 3）
func encodeInteractionCodeResult(result *CodeExecutionResult, id string) []any {
	var isError any
	if result.Outcome != "" && result.Outcome != "OUTCOME_OK" {
		isError = true
	}
	return []any{nil, nil, nil, nil, []any{id, nil, nil, trimWireNil([]any{result.Output, isError})}}
}

// encodeInteractionServerToolCall 将 Google Search 服务端工具调用编码为 step field 4 -> field 7
func encodeInteractionServerToolCall(step *ServerToolStep) []any {
	var data struct {
		Queries []string `json:"queries"`
	}
	_ = json.Unmarshal(step.Data, &data)
	queries := make([]any, 0, len(data.Queries))
	for _, query := range data.Queries {
		queries = append(queries, query)
	}
	return []any{nil, nil, nil, []any{step.ID, nil, nil, nil, nil, nil, []any{[]any{queries}}}}
}

// encodeInteractionServerToolResponse 将 Google Search 服务端工具结果编码为 step field 5 -> field 6
func encodeInteractionServerToolResponse(step *ServerToolStep) []any {
	var data struct {
		SearchSuggestions string `json:"search_suggestions"`
		Results           []struct {
			SearchSuggestions string `json:"search_suggestions"`
		} `json:"results"`
	}
	_ = json.Unmarshal(step.Data, &data)
	entries := make([]any, 0, len(data.Results)+1)
	if data.SearchSuggestions != "" {
		entries = append(entries, []any{nil, nil, nil, nil, data.SearchSuggestions})
	}
	for _, item := range data.Results {
		entries = append(entries, []any{nil, nil, nil, nil, item.SearchSuggestions})
	}
	return []any{nil, nil, nil, nil, []any{step.ID, nil, nil, nil, nil, []any{entries}}}
}

// parseReasoningEffortLevel 把规范化后的 reasoning effort 映射到内部档位编码，空值返回 ok=false
func parseReasoningEffortLevel(effort string, xhighLevel int64) (int64, bool, error) {
	switch effort {
	case "":
		return 0, false, nil
	case "minimal", "none":
		return 4, true, nil
	case "low":
		return 1, true, nil
	case "medium":
		return 2, true, nil
	case "high":
		return 3, true, nil
	case "xhigh", "extra_high", "max":
		return xhighLevel, true, nil
	default:
		return 0, false, fmt.Errorf("reasoning effort 必须是 none、minimal、low、medium、high、xhigh、extra_high 或 max")
	}
}

// interactionThinkingLevel 按请求的思考强度或预算选择模型支持的 Interaction thinking level，模型没有思考档位能力时与官网一样不发送并返回 0
func interactionThinkingLevel(config GenerationConfig, defaults GenerationDefaults) (int64, error) {
	level := defaults.DefaultThinkingLevel
	if parsed, ok, err := parseReasoningEffortLevel(normalizedReasoningEffort(config.ReasoningEffort), 5); err != nil {
		return 0, err
	} else if ok {
		level = parsed
	} else if config.ThinkingBudget != nil {
		level = thinkingLevelForBudget(*config.ThinkingBudget)
	}
	if !defaults.ThinkingLevel {
		return 0, nil
	}
	level = closestSupportedThinkingLevel(level, defaults.ThinkingLevels)
	wire, ok := interactionThinkingLevels[level]
	if !ok {
		return 0, fmt.Errorf("未识别的 thinking level %d", level)
	}
	return wire, nil
}

// generateInteraction 经 CreateInteractionStream 生成并映射为规范事件

func interactionTools(tools Tools, model Model, applyDefaults bool) ([]any, error) {
	return interactionToolsWithNames(tools, model, applyDefaults, nil)
}

func interactionToolsWithNames(tools Tools, model Model, applyDefaults bool, names map[string]string) ([]any, error) {
	subject := "Interaction 模型"
	if applyDefaults {
		subject = "agent"
	}
	switch {
	case len(tools.MCPServers) > 0 && applyDefaults:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "mcp_server")
	case len(tools.FileSearch) > 0:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "file_search")
	case tools.ComputerUse != nil && applyDefaults:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "computer_use")
	}
	code := false
	webSearch := tools.GoogleSearch != nil && tools.GoogleSearch.WebSearch
	imageSearch := tools.GoogleSearch != nil && tools.GoogleSearch.ImageSearch
	fetch, googleMaps := false, false
	for _, name := range tools.Google {
		switch name {
		case "code_execution":
			code = true
		case "google_search":
			webSearch = true
		case "image_search":
			imageSearch = true
		case "url_context":
			fetch = true
		case "google_maps":
			if applyDefaults {
				return nil, fmt.Errorf("%s 不接受 %s 工具", subject, name)
			}
			googleMaps = true
		default:
			return nil, fmt.Errorf("%s 不接受 %s 工具", subject, name)
		}
	}
	if applyDefaults && !tools.Explicit {
		code = code || model.Capabilities["default_capability_code_9"]
		webSearch = webSearch || model.Capabilities["default_capability_code_12"]
		fetch = fetch || model.Capabilities["default_capability_code_13"]
	}
	var list []any
	if code {
		list = append(list, []any{nil, []any{}})
	}
	for _, function := range tools.Functions {
		// Tool field 1 为函数声明：field 1 名称、field 2 说明、field 3 以 Value 表示的参数
		name := function.Name
		if !applyDefaults {
			name = mapWireFunctionName(names, name)
		}
		declaration := []any{name, nil, nil}
		if function.Description != "" {
			declaration[1] = function.Description
		}
		if len(function.Parameters) > 0 {
			var parameters any
			if err := json.Unmarshal(function.Parameters, &parameters); err != nil {
				return nil, fmt.Errorf("function %q parameters: %w", function.Name, err)
			}
			declaration[2] = encodeWireValue(parameters)
		}
		list = append(list, []any{declaration})
	}
	if webSearch || imageSearch {
		// Tool field 6：仅网页搜索发空数组，启用图片搜索时在 field 1 写类型列表（1=web、2=image）
		searchConfig := []any{}
		switch {
		case webSearch && imageSearch:
			searchConfig = []any{[]int64{1, 2}}
		case imageSearch:
			searchConfig = []any{[]int64{2}}
		}
		list = append(list, []any{nil, nil, nil, nil, nil, searchConfig})
	}
	if fetch {
		list = append(list, []any{nil, nil, []any{}})
	}
	if computer := tools.ComputerUse; computer != nil {
		// Tool field 4：field 1 为运行环境，field 2 为不使用的预置函数
		environment, ok := computerEnvironments[computer.Environment]
		if !ok {
			return nil, fmt.Errorf("computer use environment %q 不受支持", computer.Environment)
		}
		config := []any{environment}
		if len(computer.ExcludedPredefinedFunctions) > 0 {
			config = append(config, computer.ExcludedPredefinedFunctions)
		}
		list = append(list, []any{nil, nil, nil, config})
	}
	for _, server := range tools.MCPServers {
		// Tool field 5：名称、网址、请求头与允许调用的工具 [[模式?, 名称...]]
		config := []any{server.Name, server.URL}
		if len(server.Headers) > 0 {
			headers := make([]any, 0, len(server.Headers))
			for _, name := range slices.Sorted(maps.Keys(server.Headers)) {
				headers = append(headers, []any{name, server.Headers[name]})
			}
			config = setWireField(config, 2, headers)
		}
		if len(server.AllowedTools) > 0 {
			config = setWireField(config, 3, []any{[]any{nil, server.AllowedTools}})
		}
		list = append(list, []any{nil, nil, nil, nil, config})
	}
	if googleMaps {
		// Tool field 8：field 1 要求返回地图小组件 token，field 2 与 3 为用户所在纬度与经度
		config := []any{}
		if tools.MapsWidget {
			config = append(config, true)
		}
		if place := tools.ToolConfig.Retrieval; place != nil && place.Latitude != nil && place.Longitude != nil {
			config = setWireField(setWireField(config, 1, *place.Latitude), 2, *place.Longitude)
		}
		list = append(list, []any{nil, nil, nil, nil, nil, nil, nil, config})
	}
	return list, nil
}

// AgentInput 按官网选取 agent 后台任务实际发送的输入内容：续接上游 interaction 时只取最后一个模型轮之后的内容，否则只取用户内容
func AgentInput(contents []Content, continued bool) []Content {
	if continued {
		for index := len(contents) - 1; index >= 0; index-- {
			if contents[index].Role == RoleAssistant {
				return contents[index+1:]
			}
		}
		return contents
	}
	return slices.DeleteFunc(slices.Clone(contents), func(content Content) bool { return content.Role != RoleUser })
}

// deepResearchConfig 编码 Deep Research 的 agent 配置，未设置时默认为 [1, 2]
// field 1 思考摘要（1=auto、2=none），field 2 可视化（2=auto、1=off），field 3 协作规划（开启时为 true）
func deepResearchConfig(config *AgentConfig) []any {
	value := []any{int64(1), int64(2)}
	if config == nil {
		return value
	}
	if config.ThinkingSummaries == "none" {
		value[0] = int64(2)
	}
	if config.Visualization == "off" {
		value[1] = int64(1)
	}
	if config.CollaborativePlanning {
		value = append(value, true)
	}
	return value
}

// environmentSourceTypes 是环境源类型在官网请求中的枚举值
var environmentSourceTypes = map[string]int64{"gcs": 2, "inline": 3, "repository": 4}

// setInteractionEnvironment 按官网运行设置写入 agent 远程环境配置，未设置时默认为禁止出站的新环境
// 仅引用已有环境时写入 field 24（idx 23），否则写入 field 23（idx 22）：field 1 源、2 出站白名单、3 禁止出站、4 已有环境 ID
func setInteractionEnvironment(interaction []any, environment *AgentEnvironment) error {
	if environment == nil {
		environment = &AgentEnvironment{}
	}
	if environment.ID != "" && len(environment.Sources) == 0 && len(environment.Allowlist) == 0 && !environment.NetworkDisabled {
		interaction[23] = environment.ID
		return nil
	}
	config := make([]any, 4)
	if len(environment.Sources) > 0 {
		sources := make([]any, 0, len(environment.Sources))
		for index, source := range environment.Sources {
			kind, ok := environmentSourceTypes[source.Type]
			if !ok {
				return fmt.Errorf("environment.sources[%d].type %q 应为 gcs、inline 或 repository", index, source.Type)
			}
			sources = append(sources, trimWireNil([]any{kind, emptyNil(source.Source), emptyNil(source.Target), emptyNil(source.Content), emptyNil(source.Encoding)}))
		}
		config[0] = sources
	}
	switch {
	case len(environment.Allowlist) > 0:
		rules := make([]any, 0, len(environment.Allowlist))
		for _, rule := range environment.Allowlist {
			// 与官网一致，设置凭据时只发送凭据，否则发送请求头
			wire := []any{rule.Domain, nil, nil}
			if rule.Credential != "" {
				wire[2] = rule.Credential
			} else if len(rule.Headers) > 0 {
				headers := make([]any, 0, len(rule.Headers))
				for _, name := range slices.Sorted(maps.Keys(rule.Headers)) {
					headers = append(headers, []any{name, rule.Headers[name]})
				}
				wire[1] = headers
			}
			rules = append(rules, trimWireNil(wire))
		}
		config[1] = []any{rules}
	case environment.NetworkDisabled || environment.ID == "":
		config[2] = int64(1)
	}
	if environment.ID != "" {
		config[3] = environment.ID
	}
	interaction[22] = trimWireNil(config)
	return nil
}

// emptyNil 把空字符串换为 nil，使未设置的字段不出现在请求中
func emptyNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// trimWireNil 去掉数组末尾的 nil，与官网 JSPB 序列化一致
func trimWireNil(values []any) []any {
	for len(values) > 0 && values[len(values)-1] == nil {
		values = values[:len(values)-1]
	}
	return values
}

// encodeGetInteractionStreamRequest 编码 GetInteractionStream 请求，usedHostedProject 为真时在 field 8 回传 1
