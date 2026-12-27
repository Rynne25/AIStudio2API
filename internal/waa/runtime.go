package waa

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

// Options 定义一份 BotGuard VM 的解释器、宿主现场与网络依赖
type Options struct {
	Challenge   Challenge
	Interpreter string
	Profile     Profile
	LoadImage   func(string) bool
	// LoadFrame 以浏览器 iframe 导航形状载入地址，返回是否收到文档响应
	LoadFrame func(string) bool
	// Pointer 是页面上可信指针与焦点所在的位置，同一页面先后新建的 VM 共用；为 nil 时按刚载入的页面
	Pointer *Pointer
	// Rhythm 是账户点击与粘贴的事件节奏
	Rhythm rhythm.Rhythm
	// Start 是页面 load 事件结束的时刻，晚于现在时真实等到这一时刻再新建 VM
	Start time.Time
}

// Pointer 记录页面上可信指针与焦点所在位置，由同一页面先后新建的 VM 共用
// 所有状态由内部 mu 保护，可跨 goroutine 安全访问
type Pointer struct {
	mu sync.Mutex
	// at 是指针所在位置，未进入页面时为空
	// 取值含 prompt/run/turn/rerun/content/answer/result/submit、newchat/backdrop/discard/category 及运行设置各控件
	at string
	// focus 是焦点所在位置（含 prompt/run/rerun/result/submit、newchat/dialog 及运行设置各控件），不在页面元素上时为空
	focus string
	// rounds 是最近一次 Rerun 或提交函数结果时的对话轮数，决定最后一轮、Rerun 按钮与函数结果表单的纵向位置
	rounds int
	// edited 表示焦点进入输入框（prompt、result、instructions、declarations）后粘贴过内容，焦点移出时由 Firefox 派发 change
	edited bool
	// clicked 是最近一次派发可信 click 的时刻
	clicked time.Time
	// streamed 是流式回答中最近一次派发指针下元素变化事件的时刻
	streamed time.Time
}

// Clicked 返回最近一次派发可信 click 的时刻
func (pointer *Pointer) Clicked() time.Time {
	pointer.mu.Lock()
	defer pointer.mu.Unlock()
	return pointer.clicked
}

// NewPointer 返回刚载入的页面上的位置：指针还没进入页面，焦点在提示词输入框
func NewPointer() *Pointer {
	return &Pointer{focus: "prompt"}
}

// Runtime 在共享 SpiderMonkey 分片中持有一份与官网页面同形态的 BotGuard VM 生命周期
// 并发约束：
//   - operationMu 串行化同一 VM 的取 proof 与 RefreshSnapshot，锁序位于 pointer.mu 与 waaShard.mu 之前
//   - results、nextResult、metrics 与句柄的使用和释放仅在所属分片线程；Close 可在调用方读 shutdown 与 agent.cx 以投递关闭和定向中断
//   - 对外公开方法均可跨 goroutine 调用，经 eventLoop 投递至分片线程串行执行
type Runtime struct {
	loop       *eventLoop
	agent      *agent
	snapshot   mozjs.Handle
	shutdown   mozjs.Handle
	prompt     mozjs.Handle
	mouse      mozjs.Handle
	key        mozjs.Handle
	clear      mozjs.Handle
	setStorage mozjs.Handle
	runSnap    mozjs.Handle
	deliver    mozjs.Handle
	results    map[float64]func(string)
	nextResult float64
	// metrics 是上次取出以来按官网包装层记录的 BotGuard 指标，只在事件循环中读写
	metrics []BotGuardMetric
	// hasMetrics 标记 metrics 是否非空，用于空闲 TakeMetrics 无唤醒快速返回
	hasMetrics atomic.Bool
	// lastProofAsync 标记最近一次 snapshot 是否经异步分片完成
	lastProofAsync atomic.Bool
	// pendingResults 记录已发出尚未结算回调的 snapshot 数量，非零时 TakeMetrics 须经事件循环排队
	pendingResults atomic.Int32
	// operationMu 串行化同一 VM 上的取 proof 与刷新 snapshot 操作
	operationMu sync.Mutex
	pointer     *Pointer
	rhythm      rhythm.Rhythm
	closeOnce   sync.Once
}

// idleGCDelay 为整条分片空闲后执行普通 GC（保留 JIT）的等待时长
const idleGCDelay = 5 * time.Minute

// longIdleGCDelay 为整条分片长时间无请求后执行收缩 GC 回收 JIT 代码与空闲内存的等待时长
var longIdleGCDelay = 30 * time.Minute

// BotGuardMetric 是官网 BotGuard 包装层记录的一条 client streamz 指标
// Metric 为 ec 或 cec 时 Value 是计数增量，其余为分布取值
type BotGuardMetric struct {
	Metric string
	Label  string
	Value  float64
}

// NewRuntime 在 Firefox 宿主中加载解释器并初始化 challenge program
// 若 Options.Start 晚于当前时刻则真实等待至该时刻；ctx 取消或初始化失败时自动释放分片登记
func NewRuntime(ctx context.Context, options Options) (*Runtime, error) {
	return newRuntime(ctx, options, "")
}

// newRuntime 创建 VM，prelude 在顶层宿主安装后、解释器执行前运行
// 就绪后经宿主维护任务预热热接口，并执行保留 JIT 的普通 GC 回收初始化残留
func newRuntime(ctx context.Context, options Options, prelude string) (*Runtime, error) {
	if options.Interpreter == "" {
		return nil, errors.New("WAA 解释器为空")
	}
	if options.Challenge.Program == "" || options.Challenge.GlobalName == "" {
		return nil, errors.New("WAA challenge 缺少 program")
	}
	sourceName := options.Challenge.InterpreterURL
	if sourceName == "" {
		sourceName = "https://www.google.com/js/bg/" + options.Challenge.InterpreterHash + ".js"
	}
	zone := options.Profile.TimeZone
	if zone == "" {
		zone = "UTC"
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return nil, err
	}
	if wait := time.Until(options.Start); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
	shard, loop, err := defaultShardPool.acquire()
	if err != nil {
		return nil, err
	}
	pointer := options.Pointer
	if pointer == nil {
		pointer = NewPointer()
	}
	runtime := &Runtime{loop: loop, results: make(map[float64]func(string)), pointer: pointer, rhythm: options.Rhythm}
	ready := make(chan error, 1)
	var readyOnce sync.Once
	complete := func(err error) { readyOnce.Do(func() { ready <- err }) }
	if !loop.post(func() {
		state := &agent{
			shard:           shard,
			cx:              shard.cx,
			loop:            loop,
			profile:         options.Profile,
			loadImage:       options.LoadImage,
			loadFrame:       options.LoadFrame,
			timezone:        location.String(),
			locale:          options.Profile.Locale,
			navigationStart: options.Profile.NavigationStart,
		}
		runtime.agent = state
		loop.activate = state.activateVM
		loop.afterTask = state.afterTask
		loop.cleanup = runtime.cleanupOnThread
		state.activateVM()
		if err := runtime.start(options, sourceName, prelude, complete); err != nil {
			complete(err)
		}
	}) {
		loop.close()
		<-loop.exited
		return nil, errors.New("WAA 事件循环未启动")
	}
	select {
	case err := <-ready:
		if err != nil {
			loop.close()
			<-loop.exited
			return nil, err
		}
		// 启动就绪后经宿主维护任务预热请求路径热接口，再执行保留 JIT 的普通 GC
		loop.postHost(func() {
			if runtime.agent.warm != 0 {
				warm := runtime.agent.warm
				runtime.agent.warm = 0
				if value, err := runtime.agent.cx.Call(warm, 0); err == nil {
					runtime.agent.cx.ReleaseValue(value)
				} else {
					runtime.agent.release(err)
				}
				runtime.agent.cx.Release(warm)
			}
			shard.gcIfDue()
		})
		return runtime, nil
	case <-ctx.Done():
		loop.close()
		<-loop.exited
		return nil, ctx.Err()
	}
}

// start 仅在分片线程调用，安装顶层 Realm、执行解释器并调用 BotGuard 初始化函数，snapshot 就绪时调用 complete
func (runtime *Runtime) start(options Options, sourceName, prelude string, complete func(error)) error {
	state := runtime.agent
	cx := state.cx
	shard := state.shard
	top, err := state.installRealm("top", shard.anchor)
	if err != nil {
		return err
	}
	state.top = top
	if runtime.runSnap, err = handleOf(state.evaluate(top.global, runSnapScript, hostScriptName)); err != nil {
		return fmt.Errorf("编译 WAA 宿主辅助函数: %w", err)
	}
	controls, err := handleOf(state.invoke(shard.controlsFactory, 0, mozjs.Object(top.global)))
	if err != nil {
		return fmt.Errorf("编译 WAA 页面操作脚本: %w", err)
	}
	defer cx.Release(controls)
	if runtime.prompt, err = handleOf(cx.Get(controls, "prompt")); err != nil {
		return err
	}
	if runtime.mouse, err = handleOf(cx.Get(controls, "mouse")); err != nil {
		return err
	}
	if runtime.key, err = handleOf(cx.Get(controls, "key")); err != nil {
		return err
	}
	if runtime.clear, err = handleOf(cx.Get(controls, "clear")); err != nil {
		return err
	}
	if runtime.setStorage, err = handleOf(cx.Get(controls, "setStorage")); err != nil {
		return err
	}
	if prelude != "" {
		value, err := state.evaluate(top.global, prelude, "")
		if err != nil {
			return fmt.Errorf("执行 prelude: %w", err)
		}
		cx.ReleaseValue(value)
	}
	value, err := state.evaluate(top.global, options.Interpreter, sourceName)
	if err != nil {
		return fmt.Errorf("执行 WAA 解释器: %w", err)
	}
	cx.ReleaseValue(value)
	object, err := handleOf(cx.Get(top.global, options.Challenge.GlobalName))
	if err != nil {
		return errors.New("WAA 解释器未定义全局对象")
	}
	defer cx.Release(object)
	initialize, err := handleOf(cx.Get(object, "a"))
	if err != nil {
		return errors.New("WAA 解释器缺少初始化函数")
	}
	defer cx.Release(initialize)
	signals, state0, err := experimentSignals(cx, top.global, options.Challenge.ClientExperimentsStateBlob)
	if err != nil {
		return err
	}
	defer cx.ReleaseValue(signals)
	initStarted := runtime.loop.now()
	runtime.appendMetrics(BotGuardMetric{Metric: "ec", Label: "t", Value: 1})
	callback, cbSlot, err := cx.NewFunctionTracked(top.global, "", 2, func(call *mozjs.Call) error {
		snapshot := call.Arg(0)
		if snapshot.Kind != mozjs.KindHandle {
			complete(errors.New("WAA 解释器未返回 snapshot 函数"))
			return nil
		}
		runtime.appendMetrics(BotGuardMetric{Metric: "el", Label: "t", Value: math.Floor(runtime.loop.now() - initStarted)})
		runtime.snapshot = snapshot.Handle
		if shutdown := call.Arg(1); shutdown.Kind == mozjs.KindHandle {
			runtime.shutdown = shutdown.Handle
		}
		complete(nil)
		return nil
	})
	if err != nil {
		return err
	}
	state.nativeIDs = append(state.nativeIDs, cbSlot)
	defer cx.Release(callback)
	if runtime.deliver, err = runtime.newDeliver(); err != nil {
		return err
	}
	record, recSlot, err := cx.NewFunctionTracked(top.global, "", 3, func(call *mozjs.Call) error {
		label := call.Arg(1)
		cx.ReleaseValue(label)
		text := label.String
		if label.Kind == mozjs.KindNumber {
			text = fmt.Sprint(label.Number)
		}
		runtime.appendMetrics(BotGuardMetric{Metric: call.ArgString(0), Label: text, Value: call.ArgNumber(2)})
		return nil
	})
	if err != nil {
		return err
	}
	state.nativeIDs = append(state.nativeIDs, recSlot)
	defer cx.Release(record)
	recorder, err := handleOf(state.evaluate(top.global, recorderScript, ""))
	if err != nil {
		return fmt.Errorf("编译 WAA 宿主辅助函数: %w", err)
	}
	defer cx.Release(recorder)
	recorded, err := handleOf(state.invoke(recorder, 0, mozjs.Object(record)))
	if err != nil {
		return err
	}
	defer cx.Release(recorded)
	eventCb, err := cx.Get(recorded, "0")
	if err != nil {
		return err
	}
	defer cx.ReleaseValue(eventCb)
	loggers, err := cx.Get(recorded, "1")
	if err != nil {
		return err
	}
	defer cx.ReleaseValue(loggers)
	result, err := state.invoke(initialize, object, mozjs.String(options.Challenge.Program), mozjs.Object(callback), mozjs.Bool(true), mozjs.Undefined(), eventCb, signals, state0, mozjs.Bool(false), loggers)
	if err != nil {
		return fmt.Errorf("初始化 WAA program: %w", err)
	}
	cx.ReleaseValue(result)
	return nil
}

// newDeliver 新建把 (序号, 结果) 交给等待中的请求的原生函数，仅处理异步完成的 snapshot 回调
func (runtime *Runtime) newDeliver() (mozjs.Handle, error) {
	state := runtime.agent
	deliver, slot, err := state.cx.NewFunctionTracked(state.top.global, "deliver", 2, func(call *mozjs.Call) error {
		id := call.ArgNumber(0)
		value := call.Arg(1)
		state.cx.ReleaseValue(value)
		text := value.String
		if value.Kind != mozjs.KindString {
			text = fmt.Sprint(value.Number)
		}
		if finish, ok := runtime.results[id]; ok {
			delete(runtime.results, id)
			finish(text)
			runtime.pendingResults.Add(-1)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	state.nativeIDs = append(state.nativeIDs, slot)
	return deliver, nil
}

// experimentSignals 按官网规则从 client experiments blob 派生 signal lists 与持久状态
func experimentSignals(cx *mozjs.Context, global mozjs.Handle, blob string) (mozjs.Value, mozjs.Value, error) {
	state := mozjs.Undefined()
	if blob == "" {
		signals, err := cx.ParseJSON(global, "[[],[]]")
		return signals, state, err
	}
	var fields []json.RawMessage
	if err := json.Unmarshal([]byte(blob), &fields); err != nil {
		return mozjs.Value{}, state, fmt.Errorf("解析 client experiments blob: %w", err)
	}
	var low, high []float64
	// 槽位 5 为 [value, key] 列表：按官网 BotGuard 规则以 key <= 53 分成第一组与第二组
	if len(fields) > 5 {
		var entries [][]json.RawMessage
		_ = json.Unmarshal(fields[5], &entries)
		for _, entry := range entries {
			if len(entry) < 2 {
				continue
			}
			var value, key float64
			if json.Unmarshal(entry[0], &value) != nil || json.Unmarshal(entry[1], &key) != nil {
				continue
			}
			if key <= 53 {
				low = append(low, value)
			} else {
				high = append(high, value)
			}
		}
	}
	// 槽位 4 为非空字符串时作为持久状态传给初始化函数，否则保持 undefined
	if len(fields) > 4 {
		var stored string
		if json.Unmarshal(fields[4], &stored) == nil && stored != "" {
			state = mozjs.String(stored)
		}
	}
	// 两组按序展平为 [list, types]：第一组（key <= 53）类型码为 1，第二组为 2
	list := make([]float64, 0, len(low)+len(high))
	types := make([]int, 0, len(low)+len(high))
	for _, value := range low {
		list = append(list, value)
		types = append(types, 1)
	}
	for _, value := range high {
		list = append(list, value)
		types = append(types, 2)
	}
	encoded, err := json.Marshal([]any{list, types})
	if err != nil {
		return mozjs.Value{}, state, err
	}
	signals, err := cx.ParseJSON(global, string(encoded))
	return signals, state, err
}

var errClosed = errors.New("WAA runtime 已关闭")

// await 等待事件循环送出的结果，VM 关闭或 ctx 结束时提前返回
func await[T any](ctx context.Context, runtime *Runtime, result <-chan T) (T, error) {
	var zero T
	select {
	case value := <-result:
		return value, nil
	case <-runtime.loop.done:
		return zero, errClosed
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// awaitError 等待事件循环中的操作结束并返回其错误
func (runtime *Runtime) awaitError(ctx context.Context, result <-chan error) error {
	err, waitErr := await(ctx, runtime, result)
	return cmp.Or(waitErr, err)
}

// Settle 等待 VM 发出的页面资源请求完成，请求完成回调中发出的新请求一并等待
func (runtime *Runtime) Settle(ctx context.Context) error {
	done := make(chan struct{})
	if !runtime.loop.post(func() {
		if runtime.agent.pending == 0 {
			close(done)
			return
		}
		runtime.agent.settled = append(runtime.agent.settled, done)
	}) {
		return errClosed
	}
	_, err := await(ctx, runtime, done)
	return err
}

type snapshotResult struct {
	value string
	err   error
}

// LastProofAsync 返回最近一次 snapshot 是否经异步分片完成
func (runtime *Runtime) LastProofAsync() bool {
	return runtime.lastProofAsync.Load()
}

// appendMetrics 仅在分片线程调用，追加指标并置位 hasMetrics
func (runtime *Runtime) appendMetrics(items ...BotGuardMetric) {
	runtime.metrics = append(runtime.metrics, items...)
	runtime.hasMetrics.Store(true)
}

// runSnapshotTimed 仅在分片线程调用，在单次 cgo 中完成设表、调用 snapshot、排空微任务与处理拒绝
// 同步返回时当场记录指标并调用 finish；异步完成时暂存同步阶段 CPU 耗时，待 deliver 回调再结算
func (runtime *Runtime) runSnapshotTimed(started, pace, limit float64, digest string, hasDigest bool, finish func(string, error)) (float64, error) {
	state := runtime.agent
	runtime.nextResult++
	id := runtime.nextResult
	runtime.appendMetrics(BotGuardMetric{Metric: "ec", Label: "n", Value: 1})
	var syncCPU float64
	runtime.pendingResults.Add(1)
	runtime.results[id] = func(value string) {
		recordSnapshotCost(syncCPU)
		runtime.appendMetrics(
			BotGuardMetric{Metric: "el", Label: "n", Value: math.Floor(runtime.loop.now() - started)},
			BotGuardMetric{Metric: "frs", Value: float64(len(value))})
		finish(value, nil)
	}
	state.depth++
	res, err := state.cx.RunSnapshot(started, pace, limit, runtime.runSnap, runtime.snapshot, digest, hasDigest, runtime.deliver, id, state.track, state.notify)
	state.depth--
	if err != nil {
		delete(runtime.results, id)
		runtime.pendingResults.Add(-1)
		state.release(err)
		return res.ClockEnd, fmt.Errorf("执行 WAA snapshot: %w", err)
	}
	runtime.lastProofAsync.Store(!res.Done)
	if res.Done {
		delete(runtime.results, id)
		recordSnapshotCost(res.CPUMS)
		runtime.appendMetrics(
			BotGuardMetric{Metric: "el", Label: "n", Value: math.Floor(res.ClockEnd - started)},
			BotGuardMetric{Metric: "frs", Value: float64(len(res.Proof))})
		finish(res.Proof, nil)
		runtime.pendingResults.Add(-1)
	} else {
		syncCPU = res.CPUMS
	}
	return res.ClockEnd, nil
}

// TakeMetrics 以宿主维护任务取出上次以来记录的 BotGuard 指标，不推进 VM 时钟且不占用空闲区间
// 排在当前时刻之前已入队的任务之后执行，对应官网包装层以 setTimeout(0) 上报的时机
// VM 空闲、无待决 snapshot 且无积攒指标时直接返回 nil，避免唤醒空闲分片线程
func (runtime *Runtime) TakeMetrics(ctx context.Context) ([]BotGuardMetric, error) {
	if !runtime.hasMetrics.Load() && runtime.pendingResults.Load() == 0 {
		if idle, closed := runtime.loop.idle(); closed {
			return nil, errClosed
		} else if idle && !runtime.hasMetrics.Load() && runtime.pendingResults.Load() == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, nil
		}
	}
	result := make(chan []BotGuardMetric, 1)
	if !runtime.loop.postHost(func() {
		taken := runtime.metrics
		runtime.metrics = nil
		runtime.hasMetrics.Store(false)
		result <- taken
	}) {
		return nil, errClosed
	}
	return await(ctx, runtime, result)
}

// cleanupOnThread 仅在分片线程调用，释放本 VM 全部根表句柄与原生回调，保留同分片共享资产与兄弟 VM
func (runtime *Runtime) cleanupOnThread() {
	if runtime.agent == nil || runtime.agent.cx == nil {
		return
	}
	cx := runtime.agent.cx
	cx.Release(runtime.snapshot)
	cx.Release(runtime.shutdown)
	cx.Release(runtime.prompt)
	cx.Release(runtime.mouse)
	cx.Release(runtime.key)
	cx.Release(runtime.clear)
	cx.Release(runtime.setStorage)
	cx.Release(runtime.runSnap)
	cx.Release(runtime.deliver)
	runtime.snapshot, runtime.shutdown, runtime.prompt, runtime.mouse, runtime.key, runtime.clear, runtime.setStorage, runtime.runSnap, runtime.deliver = 0, 0, 0, 0, 0, 0, 0, 0, 0
	clear(runtime.results)
	runtime.pendingResults.Store(0)
	runtime.metrics = nil
	runtime.hasMetrics.Store(false)
	runtime.agent.close()
}

// Close 幂等结束 VM 生命周期并停止事件循环，可跨 goroutine 调用
// 先尝试执行 shutdown 回调（最多等 1 秒），再关闭循环并等待退出（最多等 1 秒）
// 超时仍未退出时按 vmID 调用 InterruptVM 定向中断
func (runtime *Runtime) Close() {
	runtime.closeOnce.Do(func() {
		if runtime.shutdown != 0 {
			done := make(chan struct{})
			if runtime.loop.post(func() {
				if value, err := runtime.agent.invoke(runtime.shutdown, 0); err == nil {
					runtime.agent.cx.ReleaseValue(value)
				} else {
					runtime.agent.release(err)
				}
				close(done)
			}) {
				select {
				case <-done:
				case <-time.After(time.Second):
				}
			}
		}
		runtime.loop.close()
		select {
		case <-runtime.loop.exited:
		case <-time.After(time.Second):
			if runtime.agent != nil {
				runtime.agent.cx.InterruptVM(runtime.loop.vmID)
			}
			select {
			case <-runtime.loop.exited:
			case <-time.After(time.Second):
			}
		}
	})
}
