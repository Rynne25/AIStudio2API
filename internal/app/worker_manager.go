package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 锁归属：mu 保护 accounts 与 closed；fillMu 串行化预热轮次；rebalanceMu 保护 openings 并串行化槽位核算与摘除；
// 叶子锁 signalMu/victimMu/backgroundMu/headersMu 各自保护对应字段且不嵌套其他锁
// 加锁顺序：fillMu -> account.startupMu -> rebalanceMu -> account.mu -> manager.mu
// manager.mu 写锁见于 Add、Close 与 Remove（在 rebalanceMu 内）；嵌套在 account.mu 内时只取读锁复核
// Close 须先释放 manager.mu 再等待 renewals、fillMu 与各账户停机
// 原子字段 hotGlobalProxy、initTimeout（纳秒）、warmTarget、maxActive、warming 及
// camoufoxHeaded、camoufoxSharedBrowser 支持无锁热更
type accountWorkerManager struct {
	mu                    sync.RWMutex
	fillMu                sync.Mutex
	rebalanceMu           sync.Mutex
	pool                  *aistudio.AccountPool
	accounts              map[string]*accountWorker
	openings              map[string]chan struct{}
	requests              *requestRegistry
	refresher             *authRuntimeRefresher
	proxyFailed           func(proxy string, accountID string, err error)
	camoufox              string
	camoufoxHeaded        atomic.Bool
	camoufoxSharedBrowser atomic.Bool
	hotGlobalProxy        atomic.Pointer[string]
	initTimeout           atomic.Int64
	warmTarget            atomic.Int64
	maxActive             atomic.Int64
	startup               startupLimiter
	egressNav             egressNavGate
	lifecycle             context.Context
	cancel                context.CancelFunc
	closed                bool
	// renewals 在后台续签循环退出后结束等待
	renewals       sync.WaitGroup
	signalMu       sync.Mutex
	signal         chan struct{}
	dispatch       *dispatchQueue
	victimMu       sync.Mutex
	victims        map[string]struct{}
	backgroundMu   sync.Mutex
	background     context.Context
	stopBackground context.CancelFunc
	headersMu      sync.Mutex
	// pageHeaders 是各账户最近一次页面载入的公共协议头，由 headersMu 保护
	pageHeaders map[string]http.Header
	// warming 表示一轮预热已开始而还没有给出第一个结果
	warming atomic.Bool
	// startups 记录页面就绪时提前交出租约对应的 Worker 启动结果，租约归还后移除
	// 键为 *aistudio.AccountLease，值为 *workerStartup
	startups sync.Map
}

// managedWorker 是账户常驻 WAA Worker 的运行期接口，由 *aistudio.NativeWorker 实现
type managedWorker interface {
	aistudio.ProtectedPreparer
	aistudio.ProtocolHeaderProvider
	BrowserStorageState(context.Context) (aistudio.StorageState, error)
	MergeSetCookieHeaders(context.Context, []string, string) error
	PageCatalog() camoufoxnative.PageCatalog
	PageModel() string
	PageLoadedAt() time.Time
	IsSpiderMonkey() bool
	RotateSessionCookies(context.Context) (aistudio.RotateCookiesResult, error)
	TakeReceivedCookies() []aistudio.CookieBatch
	Reload(context.Context) error
	State() aistudio.WorkerState
	Retire()
	Close() error
}

// accountWorker 保存单个账户的 WAA Worker 运行态、跨进程 runtime 租约与占用退避状态
// 锁归属与顺序：startupMu -> mu
//   - startupMu：串行化冷启动、配置更新与停机；可经 pending preparer 或 accountWorkerUpdate 跨函数移交
//   - mu：保护 label、config、worker、runtimeLease、cleanupWorker、cleanupLease、
//     busy*、expandFailedUntil 与 closing
//   - 原子字段：warm、readyAt（Unix 纳秒）、generation（每次替换或关闭在用 Worker 递增）
type accountWorker struct {
	mu                  sync.Mutex
	startupMu           sync.Mutex
	id                  string
	label               string
	config              camoufoxnative.Options
	worker              managedWorker
	workerHeadless      bool
	workerSharedBrowser bool
	runtimeLease        *aistudio.AccountRuntimeLease
	cleanupWorker       managedWorker
	cleanupLease        *aistudio.AccountRuntimeLease
	warm                atomic.Bool
	readyAt             atomic.Int64
	generation          atomic.Uint64
	busyUntil           time.Time
	busyDelay           time.Duration
	busyErr             error
	expandFailedUntil   time.Time
	// closing 是持有启动锁的调用方正在释放状态锁关闭的 Worker
	closing managedWorker
}

// accountWorkerPreparer 是账户 Worker 的受保护请求 preparer
// 约束：pending 为 true 时 Worker 尚未发布且持有 account.startupMu
// 必须由 activateAccountWorker、discardAccountWorker 或 closePendingWorker 释放该锁
type accountWorkerPreparer struct {
	account      *accountWorker
	worker       managedWorker
	pageModel    string
	manager      *accountWorkerManager
	runtimeLease *aistudio.AccountRuntimeLease
	ownsLease    bool
	startedAt    time.Time
	options      camoufoxnative.Options
	pending      bool
}

// accountWorkerUpdate 表示待发布的单账户 Worker 配置更新
// 约束：由 prepareUpdate 持 account.startupMu 返回，调用方必须以 Commit 或 Discard 释放该锁
type accountWorkerUpdate struct {
	account *accountWorker
	config  camoufoxnative.Options
	label   string
}

var errAccountWorkerReplaced = errors.New("WAA worker 已更新")
var errAccountWorkerOpening = errors.New("WAA worker 正在启动")

// errAccountWorkerCapacity 表示当前没有可立即使用的 Worker 槽位
var errAccountWorkerCapacity = errors.New("WAA worker 槽位已满")
var errAccountWorkerCleanupPending = errors.New("WAA worker 清理未完成")

// errPrewarmRunning 表示已有一轮预热在进行且还没有 Worker 就绪
var errPrewarmRunning = errors.New("WAA 预热已在进行")

// errAccountRuntimeBusy 表示账户 WAA runtime 租约由其他进程持有
var errAccountRuntimeBusy = errors.New("WAA runtime 由其他进程占用")

const (
	// runtimeBusyInitialDelay 为账户被其他进程占用后首次重新探测的间隔
	runtimeBusyInitialDelay = 5 * time.Second
	// runtimeBusyMaxDelay 为占用账户重新探测间隔的上限
	runtimeBusyMaxDelay = time.Minute
)

const (
	// workerEvictionTimeout 是驱逐空闲 Worker 时等待账户独占租约的上限，超时视作账户已变忙
	workerEvictionTimeout = 100 * time.Millisecond
)

// Prepare 在账户 Worker 有效期间生成 proof
func (preparer *accountWorkerPreparer) Prepare(ctx context.Context, request aistudio.ProtectedRequest) (aistudio.PreparedProtectedRequest, error) {
	if !preparer.current() {
		return aistudio.PreparedProtectedRequest{}, errAccountWorkerReplaced
	}
	startedAt := time.Now()
	timing := &prooftime.Timing{}
	defer func() {
		proof := accessLogProof(timing)
		proof.Total = time.Since(startedAt)
		api.AddAccessLogProof(ctx, proof)
	}()
	prepared, err := preparer.worker.Prepare(prooftime.With(ctx, timing), request)
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok && prepared.Proof != "" {
		lease.ProofDone()
	}
	if err != nil && !preparer.current() {
		return aistudio.PreparedProtectedRequest{}, errAccountWorkerReplaced
	}
	return prepared, err
}

// SendProtected 校验当前账户 Worker 后发送浏览器请求，界面运行时页面取 proof 的分项计入请求的 WAA 耗时
func (preparer *accountWorkerPreparer) SendProtected(ctx context.Context, request aistudio.ProtectedRequest) (*aistudio.RPCResponse, error) {
	if !preparer.current() {
		return nil, errAccountWorkerReplaced
	}
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
		defer lease.ProofDone()
	}
	timing := &prooftime.Timing{}
	defer func() { api.AddAccessLogProof(ctx, accessLogProof(timing)) }()
	return preparer.worker.SendProtected(prooftime.With(ctx, timing), request)
}

func accessLogProof(timing *prooftime.Timing) api.ProofTiming {
	proof := api.ProofTiming{
		Lock: timing.Duration(prooftime.Lock), Interaction: timing.Duration(prooftime.Interaction),
		Refresh: timing.Duration(prooftime.Refresh), Compute: timing.Duration(prooftime.Compute), SettingsSkipped: timing.Skipped(),
	}
	proof.Total = proof.Lock + proof.Interaction + proof.Refresh + proof.Compute
	return proof
}

// BrowserStorageState 返回同一有效账户 Worker 的浏览器 Cookie 状态，Worker 正在关闭时仍可读取
func (preparer *accountWorkerPreparer) BrowserStorageState(ctx context.Context) (aistudio.StorageState, error) {
	if !preparer.current() && !preparer.closing() {
		return aistudio.StorageState{}, errAccountWorkerReplaced
	}
	state, err := preparer.worker.BrowserStorageState(ctx)
	if err != nil && !preparer.current() {
		return aistudio.StorageState{}, errAccountWorkerReplaced
	}
	return state, err
}

// current 在账户锁内核对 Worker 未被替换，浏览器 RPC 在锁外执行，失败后再次核对
func (preparer *accountWorkerPreparer) current() bool {
	preparer.account.mu.Lock()
	defer preparer.account.mu.Unlock()
	return preparer.account.worker == preparer.worker
}

// closing 报告 Worker 正在关闭
func (preparer *accountWorkerPreparer) closing() bool {
	preparer.account.mu.Lock()
	defer preparer.account.mu.Unlock()
	return preparer.account.closing == preparer.worker
}

// accountWorkerInitError 表示单账户 WAA Worker 初始化失败
// authHandled 为 true 表示已执行过认证恢复或确认，调用方不再重复续签；proxy 记录失败时所用出口
type accountWorkerInitError struct {
	err         error
	authHandled bool
	proxy       string
}

func (err *accountWorkerInitError) Error() string {
	return err.err.Error()
}

func (err *accountWorkerInitError) Unwrap() error {
	return err.err
}

// newAccountWorkerManager 初始化账户 Worker 管理器并启动池变更转发、空闲回收与后台会话续签协程
func newAccountWorkerManager(
	pool *aistudio.AccountPool,
	accounts []*aistudio.Account,
	requests *requestRegistry,
	camoufoxPath string,
	globalProxy string,
	initTimeout time.Duration,
	warmTarget int,
	maxActive int,
	warmConcurrency int,
) *accountWorkerManager {
	lifecycle, cancel := context.WithCancel(context.Background())
	manager := &accountWorkerManager{
		pool: pool, accounts: make(map[string]*accountWorker, len(accounts)), requests: requests, camoufox: camoufoxPath,
		openings:  make(map[string]chan struct{}),
		lifecycle: lifecycle, cancel: cancel, signal: make(chan struct{}), dispatch: newDispatchQueue(),
		victims: make(map[string]struct{}), pageHeaders: make(map[string]http.Header),
	}
	manager.SetGlobalProxy(globalProxy)
	manager.SetInitTimeout(initTimeout)
	manager.setLimits(warmTarget, maxActive, warmConcurrency)
	manager.background, manager.stopBackground = context.WithCancel(lifecycle)
	for _, account := range accounts {
		manager.accounts[account.ID] = manager.newAccountWorker(account)
	}
	go manager.forwardPoolChanges()
	go manager.reapIdleWorkers()
	manager.renewals.Go(func() { manager.renewSessions(boundRenewInterval) })
	return manager
}

// camoufoxModeMismatchLocked 判断当前运行中的 Camoufox Worker 启动方式是否与目标配置不一致；调用方须持有 account.mu
func (account *accountWorker) camoufoxModeMismatchLocked() bool {
	return account.worker != nil &&
		account.config.ExecutablePath != "" &&
		(account.workerHeadless != account.config.Headless || account.workerSharedBrowser != account.config.SharedBrowser)
}

// SetCamoufoxOptions 设置 Camoufox Worker 的有头与共享浏览器选项，返回选项是否发生变化
// 对已运行且方式不匹配的旧 Worker，在账户空闲后后台关闭，下一次请求直接按新方式启动，不中断进行中的请求
func (manager *accountWorkerManager) SetCamoufoxOptions(headed, sharedBrowser bool) bool {
	if manager == nil {
		return false
	}
	prevHeaded := manager.camoufoxHeaded.Swap(headed)
	prevShared := manager.camoufoxSharedBrowser.Swap(sharedBrowser)
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	var mismatched []string
	for _, account := range accounts {
		account.mu.Lock()
		account.config.Headless = !headed
		account.config.SharedBrowser = sharedBrowser
		if account.camoufoxModeMismatchLocked() {
			mismatched = append(mismatched, account.id)
		}
		account.mu.Unlock()
	}
	if len(mismatched) > 0 {
		manager.scheduleMismatchedReset(mismatched...)
	}
	return prevHeaded != headed || prevShared != sharedBrowser
}

// scheduleMismatchedReset 为配置不匹配的账户立即登记独占等待者以阻挡新普通租约，并在后台等全部在途租约结束后关闭旧 Worker
func (manager *accountWorkerManager) scheduleMismatchedReset(accountIDs ...string) {
	if len(accountIDs) == 0 || manager.pool == nil {
		return
	}
	ctx := manager.backgroundContext()
	scheduled := false
	for _, accountID := range accountIDs {
		wait, err := manager.pool.BeginExclusiveAccount(accountID)
		if err != nil {
			continue
		}
		scheduled = true
		go manager.resetMismatchedWhenIdle(ctx, accountID, wait)
	}
	if scheduled {
		manager.notifyScheduling()
	}
}

// resetMismatchedWhenIdle 等待账户当前在途租约全部结束后，仅在独占空闲状态下关闭与目标配置不匹配的旧 Worker
func (manager *accountWorkerManager) resetMismatchedWhenIdle(
	ctx context.Context,
	accountID string,
	wait func(context.Context) (*aistudio.AccountLease, error),
) {
	lease, err := wait(ctx)
	if err != nil {
		return
	}
	defer func() { _ = lease.Release() }()
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if !account.camoufoxModeMismatchLocked() {
		return
	}
	_ = manager.stopAccountWorker(account, "config_change")
}

// SetGlobalProxy 替换后续新建或重建 Worker 使用的默认代理
func (manager *accountWorkerManager) SetGlobalProxy(proxy string) {
	if manager == nil {
		return
	}
	trimmed := strings.TrimSpace(proxy)
	manager.hotGlobalProxy.Store(&trimmed)
}

func (manager *accountWorkerManager) currentGlobalProxy() string {
	if manager == nil {
		return ""
	}
	if proxy := manager.hotGlobalProxy.Load(); proxy != nil {
		return *proxy
	}
	return ""
}

// SetInitTimeout 替换后续冷启动与重新载入页面使用的初始化超时
func (manager *accountWorkerManager) SetInitTimeout(timeout time.Duration) {
	if manager == nil {
		return
	}
	manager.initTimeout.Store(int64(timeout))
}

func (manager *accountWorkerManager) currentInitTimeout() time.Duration {
	if manager == nil {
		return 0
	}
	return time.Duration(manager.initTimeout.Load())
}

// SetCapacity 设置常驻 Worker 数、峰值 Worker 上限与 Camoufox 启动并发，随后关闭超出峰值上限的空闲 Worker
func (manager *accountWorkerManager) SetCapacity(warmTarget int, maxActive int, startupConcurrency int) {
	manager.setLimits(warmTarget, maxActive, startupConcurrency)
	manager.dispatch.wakeHeads()
	go func() {
		for manager.reapIdleWorker(time.Now().Add(-workerIdleTimeout)) {
		}
	}()
}

// setLimits 保存 Worker 数量上限，SpiderMonkey 后端启动并发直接取峰值上限 maxActive
func (manager *accountWorkerManager) setLimits(warmTarget int, maxActive int, startupConcurrency int) {
	if manager.camoufox == "" {
		startupConcurrency = maxActive
	}
	manager.warmTarget.Store(int64(warmTarget))
	manager.maxActive.Store(int64(maxActive))
	manager.startup.setLimit(max(startupConcurrency, 1))
}

func (manager *accountWorkerManager) warmLimit() int {
	return int(manager.warmTarget.Load())
}

func (manager *accountWorkerManager) activeLimit() int {
	return int(manager.maxActive.Load())
}

// expandFailureBackoff 是后台预起待命账户失败后的退避时长
const expandFailureBackoff = time.Minute

// expandInBackground 在后台为账户启动 Worker，就绪后由调度信号唤醒排队请求
// 真正启动失败时记下 expandFailureBackoff 退避期，期间不再为该账户触发后台预起
func (manager *accountWorkerManager) expandInBackground(accountID string, modelID string) {
	ctx := manager.backgroundContext()
	go func() {
		_, err := manager.ensureWorker(ctx, accountID, modelID, false, false)
		if err == nil {
			manager.clearExpandFailed(accountID)
			return
		}
		if ctx.Err() != nil || errors.Is(err, errAccountWorkerOpening) ||
			errors.Is(err, errAccountWorkerCapacity) || errors.Is(err, errAccountRuntimeBusy) {
			return
		}
		manager.markExpandFailed(accountID)
		manager.requests.log(accountID, "WARN", "WAA Worker 后台扩容失败", "error", err)
		var startup *accountWorkerInitError
		if manager.proxyFailed != nil && errors.As(err, &startup) && proxyNetworkError(ctx, err) {
			manager.proxyFailed(startup.proxy, accountID, err)
		}
	}()
}

func (manager *accountWorkerManager) markExpandFailed(accountID string) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return
	}
	account.mu.Lock()
	account.expandFailedUntil = time.Now().Add(expandFailureBackoff)
	account.mu.Unlock()
}

func (manager *accountWorkerManager) clearExpandFailed(accountID string) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return
	}
	account.mu.Lock()
	account.expandFailedUntil = time.Time{}
	account.mu.Unlock()
}

func (manager *accountWorkerManager) withoutExpandBackoff(accountIDs []string) []string {
	now := time.Now()
	filtered := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account != nil {
			account.mu.Lock()
			until := account.expandFailedUntil
			account.mu.Unlock()
			if until.After(now) {
				continue
			}
		}
		filtered = append(filtered, accountID)
	}
	return filtered
}

// spareForCooling 在热 Worker 账户进入长冷却（超 cooldownQueueLimit）且峰值未满时后台预起备选账户
// 原冷却 Worker 保留给其他模型或指定账户请求
func (manager *accountWorkerManager) spareForCooling(ctx context.Context, selection aistudio.AccountSelection, accountID string, until time.Time) {
	if time.Until(until) <= cooldownQueueLimit {
		return
	}
	warm := manager.WarmAccountIDs()
	if !slices.Contains(warm, accountID) || len(warm)+manager.openingCount() >= manager.activeLimit() {
		return
	}
	selection.AccountID, selection.ResourceID, selection.PreferredAccountID, selection.IgnoreQuotaCooldown = "", "", "", false
	groups, err := manager.pool.ClassifyCandidates(ctx, selection, manager.ReadyWarmAccountIDs())
	if err != nil {
		return
	}
	standby, _ := manager.runtimeAvailable(groups.StandbyReady)
	standby, _ = manager.withoutOpening(standby)
	standby = manager.withoutExpandBackoff(standby)
	if cold := manager.coldAccounts(standby); len(cold) > 0 {
		manager.expandInBackground(cold[0], selection.ModelID)
	}
}

// backgroundContext 返回后台扩容使用的 context，ResetAll 时取消
func (manager *accountWorkerManager) backgroundContext() context.Context {
	manager.backgroundMu.Lock()
	defer manager.backgroundMu.Unlock()
	return manager.background
}

// cancelBackgroundStartups 取消进行中的后台扩容并为后续扩容建立新 context
func (manager *accountWorkerManager) cancelBackgroundStartups() {
	manager.backgroundMu.Lock()
	manager.stopBackground()
	manager.background, manager.stopBackground = context.WithCancel(manager.lifecycle)
	manager.backgroundMu.Unlock()
}

// markRuntimeBusy 让被其他进程占用的账户按指数退避暂时退出候选，每段占用只记录一次
func (manager *accountWorkerManager) markRuntimeBusy(account *accountWorker, cause error) error {
	account.mu.Lock()
	first := account.busyDelay == 0
	if first {
		account.busyDelay = runtimeBusyInitialDelay
	} else {
		account.busyDelay = min(account.busyDelay*2, runtimeBusyMaxDelay)
	}
	delay := account.busyDelay
	account.busyUntil = time.Now().Add(delay)
	account.busyErr = fmt.Errorf("%w: %w", errAccountRuntimeBusy, cause)
	busyErr := account.busyErr
	label := account.label
	account.mu.Unlock()
	if first {
		manager.requests.log(label, "WARN", "WAA Worker 账户由其他进程占用", "paused", delay, "error", cause)
	}
	time.AfterFunc(delay, manager.notifyScheduling)
	return busyErr
}

// clearRuntimeBusy 在重新取得 runtime 租约后恢复账户调度
func (manager *accountWorkerManager) clearRuntimeBusy(account *accountWorker) {
	account.mu.Lock()
	wasBusy := account.busyDelay != 0
	account.busyDelay = 0
	account.busyUntil = time.Time{}
	account.busyErr = nil
	label := account.label
	account.mu.Unlock()
	if wasBusy {
		manager.requests.log(label, "INFO", "WAA Worker 账户占用解除")
	}
}

// runtimeAvailable 过滤仍在占用退避期内的账户，并返回其中一个占用原因
func (manager *accountWorkerManager) runtimeAvailable(accountIDs []string) ([]string, error) {
	now := time.Now()
	available := make([]string, 0, len(accountIDs))
	var busyErr error
	for _, accountID := range accountIDs {
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account == nil {
			available = append(available, accountID)
			continue
		}
		account.mu.Lock()
		busy := now.Before(account.busyUntil)
		if busy && busyErr == nil {
			busyErr = account.busyErr
		}
		account.mu.Unlock()
		if !busy {
			available = append(available, accountID)
		}
	}
	return available, busyErr
}
