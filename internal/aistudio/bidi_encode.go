package aistudio

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"strings"
)

// BidiMode 区分 Gemini Live 与 Robotics Streaming 的独立会话配置
// 11 proactivity、15 clientMetadata(timezone)；系统指令按 clientSystemText 改写
func EncodeBidiSetupRequest(request BidiRequest, runtime RequestContext) ([]byte, int, string, error) {
	request.SystemInstruction = clientSystemText(request.SystemInstruction)
	model := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if model == "" {
		return nil, 0, "", fmt.Errorf("%w: bidi model 不能为空", ErrInvalidArgument)
	}
	configuration := make([]any, 18)
	setup := make([]any, 16)
	conversation := true
	switch request.Mode {
	case BidiModeLive:
		if err := validateLiveVariant(request); err != nil {
			return nil, 0, "", err
		}
		switch request.variant {
		case bidiVariantTranslation:
			// 官网实时翻译 setup：无思考与 MediaResolution
			// 选音色时 field 16 为带目标语言的 SpeechConfig，field 31 为 TranslationConfig
			conversation = false
			configuration = make([]any, 31)
			configuration[13] = int64(0)
			configuration[14] = []any{int64(3)}
			echo := int64(0)
			if request.Translation.EchoTargetLanguage {
				echo = 1
			}
			target := strings.TrimSpace(request.Translation.TargetLanguageCode)
			if request.Voice != "" {
				// 官网翻译模型选了音色时，SpeechConfig 同时写入目标语言
				configuration[15] = bidiSpeechConfig(request.Voice, target)
			}
			configuration[30] = []any{echo, target}
		case bidiVariantTranscription:
			// 官网实时转录 setup：只输出 TEXT，setup field 10 为输入转录参数
			conversation = false
			configuration = make([]any, 15)
			configuration[14] = []any{int64(1)}
		default:
			configuration[14] = []any{int64(3)}
			voice := cmp.Or(request.Voice, request.defaultVoice)
			language := strings.TrimSpace(request.LanguageCode)
			if voice != "" || language != "" {
				configuration[15] = bidiSpeechConfig(voice, language)
			}
			if request.ThinkingLevel != "" {
				configuration[16] = []any{int64(1), nil, nil, bidiThinkingLevels[request.ThinkingLevel]}
			} else if request.generationDefaults.ThinkingLevel {
				configuration[16] = []any{int64(1), nil, nil, request.generationDefaults.DefaultThinkingLevel}
			}
		}
	case BidiModeRobotics:
		configuration[14] = []any{int64(1)}
		configuration[16] = []any{int64(1), nil, nil, int64(3)}
	default:
		return nil, 0, "", fmt.Errorf("%w: 未识别的 bidi mode %q", ErrInvalidArgument, request.Mode)
	}
	if conversation {
		configuration[17] = bidiMediaResolutions[cmp.Or(request.MediaResolution, "medium")]
	}
	if request.AffectiveDialog {
		// GenerationConfig field 20 为 enable_affective_dialog
		configuration = append(configuration, nil, int64(1))
	}
	wireModel := wireModelName(model)
	setup[0] = wireModel
	setup[1] = configuration
	bindingParts := []string{wireModel}
	if request.SystemInstruction != "" {
		// BidiGenerateContentSetup field 3 为系统指令 Content
		setup[2] = []any{[]any{[]any{nil, request.SystemInstruction}}}
		bindingParts = append(bindingParts, request.SystemInstruction)
	}
	toWire, _ := buildFunctionNameMap(request.Tools)
	tools, toolParts, err := encodeBidiTools(request.Tools, request.GoogleSearch, toWire)
	if err != nil {
		return nil, 0, "", err
	}
	bindingParts = append(bindingParts, toolParts...)
	if len(tools) > 0 {
		setup[3] = tools
	}
	if sessionToken := strings.TrimSpace(request.SessionToken); sessionToken != "" {
		setup[6] = []any{sessionToken}
	} else if conversation || request.SessionResumption {
		setup[6] = []any{}
	}
	if conversation {
		window := BidiContextWindow{TriggerTokens: 104857, TargetTokens: 52428}
		if custom := request.ContextWindow; custom != nil {
			window.TriggerTokens = cmp.Or(custom.TriggerTokens, window.TriggerTokens)
			window.TargetTokens = cmp.Or(custom.TargetTokens, window.TargetTokens)
		}
		setup[7] = []any{window.TriggerTokens, []any{window.TargetTokens}}
	} else if request.variant == bidiVariantTranscription && request.ContextWindow != nil {
		window := *request.ContextWindow
		if window.TriggerTokens > 0 || window.TargetTokens > 0 {
			var sliding []any
			if window.TargetTokens > 0 {
				sliding = []any{window.TargetTokens}
			}
			setup[7] = []any{window.TriggerTokens, sliding}
		}
	}
	setup[9] = encodeBidiTranscriptionConfig(request.Transcription)
	setup[10] = []any{}
	if request.ProactiveAudio || request.ProactiveVideo {
		// BidiGenerateContentSetup field 12 为 ProactivityConfig
		// field 1 为 Proactive audio，field 2 为 Proactive video
		proactivity := []any{nil, int64(1)}
		if request.ProactiveAudio {
			proactivity[0] = int64(1)
		}
		if !request.ProactiveVideo {
			proactivity = proactivity[:1]
		}
		setup[11] = proactivity
	}
	if realtimeInputConfig := encodeBidiRealtimeInputConfig(request); len(realtimeInputConfig) > 0 {
		// BidiGenerateContentSetup field 6 为 RealtimeInputConfig
		setup[5] = realtimeInputConfig
	}
	if timezone := strings.TrimSpace(runtime.Timezone); timezone != "" {
		setup[15] = []any{nil, nil, nil, nil, []any{timezone}}
	}
	wire := make([]any, 7)
	wire[6] = setup
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi setup: %w", err)
	}
	return body, proofAt, strings.Join(bindingParts, " "), nil
}

// encodeBidiTools 编码 Live 的工具列表，返回工具数组与 WAA 绑定串中各工具的文本
func encodeBidiTools(declarations []FunctionDeclaration, googleSearch bool, names map[string]string) ([]any, []string, error) {
	tools := []any{}
	var parts []string
	if len(declarations) > 0 {
		encodedDeclarations := make([]any, 0, len(declarations))
		for _, declaration := range declarations {
			declaration.Name = mapWireFunctionName(names, declaration.Name)
			encoded, err := encodeFunctionDeclaration(declaration)
			if err != nil {
				return nil, nil, fmt.Errorf("编码 bidi function declaration: %w", err)
			}
			encodedDeclarations = append(encodedDeclarations, encoded)
			parts = append(parts, declaration.Name+" "+declaration.Description)
		}
		tool := make([]any, 2)
		tool[1] = encodedDeclarations
		tools = append(tools, tool)
	}
	if googleSearch {
		// Tool field 4 为 GoogleSearch
		tools = append(tools, []any{nil, nil, nil, []any{}})
	}
	return tools, parts, nil
}

// validateBidiText 校验实时文本输入非空
func validateBidiText(text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: bidi text 不能为空", ErrInvalidArgument)
	}
	return nil
}

// encodeBidiTranscriptionConfig 编码 setup field 10 的 AudioTranscriptionConfig
// field 4..9 依次为 sourceText、wordTimestamp、diarization、customVocabulary、languageCodes、mode
func encodeBidiTranscriptionConfig(config *BidiTranscriptionConfig) []any {
	if config == nil {
		return []any{}
	}
	wire := make([]any, 9)
	if config.SourceText != "" {
		wire[3] = config.SourceText
	}
	if config.WordTimestamps {
		wire[4] = int64(1)
	}
	if config.SpeakerLabels {
		wire[5] = int64(1)
	}
	if len(config.CustomVocabulary) > 0 {
		wire[6] = append([]string(nil), config.CustomVocabulary...)
	}
	if len(config.LanguageCodes) > 0 {
		wire[7] = append([]string(nil), config.LanguageCodes...)
	}
	if config.Smart {
		wire[8] = int64(2)
	}
	for len(wire) > 0 && wire[len(wire)-1] == nil {
		wire = wire[:len(wire)-1]
	}
	if len(wire) == 0 {
		return []any{}
	}
	return wire
}

// encodeBidiRealtimeInputConfig 编码 setup field 6 的 RealtimeInputConfig
// field 1 为 AutomaticActivityDetection（2 disabled、3 起始灵敏度、4 前缀填充毫秒、5 结束灵敏度、6 静音毫秒）
// field 3 activityHandling、4 turnCoverage、5 interimTranscriptTimestampEnabled
func encodeBidiRealtimeInputConfig(request BidiRequest) []any {
	var aad []any
	if config := request.AutomaticActivityDetection; config != nil {
		aad = make([]any, 6)
		if config.Disabled {
			aad[1] = int64(1)
		}
		if config.StartOfSpeechSensitivity != 0 {
			aad[2] = config.StartOfSpeechSensitivity
		}
		if config.PrefixPaddingMS != nil {
			aad[3] = *config.PrefixPaddingMS
		}
		if config.EndOfSpeechSensitivity != 0 {
			aad[4] = config.EndOfSpeechSensitivity
		}
		if config.SilenceDurationMS != nil {
			aad[5] = *config.SilenceDurationMS
		}
		for len(aad) > 0 && aad[len(aad)-1] == nil {
			aad = aad[:len(aad)-1]
		}
	}
	wire := make([]any, 5)
	if len(aad) > 0 {
		wire[0] = aad
	}
	if request.ActivityHandling != 0 {
		wire[2] = request.ActivityHandling
	}
	if request.TurnCoverage != 0 {
		wire[3] = request.TurnCoverage
	}
	if request.InterimTranscriptTimestampEnabled {
		wire[4] = int64(1)
	}
	for len(wire) > 0 && wire[len(wire)-1] == nil {
		wire = wire[:len(wire)-1]
	}
	return wire
}

// validateBidiMedia 校验实时媒体输入非空且为 16 kHz PCM 音频或 JPEG 图像
func validateBidiMedia(mimeType string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: bidi media 不能为空", ErrInvalidArgument)
	}
	if mimeType != "audio/pcm" && mimeType != "image/jpeg" {
		return fmt.Errorf("%w: 未识别的 bidi media type %q", ErrInvalidArgument, mimeType)
	}
	return nil
}

// validateBidiToolResponses 校验函数响应列表非空且每条都带调用 ID 与函数名
func validateBidiToolResponses(results []FunctionResult) error {
	if len(results) == 0 {
		return fmt.Errorf("%w: bidi function response 列表为空", ErrInvalidArgument)
	}
	for _, result := range results {
		if strings.TrimSpace(result.ID) == "" {
			return fmt.Errorf("%w: bidi function response 缺少调用 ID", ErrInvalidArgument)
		}
		if strings.TrimSpace(result.Name) == "" {
			return fmt.Errorf("%w: bidi function response 缺少函数名", ErrInvalidArgument)
		}
	}
	return nil
}

// EncodeBidiTextRequest 编码客户端文本输入帧（wire[2] realtimeInput field 5，wire[5] WAA proof）
func EncodeBidiTextRequest(text string) ([]byte, int, string, error) {
	if err := validateBidiText(text); err != nil {
		return nil, 0, "", err
	}
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, nil, nil, text}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiMediaRequest 编码客户端实时媒体帧（audio/pcm 写 realtimeInput[1]，image/jpeg 写 [3]）
func EncodeBidiMediaRequest(mimeType string, data []byte) ([]byte, int, string, error) {
	mimeType = strings.TrimSpace(mimeType)
	if err := validateBidiMedia(mimeType, data); err != nil {
		return nil, 0, "", err
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	var realtimeInput []any
	if mimeType == "audio/pcm" {
		realtimeInput = make([]any, 2)
		realtimeInput[1] = []any{mimeType, encoded}
	} else {
		realtimeInput = make([]any, 4)
		realtimeInput[3] = []any{mimeType, encoded}
	}
	wire := make([]any, 6)
	wire[2] = realtimeInput
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiMediaEndRequest 编码客户端实时媒体结束帧（realtimeInput field 3 = 1）
func EncodeBidiMediaEndRequest() ([]byte, int, string, error) {
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, int64(1)}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiActivityStartRequest 编码官网实时手动活动开始帧（realtimeInput field 6）
func EncodeBidiActivityStartRequest() ([]byte, int, string, error) {
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, nil, nil, nil, []any{}}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiActivityEndRequest 编码官网实时手动活动结束帧（realtimeInput field 7）
func EncodeBidiActivityEndRequest() ([]byte, int, string, error) {
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, nil, nil, nil, nil, []any{}}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// encodeBidiToolResponseRequestWithNames 编码客户端函数响应帧（wire[3] toolResponse field 2），函数名按 names 换为上游名称
func encodeBidiToolResponseRequestWithNames(results []FunctionResult, names map[string]string) ([]byte, int, string, error) {
	if err := validateBidiToolResponses(results); err != nil {
		return nil, 0, "", err
	}
	functionResponses := make([]any, 0, len(results))
	for _, result := range results {
		response, err := encodeWireStructJSON(result.Content)
		if err != nil {
			return nil, 0, "", fmt.Errorf("%w: bidi function response content %v", ErrInvalidArgument, err)
		}
		entry := []any{mapWireFunctionName(names, result.Name), response, result.ID}
		if result.WillContinue {
			// FunctionResponse field 4 为 willContinue，官网写为 1
			entry = append(entry, int64(1))
		}
		functionResponses = append(functionResponses, entry)
	}
	responses := make([]any, 2)
	responses[1] = functionResponses
	wire := make([]any, 6)
	wire[3] = responses
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi function response: %w", err)
	}
	return body, proofAt, results[0].ID, nil
}

// BidiTurn 是 clientContent 的一个对话轮，Parts 为其文本或内联媒体片段
type BidiTurn struct {
	Role  string
	Parts []Part
}

// BidiContextUpdate 是会话进行中对系统指令与工具的更新
// 约束：SystemInstruction 为 nil 时系统指令不变；UpdateTools 为 true 时 Tools 与 GoogleSearch 整体替换工具，两者都空即清空工具
type BidiContextUpdate struct {
	SystemInstruction *string
	UpdateTools       bool
	Tools             []FunctionDeclaration
	GoogleSearch      bool
}

// EncodeBidiClientContentRequest 编码 clientContent 帧（wire[1]：field 1 turns、field 2 turn_complete）
func EncodeBidiClientContentRequest(turns []BidiTurn, turnComplete bool) ([]byte, int, string, error) {
	if len(turns) == 0 && !turnComplete {
		return nil, 0, "", fmt.Errorf("%w: bidi client_content 不能为空", ErrInvalidArgument)
	}
	contents := make([]any, 0, len(turns))
	var bindingParts []string
	for _, turn := range turns {
		parts := make([]any, 0, len(turn.Parts))
		for _, part := range turn.Parts {
			if part.InlineData != nil {
				if strings.TrimSpace(part.InlineData.MIME) == "" || part.InlineData.Empty() {
					return nil, 0, "", fmt.Errorf("%w: inline data 缺少 MIME 或数据", ErrInvalidArgument)
				}
				var encoded string
				if raw := part.InlineData.RawBase64(); raw != nil {
					encoded = string(raw)
				} else {
					encoded = base64.StdEncoding.EncodeToString(part.InlineData.Bytes())
				}
				parts = append(parts, []any{nil, nil, []any{strings.TrimSpace(part.InlineData.MIME), encoded}})
				bindingParts = append(bindingParts, encoded)
				continue
			}
			parts = append(parts, []any{nil, part.Text})
			bindingParts = append(bindingParts, part.Text)
		}
		content := []any{parts}
		if turn.Role != "" {
			content = append(content, turn.Role)
		}
		contents = append(contents, content)
	}
	clientContent := []any{contents}
	if turnComplete {
		clientContent = append(clientContent, int64(1))
	}
	wire := make([]any, 6)
	wire[1] = clientContent
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi client_content: %w", err)
	}
	return body, proofAt, strings.Join(bindingParts, " "), nil
}

// EncodeBidiContextUpdateRequest 编码 contextUpdate 帧（wire[8]：field 1 工具包装、field 3 系统指令）
func EncodeBidiContextUpdateRequest(update BidiContextUpdate) ([]byte, int, string, error) {
	if update.SystemInstruction == nil && !update.UpdateTools {
		return nil, 0, "", fmt.Errorf("%w: bidi context_update 不能为空", ErrInvalidArgument)
	}
	message := make([]any, 3)
	var bindingParts []string
	if update.SystemInstruction != nil {
		text := clientSystemText(*update.SystemInstruction)
		message[2] = []any{[]any{[]any{nil, text}}}
		if text != "" {
			bindingParts = append(bindingParts, text)
		}
	}
	if update.UpdateTools {
		toWire, _ := buildFunctionNameMap(update.Tools)
		tools, toolParts, err := encodeBidiTools(update.Tools, update.GoogleSearch, toWire)
		if err != nil {
			return nil, 0, "", err
		}
		// 工具包装带有存在位：空包装表示清空，缺省表示不更新
		wrapper := []any{}
		if len(tools) > 0 {
			wrapper = []any{tools}
		}
		message[0] = wrapper
		bindingParts = append(bindingParts, toolParts...)
	}
	wire := make([]any, 9)
	wire[8] = message
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi context_update: %w", err)
	}
	return body, proofAt, strings.Join(bindingParts, " "), nil
}

// ParseBidiServerPayload 解码一条 WebChannel 业务 payload
