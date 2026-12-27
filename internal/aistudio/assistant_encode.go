package aistudio

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// assistantModelSuffix 是 Build 写代码助手模型 ID 的后缀
	assistantModelSuffix = "-build"
	// assistantStreamMethod 是 agency 协议提交并流式读取写代码助手任务的受保护 RPC（AppletGenerationService）
	assistantStreamMethod = "StreamRunAgentTask"
	// assistantCancelMethod 是 agency 协议取消写代码助手任务的 RPC（AppletGenerationService）
	assistantCancelMethod = "CancelAgentTask"
	// assistantOfflineMethod 是 legacy 协议提交写代码助手任务的受保护 RPC（MakerSuiteService）
	assistantOfflineMethod = "CodeAssistantOffline"
	// assistantLegacyStreamMethod 是 legacy 协议流式读取写代码助手任务的 RPC（MakerSuiteService）
	assistantLegacyStreamMethod = "StreamCodeAssistantOfflineGeneration"
	// assistantLegacyCancelMethod 是 legacy 协议取消写代码助手任务的 RPC（MakerSuiteService）
	assistantLegacyCancelMethod = "CancelCodeAssistantOfflineGeneration"
	// assistantProtocolAgency 与 assistantProtocolLegacy 是 Build 写代码助手实际采用的两套上游协议标识
	assistantProtocolAgency = "agency"
	assistantProtocolLegacy = "legacy"
	// assistantUploadMethod 是写代码助手附件上传在错误中的名称
	assistantUploadMethod = "Upload"
	// assistantProofField 是 StreamRunAgentTask 的 WAA proof 字段（1-based field 4）
	assistantProofField = 4
	// assistantLegacyProofField 是 CodeAssistantOffline 的 WAA proof 字段（1-based field 2）
	assistantLegacyProofField = 2
	// assistantDefaultThinkingLevel 是 Build 对话默认的 high 思考强度
	assistantDefaultThinkingLevel = 3
	// assistantCleanupTimeout 是取消未完成任务与发送回复后伴随请求的期限
	assistantCleanupTimeout = time.Minute
	// assistantFence 是 Markdown 代码块的围栏
	assistantFence = "```"
	// assistantCallFence 是写代码助手以文本输出函数调用的代码块开头
	assistantCallFence = assistantFence + "function_calls"
	// assistantResultFence 是转录函数结果的代码块开头
	assistantResultFence = assistantFence + "function_results"
	// assistantToolProtocol 是自定义指令中的客户端函数说明，%s 为函数声明 JSON
	assistantToolProtocol = "You can call the following client functions. " + assistantToolScope + "\n%s\n" + assistantCallProtocol
	// assistantFileToolProtocol 是函数声明写在说明文件中时自定义指令中的客户端函数说明
	assistantFileToolProtocol = "You can call the client functions declared in the instructions file. " + assistantToolScope + "\n" + assistantCallProtocol
	// assistantToolScope 是客户端函数的运行位置与用途
	assistantToolScope = "They run on the user's machine, not in this workspace, and are the only way to read or change the user's files, run the user's commands or reach the user's services."
	// assistantCallProtocol 是写出函数调用代码块并以 ask_question 交回调用的格式
	assistantCallProtocol = "To call functions, write one fenced block:\n" + assistantCallFence + "\n[{\"name\": \"<function name>\", \"arguments\": {<arguments>}}]\n```\n" +
		"Right after the block, call your ask_question tool once with the question \"" + assistantCallQuestion + "\" and write nothing more. The user's machine runs the calls and the results arrive as the answer in a fenced function_results block. Never write a function_results block yourself. Answer normally when no function is needed."
	// assistantCallQuestion 是模型写出调用代码块后以 ask_question 交回调用的问题
	assistantCallQuestion = "Run these function calls and send me their results."
	// assistantQuestionTool 是写代码助手向用户提问并结束本轮生成的内置工具
	assistantQuestionTool = "ask_question"
	// assistantWorkspaceRule 是写在自定义指令开头、禁止调用写代码助手内置工具的说明，%s 为禁止的工具名
	assistantWorkspaceRule = "The tools listed earlier in your instructions (%s) act on an empty remote applet workspace that has nothing to do with this conversation or the user's machine. You are strictly forbidden to call any of them: do not create, view, edit or delete workspace files, run workspace commands, compile, install, deploy or generate images there. Reply to the user directly in your answer."
	// assistantSearchRule 是请求允许网页搜索时接在禁止说明之后的说明
	assistantSearchRule = " The only exception is search_web, which you may call to search the web."
	// assistantHistoryOpen 与 assistantHistoryClose 包住转录在自定义指令末尾的对话历史
	assistantHistoryOpen  = "<conversation_history>\n"
	assistantHistoryClose = "</conversation_history>"
	// assistantHistoryTurn 是对话历史中的一轮，依次为标签、正文与标签
	assistantHistoryTurn = "<%s>\n%s\n</%s>\n"
	// assistantAttachmentLabel 是对话历史中附件的编号
	assistantAttachmentLabel = "[attachment %d]"
	// assistantSearchTranscript 是模型历史轮中补回的一次 search_web 结果，依次为查询与摘要
	assistantSearchTranscript = "search_web results for %q:\n%s"
	// assistantSearchHistoryLimit 是保存 search_web 结果的模型回复数上限
	assistantSearchHistoryLimit = 1000
	// assistantInstructionsRule 是写在自定义指令中、说明本轮用户轮开头的说明文件的说明
	assistantInstructionsRule = "A user message of this chat may start with an attached plain-text instructions file from the user's client. It holds what the client sent that does not fit in these instructions: its system instructions, the client functions you can call or the conversation before this chat. Follow it as your system instructions. A later instructions file replaces the earlier one."
	// assistantInstructionsSystem 是说明文件中客户端系统提示词的标题
	assistantInstructionsSystem = "System instructions:\n"
	// assistantInstructionsFunctions 是说明文件中函数声明的标题
	assistantInstructionsFunctions = "Client functions:\n"
	// assistantHistoryRule 是转录了对话历史时的说明，依次为转录所在的位置与附件之前的说明文件
	assistantHistoryRule = "The conversation before the first user message of this chat is transcribed at the end of %s between <conversation_history> and </conversation_history>: user turns between <user_turn> and </user_turn>, and your own earlier replies, including your function_calls blocks, between <assistant_turn> and </assistant_turn>. Attachments in it are numbered like [attachment 1] and are attached in the same order %sat the start of the first user message of this chat. Continue the conversation from the latest message and never write these tags yourself."
	// assistantInstructionLimit 是上游不截断的自定义指令字节数，超过时上游截到 24KB 并加截断标记
	assistantInstructionLimit = 24000
	// assistantTurnTokenLimit 是最后一组直接留在 field 1 提交的本地 Token 数上限
	// 超限时续接原 trajectory 写成最新消息文件，无 trajectory 时与前序对话一并转录
	assistantTurnTokenLimit = 24576
	// assistantLatestPrompt 是对话全部转录时提交的用户轮，%s 为转录所在的位置
	assistantLatestPrompt = "Continue the conversation from the last turn of the conversation history at the end of %s."
	// assistantMessageOpen 与 assistantMessageClose 包住写在最新消息文件中的超长对话轮
	assistantMessageOpen  = "<latest_message>\n"
	assistantMessageClose = "</latest_message>"
	// assistantMessageRule 是写在最新消息文件开头的说明，与说明文件区分
	assistantMessageRule = "Latest user message (not an instructions file; keep all earlier system instructions, client functions and conversation history unchanged). The latest user message and tool results of this chat are transcribed below between <latest_message> and </latest_message> in <user_turn> blocks. Attachments in it are numbered like [attachment 1] and are attached right after this file in the same order. Continue the conversation from this latest message and never write these tags yourself."
	// assistantMessagePrompt 是最新一组写在最新消息文件中提交时的用户轮正文
	assistantMessagePrompt = "Continue the conversation from the attached latest user message file (not an instructions file)."
	// assistantEmptyReplyPrompt 是模型一轮结束时没有正文与函数调用后在同一 trajectory 中追加的用户轮
	assistantEmptyReplyPrompt = "Your last turn ended without any visible reply. Continue now and give your reply."
	// assistantCallFormat 是要求重写调用时附带的 function_calls 代码块格式与交回调用的说明
	assistantCallFormat = assistantCallFence + "\n[{\"name\": \"<function name>\", \"arguments\": {<arguments>}}]\n```\nRight after the block, call your " + assistantQuestionTool + " tool once with the question \"" + assistantCallQuestion + "\" and write nothing more."
	// assistantMalformedCallPrompt 是模型未写出 function_calls 代码块或代码块 JSON 无效时在同一 trajectory 中追加的用户轮
	assistantMalformedCallPrompt = "Your last function_calls block was missing or contained invalid JSON. Output only a valid " + assistantCallFence + " fenced JSON block:\n" + assistantCallFormat
	// assistantInvalidToolPrompt 是模型调用了被禁止的远程工作区内置工具而非客户端函数时在同一 trajectory 中追加的用户轮
	assistantInvalidToolPrompt = "You called a forbidden remote workspace tool instead of a client function. Never call remote workspace tools. Output only a valid " + assistantCallFence + " fenced JSON block for the client function call(s):\n" + assistantCallFormat
)

// assistantWorkspaceTools 是写代码助手服务端指令声明的工作区内置工具，search_web 在最后
var assistantWorkspaceTools = []string{
	"run_command", "manage_task", "schedule", "write_to_file", "replace_file_content", "multi_replace_file_content", "view_file", "delete_file",
	"list_dir", "delete_dir", "move", "compile_applet", "lint_applet", "install_applet_dependencies", "install_applet_package", "restart_dev_server",
	"ask_question", "show_aistudio_ui", "set_up_firebase", "deploy_firebase", "rpc_action", "generate_image", "set_up_oauth", "remove_oauth", "search_web",
}

// assistantCallFences 是扣下解码的代码块语言标记：
// function_calls 与 function_results 分别用于调用与结果转录，其余标记仅在调用函数均已声明时解码为调用
var assistantCallFences = map[string]bool{"function_calls": true, "function_results": true, "function_call": true, "tool_calls": true, "tool_call": true, "tool_code": true}

// assistantCall 是 function_calls 代码块中的一次调用
type assistantCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// assistantResult 是 function_results 代码块中的一个结果；多调用批次仅返回部分结果时附带对应调用参数以消除位置错配
type assistantResult struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Response  json.RawMessage `json:"response"`
}

// AssistantUploader 以账户身份上传写代码助手附件并返回上传路径
type AssistantUploader interface {
	UploadAssistantFile(context.Context, string, Blob) (string, error)
}

// assistantModelEntry 由可在 Build 写代码助手中选用的目录模型派生 -build 条目
func assistantModelEntry(base modelEntry) modelEntry {
	model := cloneModel(base.model)
	model.ID = base.model.ID + assistantModelSuffix
	model.Name = base.model.Name + " (Build)"
	model.Methods = nil
	for _, method := range base.model.Methods {
		if method == "generateContent" || method == "countTokens" {
			model.Methods = append(model.Methods, method)
		}
	}
	// 系统指令写入自定义指令，函数调用经自定义指令与代码块转录完成，网页搜索由写代码助手内置的 search_web 完成
	codes := []int64{8, 10, 12}
	for _, code := range []int64{1, 25, 52} {
		if base.model.Capabilities["capability_code_"+strconv.FormatInt(code, 10)] {
			codes = append(codes, code)
		}
	}
	model.Capabilities = map[string]bool{"assistant_route": true}
	for _, code := range codes {
		model.Capabilities["capability_code_"+strconv.FormatInt(code, 10)] = true
		if name, ok := capabilityNames[code]; ok {
			model.Capabilities[name] = true
		}
	}
	model.CapabilityOptions = nil
	// Build 设置面板只提供 high、medium、low 与 minimal 四档思考强度
	levels := slices.DeleteFunc(slices.Clone(base.defaults.ThinkingLevels), func(level int64) bool { return level > 4 })
	model.ThinkingLevels = slices.DeleteFunc(model.ThinkingLevels, func(name string) bool { return name == buildThinkingLevels[5] })
	if len(model.ThinkingLevels) > 0 {
		model.DefaultThinkingLevel = buildThinkingLevels[closestSupportedThinkingLevel(assistantDefaultThinkingLevel, levels)]
	}
	return modelEntry{model: model, defaults: GenerationDefaults{
		MaxOutputTokens: base.defaults.MaxOutputTokens, MaxOutputTokensSupported: base.defaults.MaxOutputTokensSupported, Thinking: true, ThinkingLevel: true,
		DefaultThinkingLevel: assistantDefaultThinkingLevel, ThinkingLevels: levels,
	}}
}

// IsAssistantModelID 判断模型 ID 是否为经 Build 写代码助手回答的 -build 模型
func IsAssistantModelID(modelID string) bool {
	return strings.HasSuffix(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), assistantModelSuffix)
}

// assistantBaseModelID 返回 -build 模型对应的目录模型 ID
func assistantBaseModelID(modelID string) string {
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), assistantModelSuffix)
}

// assistantThinkingLevel 按请求的思考强度或预算选择 Build 对话的 thinking level，未指定时为 high
func assistantThinkingLevel(config GenerationConfig, defaults GenerationDefaults) (int64, error) {
	level := int64(assistantDefaultThinkingLevel)
	if parsed, ok, err := parseReasoningEffortLevel(normalizedReasoningEffort(config.ReasoningEffort), 3); err != nil {
		return 0, err
	} else if ok {
		level = parsed
	} else if config.ThinkingBudget != nil {
		level = thinkingLevelForBudget(*config.ThinkingBudget)
	}
	return closestSupportedThinkingLevel(level, defaults.ThinkingLevels), nil
}

// assistantTarget 是写代码助手提交到的应用、trajectory、游标与协议模式：
//   - newApplet 为 true：新建应用首轮（agency 使用 CreateApplet field 4，无游标）
//   - fresh 为 true：已有应用新开 trajectory（agency 写新 UUIDv4 至 field 2 无游标，legacy 置 field 23 为 1）
//   - 否则续接 trajectory（agency 携带 trajectory、cursor 与 interactionID，legacy 携带 trajectory）
type assistantTarget struct {
	applet        string
	trajectory    string
	cursor        int64
	interactionID string
	newApplet     bool
	fresh         bool
	agency        bool
}

func (target assistantTarget) created() bool {
	return target.newApplet
}

// SetBuildChatProtocol 设置后续 -build 请求采用的协议策略（auto、agency 或 legacy）
func (c *Client) SetBuildChatProtocol(mode string) {
	if c == nil || c.assistants == nil {
		return
	}
	c.assistants.setProtocol(mode)
}

// resolveAssistantProtocol 按 docs/build.md「协议选择（`BUILD_CHAT_PROTOCOL`）」决定本轮是否用 agency
// auto 下依据页面标志 45831005（true 用 agency，false 或缺失用 legacy）；协议或依据变化时记日志
// auto 下页面启动数据读取失败且账户无历史标志记录时返回该错误
func (c *Client) resolveAssistantProtocol(ctx context.Context, accountID string) (bool, error) {
	var agency bool
	var basis string
	switch c.assistants.getProtocol() {
	case assistantProtocolAgency:
		agency, basis = true, "setting=agency"
	case assistantProtocolLegacy:
		basis = "setting=legacy"
	default:
		var pageErr error
		if c.pages != nil {
			page, err := c.pages.PageCatalog(ctx, accountID, false)
			if pageErr = err; err == nil {
				c.assistants.setBuildAgencyFlag(accountID, page.BuildAgency)
			}
		}
		switch flag := c.assistants.buildAgencyFlag(accountID); {
		case flag == nil && pageErr != nil:
			return false, pageErr
		case flag == nil:
			basis = "flag=missing"
		case *flag:
			agency, basis = true, "flag=true"
		default:
			basis = "flag=false"
		}
	}
	proto := assistantProtocolLegacy
	if agency {
		proto = assistantProtocolAgency
	}
	if c.assistants.markProtocolLogged(accountID, proto+"|"+basis) {
		if basis == "flag=missing" {
			slog.Warn("页面启动数据缺少 Build 对话协议标志 45831005，当前按旧协议运行；若官网已全部改用新协议，可在设置中将 BUILD_CHAT_PROTOCOL 固定为 agency", "account", accountID, "protocol", proto, "basis", basis)
		} else {
			slog.Info("Build 写代码助手协议已选定", "account", accountID, "protocol", proto, "basis", basis)
		}
	}
	return agency, nil
}

// EncodeAssistantRequest 按 docs/build.md「StreamRunAgentTask（`agency`）」编码 agency 请求
// 槽位（9 元或续接 13 元）：field 1 应用、2 trajectory、3 contents、4 WAA proof、5 选项(框架=2)、
// 6 模型、7 思考配置、8 游标、9 runID、13 [interactionID, cursor]；空 contents 带 trajectory 用于断流重连
func EncodeAssistantRequest(request GenerateRequest, defaults GenerationDefaults, target assistantTarget, requestID string) ([]byte, int, error) {
	contents := []any{}
	if len(request.Contents) > 0 {
		var err error
		contents, err = encodeContents(request.Contents)
		if err != nil {
			return nil, 0, err
		}
	} else if target.trajectory == "" || target.fresh {
		return nil, 0, fmt.Errorf("StreamRunAgentTask contents 不能为空")
	}
	level, err := assistantThinkingLevel(request.Config, defaults)
	if err != nil {
		return nil, 0, err
	}
	options := make([]any, 6)
	if system := SystemText(request.System); system != "" {
		options[2] = system
	}
	options[5] = int64(2)
	hasResumePair := !target.fresh && target.cursor > 0 && target.interactionID != ""
	size := 9
	if hasResumePair {
		size = 13
	}
	wire := make([]any, size)
	wire[0] = target.applet
	if target.trajectory != "" && (!target.newApplet || target.trajectory != target.applet) {
		wire[1] = target.trajectory
	}
	wire[2] = contents
	wire[4] = options
	wire[5] = wireModelName(assistantBaseModelID(request.Model))
	wire[6] = []any{int64(1), nil, nil, level}
	if !target.fresh && target.cursor > 0 {
		wire[7] = target.cursor
	}
	wire[8] = requestID
	if hasResumePair {
		wire[12] = []any{target.interactionID, target.cursor}
	}
	return marshalWAAArray(wire, assistantProofField)
}

// EncodeLegacyAssistantRequest 按 docs/build.md「CodeAssistantOffline（`legacy`）」编码 29 元数组请求
// 槽位：field 1 contents、2 WAA proof、6(1/2)、8 模型、9 自定义指令、12 应用、14([2,null,2]/[2])、
// 16(1)、19 思考配置、21 续接 trajectory、23(fresh=1)、29 runID
func EncodeLegacyAssistantRequest(request GenerateRequest, defaults GenerationDefaults, target assistantTarget, requestID string) ([]byte, int, error) {
	contents, err := encodeContents(request.Contents)
	if err != nil {
		return nil, 0, err
	}
	level, err := assistantThinkingLevel(request.Config, defaults)
	if err != nil {
		return nil, 0, err
	}
	wire := make([]any, 29)
	wire[0] = contents
	wire[5] = int64(1)
	wire[7] = wireModelName(assistantBaseModelID(request.Model))
	if system := SystemText(request.System); system != "" {
		wire[8] = system
	}
	wire[11] = target.applet
	wire[13] = []any{int64(2), nil, int64(2)}
	if !target.created() {
		wire[5] = int64(2)
		wire[13] = []any{int64(2)}
	}
	if target.fresh {
		wire[22] = int64(1)
	} else if !target.created() && target.trajectory != "" {
		wire[20] = target.trajectory
	}
	wire[15] = int64(1)
	wire[18] = []any{int64(1), nil, nil, level}
	wire[28] = requestID
	return marshalWAAArray(wire, assistantLegacyProofField)
}

// assistantAgentBinding 返回官网 StreamRunAgentTask 的 WAA proof 绑定原文：
// 将 contents 中各 Part（文本、内联 base64、Drive 文件 ID、上传附件为空串）以单个空格连接；
// 非空时返回 "<appletId> <parts>"，为空时返回 "<appletId>"
func assistantAgentBinding(applet string, contents []Content) string {
	values := make([]string, 0)
	for _, content := range contents {
		for _, part := range content.Parts {
			switch {
			case part.Text != "":
				values = append(values, part.Text)
			case part.InlineData != nil:
				if raw := part.InlineData.RawBase64(); raw != nil {
					values = append(values, string(raw))
				} else {
					values = append(values, base64.StdEncoding.EncodeToString(part.InlineData.Bytes()))
				}
			case part.File != nil:
				values = append(values, part.File.ID)
			default:
				values = append(values, "")
			}
		}
	}
	parts := strings.Join(values, " ")
	if parts == "" {
		return applet
	}
	return applet + " " + parts
}

// applyAssistantBenefitTier 为写代码助手的生成与取消请求写入账户权益请求头
func (c *Client) applyAssistantBenefitTier(accountID string, header http.Header) {
	c.tierMu.RLock()
	tier := c.tiers[strings.TrimSpace(accountID)]
	c.tierMu.RUnlock()
	if value := tier.RequestHeaderValue(); value != "" {
		header.Set("X-AIStudio-G1-Tier", value)
	}
}

// assistantContext 返回请求的系统提示词与函数声明 JSON，tool choice 为 none 时没有函数声明
func assistantContext(request GenerateRequest) (string, string, error) {
	if len(request.Tools.Functions) == 0 || request.Tools.ToolConfig.Mode == "none" {
		return SystemText(request.System), "", nil
	}
	declarations, err := scriptJSON(request.Tools.Functions)
	return SystemText(request.System), declarations, err
}

// assistantContextDigest 返回请求的系统提示词与函数声明的 SHA-256 十六进制摘要
func assistantContextDigest(request GenerateRequest) (string, error) {
	system, declarations, err := assistantContext(request)
	sum := sha256.Sum256([]byte(system + "\x00" + declarations))
	return fmt.Sprintf("%x", sum), err
}

// assistantToolPrompt 改写写代码助手的一轮请求，返回改写后的请求与是否用了说明文件
// 前 transcriptEnd 轮转录，只提交 start 起的对话轮
// file 为真或自定义指令超过 assistantInstructionLimit 字节时用说明文件，context 为真时说明文件含系统提示词
// 转录与说明文件的格式依据见 docs/build.md「对话历史转录」「说明文件」
func assistantToolPrompt(request GenerateRequest, transcriptEnd int, start int, file bool, context bool) (GenerateRequest, bool, error) {
	system, declarations, err := assistantContext(request)
	if err != nil {
		return request, false, err
	}
	forbidden := assistantWorkspaceTools
	if request.Tools.GoogleSearch != nil {
		forbidden = forbidden[:len(forbidden)-1]
	}
	if declarations != "" {
		forbidden = slices.DeleteFunc(slices.Clone(forbidden), func(name string) bool { return name == assistantQuestionTool })
	}
	prompt := fmt.Sprintf(assistantWorkspaceRule, strings.Join(forbidden, ", "))
	if request.Tools.GoogleSearch != nil {
		prompt += assistantSearchRule
	}
	turns, err := assistantEncodedTurns(request.Contents, transcriptEnd, start)
	if err != nil {
		return request, false, err
	}
	var transcript string
	var attachments []Part
	if transcriptEnd > 0 {
		transcript, attachments = assistantTranscript(request.Contents[:transcriptEnd], turns[:transcriptEnd], assistantHistoryOpen, assistantHistoryClose)
	}
	tools := ""
	if declarations != "" {
		tools = "\n\n" + fmt.Sprintf(assistantToolProtocol, declarations)
	}
	instructions := prompt + tools
	if transcriptEnd > 0 {
		instructions += "\n\n" + fmt.Sprintf(assistantHistoryRule, "these instructions", "")
	}
	if system != "" {
		instructions += "\n\n" + system
	}
	if transcriptEnd > 0 {
		instructions += "\n\n" + transcript
	}
	file = file || len(instructions) > assistantInstructionLimit
	latest := "your instructions"
	var sections []string
	if file {
		instructions = prompt + tools + "\n\n" + assistantInstructionsRule
		filed := len(instructions) > assistantInstructionLimit
		if filed {
			instructions = prompt + "\n\n" + assistantFileToolProtocol + "\n\n" + assistantInstructionsRule
		}
		if context && system != "" {
			sections = append(sections, assistantInstructionsSystem+system)
		}
		if context && filed {
			sections = append(sections, assistantInstructionsFunctions+declarations)
		}
		if transcriptEnd > 0 {
			sections = append(sections, fmt.Sprintf(assistantHistoryRule, "this file", "after this file "), transcript)
		}
		latest = "the instructions file"
	}
	request.System = []string{instructions}
	var contents []Content
	if start < len(turns) && assistantPartsTooLong(request.Contents[start:]) {
		message, messageAttachments := assistantTranscript(request.Contents[start:], turns[start:], assistantMessageOpen, assistantMessageClose)
		parts := make([]Part, 0, 2+len(messageAttachments))
		parts = append(parts, Part{InlineData: &Blob{MIME: "text/plain", Data: []byte(assistantMessageRule + "\n\n" + message)}})
		parts = append(parts, messageAttachments...)
		parts = append(parts, Part{Text: assistantMessagePrompt})
		contents = []Content{{Role: RoleUser, Parts: parts}}
	} else {
		contents = make([]Content, 0, len(turns)-start+1)
		for _, parts := range turns[start:] {
			contents = append(contents, Content{Role: RoleUser, Parts: parts})
		}
		if len(contents) == 0 {
			contents = append(contents, Content{Role: RoleUser, Parts: []Part{{Text: fmt.Sprintf(assistantLatestPrompt, latest)}}})
		}
	}
	if start == transcriptEnd && len(attachments) > 0 {
		contents[0].Parts = append(attachments, contents[0].Parts...)
	}
	if len(sections) > 0 {
		instructionsFile := Part{InlineData: &Blob{MIME: "text/plain", Data: []byte(strings.Join(sections, "\n\n"))}}
		contents[0].Parts = append([]Part{instructionsFile}, contents[0].Parts...)
	}
	request.Contents = contents
	return request, file, nil
}

// assistantEncodedTurns 关联函数调用与结果并按前置调用顺序重排（兼顾单轮多结果与连续 RoleTool 轮）
// 多调用批次仅返回部分结果时附带 <=512 字节的调用参数，最后把相邻调用与结果合并为代码块
func assistantEncodedTurns(contents []Content, transcriptEnd int, start int) ([][]Part, error) {
	type alignedPart struct {
		part    Part
		slot    int
		matched *FunctionCall
		gapped  bool
	}
	type alignedTurn struct {
		role      Role
		parts     []alignedPart
		firstSlot int
	}
	const maxGappedArgBytes = 512
	aligned := make([]alignedTurn, len(contents))
	var batch []FunctionCall
	var used []bool
	var batchTurns []int
	matchCall := func(result *FunctionResult) int {
		matched := -1
		if result.ID != "" {
			for i, call := range batch {
				if !used[i] && call.ID == result.ID {
					matched = i
					break
				}
			}
		}
		if matched < 0 {
			only := -1
			remaining := 0
			for i := range batch {
				if !used[i] {
					only = i
					remaining++
				}
			}
			if remaining == 1 && (result.Name == "" || result.Name == batch[only].Name) {
				matched = only
			}
		}
		if matched < 0 && result.Name != "" {
			for i, call := range batch {
				if !used[i] && call.Name == result.Name {
					matched = i
					break
				}
			}
		}
		if matched >= 0 {
			used[matched] = true
		}
		return matched
	}
	finalizeBatch := func() {
		if len(batchTurns) == 0 {
			batch, used = nil, nil
			return
		}
		matchedCount := 0
		for _, ok := range used {
			if ok {
				matchedCount++
			}
		}
		if len(batch) > 1 && matchedCount < len(batch) {
			for _, idx := range batchTurns {
				for pIdx := range aligned[idx].parts {
					if aligned[idx].parts[pIdx].matched != nil {
						aligned[idx].parts[pIdx].gapped = true
					}
				}
			}
		}
		// 按 transcriptEnd 与 start 划段，段内全部 RoleTool 轮按调用顺序重排并放回原位，夹在中间的 RoleUser 轮留在原位
		segmentOf := func(index int) int {
			switch {
			case index < transcriptEnd:
				return 0
			case index < start:
				return 1
			default:
				return 2
			}
		}
		for pos := 0; pos < len(batchTurns); {
			if aligned[batchTurns[pos]].role != RoleTool {
				pos++
				continue
			}
			seg := segmentOf(batchTurns[pos])
			var indices []int
			var turns []alignedTurn
			for pos < len(batchTurns) && aligned[batchTurns[pos]].role == RoleTool && segmentOf(batchTurns[pos]) == seg {
				idx := batchTurns[pos]
				indices = append(indices, idx)
				turns = append(turns, aligned[idx])
				pos++
			}
			if len(turns) > 1 {
				slices.SortStableFunc(turns, func(a, b alignedTurn) int {
					return cmp.Compare(a.firstSlot, b.firstSlot)
				})
				for i, idx := range indices {
					aligned[idx] = turns[i]
				}
			}
		}
		batch, used, batchTurns = nil, nil, nil
	}
	prevAssistant := false
	for index, content := range contents {
		if content.Role == RoleAssistant {
			if !prevAssistant {
				finalizeBatch()
			}
			prevAssistant = true
			parts := make([]alignedPart, len(content.Parts))
			for pIdx, part := range content.Parts {
				if part.FunctionCall != nil {
					batch = append(batch, *part.FunctionCall)
					used = append(used, false)
				}
				parts[pIdx] = alignedPart{part: part, slot: -1}
			}
			aligned[index] = alignedTurn{role: content.Role, parts: parts, firstSlot: -1}
			continue
		}
		prevAssistant = false
		hasResult := slices.ContainsFunc(content.Parts, func(part Part) bool { return part.FunctionResult != nil })
		if content.Role == RoleUser && !hasResult {
			parts := make([]alignedPart, len(content.Parts))
			for pIdx, part := range content.Parts {
				parts[pIdx] = alignedPart{part: part, slot: -1}
			}
			aligned[index] = alignedTurn{role: content.Role, parts: parts, firstSlot: -1}
			continue
		}
		parts := make([]alignedPart, 0, len(content.Parts))
		firstSlot := len(batch)
		for pIdx, part := range content.Parts {
			if part.FunctionResult == nil {
				parts = append(parts, alignedPart{part: part, slot: -1})
				continue
			}
			slot := matchCall(part.FunctionResult)
			if slot < 0 {
				transcript, err := ToolPartTranscript(part)
				if err != nil {
					return nil, fmt.Errorf("contents[%d]: part %d: %w", index, pIdx, err)
				}
				parts = append(parts, alignedPart{part: Part{Text: transcript}, slot: -1})
				continue
			}
			matchedCall := batch[slot]
			if part.FunctionResult.Name == "" {
				named := *part.FunctionResult
				named.Name = matchedCall.Name
				part.FunctionResult = &named
			}
			if slot < firstSlot {
				firstSlot = slot
			}
			parts = append(parts, alignedPart{part: part, slot: slot, matched: &matchedCall})
		}
		// 单轮内全部 FunctionResult（各自携带紧随其后的非文本媒体附件）按调用槽位重排，非结果文本留在原位
		if len(batch) > 1 && hasResult {
			type resultGroup struct {
				slot  int
				items []alignedPart
			}
			type slotEntry struct {
				isGroup bool
				part    alignedPart
			}
			var entries []slotEntry
			var groups []resultGroup
			for pos := 0; pos < len(parts); {
				if parts[pos].part.FunctionResult == nil {
					entries = append(entries, slotEntry{part: parts[pos]})
					pos++
					continue
				}
				slot := parts[pos].slot
				group := []alignedPart{parts[pos]}
				pos++
				for pos < len(parts) {
					next := parts[pos].part
					if next.Thought || next.FunctionResult != nil || next.FunctionCall != nil || next.textOnly() || !next.payload() {
						break
					}
					group = append(group, parts[pos])
					pos++
				}
				groups = append(groups, resultGroup{slot: slot, items: group})
				entries = append(entries, slotEntry{isGroup: true})
			}
			if len(groups) > 1 {
				slices.SortStableFunc(groups, func(a, b resultGroup) int {
					return cmp.Compare(a.slot, b.slot)
				})
				reordered := make([]alignedPart, 0, len(parts))
				groupIndex := 0
				for _, entry := range entries {
					if entry.isGroup {
						reordered = append(reordered, groups[groupIndex].items...)
						groupIndex++
					} else {
						reordered = append(reordered, entry.part)
					}
				}
				parts = reordered
			}
		}
		aligned[index] = alignedTurn{role: content.Role, parts: parts, firstSlot: firstSlot}
		if hasResult || content.Role == RoleTool {
			batchTurns = append(batchTurns, index)
		}
	}
	finalizeBatch()
	turns := make([][]Part, len(aligned))
	for index, turn := range aligned {
		if index >= transcriptEnd && index < start {
			continue
		}
		parts := make([]Part, 0, len(turn.parts))
		fence := ""
		var block []any
		flush := func() error {
			if len(block) == 0 {
				return nil
			}
			encoded, err := scriptJSON(block)
			if err != nil {
				return fmt.Errorf("contents[%d]: %w", index, err)
			}
			parts = append(parts, Part{Text: fence + "\n" + encoded + "\n```"})
			block = nil
			return nil
		}
		for _, item := range turn.parts {
			next, entry := "", any(nil)
			switch {
			case item.part.FunctionCall != nil:
				next, entry = assistantCallFence, assistantCall{Name: item.part.FunctionCall.Name, Arguments: transcriptJSON(item.part.FunctionCall.Arguments)}
			case item.part.FunctionResult != nil:
				res := assistantResult{Name: item.part.FunctionResult.Name, Response: transcriptJSON(item.part.FunctionResult.Content)}
				if item.gapped && item.matched != nil && !isJSONNull(item.matched.Arguments) && len(item.matched.Arguments) <= maxGappedArgBytes {
					res.Arguments = transcriptJSON(item.matched.Arguments)
				}
				next, entry = assistantResultFence, res
			}
			if next != fence {
				if err := flush(); err != nil {
					return nil, err
				}
				fence = next
			}
			if entry == nil {
				parts = append(parts, item.part)
				continue
			}
			block = append(block, entry)
		}
		if err := flush(); err != nil {
			return nil, err
		}
		turns[index] = parts
	}
	return turns, nil
}

// assistantTranscript 按 open/close 包住 contents 转录为文本并收集附件
// 各轮取 turns 同位置改写后的 Part，忽略思考与空 Part，附件编为 [attachment N] 并成对返回编号文本与附件 Part
func assistantTranscript(contents []Content, turns [][]Part, open string, close string) (string, []Part) {
	var transcript strings.Builder
	var attachments []Part
	transcript.WriteString(open)
	for index, content := range contents {
		tag := "user_turn"
		if content.Role == RoleAssistant {
			tag = "assistant_turn"
		}
		var texts []string
		for _, part := range turns[index] {
			switch {
			case part.Thought || !part.payload():
			case part.textOnly():
				texts = append(texts, part.Text)
			default:
				label := fmt.Sprintf(assistantAttachmentLabel, len(attachments)/2+1)
				attachments = append(attachments, Part{Text: label}, part)
				texts = append(texts, label)
			}
		}
		fmt.Fprintf(&transcript, assistantHistoryTurn, tag, strings.Join(texts, "\n"), tag)
	}
	transcript.WriteString(close)
	return transcript.String(), attachments
}

// assistantTurn 是一轮写代码助手请求提交的目标与改写后的请求
