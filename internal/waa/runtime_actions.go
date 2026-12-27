package waa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

// action 是一次界面操作中的单步动作
type action struct {
	// after 是与上一步的 VM 时钟间隔
	after time.Duration
	// run 在事件循环线程中执行本步
	run func() error
	// runTimed 非空时在单次 cgo 中完成设表、调用与收尾，返回结束 VM 时钟与错误
	runTimed func(started, pace, limit float64) (float64, error)
	// span 与 pace 含义见 timedJob
	span float64
	pace float64
	// holds 与 frees 记录本步按下与抬起的指针或按键标识，用于中途出错或取消时成对释放
	holds string
	frees string
}

// perform 把 actions 按间隔排进 VM 此前的空闲区间并等待执行完成，空闲不足时仅真实等待差额
// 任一步出错或 ctx 取消时立即抬起已按下的指针与按键，后续步骤不再执行且不推进 VM 时钟
func (runtime *Runtime) perform(ctx context.Context, actions []action) error {
	return runtime.performFitted(ctx, func(float64) []action { return actions })
}

// performFitted 与 perform 相同，各步由 build 在事件循环中按此前空闲的 VM 时钟毫秒数给出
// ctx 取消时立即返回 ctx.Err()，并在取消时刻投递任务抬起已按下的指针与按键
func (runtime *Runtime) performFitted(ctx context.Context, build func(idle float64) []action) error {
	result := make(chan error, 1)
	failed := false
	var actions []action
	done := 0
	// release 返回其余各步中抬起已按下、还没有抬起的指针与按键的各步，只在事件循环中调用
	release := func() []action {
		held := map[string]bool{}
		for _, item := range actions[:done] {
			if item.holds != "" {
				held[item.holds] = true
			}
			delete(held, item.frees)
		}
		var pending []action
		for _, item := range actions[done:] {
			if held[item.frees] {
				delete(held, item.frees)
				pending = append(pending, item)
			}
		}
		return pending
	}
	// stop 在事件循环中停止其余各步，并依次执行 release 给出的各步
	stop := func() error {
		failed = true
		var errs []error
		for _, item := range release() {
			errs = append(errs, item.run())
		}
		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("抬起按下的指针与按键: %w", err)
		}
		return nil
	}
	if !runtime.loop.arrange(func(idle float64) []timedJob {
		actions = build(idle)
		jobs := make([]timedJob, len(actions))
		for index, item := range actions {
			if item.runTimed != nil {
				jobs[index] = timedJob{after: item.after, span: item.span, pace: item.pace, halt: &failed, customRun: func(started, pace, limit float64) float64 {
					if err := ctx.Err(); err != nil {
						mozjs.SetClock(started, pace, limit)
						stopErr := stop()
						runtime.agent.afterTask()
						clockEnd := mozjs.Clock()
						result <- errors.Join(err, stopErr)
						return clockEnd
					}
					clockEnd, err := item.runTimed(started, pace, limit)
					done = index + 1
					if err != nil {
						stopErr := stop()
						runtime.agent.afterTask()
						clockEnd = mozjs.Clock()
						result <- errors.Join(err, stopErr)
						return clockEnd
					}
					if index == len(actions)-1 {
						result <- nil
					}
					return clockEnd
				}}
			} else {
				jobs[index] = timedJob{after: item.after, span: item.span, pace: item.pace, halt: &failed, job: func() {
					if err := ctx.Err(); err != nil {
						result <- errors.Join(err, stop())
						return
					}
					err := item.run()
					done = index + 1
					if err != nil {
						result <- errors.Join(err, stop())
						return
					}
					if index == len(actions)-1 {
						result <- nil
					}
				}}
			}
		}
		return jobs
	}) {
		return errClosed
	}
	select {
	case err := <-result:
		return err
	case <-runtime.loop.done:
		return errClosed
	case <-ctx.Done():
		// 停止其余各步与抬起按下的指针与按键都排在取消时刻，此后排进事件循环的操作都在它们之后
		at := mozjs.Now()
		runtime.loop.push(&task{at: at, host: true, job: func() {
			if failed || done == len(actions) || len(release()) == 0 {
				failed = true
				return
			}
			runtime.loop.push(&task{at: at, job: func() {
				if failed {
					return
				}
				if err := stop(); err != nil {
					slog.Warn("取消界面操作后抬起按下的指针与按键失败", "error", err)
				}
			}})
		}})
		return ctx.Err()
	}
}

// actionsNeed 返回 actions 排进空闲区间所需的 VM 时钟毫秒数
func actionsNeed(actions []action) float64 {
	var total float64
	for _, item := range actions {
		total += need(item.after, item.span, item.pace)
	}
	return total
}

// fillPrompt 返回向页面提示词输入框写入文本并派发 input/change 的一步
func (runtime *Runtime) fillPrompt(prompt string) []action {
	prompt = textareaValue(prompt)
	return []action{{run: func() error {
		value, err := runtime.agent.invoke(runtime.prompt, 0, mozjs.String(prompt))
		if err != nil {
			runtime.agent.release(err)
			return fmt.Errorf("写入页面提示词: %w", err)
		}
		runtime.agent.cx.ReleaseValue(value)
		if value.Kind != mozjs.KindBool || !value.Bool {
			return errors.New("页面提示词状态未同步")
		}
		return nil
	}}}
}

// textareaValue 返回按 Firefox textarea 取值规则把 CRLF 与 CR 规范为 LF 的文本
func textareaValue(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
}

// Proof 同步页面提示词后为 SHA-256 digest 生成 snapshot proof，结束后清空输入框
func (runtime *Runtime) Proof(ctx context.Context, digest string, prompt string) (string, error) {
	return runtime.proof(ctx, digest, prompt, func(text string, _ float64) []action { return runtime.fillPrompt(text) }, nil)
}

// RunProof 按官网 GenerateContent 顺序粘贴提示词并点击 Run，随后为 SHA-256 digest 生成 fresh proof
// 输入框无焦点时先以可信指针点击，返回前清空输入框
func (runtime *Runtime) RunProof(ctx context.Context, digest string, prompt string) (string, error) {
	return runtime.proof(ctx, digest, prompt, func(text string, _ float64) []action { return runtime.paste(text) }, runtime.click("run"))
}

// SettingStep 是点击 Run 之前在运行设置中的一次可信指针点击
// Wait 为与上一步的间隔，Text 非空时点击后以可信键盘粘贴 Text
// To 为点击位置：selector、all、row、level、option、system、instructions、close、
// grounding、functions、edit、declarations、save
// Clicked 在抬起后以 click 事件发生时的 VM 墙上时刻调用
type SettingStep struct {
	Wait    time.Duration
	To      string
	Text    string
	Clicked func(at time.Time)
}

// RunProofAfter 做完运行设置操作后粘贴文本并点击 Run，为 SHA-256 digest 生成 fresh proof
// groups 按顺序做，放不下的一组与其后各组这次不做，步数计入 prooftime 的跳过步数
// newChat 不为 nil 且连同运行设置与粘贴都放得下时先点顶栏 New chat 并在确认框点 Discard and continue
// 放不下时这次不点 New chat，两次点击计入跳过步数；点击确认后以两次 click 事件发生时的 VM 墙上时刻调用 newChat
// 做过运行设置时隔 back 以可信指针点击提示词输入框；各步按 VM 时钟排进空闲区间，不足时仅真实等待差额
func (runtime *Runtime) RunProofAfter(ctx context.Context, digest string, prompt string, newChat func(opened, confirmed time.Time), groups [][]SettingStep, back time.Duration) (string, error) {
	return runtime.proof(ctx, digest, prompt, func(text string, idle float64) []action {
		click := runtime.click("prompt")
		click[0].delay = back
		resume := append(runtime.pointerActions(click), runtime.pasteInto("prompt", text)...)
		var settings []action
		done := 0
		for ; done < len(groups); done++ {
			group := runtime.settingActions(groups[done])
			if actionsNeed(settings)+actionsNeed(group)+actionsNeed(resume) > idle {
				break
			}
			settings = append(settings, group...)
		}
		skipped := 0
		for _, group := range groups[done:] {
			skipped += len(group)
		}
		var actions []action
		if newChat != nil {
			chat := runtime.newChatActions(newChat)
			paste := runtime.pasteInto("prompt", text)
			if len(settings) > 0 {
				paste = resume
			}
			if actionsNeed(chat)+actionsNeed(settings)+actionsNeed(paste) <= idle {
				actions = chat
			} else {
				skipped += newChatClicks
			}
		}
		prooftime.Skip(ctx, skipped)
		if len(settings) == 0 {
			if len(actions) > 0 {
				return append(actions, runtime.pasteInto("prompt", text)...)
			}
			return runtime.paste(text)
		}
		return append(append(actions, settings...), resume...)
	}, runtime.click("run"))
}

// newChatClicks 是开启新对话的点击数：顶栏 New chat 与确认框的 Discard and continue
const newChatClicks = 2

// 官网点顶栏 New chat 后确认框各步的间隔
const (
	// newChatDialogFocus 是点击 New chat 到焦点移入确认框
	newChatDialogFocus = 18 * time.Millisecond
	// newChatBackdrop 是焦点移入确认框到遮罩出现在指针下
	newChatBackdrop = 860 * time.Millisecond
	// newChatDiscardMove 是遮罩出现到指针移到 Discard and continue
	newChatDiscardMove = 300 * time.Millisecond
	// newChatPromptFocus 是点击 Discard and continue 到新对话页的提示词输入框取得焦点
	newChatPromptFocus = 383 * time.Millisecond
	// newChatUncover 是提示词输入框取得焦点到确认框移除后指针下为新对话页内容
	newChatUncover = 560 * time.Millisecond
)

// afterAction 在 action 正常完成后调用 fn，同时兼容普通 run 与单次 cgo 的 runTimed 路径
func afterAction(a *action, fn func()) {
	if a.runTimed != nil {
		prev := a.runTimed
		a.runTimed = func(started, pace, limit float64) (float64, error) {
			clockEnd, err := prev(started, pace, limit)
			if err == nil {
				fn()
			}
			return clockEnd, err
		}
	}
	if a.run != nil {
		prev := a.run
		a.run = func() error {
			if err := prev(); err != nil {
				return err
			}
			fn()
			return nil
		}
	}
}

// newChatActions 返回点击 New chat 并通过确认框开启新对话的完整交互步骤
// 含焦点移入确认框、遮罩覆盖、点 Discard and continue、新对话输入框获焦与遮罩移除；确认点击后以两次点击的 VM 墙上时刻调用 discarded
func (runtime *Runtime) newChatActions(discarded func(opened, confirmed time.Time)) []action {
	actions := runtime.pointerActions(runtime.click("newchat"))
	var opened time.Time
	afterAction(&actions[len(actions)-1], func() { opened = runtime.pointer.Clicked() })
	confirm := runtime.click("discard")
	confirm[0].delay = newChatDiscardMove
	actions = append(actions, runtime.pointerActions([]pointerStep{{newChatDialogFocus, "focus", "dialog"}, {newChatBackdrop, "cover", "backdrop"}})...)
	confirmed := runtime.pointerActions(confirm)
	afterAction(&confirmed[len(confirmed)-1], func() { discarded(opened, runtime.pointer.Clicked()) })
	actions = append(actions, confirmed...)
	return append(actions, runtime.pointerActions([]pointerStep{{newChatPromptFocus, "refocus", "prompt"}, {newChatUncover, "uncover", "category"}})...)
}

// settingActions 返回以可信指针点击 steps 各位置、需要时以可信键盘粘贴的各步，Clicked 在抬起后调用
func (runtime *Runtime) settingActions(steps []SettingStep) []action {
	var actions []action
	for _, step := range steps {
		click := runtime.click(step.To)
		click[0].delay = step.Wait
		pointer := runtime.pointerActions(click)
		if step.Clicked != nil {
			clicked := step.Clicked
			afterAction(&pointer[len(pointer)-1], func() { clicked(runtime.pointer.Clicked()) })
		}
		actions = append(actions, pointer...)
		if step.Text != "" {
			actions = append(actions, runtime.pasteInto(step.To, step.Text)...)
		}
	}
	return actions
}

// SubmitProof 按官网提交函数结果的顺序点击函数响应输入框、粘贴 result 并提交，随后为 SHA-256 digest 生成 fresh proof
// rounds 为当前对话轮数，用于定位最后一轮函数调用块
func (runtime *Runtime) SubmitProof(ctx context.Context, digest string, result string, rounds int) (string, error) {
	runtime.pointer.mu.Lock()
	runtime.pointer.rounds = rounds
	runtime.pointer.mu.Unlock()
	return runtime.proof(ctx, digest, result, func(text string, _ float64) []action {
		return append(runtime.pointerActions(runtime.click("result")), runtime.pasteInto("result", text)...)
	}, runtime.click("submit"))
}

// paste 返回在输入框没有焦点时以可信指针点击输入框、再按 pasteKeys 以可信键盘粘贴提示词的各步
func (runtime *Runtime) paste(prompt string) []action {
	runtime.pointer.mu.Lock()
	focused := runtime.pointer.focus == "prompt"
	runtime.pointer.mu.Unlock()
	var actions []action
	if !focused {
		actions = runtime.pointerActions(runtime.click("prompt"))
	}
	return append(actions, runtime.pasteInto("prompt", prompt)...)
}

// pasteInto 返回按 pasteKeys 以可信键盘把 text 粘贴进有焦点的 target 输入框（prompt、result 或运行设置输入框）的各步
func (runtime *Runtime) pasteInto(target string, text string) []action {
	prompt := textareaValue(text)
	keys := runtime.pasteKeys()
	actions := make([]action, len(keys))
	for index, step := range keys {
		pasted := step.types[len(step.types)-1] == "input"
		typesJoined := strings.Join(step.types, ",")
		text := ""
		if pasted {
			text = prompt
		}
		actions[index] = action{
			after: step.delay,
			run: func() error {
				same, err := runtime.keyInput(target, text, typesJoined)
				if err != nil {
					return err
				}
				if pasted {
					if !same {
						return errors.New("页面提示词状态未同步")
					}
					runtime.pointer.mu.Lock()
					runtime.pointer.edited = true
					runtime.pointer.mu.Unlock()
				}
				return nil
			},
			runTimed: func(started, pace, limit float64) (float64, error) {
				same, clockEnd, err := runtime.keyInputTimed(started, pace, limit, target, text, typesJoined)
				if err != nil {
					return clockEnd, err
				}
				if pasted {
					if !same {
						return clockEnd, errors.New("页面提示词状态未同步")
					}
					runtime.pointer.mu.Lock()
					runtime.pointer.edited = true
					runtime.pointer.mu.Unlock()
				}
				return clockEnd, nil
			},
		}
		if key, ok := strings.CutPrefix(step.types[0], "keydown:"); ok {
			actions[index].holds = key
		} else if key, ok := strings.CutPrefix(step.types[0], "keyup:"); ok {
			actions[index].frees = key
		}
	}
	return actions
}

// keyInput 仅在事件循环线程调用，以可信键盘向 target（prompt、result 或运行设置输入框）派发 types 事件并返回输入框值是否等于 text
func (runtime *Runtime) keyInput(target string, text string, typesJoined string) (bool, error) {
	state := runtime.agent
	returned, err := state.invoke(runtime.key, 0, mozjs.Object(state.keyInput), mozjs.String(text), mozjs.String(typesJoined), mozjs.String(target))
	if err != nil {
		state.release(err)
		return false, fmt.Errorf("派发键盘事件: %w", err)
	}
	return returned.Kind == mozjs.KindBool && returned.Bool, nil
}

// keyInputTimed 仅在分片线程调用，以单次 cgo 完成设表、可信键盘事件派发、任务后处理与读取结束时钟
func (runtime *Runtime) keyInputTimed(started, pace, limit float64, target string, text string, typesJoined string) (bool, float64, error) {
	state := runtime.agent
	state.depth++
	returned, clockEnd, err := state.cx.RunTimedCall(started, pace, limit, runtime.key, 0, state.track, state.notify, true,
		mozjs.Object(state.keyInput), mozjs.String(text), mozjs.String(typesJoined), mozjs.String(target))
	state.depth--
	if err != nil {
		state.release(err)
		return false, clockEnd, fmt.Errorf("派发键盘事件: %w", err)
	}
	return returned.Kind == mozjs.KindBool && returned.Bool, clockEnd, nil
}

// RerunProof 在 rounds 轮的对话上点击最后一轮的 Rerun 后为 SHA-256 digest 生成 fresh proof，与官网 Rerun 一样不写入提示词
func (runtime *Runtime) RerunProof(ctx context.Context, digest string, rounds int) (string, error) {
	runtime.pointer.mu.Lock()
	runtime.pointer.rounds = rounds
	runtime.pointer.mu.Unlock()
	return runtime.proof(ctx, digest, "", nil, runtime.rerunClick())
}

// proof 按 write 写入输入、按 click 派发可信点击，随后按账户节奏为 digest 生成 proof，返回前清空输入框
// 全部步骤排进此前的 VM 空闲区间，空闲不足时仅真实等待差额
// write 在事件循环线程中调用，idle 为扣除点击与取 proof 所需时间后剩余的空闲毫秒数
func (runtime *Runtime) proof(ctx context.Context, digest string, prompt string, write func(text string, idle float64) []action, click []pointerStep) (string, error) {
	lockStarted := time.Now()
	runtime.operationMu.Lock()
	defer runtime.operationMu.Unlock()
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(lockStarted))
	defer runtime.loop.post(func() {
		if value, err := runtime.agent.invoke(runtime.clear, 0); err == nil {
			runtime.agent.cx.ReleaseValue(value)
		} else {
			runtime.agent.release(err)
		}
	})
	var tail []action
	var delay time.Duration
	if click != nil {
		tail = runtime.pointerActions(click)
		delay = rhythm.Duration(runtime.rhythm.Sample().Proof)
	}
	result := make(chan snapshotResult, 1)
	var computeStarted time.Time
	cost := newProofCost()
	tail = append(tail, action{after: delay, span: cost, pace: proofPace(cost), runTimed: func(started, pace, limit float64) (float64, error) {
		computeStarted = time.Now()
		return runtime.runSnapshotTimed(started, pace, limit, digest, true, func(value string, err error) { result <- snapshotResult{value, err} })
	}})
	if err := runtime.performFitted(ctx, func(idle float64) []action {
		if write == nil {
			return tail
		}
		return append(write(prompt, idle-actionsNeed(tail)), tail...)
	}); err != nil {
		return "", err
	}
	output, err := await(ctx, runtime, result)
	if err != nil {
		return "", err
	}
	prooftime.Observe(ctx, prooftime.Interaction, computeStarted.Sub(locked))
	prooftime.Observe(ctx, prooftime.Compute, time.Since(computeStarted))
	return output.value, output.err
}

// pointerActions 返回按 steps 的顺序与间隔以可信鼠标操作的各步，并为 press/release 配对标记 holds/frees 供取消时抬起
func (runtime *Runtime) pointerActions(steps []pointerStep) []action {
	actions := make([]action, len(steps))
	for index, step := range steps {
		actions[index] = action{
			after: step.delay,
			run:   func() error { return runtime.pointerInput(step) },
			runTimed: func(started, pace, limit float64) (float64, error) {
				return runtime.pointerInputTimed(started, pace, limit, step)
			},
		}
		switch step.action {
		case "press":
			actions[index].holds = "mouse"
		case "release":
			actions[index].frees = "mouse"
		}
	}
	return actions
}

// Replaced 在页面替换指针下元素时派发 Firefox 的 pointerover 与 mouseover，指针不在目标处时不派发
// 对应三种场景：Run/Stop 按钮切换、点击 Rerun 移除最后一轮、提交函数结果替换调用块
func (runtime *Runtime) Replaced(ctx context.Context) error {
	result := make(chan error, 1)
	if !runtime.loop.post(func() { result <- runtime.pointerInput(pointerStep{action: "replace"}) }) {
		return errClosed
	}
	return runtime.awaitError(ctx, result)
}

// Streamed 在流式渲染使对话区内容于静止指针下移动时异步排入 pointerout/pointerover/mouseout/mouseover
// 仅当指针在对话区（Rerun 或提交函数结果后）生效，在 content 与 answer 间交替且每帧最多派发一组
func (runtime *Runtime) Streamed() {
	runtime.loop.post(func() { _ = runtime.pointerInput(pointerStep{action: "stream"}) })
}

// pointerInput 在事件循环中按 step 与页面当前的指针和焦点位置派发可信鼠标与焦点事件
func (runtime *Runtime) pointerInput(step pointerStep) error {
	from, to, blurred, focused, rounds, types := runtime.pointer.events(step, runtime.loop.wall())
	if len(types) == 0 {
		return nil
	}
	state := runtime.agent
	value, err := state.invoke(runtime.mouse, 0, mozjs.Object(state.mouseInput), mozjs.String(from), mozjs.String(to), mozjs.String(blurred), mozjs.String(focused), mozjs.Number(float64(rounds)), mozjs.String(strings.Join(types, ",")))
	if err != nil {
		state.release(err)
		return fmt.Errorf("派发鼠标事件: %w", err)
	}
	state.cx.ReleaseValue(value)
	return nil
}

// pointerInputTimed 仅在分片线程调用，以单次 cgo 完成设表、可信鼠标事件派发、任务后处理与读取结束时钟
func (runtime *Runtime) pointerInputTimed(started, pace, limit float64, step pointerStep) (float64, error) {
	at := time.Now().Add(time.Duration((started - mozjs.Now()) * float64(time.Millisecond)))
	from, to, blurred, focused, rounds, types := runtime.pointer.events(step, at)
	if len(types) == 0 {
		return started, nil
	}
	state := runtime.agent
	state.depth++
	_, clockEnd, err := state.cx.RunTimedCall(started, pace, limit, runtime.mouse, 0, state.track, state.notify, false,
		mozjs.Object(state.mouseInput), mozjs.String(from), mozjs.String(to), mozjs.String(blurred), mozjs.String(focused), mozjs.Number(float64(rounds)), mozjs.String(strings.Join(types, ",")))
	state.depth--
	if err != nil {
		state.release(err)
		return clockEnd, fmt.Errorf("派发鼠标事件: %w", err)
	}
	return clockEnd, nil
}

// Activate 记录一次用户点击或按键：此后 navigator.userActivation 的 hasBeenActive 为 true，5 秒内 isActive 为 true
func (runtime *Runtime) Activate(ctx context.Context) error {
	result := make(chan error, 1)
	if !runtime.loop.post(func() {
		value, err := runtime.agent.invoke(runtime.agent.activate, 0)
		if err != nil {
			runtime.agent.release(err)
			result <- fmt.Errorf("记录用户操作: %w", err)
			return
		}
		runtime.agent.cx.ReleaseValue(value)
		result <- nil
	}) {
		return errClosed
	}
	return runtime.awaitError(ctx, result)
}

// SetLocalStorage 把页面外部写入的 localStorage 键值同步到当前活跃 VM 的顶层 Realm
func (runtime *Runtime) SetLocalStorage(ctx context.Context, key, value string) error {
	done := make(chan error, 1)
	if !runtime.loop.post(func() {
		res, err := runtime.agent.invoke(runtime.setStorage, 0, mozjs.String(key), mozjs.String(value))
		if err != nil {
			runtime.agent.release(err)
			done <- err
			return
		}
		runtime.agent.cx.ReleaseValue(res)
		done <- nil
	}) {
		return errClosed
	}
	return runtime.awaitError(ctx, done)
}

// RefreshSnapshot 生成官网刷新 Waa/Create 时携带的无绑定 snapshot
// 按官网取 proof 耗时抽值并排进此前空闲区间
func (runtime *Runtime) RefreshSnapshot(ctx context.Context) (string, error) {
	runtime.operationMu.Lock()
	defer runtime.operationMu.Unlock()
	result := make(chan snapshotResult, 1)
	cost := newProofCost()
	if err := runtime.perform(ctx, []action{{span: cost, pace: proofPace(cost), runTimed: func(started, pace, limit float64) (float64, error) {
		return runtime.runSnapshotTimed(started, pace, limit, "", false, func(value string, err error) { result <- snapshotResult{value, err} })
	}}}); err != nil {
		return "", err
	}
	output, err := await(ctx, runtime, result)
	if err != nil {
		return "", err
	}
	return output.value, output.err
}
