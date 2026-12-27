package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
	"github.com/gofrs/flock"
	"github.com/gorilla/websocket"
)

const aiStudioOrigin = "https://aistudio.google.com"

const generateContentPath = "/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent"

// directGenerateMark 是 SendProtected 发出的 GenerateContent 在页面 XHR 的 Content-Type 值后追加的参数，浏览器桥在请求发出前删去，不发往上游
const directGenerateMark = "; aistudio2api-direct=1"

// publicHeaderNames 是页面 MakerSuite 请求共用的公共头，x-goog-ext-519733851-bin 由页面 GetLoggingContext 响应得出
var publicHeaderNames = []string{
	"x-goog-api-key",
	"x-goog-authuser",
	"x-user-agent",
	"x-aistudio-visit-id",
	"user-agent",
}

// Worker 保存单个账户的长驻 Camoufox 进程、标签页池与 WAA service
//
// 锁归属：
//   - mu：保护主页状态（contextID/page/state/closed/pageCatalog/driveToken*/interactionOrigins）、
//     标签页池（tabs/chats/chatsChanged/chatOpening/chatOpenErr/reloads/selected）与主窗口通道缓存（chrome*）
//   - inputMu：串行化页面可信输入与标签页切换（配合原子计数 inputWaiters 让前台优先）
//   - frameMu：单进程模式下保护 frameBoosts、frameClosed、unboostTimers、idle、settle、minimizePending 与帧率切换；
//     共享宿主模式下改由 host.frameMu 接管并保护 workerBoosts（host/userContext/userContextID 启动后不变）
//   - genRouteMu：保护 genRouteChanged、directGen、armedGen（同标签页界面 Generate 与 SendProtected 互斥）
//   - bridgeInitMu：串行化主窗口常驻流式响应桥的首次安装
//   - bridgeMu：保护 bridgeStreams 与 bridgeCancel
//
// 跨锁顺序：inputMu → frameMu / host.frameMu → mu；
// inputMu → bridgeInitMu → genRouteMu / mu；
// bridgeInitMu → bridgeMu；mu、genRouteMu 与 bridgeMu 为叶锁，持有期间不再获取其余锁
type Worker struct {
	mu         sync.Mutex
	process    *browserProcess
	connection *websocket.Conn
	client     *bidiClient
	contextID  string
	rhythm     rhythm.Rhythm
	profile    AccountProfile
	// page 为页面主世界中保存官方 WAA service 与受保护请求状态的对象
	page   pageHandle
	state  State
	closed bool
	// closedReason 是窗口被用户关掉或浏览器没有回应而结束时的原因，服务自己关闭时为空
	closedReason error
	// abandoned 在 closedReason 非空时为真，供调度无锁读取
	abandoned atomic.Bool
	// openTabs 是有头窗口中账户打开着的标签页数
	openTabs  atomic.Int32
	cacheLock *flock.Flock
	// cookieChanges 是尚未交给 options.CookiesChanged 的登录 Cookie 变化次数
	cookieChanges atomic.Int32
	// cookieOrder 是启动时写入浏览器的各 Cookie 的序号
	cookieOrder map[cookieKey]int
	// interactionOrigins 是已恢复 Cookie 对应站点及官网的 origin 列表，用于写入与刷新 Firefox 交互权限
	interactionOrigins []string
	pageCatalog        PageCatalog
	// driveToken、driveTokenAt 与 driveDenied 是页面冷启动 GenerateAccessToken 观察到的 Drive 令牌与 401 状态
	driveToken   string
	driveTokenAt time.Time
	driveDenied  bool
	// options 是启动选项，重新载入页面时沿用
	options Options
	// tabs 是有进行中受保护请求或已被替换的标签页，键为标签页的 context
	tabs map[string]*tabUse
	// chats 是可运行界面对话的标签页，第一个是当前页面所在的标签页
	chats []*chatTab
	// readyPages 是当前未重置的可立即接收请求的界面对话标签页数，供选号路径无锁读取
	readyPages atomic.Int32
	// chatsChanged 在界面对话标签页空出或新开结束时关闭
	chatsChanged chan struct{}
	// chatOpening 表示正在后台新开界面对话标签页，chatOpenErr 是最近一次新开失败的原因
	chatOpening atomic.Bool
	chatOpenErr error
	// reloads 是重新载入切换标签页的次数，用于丢弃切换前开始新开的标签页
	reloads uint64
	// selected 是浏览器窗口中选中的标签页
	selected string
	inputMu  sync.Mutex
	// inputWaiters 是正在等待 inputMu 的前台操作数
	inputWaiters atomic.Int32
	frameMu      sync.Mutex
	// frameBoosts 是进行中的界面操作数，大于 0 时 vsync 不分频并启用图层绘制
	frameBoosts int
	// frameClosed 表示 Worker 已开始关闭，不再发送帧率或内存回收命令
	frameClosed bool
	// unboostTimers 保存响应结束后尚未到期的延迟降帧定时器
	unboostTimers map[*time.Timer]struct{}
	// idle 在最后一次界面操作 idleMinimizeDelay 后发出 memory-pressure
	idle *time.Timer
	// settle 在 Worker 就绪 readyMinimizeDelay 后发出一次 memory-pressure
	settle *time.Timer
	// minimizePending 表示有一次内存回收因界面提帧而被推迟，待 frameBoosts 归零后按 readyMinimizeDelay 补发
	minimizePending bool
	genRouteMu      sync.Mutex
	genRouteChanged chan struct{}
	// directGen 记录各标签页正在经 SendProtected 直接发出的 GenerateContent 请求数
	directGen map[string]int
	// armedGen 记录各标签页当前已登记等待界面 GenerateContent 发出的状态
	armedGen map[string]bool
	// chromeCtxID 缓存浏览器主窗口界面层的 BiDi context ID
	chromeCtxID string
	// chromeSubscribed 表示已为浏览器主窗口订阅 script.message
	chromeSubscribed bool
	// chromeBridgeReady 表示浏览器主窗口常驻流式响应桥已安装
	chromeBridgeReady bool
	// chromeBridgeChID 是常驻主窗口流式响应桥使用的 script.message 通道 ID
	chromeBridgeChID string
	bridgeInitMu     sync.Mutex
	bridgeMu         sync.Mutex
	// bridgeStreams 按 streamID 分发主窗口流式响应桥推送的发出确认、响应头、正文块与结束标记
	bridgeStreams map[string]*bridgeStream
	// bridgeCancel 结束主窗口流式响应桥的分发协程
	bridgeCancel context.CancelCauseFunc

	// host 为多账户共享单浏览器进程时的宿主对象，单进程直接启动模式为 nil
	host *browserHost
	// userContext 与 userContextID 为共享宿主上本账户容器的 BiDi UUID 与 Firefox 内部编号（slot 0 为空/0）
	userContext       string
	userContextID     uint32
	windowOuterW      int
	windowOuterH      int
	containerPrefKeys []string
	proxyRelay        *proxydial.Relay
	// workerBoosts 记录本账户在共享宿主上的活跃提帧计数，由 host.frameMu 保护
	workerBoosts int

	window windowStatus
}

// tabUse 是一个标签页中进行中的受保护请求数，retired 表示该标签页已被重新载入的页面替换
type tabUse struct {
	requests int
	retired  bool
}

// Start 启动隔离 Camoufox 并完成一次官网 WAA bootstrap
func Start(ctx context.Context, options Options) (*Worker, error) {
	state, err := loadStorageState(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	options.reportStartup(StartupPreparingBrowser)
	ffVersion := camoufoxFirefoxMajor
	fingerprint, err := loadAccountCamoufoxConfig(options.StorageStatePath, ffVersion, options.Locale, options.Timezone)
	if err != nil {
		return nil, err
	}
	account, err := loadAccountRhythm(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	accountProfile, err := loadAccountProfile(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	cacheDirectory, cacheLock, pending, err := lockAccountCache(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	if pending {
		if _, err := cacheLock.TryLockContext(ctx, cacheLockPoll); err != nil {
			return nil, fmt.Errorf("等待旧 Worker 释放账户浏览器缓存: %w", err)
		}
	}
	options.CacheDirectory = cacheDirectory
	worker := &Worker{cacheLock: cacheLock, options: options, tabs: make(map[string]*tabUse), rhythm: account, profile: accountProfile}
	failed := true
	defer func() {
		if failed {
			_ = worker.abort()
		}
	}()
	if canShareBrowser(options) {
		host, _, err := acquireSharedBrowser(ctx, worker, options, fingerprint)
		if err != nil {
			return nil, err
		}
		worker.host = host
		worker.process = host.process
		worker.connection = host.connection
		worker.client = host.client
		if err := worker.setupContainer(ctx, options, fingerprint); err != nil {
			return nil, err
		}
	} else {
		for {
			err := worker.launch(ctx, options, fingerprint)
			if err == nil {
				break
			}
			if !errors.Is(err, errBrowserStartupStalled) {
				return nil, err
			}
			if err := worker.closeBrowser(); err != nil {
				return nil, err
			}
		}
	}
	if err := worker.bootstrap(ctx, options, state); err != nil {
		return nil, err
	}
	if options.Headless && !options.liveView {
		containerDiv := max(interactiveFrameRate, worker.profile.FrameRate)
		if host := worker.host; host != nil {
			var apply bool
			var globalDiv int
			var wSeq, gSeq uint64
			host.frameMu.Lock()
			if !host.frameClosed {
				if worker.workerBoosts == 0 {
					apply = true
					wSeq = host.nextContainerFrameSeqLocked(worker.userContextID)
					if host.frameBoosts == 0 {
						globalDiv = host.idleDivisor
						host.globalFrameSeq++
						gSeq = host.globalFrameSeq
					}
				}
				host.ensureSharedHostTimersLocked()
			}
			host.frameMu.Unlock()
			if apply {
				if err := worker.applySharedRenderState(ctx, worker.contextID, false, containerDiv, globalDiv, wSeq, gSeq); err != nil {
					return nil, fmt.Errorf("停止 Camoufox 标签页绘制: %w", err)
				}
			}
		} else {
			if _, err := worker.chromeEvaluate(ctx, containerRenderStateExpr(0, worker.contextID, false, containerDiv, containerDiv, 0, 0)); err != nil {
				return nil, fmt.Errorf("停止 Camoufox 标签页绘制: %w", err)
			}
			worker.frameMu.Lock()
			if !worker.frameClosed {
				worker.idle = time.AfterFunc(idleMinimizeDelay, worker.minimizeMemory)
				worker.settle = time.AfterFunc(readyMinimizeDelay, worker.minimizeMemory)
			}
			worker.frameMu.Unlock()
		}
	}
	if len(worker.chats) > 0 {
		worker.scheduleIdlePrepare(worker.chats[0])
	}
	worker.showIdle(i18n.Translate(i18n.Console, "空闲"), false)
	failed = false
	return worker, nil
}

// browserStartupTimeout 为 Camoufox 完成启动并响应 session.new 的最长等待
const browserStartupTimeout = 30 * time.Second

// pageImageTimeout 为页面载入等待官方 WAA 程序图片请求结束的上限，到期后页面照常就绪
const pageImageTimeout = 3 * time.Second

// pageReleaseTimeout 为页面载入结束后移除载入期间 BiDi 资源的期限
const pageReleaseTimeout = 10 * time.Second

var errBrowserStartupStalled = errors.New("Camoufox 启动未完成")

var ErrProxyUnreachable = errors.New("代理不可达")

const proxyWatchInterval = 2 * time.Second

// watchProxy 在返回的 context 结束前定期连接代理，连接失败时以 ErrProxyUnreachable 取消该 context
func watchProxy(ctx context.Context, proxy string) (context.Context, func()) {
	watchCtx, cancel := context.WithCancelCause(ctx)
	stop := func() { cancel(nil) }
	parsed, err := url.Parse(strings.TrimSpace(proxy))
	if err != nil || parsed.Host == "" {
		return watchCtx, stop
	}
	address := proxydial.Address(parsed)
	go func() {
		ticker := time.NewTicker(proxyWatchInterval)
		defer ticker.Stop()
		dialer := net.Dialer{Timeout: proxyWatchInterval}
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
			}
			connection, err := dialer.DialContext(watchCtx, "tcp", address)
			if err != nil {
				if watchCtx.Err() == nil {
					cancel(fmt.Errorf("%w %s: %v", ErrProxyUnreachable, address, err))
				}
				return
			}
			_ = connection.Close()
		}
	}()
	return watchCtx, stop
}

func (worker *Worker) launch(ctx context.Context, options Options, fingerprint map[string]any) error {
	options.reportStartup(StartupLaunchingBrowser)
	process, endpoint, err := launchBrowser(ctx, options, fingerprint)
	if err != nil {
		return err
	}
	worker.process = process
	options.reportStartup(StartupConnectingBiDi)
	worker.connection, worker.client, err = openBrowserSession(ctx, endpoint, process, worker.rhythm, worker.profile)
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" && options.Headless {
		return placeWindow(ctx, worker.client)
	}
	return nil
}

// openBrowserSession 连接浏览器的 BiDi 端点并建立会话，浏览器在 browserStartupTimeout 内没有回应连接或 session.new 时返回 errBrowserStartupStalled
func openBrowserSession(ctx context.Context, endpoint string, process *browserProcess, account rhythm.Rhythm, profile AccountProfile) (*websocket.Conn, *bidiClient, error) {
	dialer := websocket.Dialer{HandshakeTimeout: browserStartupTimeout}
	connection, _, err := dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		if ctx.Err() == nil && os.IsTimeout(err) {
			return nil, nil, errBrowserStartupStalled
		}
		return nil, nil, fmt.Errorf("连接 Camoufox BiDi: %w", err)
	}
	client := newBiDiClient(connection, process)
	client.headed = process.headed
	client.rhythm = account
	client.pointerStyle = profile.Pointer
	sessionCtx, cancel := context.WithTimeout(ctx, browserStartupTimeout)
	defer cancel()
	if _, err := client.command(sessionCtx, "session.new", map[string]any{"capabilities": map[string]any{}}); err != nil {
		_ = connection.Close()
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, errBrowserStartupStalled
		}
		return nil, nil, err
	}
	return connection, client, nil
}

// placeWindow 移动主窗口，使页面内容区的屏幕坐标与 Windows 版一致
func placeWindow(ctx context.Context, client *bidiClient) error {
	result, err := client.command(ctx, "browser.getClientWindows", map[string]any{})
	if err != nil {
		return err
	}
	window := result["clientWindows"].([]any)[0].(map[string]any)
	_, err = client.command(ctx, "browser.setClientWindowState", map[string]any{
		"clientWindow": window["clientWindow"], "state": "normal", "x": windowsWindowPosition, "y": windowsWindowPosition + windowsChromeHeight - hostChromeHeight,
	})
	return err
}

const pageUnloadDelay = time.Second

// Close 像用户离开页面一样先把各标签页导航到空白页，等页面卸载时的上报发出后结束 BiDi session 并清理 Camoufox profile
func (worker *Worker) Close() error {
	if worker == nil {
		return nil
	}
	worker.mu.Lock()
	closed := worker.closed
	worker.mu.Unlock()
	if closed {
		return nil
	}
	if err := worker.shutdown(true); err != nil {
		return err
	}
	worker.mu.Lock()
	worker.closed = true
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	worker.syncReadyPages()
	worker.mu.Unlock()
	return nil
}

// retiring 跟踪仍在后台关闭中的 Worker
var retiring sync.WaitGroup

// Retire 将 Worker 标记关闭并在后台执行卸载上报与进程清理，调用后立即返回
// 期间同账户新启动的 Worker 会等待其释放账户缓存锁；后续调用 Close 直接返回
func (worker *Worker) Retire() {
	if worker != nil {
		worker.retire(nil)
	}
}

// Abandoned 报告 Worker 是否因窗口被用户关掉或浏览器没有回应而结束
func (worker *Worker) Abandoned() bool {
	return worker.abandoned.Load()
}

// closedErrorLocked 返回已结束的 Worker 拒绝请求的原因，调用方持有 mu
func (worker *Worker) closedErrorLocked() error {
	if worker.closedReason != nil {
		return worker.closedReason
	}
	return errors.New("Camoufox runtime 已关闭")
}

// retire 将 Worker 标记关闭并在后台清理，reason 非空表示窗口已被用户关掉或浏览器没有回应
func (worker *Worker) retire(reason error) {
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return
	}
	worker.closed, worker.closedReason = true, reason
	worker.abandoned.Store(reason != nil)
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	if reason != nil {
		slog.Info("下一次请求时重新打开账户的浏览器窗口", "source", worker.accountName(), "reason", reason)
	}
	directory := worker.options.CacheDirectory
	if directory != "" {
		retiringCaches.Store(directory, struct{}{})
	}
	retiring.Go(func() {
		if err := worker.shutdown(false); err != nil {
			slog.Warn("Camoufox Worker 后台关闭失败", "error", err)
		}
		retiringCaches.Delete(directory)
	})
}

// WaitRetired 等待在后台关闭中的 Worker 全部关闭
func WaitRetired() {
	retiring.Wait()
}

// gracefulBrowserExitTimeout 为正常关闭发送 browser.close 后等待浏览器自行退出的上限，覆盖并行高负载下的 SQLite 落盘
const gracefulBrowserExitTimeout = 15 * time.Second

// gracefulLeaveTimeout 为正常关闭时标签页离开官网页面的上限
const gracefulLeaveTimeout = 6 * time.Second

// CloseTimeout 是正常关闭一个 Worker 的最长时间：离开页面、等浏览器自行退出，没有退出时结束进程树并等主进程退出，再删除 profile
const CloseTimeout = gracefulLeaveTimeout + gracefulBrowserExitTimeout + 2*browserProcessCloseTimeout + profileRemoveTimeout

// shutdown 将全部标签页导航至 about:blank 等待卸载上报，随后关闭浏览器并释放账户缓存锁
//   - graceful=true（Close）：先并行导航空白页并等待卸载上报，再经 browser.close 给足退出窗口落盘持久化站点状态
//   - graceful=false（Retire）：3 秒上限，直接结束会话并回收进程，不等待落盘
//   - closedReason 非空：不再操作页面；用户关掉窗口时等浏览器自行退出至多 windowCloseWait，没有回应时立即结束进程树；共用浏览器只清理本账户
func (worker *Worker) shutdown(graceful bool) error {
	worker.mu.Lock()
	host := worker.host
	client := worker.client
	connection := worker.connection
	process := worker.process
	reason := worker.closedReason
	contexts := make([]string, 0, len(worker.chats)+len(worker.tabs))
	seen := make(map[string]struct{}, len(worker.chats)+len(worker.tabs))
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
		contexts = append(contexts, tab.contextID)
		seen[tab.contextID] = struct{}{}
	}
	for contextID := range worker.tabs {
		if _, ok := seen[contextID]; !ok {
			contexts = append(contexts, contextID)
		}
	}
	worker.mu.Unlock()
	if host != nil {
		if reason == nil && client != nil && connection != nil && host.alive() {
			limit := 3 * time.Second
			if graceful {
				limit = gracefulLeaveTimeout
			}
			closeCtx, cancel := context.WithTimeout(context.Background(), limit)
			client.leavePages(closeCtx, contexts)
			if graceful {
				saveCtx, cancelSave := context.WithTimeout(context.Background(), gracefulBrowserExitTimeout)
				if err := worker.saveContainerPersistedState(saveCtx); err != nil {
					slog.Warn("保存浏览器站点数据失败", "error", err)
				}
				cancelSave()
			}
			cancel()
		}
		return worker.releaseSharedHost(graceful, contexts)
	}
	worker.stopFrameTimers()
	if reason != nil {
		client.abandon(reason)
	}
	worker.stopChromeStreamBridge()
	if errors.Is(reason, errWindowClosed) {
		timer := time.NewTimer(windowCloseWait)
		select {
		case <-process.done:
		case <-timer.C:
		}
		timer.Stop()
	}
	exitedCleanly := false
	if reason == nil && client != nil && connection != nil {
		limit := 3 * time.Second
		if graceful {
			limit = gracefulLeaveTimeout
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), limit)
		client.leavePages(closeCtx, contexts)
		if graceful {
			// 独立计时等待 browser.close 与进程树退出，避免导航空白页或并行负载挤压 SQLite 落盘窗口
			graceCtx, cancelGrace := context.WithTimeout(context.Background(), gracefulBrowserExitTimeout)
			_, _ = client.command(graceCtx, "browser.close", map[string]any{})
			if process != nil {
				select {
				case <-process.done:
					exitedCleanly = true
				case <-graceCtx.Done():
				}
			}
			cancelGrace()
		}
		if !exitedCleanly {
			_, _ = client.command(closeCtx, "session.end", map[string]any{})
		}
		cancel()
		_ = connection.Close()
	}
	if exitedCleanly {
		process.markCleanShutdown()
	}
	closeErr := process.Close()
	// 浏览器进程树已确认终结时即使删除临时 profile 或收尾返回错误，也必须释放账户缓存锁，防止新建 Worker 永久等待超时
	if process == nil || process.terminated() {
		closeErr = errors.Join(closeErr, releaseAccountCache(worker.cacheLock))
	}
	return closeErr
}

// leavePages 把各标签页导航到空白页并等页面的卸载请求发出
func (client *bidiClient) leavePages(ctx context.Context, contexts []string) {
	if len(contexts) == 0 {
		return
	}
	navCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tasks := make([]func() error, len(contexts))
	for i, contextID := range contexts {
		tasks[i] = func() error {
			_, err := client.command(navCtx, "browsingContext.navigate", map[string]any{"context": contextID, "url": "about:blank", "wait": "complete"})
			return err
		}
	}
	_ = parallel(tasks...)
	_ = waitContext(ctx, pageUnloadDelay)
}

func parallel(functions ...func() error) error {
	errs := make([]error, len(functions))
	var wait sync.WaitGroup
	for index, function := range functions {
		wait.Go(func() { errs[index] = function() })
	}
	wait.Wait()
	return errors.Join(errs...)
}

// cookieInteractionOrigins 提取恢复 Cookie 涉及的站点与官网 origin，过滤 IP 字面量与无效主机名
