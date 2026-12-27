package camoufoxnative

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

// GenerateTurn 描述在页面界面运行的一轮 GenerateContent 请求
//   - Body[ProofStart:ProofEnd]：待替换为页面为 Digest 现算 proof 的 JSON 字段切片
//   - Digest：binding 的 SHA-256 十六进制串
//   - Result：末轮为函数结果时粘贴进函数调用块的文本，普通对话为空
type GenerateTurn struct {
	Body []byte
	// Contents 可选：已归一化的每轮对话指纹（内联媒体与转 Drive 引用同形），为空时由 Body 解析
	Contents   []json.RawMessage
	ProofStart int
	ProofEnd   int
	Digest     string
	Result     string
	// Step 在进入每个界面步骤与页面发出 GenerateContent 时回调
	Step func(GenerateStep)
}

// GenerateStep 是界面运行一轮 GenerateContent 所在的界面步骤，取值为步骤说明
type GenerateStep string

const (
	StepAcquireTab GenerateStep = "取得标签页"
	StepLockInput  GenerateStep = "等待其他请求的界面操作"
	// StepSelectTab 选中标签页并等上一轮生成结束
	StepSelectTab    GenerateStep = "选中标签页"
	StepNewChat      GenerateStep = "新开对话"
	StepPastePrompt  GenerateStep = "粘贴提示词"
	StepWaitRunnable GenerateStep = "等待 Run 可点"
	StepClickRun     GenerateStep = "点击 Run"
	StepClickRerun   GenerateStep = "点击 Rerun"
	StepPasteResult  GenerateStep = "粘贴函数结果"
	StepClickSubmit  GenerateStep = "点击提交"
	StepWaitSent     GenerateStep = "等待页面发出请求"
	// StepSent 页面已发出 GenerateContent，此后等待响应头
	StepSent GenerateStep = "页面已发出请求"
)

// 界面运行各步骤的等待上限
const (
	// chatAcquireTimeout 是取得界面对话标签页并提高其刷新帧率的上限，与新标签页载入官网页面时等输入框出现的上限相同
	chatAcquireTimeout = 2 * time.Minute
	// inputLockTimeout 是等待其他请求界面操作结束的上限，与重新载入页面期间持有界面输入时等输入框出现的上限相同
	inputLockTimeout = 2 * time.Minute
	// turnInputTimeout 是一轮界面输入从选中标签页到点击结束的上限，覆盖其中等上一轮生成结束、新开对话各步的上限之和与页面忙碌时的等待
	turnInputTimeout = time.Minute
	// pageSendTimeout 是页面进入运行后发出 GenerateContent 的上限，与载入页面时等官网 WAA service 与 WAA 程序图片请求的上限相同
	pageSendTimeout = 30 * time.Second
	// functionTabReserveDuration 是函数调用完成后为回传函数结果保留标签页不被其他对话抢占的时长
	functionTabReserveDuration = 2 * time.Minute
)

func (turn GenerateTurn) report(step GenerateStep) {
	if turn.Step != nil {
		turn.Step(step)
	}
}

func stepTimeout(step GenerateStep, limit time.Duration) error {
	return fmt.Errorf("界面运行停在%s，%s 内没有完成", step, limit)
}

// chatTab 是运行界面对话的标签页，除 contextID、page 与 activeGen 外均由 worker.mu 保护
type chatTab struct {
	contextID string
	page      pageHandle
	// busy 表示标签页正在运行一轮对话
	busy bool
	// contents 是标签页上一轮成功完成的 GenerateContent 的 contents，页面没有对话或上一轮未成功完成时为空
	contents []json.RawMessage
	// rerunContents 是上一轮收到 200 响应头但在流完成前中止时的 contents，若页面最后一轮渲染了 Rerun 按钮则同对话重试时直接 Rerun 而不重新粘贴
	rerunContents []json.RawMessage
	// model 是标签页当前选中的官网模型（models/<id> 形式），用于减少重复切模型操作
	model string
	// desiredModel 是本标签页最近请求期望使用的官网模型，在页面空闲时间内异步切换
	desiredModel string
	// unselectable 记录在该标签页模型选择面板中未找到的官网模型，避免后续请求反复打开面板
	unselectable map[string]bool
	// resetting 表示一轮对话结束后正在后台新开对话、空闲切模型或页面正在原标签页重新载入
	resetting bool
	// idlePrepTimer 与 idlePrepGen 在标签页就绪或后台清空后短暂静置且无新请求到来时触发后台空闲准备（按需切模型、预装常驻拦截与预悬停 Run）
	idlePrepTimer *time.Timer
	idlePrepGen   uint64
	// idlePrepCancel 在前台请求需要标签页时取消正在进行的后台空闲准备
	idlePrepCancel context.CancelFunc
	// idleCloseTimer 与 idleCloseGen 在并发多出的非主标签页持续空闲 extraTabIdleDelay 后关闭并回收该标签页
	idleCloseTimer *time.Timer
	idleCloseGen   uint64
	// runHovered 表示空闲准备或后台新开对话后指针已沿微弧悬停在 Run 按钮上
	runHovered bool
	// unsent 表示输入框或函数响应输入框中留有已粘贴、页面没有发出的输入，下一轮全选后粘贴，原本要 Rerun 时先开新对话
	unsent bool
	// awaitingFunctionUntil 为函数调用回答完成后保留本标签页等待客户端回传函数结果的截止时刻
	awaitingFunctionUntil time.Time
	// activeGen 是本标签页当前正在进行的 Generate 会话
	activeGen atomic.Pointer[generateSession]
}

// extraTabIdleDelay 为并发多出的非主标签页空闲后关闭回收的等待时长
var extraTabIdleDelay = 5 * time.Minute

// resetYield 是后台新开对话最多推迟的时长，其间到达的请求先在空白标签页上操作界面
// resetYieldTaken 是空白标签页被取走、请求的界面操作结束后再等的时长
const (
	resetYield      = 3 * time.Second
	resetYieldTaken = 100 * time.Millisecond
)

// stopExtraTabTimer 停止非主标签页尚未触发的空闲回收定时器；调用方持有 worker.mu
func stopExtraTabTimer(tab *chatTab) {
	tab.idleCloseGen++
	if tab.idleCloseTimer != nil {
		tab.idleCloseTimer.Stop()
		tab.idleCloseTimer = nil
	}
}

// scheduleExtraTabReclaim 在非主标签页空闲时安排关闭回收；调用方须持有 worker.mu
// 若仍在函数结果预留期内，则在预留到期后再等待 extraTabIdleDelay 回收
func (worker *Worker) scheduleExtraTabReclaim(tab *chatTab) {
	if worker.closed || worker.client == nil || tab == nil || tab.contextID == worker.contextID || len(worker.chats) <= 1 ||
		tab.busy || tab.resetting {
		return
	}
	stopExtraTabTimer(tab)
	delay := extraTabIdleDelay
	if remaining := time.Until(tab.awaitingFunctionUntil); remaining > 0 {
		delay += remaining
	}
	gen := tab.idleCloseGen
	tab.idleCloseTimer = time.AfterFunc(delay, func() {
		worker.reclaimExtraTab(tab, gen)
	})
}

// reclaimExtraTab 在定时器到期且该非主标签页仍空闲无在途请求时将其移出 chats、关闭标签页并触发一次内存回收
func (worker *Worker) reclaimExtraTab(tab *chatTab, gen uint64) {
	worker.mu.Lock()
	if worker.closed || worker.client == nil || tab.idleCloseGen != gen || tab.busy || tab.resetting ||
		tab.contextID == worker.contextID || len(worker.chats) <= 1 {
		worker.mu.Unlock()
		return
	}
	if use := worker.tabs[tab.contextID]; use != nil && use.requests > 0 {
		tab.idleCloseTimer = nil
		worker.mu.Unlock()
		return
	}
	idx := slices.Index(worker.chats, tab)
	if idx < 0 {
		tab.idleCloseTimer = nil
		worker.mu.Unlock()
		return
	}
	stopIdlePrepare(tab)
	tab.idleCloseTimer = nil
	worker.chats = slices.Delete(worker.chats, idx, idx+1)
	worker.clearSelectedLocked(tab.contextID)
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	if err := worker.closeTab(tab.contextID); err != nil {
		slog.Warn("关闭空闲多余 Camoufox 标签页失败", "context", tab.contextID, "error", err)
		return
	}
	if worker.options.Headless && !worker.options.liveView {
		go worker.minimizeMemory()
	}
}

// stopIdlePrepare 停止标签页上尚未触发或进行中的后台空闲准备；调用方持有 worker.mu
func stopIdlePrepare(tab *chatTab) {
	tab.idlePrepGen++
	if tab.idlePrepTimer != nil {
		tab.idlePrepTimer.Stop()
		tab.idlePrepTimer = nil
	}
	if tab.idlePrepCancel != nil {
		tab.idlePrepCancel()
		tab.idlePrepCancel = nil
	}
}

// chatAction 是一轮界面对话在标签页上的操作
type chatAction int

const (
	// chatContinue 在页面当前对话后输入提示词并点击 Run
	chatContinue chatAction = iota
	// chatNew 先点 New chat 并丢弃当前对话，再输入提示词并点击 Run
	chatNew
	// chatRerun 点击最后一轮的 Rerun
	chatRerun
)

func generateContents(body []byte) ([]json.RawMessage, error) {
	fields, ok := jsonscan.SplitArray(body)
	if !ok || len(fields) < 2 {
		var raw []json.RawMessage
		err := json.Unmarshal(body, &raw)
		return nil, fmt.Errorf("GenerateContent 正文缺少 contents: %v", err)
	}
	contents, ok := jsonscan.SplitArray(fields[1])
	if !ok {
		var raw []json.RawMessage
		err := json.Unmarshal(fields[1], &raw)
		return nil, fmt.Errorf("解析 GenerateContent contents: %w", err)
	}
	return contents, nil
}

// generateModel 返回 GenerateContent 正文的模型全名（models/<id>），无效时返回空串
func generateModel(body []byte) string {
	model, ok := jsonscan.FirstString(body)
	if !ok {
		return ""
	}
	return fullModelName(strings.TrimSpace(model))
}

func fullModelName(model string) string {
	if model == "" {
		return ""
	}
	if strings.HasPrefix(model, "models/") {
		return model
	}
	return "models/" + model
}

// shortModelName 去掉模型名的 models/ 前缀，与官网页面 URL 参数和模型列表 ID 一致
func shortModelName(model string) string {
	return strings.TrimPrefix(model, "models/")
}

const countTokensPath = "/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/CountTokens"

// contentRole 返回 wire 轮次 [parts, role] 的角色
func contentRole(content json.RawMessage) string {
	fields, ok := jsonscan.SplitArray(content)
	if !ok || len(fields) <= 1 {
		return ""
	}
	var role string
	_ = json.Unmarshal(fields[1], &role)
	return role
}

// contentText 返回 wire 轮次各 Part 去掉空字符后的非空文本以空格连接的结果
func contentText(content json.RawMessage) string {
	fields, ok := jsonscan.SplitArray(content)
	if !ok || len(fields) == 0 {
		return ""
	}
	rawParts, ok := jsonscan.SplitArray(fields[0])
	if !ok {
		return ""
	}
	values := make([]string, 0, len(rawParts))
	for _, rawPart := range rawParts {
		part, ok := jsonscan.SplitArray(rawPart)
		if !ok || len(part) <= 1 || bytes.Equal(part[1], []byte("null")) {
			continue
		}
		var text string
		if json.Unmarshal(part[1], &text) == nil {
			if text = strings.ReplaceAll(text, "\x00", ""); text != "" {
				values = append(values, text)
			}
		}
	}
	return strings.Join(values, " ")
}

// GeneratePrompt 返回 GenerateContent 正文最后一个轮次去掉空字符后的文本（官网输入框粘贴的提示词）
// 最后一个轮次不是带非空文本的 user 轮次时返回 false
func GeneratePrompt(body []byte) (string, bool) {
	contents, err := generateContents(body)
	if err != nil || len(contents) == 0 || contentRole(contents[len(contents)-1]) != "user" {
		return "", false
	}
	text := contentText(contents[len(contents)-1])
	return text, text != ""
}

func lastUserParts(body []byte) [][]json.RawMessage {
	contents, err := generateContents(body)
	if err != nil || len(contents) == 0 || contentRole(contents[len(contents)-1]) != "user" {
		return nil
	}
	turn, ok := jsonscan.SplitArray(contents[len(contents)-1])
	if !ok || len(turn) == 0 {
		return nil
	}
	rawParts, ok := jsonscan.SplitArray(turn[0])
	if !ok {
		return nil
	}
	parts := make([][]json.RawMessage, 0, len(rawParts))
	for _, rawPart := range rawParts {
		part, ok := jsonscan.SplitArray(rawPart)
		if !ok {
			return nil
		}
		parts = append(parts, part)
	}
	return parts
}

// GenerateAttachments 返回 GenerateContent 正文最后一个 user 轮次中
// 内联数据、Drive 文件与外部媒体 Part 的个数（官网输入框中加入的附件数）
func GenerateAttachments(body []byte) int {
	count := 0
	for _, part := range lastUserParts(body) {
		for _, index := range []int{2, 5, 6} {
			if len(part) > index && !bytes.Equal(part[index], []byte("null")) {
				count++
				break
			}
		}
	}
	return count
}

// GenerateFiles 返回 GenerateContent 正文最后一个 user 轮次中各 Drive 文件 Part 的文件 ID，顺序与正文相同
func GenerateFiles(body []byte) []string {
	var files []string
	for _, part := range lastUserParts(body) {
		var file []string
		if len(part) > 5 && json.Unmarshal(part[5], &file) == nil && len(file) > 0 {
			files = append(files, file[0])
		}
	}
	return files
}

// nextChatAction 按上一轮 contents 判断本轮界面操作：为空时直接输入，完全相同时 Rerun
// 在上一轮后恰追加 model 与 user 两轮时继续当前对话，其余情况先新开对话
func nextChatAction(previous, contents []json.RawMessage) chatAction {
	if previous == nil {
		return chatContinue
	}
	equal := func(left, right []json.RawMessage) bool {
		if len(left) != len(right) {
			return false
		}
		for index := range left {
			if !bytes.Equal(left[index], right[index]) {
				return false
			}
		}
		return true
	}
	if equal(previous, contents) {
		return chatRerun
	}
	if len(contents) == len(previous)+2 && equal(previous, contents[:len(previous)]) && contentRole(contents[len(previous)]) == "model" {
		return chatContinue
	}
	return chatNew
}

// StartsNewChat 返回页面上一次发出的对话 previous 之后要发出 contents 时是否先开新对话
func StartsNewChat(previous, contents []json.RawMessage) bool {
	return nextChatAction(previous, contents) == chatNew
}
