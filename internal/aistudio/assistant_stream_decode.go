package aistudio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// AssistantStreamDecoder 按 docs/build.md「任务流」把写代码助手的步骤快照流解码为增量事件
// 单流独占，非并发安全
type AssistantStreamDecoder struct {
	// Legacy 为 true 时解码 StreamCodeAssistantOfflineGeneration（步骤在 msg[2]）；
	// 为 false 时解码 agency StreamRunAgentTask（步骤在 msg[0]）
	Legacy bool
	// Functions 是请求声明的函数名，不为空时正文中的调用代码块解码为函数调用
	Functions []string
	// Reopen 在流分段（hasMore）或回复完成前正常结束时重连同一任务
	Reopen func() (io.ReadCloser, error)
	// OnMeta 在 agency 流收到 trajectory、游标、交互 ID 或首个用户步骤号时通知调用方
	OnMeta        func(trajectory string, cursor int64, interactionID string, cancelStep *int64)
	emitted       map[int64][]string
	usage         map[int64]Usage
	searched      map[int64]bool
	grounding     *GroundingMetadata
	trajectory    string
	cursor        int64
	interactionID string
	hasMore       bool
	cancelStep    *int64
	// pendingErr 暂存不带详情的泛化失败步骤，以便继续读取紧随其后的详因错误步骤
	pendingErr *RPCError
	// searches 是已完成的 search_web 的查询与摘要，供下一轮补回对话历史
	searches []string
	// held 是扣下的正文：可能的代码块围栏开头，或尚未结束的调用候选代码块
	held string
	// block 表示 held 以调用候选代码块开头；other 表示正处在其他代码块内，otherFence 为其开围栏反引号数
	// lineCols 追踪当前正文距最近换行的缩进列数（>3 表示不在行首）
	block      bool
	other      bool
	otherFence int
	lineCols   int
	// called 表示已输出函数调用，malformed 表示 function_calls 代码块无法解码，invalidTool 表示声明了客户端函数时模型调用了被禁止的工作区内置工具
	called      bool
	malformed   bool
	invalidTool bool
	lastStep    int64
	wroteText   bool
	finished    bool
	// answered 仅用于 legacy StreamCodeAssistantOfflineGeneration：表示最近解码的步骤已完成、含正文且无工具动作，即本轮回复结束
	answered bool
	// stopped 表示不再读取本任务后续步骤：函数调用之后模型继续输出正文、上游后续步骤失败，或模型调用了被禁止的工作区工具、交回的提问缺少调用块
	stopped bool
	// failed 表示上游任务以失败步骤结束，不再需要取消
	failed bool
}

// DecodeAssistantStream 解码 StreamRunAgentTask 或 StreamCodeAssistantOfflineGeneration 的响应并把事件交给 emit
// 响应带 hasMore 或消息列表在回复完成前正常结束时经 Reopen 重连任务流继续读取
// 停止读取与以已有内容结束本轮的条件见 docs/build.md「任务流」
func DecodeAssistantStream(source io.Reader, decoder *AssistantStreamDecoder, emit func(Event) error) error {
	err := decodeAssistantMessages(source, decoder, emit)
	for reopened := 0; err == nil && !decoder.stopped && decoder.pendingErr == nil && decoder.Reopen != nil; reopened++ {
		if !decoder.hasMore && (decoder.finished || reopened >= 1) {
			break
		}
		if reopened >= 3 {
			break
		}
		decoder.hasMore = false
		decoder.answered = false
		var next io.ReadCloser
		next, err = decoder.Reopen()
		if err != nil {
			break
		}
		err = errors.Join(decodeAssistantMessages(next, decoder, emit), next.Close())
	}
	if err != nil {
		return err
	}
	events, err := decoder.End()
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}

func (d *AssistantStreamDecoder) streamMethod() string {
	if d.Legacy {
		return assistantLegacyStreamMethod
	}
	return assistantStreamMethod
}

// decodeAssistantMessages 读取一条任务流的消息列表与流尾状态
func decodeAssistantMessages(source io.Reader, decoder *AssistantStreamDecoder, emit func(Event) error) error {
	method := decoder.streamMethod()
	reader := &streamReadRecorder{source: source}
	stream := json.NewDecoder(newSparseJSONReader(reader))
	stream.UseNumber()
	index := 0
	fail := func(path string, detail string) error {
		return reader.failure(method, index, &ProtocolEvidenceError{Method: method, Path: path, Detail: detail})
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return fail("$", "根值不是数组")
	}
	if !stream.More() {
		return fail("$", "根数组缺少消息列表")
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return fail("$[0]", "消息列表不是数组")
	}
	for ; !decoder.answered && !decoder.stopped && stream.More(); index++ {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			return fail(fmt.Sprintf("$[0][%d]", index), err.Error())
		}
		events, err := decoder.Decode(raw, fmt.Sprintf("$[0][%d]", index))
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := emit(event); err != nil {
				return err
			}
		}
	}
	if !decoder.answered && !decoder.stopped {
		if token, err := stream.Token(); err != nil || token != json.Delim(']') {
			return fail("$[0]", "消息列表没有正常结束")
		}
		for stream.More() {
			var raw json.RawMessage
			if err := stream.Decode(&raw); err != nil {
				return fail("$", err.Error())
			}
			if err := trailerError(method, raw); err != nil {
				return err
			}
		}
		_, _ = stream.Token()
		if !decoder.Legacy {
			_, _ = io.Copy(io.Discard, source)
		}
	}
	return reader.failure(method, index, nil)
}

func (d *AssistantStreamDecoder) notifyMeta() {
	if d.OnMeta != nil {
		d.OnMeta(d.trajectory, d.cursor, d.interactionID, d.cancelStep)
	}
}

// Decode 解码一条任务流消息：
// agency 模式为 [[步骤...], trajectory ID, 游标字符串, hasMore, [交互 ID, 游标字符串]]；
// legacy 模式为 [null, null, [步骤...], trajectory ID]
func (d *AssistantStreamDecoder) Decode(raw json.RawMessage, path string) ([]Event, error) {
	if d.emitted == nil {
		d.emitted = make(map[int64][]string)
		d.usage = make(map[int64]Usage)
		d.searched = make(map[int64]bool)
	}
	method := d.streamMethod()
	message, err := rawArray(raw, path, raw)
	if err != nil {
		return nil, withMethod(err, method)
	}
	stepsIndex := 0
	if d.Legacy {
		stepsIndex = 2
	} else {
		metaChanged := false
		if trajRaw := rawAt(message, 1); !isJSONNull(trajRaw) {
			traj, err := rawString(trajRaw, path+"[1]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if traj != "" && traj != d.trajectory {
				d.trajectory = traj
				metaChanged = true
			}
		}
		if cursorRaw := rawAt(message, 2); !isJSONNull(cursorRaw) {
			cursor, err := rawInt64(cursorRaw, path+"[2]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if cursor > d.cursor {
				d.cursor = cursor
				metaChanged = true
			}
		}
		if moreRaw := rawAt(message, 3); !isJSONNull(moreRaw) {
			more, err := rawBool(moreRaw, path+"[3]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if more {
				d.hasMore = true
			}
		}
		if pairRaw := rawAt(message, 4); !isJSONNull(pairRaw) {
			pair, err := rawArray(pairRaw, path+"[4]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if idRaw := rawAt(pair, 0); !isJSONNull(idRaw) {
				id, err := rawString(idRaw, path+"[4][0]", raw)
				if err != nil {
					return nil, withMethod(err, method)
				}
				if id != "" && id != d.interactionID {
					d.interactionID = id
					metaChanged = true
				}
			}
			if pairCursorRaw := rawAt(pair, 1); !isJSONNull(pairCursorRaw) {
				pairCursor, err := rawInt64(pairCursorRaw, path+"[4][1]", raw)
				if err != nil {
					return nil, withMethod(err, method)
				}
				if pairCursor > d.cursor {
					d.cursor = pairCursor
					metaChanged = true
				}
			}
		}
		if metaChanged {
			d.notifyMeta()
		}
	}
	stepsRaw := rawAt(message, stepsIndex)
	if isJSONNull(stepsRaw) {
		return nil, nil
	}
	stepsPath := fmt.Sprintf("%s[%d]", path, stepsIndex)
	steps, err := rawArray(stepsRaw, stepsPath, raw)
	if err != nil {
		return nil, withMethod(err, method)
	}
	var events []Event
	for stepIndex, stepRaw := range steps {
		stepPath := fmt.Sprintf("%s[%d]", stepsPath, stepIndex)
		stepEvents, err := d.decodeStep(stepRaw, stepPath, raw)
		if err != nil {
			return nil, err
		}
		events = append(events, stepEvents...)
		if d.stopped {
			break
		}
	}
	return events, nil
}

// decodeStep 按 docs/build.md「任务流」解码单个步骤快照
// 槽位（field N 对应 N-1）：[0]=对话轮、[5]=失败原因、[9]=工具动作、[11]=步骤序号、[12]=状态(1..4)、[15]=用量
// 状态：1 完成、2 进行中、3 出错后继续、4 失败；agency 首个用户步骤记下 number-1 作取消步骤号
func (d *AssistantStreamDecoder) decodeStep(raw json.RawMessage, path string, evidence json.RawMessage) ([]Event, error) {
	method := d.streamMethod()
	d.answered = false
	step, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	var number int64
	hasNumber := false
	if numberRaw := rawAt(step, 11); !isJSONNull(numberRaw) {
		number, err = rawInt64(numberRaw, path+"[11]", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		hasNumber = true
	} else if d.Legacy {
		return nil, withMethod(&ProtocolEvidenceError{Method: method, Path: path + "[11]", Detail: "缺少步骤序号", Raw: cloneRaw(evidence)}, method)
	}
	status, err := rawInt64(rawAt(step, 12), path+"[12]", evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	if failure := rawAt(step, 5); !isJSONNull(failure) {
		failed, hasDetail, err := decodeAssistantFailure(method, failure, path+"[5]", evidence)
		var feedback *PromptFeedbackError
		if err != nil && !errors.As(err, &feedback) {
			return nil, err
		}
		if status == 3 {
			return nil, nil
		}
		d.failed = true
		if d.called {
			d.stopped = true
			return nil, nil
		}
		if feedback != nil {
			d.pendingErr = nil
			return nil, feedback
		}
		if hasDetail || d.Legacy {
			d.pendingErr = nil
			return nil, failed
		}
		d.pendingErr = failed
		return nil, nil
	}
	// StreamRunAgentTask 在本轮正常结束时以序号为 null、状态为 1 的空步骤携带最终游标；继续读完流尾 ]] 与 EOF，不提前断流
	if !d.Legacy && !hasNumber && status == 1 && isJSONNull(rawAt(step, 0)) && isJSONNull(rawAt(step, 9)) {
		return nil, nil
	}
	if usageRaw := rawAt(step, 15); !isJSONNull(usageRaw) && status == 1 {
		usage, err := decodeAssistantUsage(method, usageRaw, path+"[15]", evidence)
		if err != nil {
			return nil, err
		}
		d.usage[number] = usage
	}
	var events []Event
	contentsRaw := rawAt(step, 0)
	if !isJSONNull(contentsRaw) {
		contents, err := rawArray(contentsRaw, path+"[0]", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		partOffset := 0
		for contentIndex, contentRaw := range contents {
			contentPath := fmt.Sprintf("%s[0][%d]", path, contentIndex)
			content, err := rawArray(contentRaw, contentPath, evidence)
			if err != nil {
				return nil, withMethod(err, method)
			}
			role, err := rawString(rawAt(content, 1), contentPath+"[1]", evidence)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if role == "user" {
				if !d.Legacy && d.cancelStep == nil && hasNumber && number > 0 {
					stepIndex := number - 1
					d.cancelStep = &stepIndex
					d.notifyMeta()
				}
				continue
			}
			if role != "model" {
				continue
			}
			parts, err := rawArray(rawAt(content, 0), contentPath+"[0]", evidence)
			if err != nil {
				return nil, withMethod(err, method)
			}
			for partIndex, partRaw := range parts {
				partEvents, err := d.decodePart(number, partOffset+partIndex, partRaw, fmt.Sprintf("%s[0][%d]", contentPath, partIndex), evidence)
				if err != nil {
					return nil, err
				}
				events = append(events, partEvents...)
			}
			partOffset += len(parts)
			if status == 1 {
				d.finished = true
				if d.Legacy && d.wroteText && !d.called && !d.malformed && !d.invalidTool && isJSONNull(rawAt(step, 9)) {
					d.answered = true
				}
			}
		}
	}
	invalidAction := false
	missingCallQuestion := false
	if actionRaw := rawAt(step, 9); !isJSONNull(actionRaw) && status == 1 && !d.searched[number] {
		action, err := rawArray(actionRaw, path+"[9]", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		if err := d.decodeSearch(action, path+"[9]", evidence); err != nil {
			return nil, err
		}
		if !d.stopped {
			questionEvents, isQuestion, err := d.decodeQuestion(action, path+"[9]", evidence)
			if err != nil {
				return nil, err
			}
			events = append(events, questionEvents...)
			invalidAction = !isQuestion && isJSONNull(rawAt(action, 18)) && len(questionEvents) == 0
			missingCallQuestion = isQuestion && len(questionEvents) == 0
		}
		d.searched[number] = true
	}
	if invalidAction && len(d.Functions) > 0 && !d.called {
		d.invalidTool = true
		d.stopped = true
	} else if missingCallQuestion && len(d.Functions) > 0 && !d.called && !d.block {
		d.malformed = true
		d.stopped = true
	}
	return events, nil
}

// decodeAssistantFailure 按 docs/build.md「写代码助手错误处理」解码错误步骤 field 6
// field 1 为错误文字，field 2 详情依次为消息/调试/内部详情/通用额度/每用户额度/原因码/键值元数据
// 验证门控映射为 HTTP 403(code 7)，额度错误为 429(code 8)，其余为 502；第二返回值表示是否含详情
func decodeAssistantFailure(method string, raw json.RawMessage, path string, evidence json.RawMessage) (*RPCError, bool, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, false, withMethod(err, method)
	}
	message, err := rawString(rawAt(values, 0), path+"[0]", evidence)
	if err != nil {
		return nil, false, withMethod(err, method)
	}
	if strings.HasPrefix(message, "The prompt could not be submitted") {
		return nil, true, &PromptFeedbackError{Reason: "prohibited_content", Message: message, Raw: cloneRaw(raw)}
	}
	failure := &RPCError{Method: method, StatusCode: http.StatusBadGateway, Message: "生成步骤失败: " + message}
	denied := camoufoxnative.DenialForMessage(message) != nil
	if denied {
		failure.StatusCode, failure.Code, failure.Message = http.StatusForbidden, 7, message
	} else if assistantQuotaMessage(message) {
		failure.StatusCode, failure.Code = http.StatusTooManyRequests, 8
	}
	detailRaw := rawAt(values, 1)
	if isJSONNull(detailRaw) {
		return failure, false, nil
	}
	detail, err := rawArray(detailRaw, path+"[1]", evidence)
	if err != nil {
		return nil, false, withMethod(err, method)
	}
	for index := range 3 {
		if text := rawAt(detail, index); !isJSONNull(text) {
			value, err := rawString(text, fmt.Sprintf("%s[1][%d]", path, index), evidence)
			if err != nil {
				return nil, false, withMethod(err, method)
			}
			if value != "" && value != message && !denied {
				failure.Message += "；" + value
			}
		}
	}
	for _, index := range []int{3, 4} {
		if flag := rawAt(detail, index); !isJSONNull(flag) {
			quota, err := rawBool(flag, fmt.Sprintf("%s[1][%d]", path, index), evidence)
			if err != nil {
				return nil, false, withMethod(err, method)
			}
			if quota {
				failure.StatusCode, failure.Code = http.StatusTooManyRequests, 8
				if index == 4 {
					failure.PerUserQuota = true
				}
			}
		}
	}
	if reasonRaw := rawAt(detail, 5); !isJSONNull(reasonRaw) {
		reason, err := rawString(reasonRaw, path+"[1][5]", evidence)
		if err != nil {
			return nil, false, withMethod(err, method)
		}
		if reason == "ACCOUNT_VERIFICATION_REQUIRED" {
			failure.StatusCode, failure.Code = http.StatusForbidden, 7
			if camoufoxnative.DenialForMessage(message) != nil {
				failure.Message = message
			} else if message != "" {
				failure.Message = "Your account must be verified before it can continue using the Gemini API. " + message
			} else {
				failure.Message = "Your account must be verified before it can continue using the Gemini API."
			}
		}
	}
	if metaRaw := rawAt(detail, 6); !isJSONNull(metaRaw) {
		if entries, err := rawArray(metaRaw, path+"[1][6]", evidence); err == nil {
			for idx, entryRaw := range entries {
				entry, err := rawArray(entryRaw, fmt.Sprintf("%s[1][6][%d]", path, idx), evidence)
				if err != nil {
					continue
				}
				k, kErr := rawString(rawAt(entry, 0), fmt.Sprintf("%s[1][6][%d][0]", path, idx), evidence)
				v, vErr := rawString(rawAt(entry, 1), fmt.Sprintf("%s[1][6][%d][1]", path, idx), evidence)
				if kErr == nil && vErr == nil && k != "" {
					if failure.Metadata == nil {
						failure.Metadata = map[string]string{}
					}
					failure.Metadata[k] = v
				}
			}
		}
	}
	return failure, true, nil
}

// assistantQuotaMessage 判断写代码助手步骤失败消息是否包含额度超限提示文案
func assistantQuotaMessage(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "quota exceeded") ||
		strings.Contains(lower, "generate_content_tokens_per_model_per_user") ||
		strings.Contains(lower, "https://one.google.com/ai")
}

// decodePart 返回模型 part 文本相对上一次快照新增的部分
func (d *AssistantStreamDecoder) decodePart(step int64, index int, raw json.RawMessage, path string, evidence json.RawMessage) ([]Event, error) {
	method := d.streamMethod()
	part, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	textRaw := rawAt(part, 1)
	if isJSONNull(textRaw) {
		return nil, nil
	}
	text, err := rawString(textRaw, path+"[1]", evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	thought, err := optionalField(part, 12, path, evidence, rawBool)
	if err != nil {
		return nil, withMethod(err, method)
	}
	emitted := d.emitted[step]
	for len(emitted) <= index {
		emitted = append(emitted, "")
	}
	previous := emitted[index]
	if !strings.HasPrefix(text, previous) {
		return nil, &ProtocolEvidenceError{Method: method, Path: path + "[1]", Detail: "步骤正文不是上一次快照的延续", Raw: cloneRaw(raw)}
	}
	emitted[index] = text
	d.emitted[step] = emitted
	delta := text[len(previous):]
	if delta == "" {
		return nil, nil
	}
	if thought {
		return []Event{{Kind: EventReasoning, Text: delta, Thought: true}}, nil
	}
	if d.wroteText && previous == "" && step != d.lastStep {
		delta = "\n\n" + delta
	}
	d.wroteText = true
	d.lastStep = step
	return d.text(delta), nil
}

// noteLine 按已消耗正文更新行首缩进列数：换行清零，行首空格累加，遇到非空格或超过 3 列记为 4
