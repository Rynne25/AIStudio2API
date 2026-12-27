package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
)

// interactiveFrameRate 是无头 Worker 未指定账户刷新率时的默认软件 vsync 频率（Hz）
const interactiveFrameRate = 60

// idleMinimizeDelay 为无头 Worker 最后一次界面操作后发出 memory-pressure 的空闲时长
const idleMinimizeDelay = 25 * time.Second

// readyMinimizeDelay 为无头 Worker 就绪后发出一次 memory-pressure 的延迟，回收浏览器启动与首次载入留下的渲染目标与 GC 垃圾
const readyMinimizeDelay = 2 * time.Second

// responseUnboostDelay 为流式响应结束后保持高刷新帧率的宽限时长，覆盖伴随 CountTokens、HaTS 与页面后台动画帧
var responseUnboostDelay = 3 * time.Second

// minimizeMemory 在无界面操作时发出 memory-pressure heap-minimize，回收各进程 GC 堆与软件 WebRender 缓存
// 界面操作期间到期时记为 minimizePending，待操作结束后按 readyMinimizeDelay 补发
func (worker *Worker) minimizeMemory() {
	if worker.host != nil {
		worker.host.minimizeMemory()
		return
	}
	worker.frameMu.Lock()
	if worker.frameClosed {
		worker.frameMu.Unlock()
		return
	}
	if worker.frameBoosts > 0 {
		worker.minimizePending = true
		worker.frameMu.Unlock()
		return
	}
	worker.minimizePending = false
	worker.frameMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := worker.chromeEvaluate(ctx, "Services.obs.notifyObservers(null, 'memory-pressure', 'heap-minimize')"); err != nil {
		slog.Warn("Camoufox 空闲回收内存失败", "error", err)
	}
}

// applySharedRenderState 在不持有 host.frameMu 的前提下切换共享宿主中本账户容器的刷新分频与图层绘制状态
func (worker *Worker) applySharedRenderState(ctx context.Context, ctxID string, active bool, containerDiv, globalDiv int, wSeq, gSeq uint64) error {
	expr := containerRenderStateExpr(worker.userContextID, ctxID, active, containerDiv, globalDiv, wSeq, gSeq)
	worker.mu.Lock()
	ownChrome := worker.chromeCtxID
	worker.mu.Unlock()
	if ownChrome != "" {
		_, err := worker.client.evaluate(ctx, ownChrome, expr)
		return err
	}
	_, err := worker.host.chromeEvaluate(ctx, expr)
	return err
}

// boostFrames 在无头 Worker 界面操作期间将本账户容器的刷新分频设为 1、关闭空闲布局节流并开启本窗口图层绘制
// 返回的释放函数幂等；本账户全部并发操作结束后恢复本账户的 1 Hz 空闲分频与 500 ms 空闲节流，宿主全部空闲时再恢复主进程 vsync 分频
// 共享宿主模式下在 host.frameMu 内维护计数、序号与定时器，BiDi IPC 在锁外执行
func (worker *Worker) boostFrames(ctx context.Context) (func(), error) {
	if !worker.options.Headless || worker.options.liveView {
		return func() {}, nil
	}
	containerDiv := max(interactiveFrameRate, worker.profile.FrameRate)
	if host := worker.host; host != nil {
		var needWorker, needGlobal bool
		var ctxID string
		var globalDiv int
		var wSeq, gSeq uint64
		host.frameMu.Lock()
		if host.frameClosed {
			host.frameMu.Unlock()
			return func() {}, nil
		}
		if worker.workerBoosts == 0 {
			needWorker = true
			wSeq = host.nextContainerFrameSeqLocked(worker.userContextID)
			worker.mu.Lock()
			ctxID = worker.contextID
			worker.mu.Unlock()
		}
		if host.frameBoosts == 0 {
			needGlobal = true
			globalDiv = 1
			host.globalFrameSeq++
			gSeq = host.globalFrameSeq
			if host.idle != nil {
				host.idle.Stop()
			}
			if host.settle != nil && host.settle.Stop() {
				host.minimizePending = true
			}
		}
		worker.workerBoosts++
		host.frameBoosts++
		host.frameMu.Unlock()

		release := sync.OnceFunc(func() {
			var restoreWorker, restoreGlobal bool
			var restoreCtxID string
			var restoreDiv int
			var rwSeq, rgSeq uint64
			host.frameMu.Lock()
			worker.workerBoosts--
			host.frameBoosts--
			if host.frameClosed {
				host.frameMu.Unlock()
				return
			}
			if worker.workerBoosts == 0 {
				restoreWorker = true
				rwSeq = host.nextContainerFrameSeqLocked(worker.userContextID)
				worker.mu.Lock()
				restoreCtxID = worker.contextID
				worker.mu.Unlock()
			}
			if host.frameBoosts == 0 {
				restoreGlobal = true
				restoreDiv = host.idleDivisor
				host.globalFrameSeq++
				rgSeq = host.globalFrameSeq
				if host.minimizePending {
					if host.settle != nil {
						host.settle.Reset(readyMinimizeDelay)
					} else {
						host.settle = time.AfterFunc(readyMinimizeDelay, host.minimizeMemory)
					}
				}
				if host.idle != nil {
					host.idle.Reset(idleMinimizeDelay)
				}
			}
			host.frameMu.Unlock()
			if restoreWorker || restoreGlobal {
				restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := worker.applySharedRenderState(restoreCtx, restoreCtxID, false, containerDiv, restoreDiv, rwSeq, rgSeq); err != nil {
					slog.Warn("恢复 Camoufox 刷新帧率失败", "ucid", worker.userContextID, "error", err)
				}
			}
		})
		if needWorker || needGlobal {
			applyCtx, cancelApply := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err := worker.applySharedRenderState(applyCtx, ctxID, true, containerDiv, globalDiv, wSeq, gSeq)
			cancelApply()
			if err != nil {
				release()
				return nil, fmt.Errorf("提高 Camoufox 刷新帧率: %w", err)
			}
		}
		return release, nil
	}
	worker.frameMu.Lock()
	defer worker.frameMu.Unlock()
	if worker.frameClosed {
		return func() {}, nil
	}
	if worker.frameBoosts == 0 {
		worker.mu.Lock()
		ctxID := worker.contextID
		worker.mu.Unlock()
		if _, err := worker.chromeEvaluate(ctx, containerRenderStateExpr(0, ctxID, true, containerDiv, 1, 0, 0)); err != nil {
			return nil, fmt.Errorf("提高 Camoufox 刷新帧率: %w", err)
		}
		if worker.idle != nil {
			worker.idle.Stop()
		}
		if worker.settle != nil && worker.settle.Stop() {
			worker.minimizePending = true
		}
	}
	worker.frameBoosts++
	var once sync.Once
	return func() {
		once.Do(func() {
			worker.frameMu.Lock()
			defer worker.frameMu.Unlock()
			worker.frameBoosts--
			if worker.frameBoosts > 0 || worker.frameClosed {
				return
			}
			restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			worker.mu.Lock()
			ctxID := worker.contextID
			worker.mu.Unlock()
			if _, err := worker.chromeEvaluate(restoreCtx, containerRenderStateExpr(0, ctxID, false, containerDiv, containerDiv, 0, 0)); err != nil {
				slog.Warn("恢复 Camoufox 刷新帧率失败", "error", err)
			}
			if worker.minimizePending {
				if worker.settle != nil {
					worker.settle.Reset(readyMinimizeDelay)
				} else {
					worker.settle = time.AfterFunc(readyMinimizeDelay, worker.minimizeMemory)
				}
			}
			if worker.idle != nil {
				worker.idle.Reset(idleMinimizeDelay)
			}
		})
	}, nil
}

// unboostAfter 在 delay 后释放一次帧率提升；Worker 关闭前已排队的定时器被取消
func (worker *Worker) unboostAfter(unboost func(), delay time.Duration) {
	if delay <= 0 {
		unboost()
		return
	}
	if host := worker.host; host != nil {
		host.frameMu.Lock()
		if host.frameClosed {
			host.frameMu.Unlock()
			return
		}
		if host.unboostTimers == nil {
			host.unboostTimers = make(map[*time.Timer]pendingUnboost)
		}
		var timer *time.Timer
		timer = time.AfterFunc(delay, func() {
			host.frameMu.Lock()
			delete(host.unboostTimers, timer)
			closed := host.frameClosed
			host.frameMu.Unlock()
			if !closed {
				unboost()
			}
		})
		host.unboostTimers[timer] = pendingUnboost{worker: worker, unboost: unboost}
		host.frameMu.Unlock()
		return
	}
	worker.frameMu.Lock()
	if worker.frameClosed {
		worker.frameMu.Unlock()
		return
	}
	if worker.unboostTimers == nil {
		worker.unboostTimers = make(map[*time.Timer]struct{})
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		worker.frameMu.Lock()
		delete(worker.unboostTimers, timer)
		closed := worker.frameClosed
		worker.frameMu.Unlock()
		if !closed {
			unboost()
		}
	})
	worker.unboostTimers[timer] = struct{}{}
	worker.frameMu.Unlock()
}

// stopFrameTimers 停止全部空闲回收与延迟降帧定时器，并阻止关闭后继续发送帧率恢复命令
func (worker *Worker) stopFrameTimers() {
	worker.frameMu.Lock()
	worker.frameClosed = true
	if worker.idle != nil {
		worker.idle.Stop()
	}
	if worker.settle != nil {
		worker.settle.Stop()
	}
	for timer := range worker.unboostTimers {
		timer.Stop()
		delete(worker.unboostTimers, timer)
	}
	worker.frameMu.Unlock()
}

const browserWindowURL = "chrome://browser/content/browser.xhtml"

// bindOwnChromeContext 查找并缓存承载 contentCtxID 所在顶层浏览器窗口的 BiDi chrome context ID
func (worker *Worker) bindOwnChromeContext(ctx context.Context, contentCtxID string) error {
	if worker.host == nil || contentCtxID == "" {
		return nil
	}
	expr := fmt.Sprintf(`(() => {
  try {
    const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
    for (const win of Services.wm.getEnumerator("navigator:browser")) {
      const tab = win.gBrowser?.tabs.find(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
      if (tab) return NavigableManager.getIdForBrowsingContext(win.browsingContext) || "";
    }
  } catch {}
  return "";
})()`, contentCtxID)
	res, err := worker.host.chromeEvaluate(ctx, expr)
	if err != nil {
		return err
	}
	if id, _ := res["value"].(string); id != "" {
		worker.mu.Lock()
		worker.chromeCtxID = id
		worker.mu.Unlock()
		return nil
	}
	return errors.New("Camoufox BiDi 没有浏览器主窗口")
}

// chromeContext 返回当前 Worker 所属浏览器窗口界面层的 BiDi context ID，首次查询后缓存在 Worker 上
func (worker *Worker) chromeContext(ctx context.Context) (string, error) {
	worker.mu.Lock()
	cached := worker.chromeCtxID
	worker.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	if worker.host != nil {
		return worker.host.chromeContext(ctx)
	}
	tree, err := worker.client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0, "moz:scope": "chrome"})
	if err != nil {
		return "", err
	}
	contexts, _ := tree["contexts"].([]any)
	for _, item := range contexts {
		window, _ := item.(map[string]any)
		if window["url"] == browserWindowURL {
			id, _ := window["context"].(string)
			if id != "" {
				worker.mu.Lock()
				worker.chromeCtxID = id
				worker.mu.Unlock()
				return id, nil
			}
		}
	}
	return "", errors.New("Camoufox BiDi 没有浏览器主窗口")
}

func (worker *Worker) chromeEvaluate(ctx context.Context, expression string) (map[string]any, error) {
	worker.mu.Lock()
	ownChrome := worker.chromeCtxID
	worker.mu.Unlock()
	if ownChrome == "" && worker.host != nil {
		return worker.host.chromeEvaluate(ctx, expression)
	}
	contextID, err := worker.chromeContext(ctx)
	if err != nil {
		return nil, err
	}
	return worker.client.evaluate(ctx, contextID, expression)
}

// ensureChromeChannel 缓存浏览器主窗口 context 并一次性订阅 script.message
func (worker *Worker) ensureChromeChannel(ctx context.Context) (string, error) {
	contextID, err := worker.chromeContext(ctx)
	if err != nil {
		return "", err
	}
	worker.mu.Lock()
	subscribed := worker.chromeSubscribed
	worker.mu.Unlock()
	if !subscribed {
		// 优先仅为当前浏览器窗口订阅 script.message，若引擎限制 contexts 为内容页则退回全局订阅（BiDi 规范保证去重）
		if _, err := worker.client.command(ctx, "session.subscribe", map[string]any{
			"events":   []string{"script.message"},
			"contexts": []string{contextID},
		}); err != nil {
			if _, globalErr := worker.client.command(ctx, "session.subscribe", map[string]any{
				"events": []string{"script.message"},
			}); globalErr != nil {
				return "", fmt.Errorf("订阅主窗口 script.message: %w", globalErr)
			}
		}
		worker.mu.Lock()
		worker.chromeSubscribed = true
		worker.mu.Unlock()
	}
	return contextID, nil
}

// chromeCallFunction 在浏览器主窗口的界面层调用函数声明，支持传入 bidiChannelArgument 接收流式消息
func (worker *Worker) chromeCallFunction(ctx context.Context, declaration string, arguments ...any) (map[string]any, error) {
	contextID, err := worker.ensureChromeChannel(ctx)
	if err != nil {
		return nil, err
	}
	return worker.client.callFunction(ctx, contextID, declaration, arguments...)
}

const selectTabExpression = `(() => {
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  for (const win of Services.wm.getEnumerator("navigator:browser")) {
    const tab = win.gBrowser?.tabs.find(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
    if (tab) { win.gBrowser.selectedTab = tab; break; }
  }
})()`

const selectTabAndRenderExpression = `(() => {
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  for (const win of Services.wm.getEnumerator("navigator:browser")) {
    const tab = win.gBrowser?.tabs.find(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
    if (tab) {
      win.gBrowser.selectedTab = tab;
      if (tab.linkedBrowser) tab.linkedBrowser.renderLayers = true;
      break;
    }
  }
})()`

// trackTab 登记账户新开的标签页：按账户设置它的输入节奏，有头窗口另记下用户关掉它时的处理
func (worker *Worker) trackTab(contextID string) {
	worker.client.setContextBehavior(contextID, worker.rhythm, worker.profile.Pointer)
	if worker.headedWindow() {
		worker.openTabs.Add(1)
		worker.client.watchTab(contextID, worker.tabClosed)
	}
}

func (worker *Worker) createWindow(ctx context.Context) (string, error) {
	params := map[string]any{"type": "window"}
	if worker.userContext != "" {
		params["userContext"] = worker.userContext
	}
	created, err := worker.client.command(ctx, "browsingContext.create", params)
	if err != nil {
		return "", fmt.Errorf("打开浏览器新窗口失败: %w", err)
	}
	contextID, _ := created["context"].(string)
	if contextID == "" {
		return "", errors.New("浏览器打开新窗口失败")
	}
	worker.trackTab(contextID)
	return contextID, nil
}

func (worker *Worker) createTab(ctx context.Context) (string, error) {
	params := map[string]any{"type": "tab", "background": true}
	worker.mu.Lock()
	refContext := worker.contextID
	worker.mu.Unlock()
	if refContext != "" {
		params["referenceContext"] = refContext
	}
	if worker.userContext != "" {
		params["userContext"] = worker.userContext
	}
	created, err := worker.client.command(ctx, "browsingContext.create", params)
	if err != nil {
		return "", fmt.Errorf("打开新标签页: %w", err)
	}
	contextID, _ := created["context"].(string)
	if contextID == "" {
		return "", errors.New("Camoufox BiDi 新标签页无效")
	}
	worker.trackTab(contextID)
	return contextID, nil
}

func (worker *Worker) inputMutex() *sync.Mutex {
	return &worker.inputMu
}

func (worker *Worker) inputWaiterCount() *atomic.Int32 {
	return &worker.inputWaiters
}

func (worker *Worker) unlockInput() {
	worker.inputMutex().Unlock()
}

// lockInput 为前台操作取得 inputMu
func (worker *Worker) lockInput() {
	waiters := worker.inputWaiterCount()
	waiters.Add(1)
	worker.inputMutex().Lock()
	waiters.Add(-1)
}

// lockInputWithin 为前台操作取得 inputMu，ctx 结束或等满 limit 时放弃等待并返回错误，此后取得的 inputMu 立即释放
func (worker *Worker) lockInputWithin(ctx context.Context, limit time.Duration) error {
	waiters := worker.inputWaiterCount()
	mu := worker.inputMutex()
	waiters.Add(1)
	locked := make(chan struct{})
	go func() {
		mu.Lock()
		close(locked)
	}()
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	var err error
	select {
	case <-locked:
	case <-ctx.Done():
		err = ctx.Err()
	case <-timeout.C:
		err = context.DeadlineExceeded
	}
	waiters.Add(-1)
	if err != nil {
		go func() {
			<-locked
			mu.Unlock()
		}()
	}
	return err
}

// lockInputIdle 在没有前台操作等待时取得 inputMu，后台新开对话让界面运行先接收输入
func (worker *Worker) lockInputIdle() {
	waiters := worker.inputWaiterCount()
	mu := worker.inputMutex()
	for {
		mu.Lock()
		if waiters.Load() == 0 {
			return
		}
		mu.Unlock()
		runtime.Gosched()
	}
}

func (worker *Worker) getSelected() string {
	worker.mu.Lock()
	selected := worker.selected
	worker.mu.Unlock()
	return selected
}

func (worker *Worker) setSelected(contextID string) {
	worker.mu.Lock()
	worker.selected = contextID
	worker.mu.Unlock()
}

// clearSelectedLocked 在持有 worker.mu 时清除与 contextID 匹配的选中记录
func (worker *Worker) clearSelectedLocked(contextID string) {
	if worker.selected == contextID {
		worker.selected = ""
	}
}

// selectTab 经浏览器界面层选中标签页并记为选中；调用方持有 inputMu
func (worker *Worker) selectTab(ctx context.Context, contextID string) error {
	if _, err := worker.chromeEvaluate(ctx, fmt.Sprintf(selectTabExpression, contextID)); err != nil {
		return fmt.Errorf("选中新标签页: %w", err)
	}
	worker.setSelected(contextID)
	return nil
}

// openTab 在后台新建标签页并选中它，返回其 context；调用方持有 inputMu
func (worker *Worker) openTab(ctx context.Context) (string, error) {
	contextID, err := worker.createTab(ctx)
	if err != nil {
		return "", err
	}
	if err := worker.selectTab(ctx, contextID); err != nil {
		return "", errors.Join(err, worker.closeTab(contextID))
	}
	return contextID, nil
}

// closeBrowser 关闭未完成启动的 Camoufox，保留账户缓存锁
func (worker *Worker) closeBrowser() error {
	err := worker.process.Close()
	worker.process = nil
	return err
}

func (worker *Worker) abort() error {
	if worker == nil {
		return nil
	}
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return nil
	}
	worker.closed = true
	var contexts []string
	seen := make(map[string]struct{}, len(worker.chats)+len(worker.tabs)+1)
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
		if tab.contextID != "" {
			contexts = append(contexts, tab.contextID)
			seen[tab.contextID] = struct{}{}
		}
	}
	for contextID := range worker.tabs {
		if _, ok := seen[contextID]; !ok {
			contexts = append(contexts, contextID)
			seen[contextID] = struct{}{}
		}
	}
	if worker.contextID != "" {
		if _, ok := seen[worker.contextID]; !ok {
			contexts = append(contexts, worker.contextID)
		}
	}
	worker.syncReadyPages()
	host := worker.host
	connection := worker.connection
	process := worker.process
	worker.mu.Unlock()
	worker.closeProxyRelay()
	if host != nil {
		return worker.releaseSharedHost(false, contexts)
	}
	worker.stopFrameTimers()
	worker.stopChromeStreamBridge()
	if connection != nil {
		_ = connection.Close()
	}
	closeErr := process.Close()
	if process == nil || process.terminated() {
		closeErr = errors.Join(closeErr, releaseAccountCache(worker.cacheLock))
	}
	return closeErr
}

// PageCatalog 返回当前页面载入时 GetLoggingContext、GetAiStudioBenefitTier 与 ListModels 的响应正文
func (worker *Worker) PageCatalog() PageCatalog {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.pageCatalog
}

// DriveAccessToken 返回当前页面冷启动时观察到的 Drive access token、取得时刻与是否被 401 拒绝
func (worker *Worker) DriveAccessToken() (string, time.Time, bool) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.driveToken, worker.driveTokenAt, worker.driveDenied
}

// Reload 在新标签页按官网冷启动重新载入页面，成功后切换过去并保留原页面直至其进行中请求结束
// 载入失败时关闭新标签页，原页面保持不变
func (worker *Worker) Reload(ctx context.Context) error {
	worker.mu.Lock()
	if worker.closed {
		err := worker.closedErrorLocked()
		worker.mu.Unlock()
		return err
	}
	options := worker.options
	worker.mu.Unlock()
	options.StartupProgress = nil
	worker.lockInput()
	defer worker.unlockInput()
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	if err := worker.grantInteractionPermissions(ctx, worker.currentInteractionOrigins()); err != nil {
		return err
	}
	contextID, err := worker.openTab(ctx)
	if err != nil {
		return err
	}
	loaded, err := worker.openPage(ctx, options, contextID, true)
	if err != nil {
		worker.mu.Lock()
		worker.clearSelectedLocked(contextID)
		worker.mu.Unlock()
		return errors.Join(err, worker.closeTab(contextID))
	}
	return worker.switchTab(contextID, loaded)
}

// switchTab 切换到已载入页面的标签页，关闭空闲的额外标签页并退役在用标签页，在用标签页在其中最后一个请求结束后关闭
func (worker *Worker) switchTab(contextID string, loaded loadedPage) error {
	worker.mu.Lock()
	previous := worker.contextID
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	var extra []*chatTab
	if len(worker.chats) > 1 {
		extra = worker.chats[1:]
	}
	worker.reloads++
	worker.contextID, worker.page, worker.state, worker.pageCatalog = contextID, loaded.page, loaded.state, loaded.catalog
	worker.driveToken, worker.driveTokenAt, worker.driveDenied = loaded.driveToken, loaded.driveTokenAt, loaded.driveDenied
	worker.chats = []*chatTab{{contextID: contextID, page: loaded.page, model: loaded.model}}
	worker.syncReadyPages()
	if previous != contextID || worker.selected == "" {
		worker.selected = contextID
	}
	var closing []string
	retire := func(id string) {
		if use := worker.tabs[id]; use != nil {
			use.retired = true
			return
		}
		worker.clearSelectedLocked(id)
		closing = append(closing, id)
	}
	if previous != contextID {
		retire(previous)
	}
	for _, tab := range extra {
		retire(tab.contextID)
	}
	worker.notifyChats()
	worker.mu.Unlock()
	var err error
	for _, id := range closing {
		err = errors.Join(err, worker.closeTab(id))
	}
	return err
}

// beginRequest 记下当前标签页的一个受保护请求并返回其 contextID 与页面对象，调用方须持有 mu
func (worker *Worker) beginRequest() (string, pageHandle) {
	worker.useTab(worker.contextID)
	return worker.contextID, worker.page
}

// useTab 记下 contextID 标签页中开始的一个请求，调用方持有 mu
func (worker *Worker) useTab(contextID string) {
	use := worker.tabs[contextID]
	if use == nil {
		use = &tabUse{}
		worker.tabs[contextID] = use
	}
	use.requests++
}

// finishRequest 结束标签页中的一个受保护请求，已被替换的标签页在其中最后一个请求结束后关闭
func (worker *Worker) finishRequest(contextID string) {
	worker.mu.Lock()
	use := worker.tabs[contextID]
	use.requests--
	idle := use.requests == 0
	if idle {
		delete(worker.tabs, contextID)
	}
	closing := idle && use.retired && !worker.closed
	if closing {
		worker.clearSelectedLocked(contextID)
	}
	worker.mu.Unlock()
	if closing {
		if err := worker.closeTab(contextID); err != nil {
			slog.Warn("关闭已替换的 Camoufox 标签页失败", "context", contextID, "error", err)
		}
	}
}

func (worker *Worker) closeTab(contextID string) error {
	worker.mu.Lock()
	client := worker.client
	worker.mu.Unlock()
	if client == nil {
		return nil
	}
	if client.unwatchTab(contextID) != nil {
		worker.openTabs.Add(-1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.command(ctx, "browsingContext.close", map[string]any{"context": contextID}); err != nil {
		return fmt.Errorf("关闭标签页: %w", err)
	}
	client.clearContextState(contextID)
	return nil
}

// ProtocolHeaders 返回当前页面观察到的 MakerSuite 公共请求头副本（publicHeaderNames）
func (worker *Worker) ProtocolHeaders(ctx context.Context) (http.Header, error) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if worker.closed {
		return nil, worker.closedErrorLocked()
	}
	return worker.state.Headers.Clone(), nil
}

// Proof 在一次页面调用中写入官网 prompt 并为 SHA-256 digest 生成 fresh WAA proof，页面值未同步时最多重试 5 秒
func (worker *Worker) Proof(ctx context.Context, digest string, prompt string) (string, error) {
	lockStarted := time.Now()
	worker.lockInput()
	defer worker.unlockInput()
	worker.mu.Lock()
	defer worker.mu.Unlock()
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(lockStarted))
	if worker.closed {
		return "", worker.closedErrorLocked()
	}
	prompt = normalizePromptNewlines(prompt)
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, err := worker.client.callFunction(ctx, worker.contextID, proofFunction, worker.page, prompt, digest)
		if err != nil {
			return "", fmt.Errorf("生成 fresh WAA proof: %w", err)
		}
		if result["type"] != "null" {
			value, _ := result["value"].(string)
			var page struct {
				Proof string `json:"proof"`
				pageProofTiming
			}
			if err := json.Unmarshal([]byte(value), &page); err != nil {
				return "", fmt.Errorf("解析 fresh WAA proof: %w", err)
			}
			if !strings.HasPrefix(page.Proof, "!") {
				return "", errors.New("fresh WAA proof 前缀无效")
			}
			page.observe(ctx, locked)
			return page.Proof, nil
		}
		if time.Now().After(deadline) {
			return "", errors.New("官网 prompt 状态未同步")
		}
		if err := waitContext(ctx, 100*time.Millisecond); err != nil {
			return "", err
		}
	}
}

// State 返回 runtime 的不可变状态副本
func (worker *Worker) State() State {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	state := worker.state
	state.Headers = state.Headers.Clone()
	return state
}

// pageUnloadDelay 是标签页离开官网页面后等浏览器发出页面卸载时 sendBeacon 上报的时长
