package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"net/http"
	"strings"
	"time"
)

func (manager *accountWorkerManager) newAccountWorker(account *aistudio.Account) *accountWorker {
	return &accountWorker{id: account.ID, label: account.Config.Label, config: manager.workerConfig(account)}
}

func (manager *accountWorkerManager) workerConfig(account *aistudio.Account) camoufoxnative.Options {
	return manager.workerConfigFor(account, account.Config)
}

func (manager *accountWorkerManager) workerConfigFor(
	account *aistudio.Account,
	config aistudio.AccountConfig,
) camoufoxnative.Options {
	proxy := strings.TrimSpace(config.Proxy)
	if proxy == "" {
		proxy = account.PoolProxy(manager.currentGlobalProxy())
	}
	return camoufoxnative.Options{
		ExecutablePath:   manager.camoufox,
		StorageStatePath: account.StoragePath,
		Locale:           config.Locale,
		Timezone:         config.Timezone,
		Proxy:            proxy,
		Headless:         !manager.camoufoxHeaded.Load(),
		SharedBrowser:    manager.camoufoxSharedBrowser.Load(),
		AuthUser:         config.AuthUser,
	}
}

// WarmAccountIDs 返回当前驻留热池的账户 ID（仅检查 warm 标记，不校验 Worker 健康状态）
func (manager *accountWorkerManager) WarmAccountIDs() []string {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	warm := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if account.warm.Load() {
			warm = append(warm, account.id)
		}
	}
	return warm
}

type workerOccupancy struct {
	accountIDs []string
	slots      int
}

// occupiedWorkers 返回仍持有进程或运行锁的账户与容量槽位
func (manager *accountWorkerManager) occupiedWorkers() workerOccupancy {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	occupied := workerOccupancy{accountIDs: make([]string, 0, len(accounts))}
	for _, account := range accounts {
		account.mu.Lock()
		if account.worker != nil || account.cleanupWorker != nil || account.runtimeLease != nil || account.cleanupLease != nil {
			occupied.accountIDs = append(occupied.accountIDs, account.id)
		}
		if account.worker != nil {
			occupied.slots++
		}
		if account.cleanupWorker != nil {
			occupied.slots++
		}
		if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease != nil {
			occupied.slots++
		}
		if account.cleanupWorker == nil && account.cleanupLease != nil {
			occupied.slots++
		}
		account.mu.Unlock()
	}
	return occupied
}

// ReadyWarmAccountIDs 返回热池中处于 WorkerReady 或 WorkerBusy、可立即生成 proof 的账户 ID
func (manager *accountWorkerManager) ReadyWarmAccountIDs() []string {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	warm := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if !account.warm.Load() {
			continue
		}
		account.mu.Lock()
		worker := account.worker
		matches := worker != nil && !account.camoufoxModeMismatchLocked()
		if matches {
			phase := worker.State().Phase
			matches = phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy
		}
		account.mu.Unlock()
		if matches {
			warm = append(warm, account.id)
		}
	}
	return warm
}

func (manager *accountWorkerManager) coldAccounts(accountIDs []string) []string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	cold := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		account := manager.accounts[accountID]
		if account != nil && !account.warm.Load() {
			cold = append(cold, accountID)
		}
	}
	return cold
}

// PrewarmTarget 返回当前配置需要预热的账户数
func (manager *accountWorkerManager) PrewarmTarget() int {
	available := 0
	for _, status := range manager.pool.Status() {
		if !status.Enabled || (status.State != aistudio.AccountReady && status.State != aistudio.AccountBusy && status.State != aistudio.AccountCooldown) {
			continue
		}
		if models, err := manager.pool.BootstrapModels(status.ID); err == nil && len(models) > 0 {
			available++
		}
	}
	return min(int(manager.warmTarget.Load()), available)
}

func (manager *accountWorkerManager) classifyBootstrapCandidates(
	ctx context.Context,
	warm []string,
) (aistudio.AccountCandidateGroups, error) {
	combined := aistudio.AccountCandidateGroups{}
	seenWarmReady := make(map[string]struct{})
	seenWarmAvailable := make(map[string]struct{})
	seenWarmBusy := make(map[string]struct{})
	seenStandbyReady := make(map[string]struct{})
	seenStandbyBusy := make(map[string]struct{})
	appendUnique := func(target *[]string, seen map[string]struct{}, values []string) {
		for _, value := range values {
			if _, exists := seen[value]; exists {
				continue
			}
			seen[value] = struct{}{}
			*target = append(*target, value)
		}
	}
	modelIDs := make([]string, 0)
	seenModels := make(map[string]struct{})
	for _, status := range manager.pool.Status() {
		if !status.Enabled {
			continue
		}
		models, err := manager.pool.BootstrapModels(status.ID)
		if err != nil {
			continue
		}
		for _, modelID := range models {
			if _, exists := seenModels[modelID]; exists {
				continue
			}
			seenModels[modelID] = struct{}{}
			modelIDs = append(modelIDs, modelID)
		}
	}
	var matched bool
	for _, modelID := range modelIDs {
		groups, err := manager.pool.ClassifyCandidates(ctx, aistudio.AccountSelection{
			ModelID: modelID, Method: "generateContent",
		}, warm)
		if errors.Is(err, aistudio.ErrModelNotFound) {
			continue
		}
		if err != nil {
			return aistudio.AccountCandidateGroups{}, err
		}
		matched = true
		combined.Eligible = combined.Eligible || groups.Eligible
		if combined.EarliestCooldown.Until.IsZero() || !groups.EarliestCooldown.Until.IsZero() && groups.EarliestCooldown.Until.Before(combined.EarliestCooldown.Until) {
			combined.EarliestCooldown = groups.EarliestCooldown
		}
		appendUnique(&combined.WarmReady, seenWarmReady, groups.WarmReady)
		appendUnique(&combined.WarmAvailable, seenWarmAvailable, groups.WarmAvailable)
		appendUnique(&combined.WarmBusy, seenWarmBusy, groups.WarmBusy)
		appendUnique(&combined.StandbyReady, seenStandbyReady, groups.StandbyReady)
		appendUnique(&combined.StandbyBusy, seenStandbyBusy, groups.StandbyBusy)
	}
	if !matched {
		return aistudio.AccountCandidateGroups{}, aistudio.ErrNoEligibleAccount
	}
	combined.StandbyReady = manager.pool.PreferWarmPool(combined.StandbyReady, warm)
	combined.StandbyBusy = manager.pool.PreferWarmPool(combined.StandbyBusy, warm)
	return combined, nil
}

// WorkerFailed 返回账户驻留 worker 是否已经失败
func (manager *accountWorkerManager) WorkerFailed(accountID string) bool {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return false
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.worker != nil && account.worker.State().Phase == aistudio.WorkerFailed
}

// Worker 在活动上限内返回账户的通用 WAA preparer
func (manager *accountWorkerManager) Worker(ctx context.Context, accountID string, modelID string) (aistudio.ProtectedPreparer, error) {
	return manager.ensureWorker(ctx, accountID, modelID, true, false)
}

// PageCatalog 返回账户页面载入时目录 RPC 的响应
// - 已有常驻 Worker：直接返回当前页面目录；reload 为 true 时先刷新 DBSC 并重载页面，认证失效时恢复后重建
// - 无常驻 Worker：常驻名额未满或 ctx 要求 ResidentCatalog 时启动常驻 Worker，否则临时载入页面后即关闭
func (manager *accountWorkerManager) PageCatalog(ctx context.Context, accountID string, reload bool) (camoufoxnative.PageCatalog, error) {
	if err := manager.waitOpening(ctx, accountID); err != nil {
		return camoufoxnative.PageCatalog{}, err
	}
	if worker := manager.residentWorker(accountID); worker != nil {
		if !reload {
			return worker.PageCatalog(), nil
		}
		generation := authGeneration(ctx)
		var workerGen uint64
		var hadWorker bool
		if manager.refresher != nil {
			workerGen, hadWorker = manager.refresher.currentWorkerGeneration(ctx)
		}
		var err error
		if manager.refresher != nil {
			err = manager.refresher.ensureBoundAccount(ctx, accountID)
		}
		if err == nil {
			err = manager.reloadWorker(ctx, accountID, worker)
		}
		if err == nil {
			return worker.PageCatalog(), nil
		}
		if !aistudio.DefinitiveAuthenticationFailure(err) || manager.refresher == nil {
			return camoufoxnative.PageCatalog{}, err
		}
		recovered, recoverErr := manager.refresher.recoverWorkerFromDisk(ctx, generation, workerGen, hadWorker)
		if recoverErr != nil {
			return camoufoxnative.PageCatalog{}, &accountWorkerInitError{err: fmt.Errorf("%w: %w", aistudio.ErrRenewalUnfinished, recoverErr), authHandled: true}
		}
		if !recovered {
			if err := manager.refresher.Recover(ctx, err, generation); err != nil {
				return camoufoxnative.PageCatalog{}, &accountWorkerInitError{err: err, authHandled: true}
			}
		}
	}
	preparer, err := manager.ensureWorker(ctx, accountID, "", true, !aistudio.ResidentCatalog(ctx))
	if err == nil {
		return preparer.(*accountWorkerPreparer).worker.PageCatalog(), nil
	}
	if !errors.Is(err, errAccountWorkerCapacity) {
		return camoufoxnative.PageCatalog{}, err
	}
	return manager.loadTemporaryPage(ctx, accountID)
}

// ProtocolHeaders 返回账户页面的公共协议头：有常驻 Worker 时取其当前页面，否则取最近一次页面载入，账户没有载入过页面时先临时载入
func (manager *accountWorkerManager) ProtocolHeaders(ctx context.Context, accountID string) (http.Header, error) {
	if worker := manager.residentWorker(accountID); worker != nil {
		return worker.ProtocolHeaders(ctx, accountID)
	}
	if headers := manager.lastPageHeaders(accountID); headers != nil {
		return headers, nil
	}
	if _, err := manager.PageCatalog(ctx, accountID, false); err != nil {
		return nil, err
	}
	if worker := manager.residentWorker(accountID); worker != nil {
		return worker.ProtocolHeaders(ctx, accountID)
	}
	return manager.lastPageHeaders(accountID), nil
}

// waitOpening 等待账户正在启动的常驻 Worker 结束启动
func (manager *accountWorkerManager) waitOpening(ctx context.Context, accountID string) error {
	manager.rebalanceMu.Lock()
	opening := manager.openings[accountID]
	manager.rebalanceMu.Unlock()
	if opening == nil {
		return nil
	}
	endWait := beginOpeningWait(ctx)
	defer endWait()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-opening:
		return nil
	}
}

// beginOpeningWait 将 ctx 中账户租约标为等待 Worker 启动占位，使启动期认证续签不等待它
func beginOpeningWait(ctx context.Context) func() {
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return func() {}
	}
	return lease.BeginOpeningWait()
}

// residentWorker 返回账户已就绪的常驻 Worker，没有时返回 nil
func (manager *accountWorkerManager) residentWorker(accountID string) managedWorker {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.worker == nil {
		return nil
	}
	if phase := account.worker.State().Phase; phase != aistudio.WorkerReady && phase != aistudio.WorkerBusy {
		return nil
	}
	return account.worker
}

// reloadWorker 占用一个启动名额在常驻 Worker 中按官网冷启动重新载入页面，新页面就绪后切换
func (manager *accountWorkerManager) reloadWorker(ctx context.Context, accountID string, worker managedWorker) error {
	label := manager.accountLabel(accountID)
	if err := manager.startup.acquire(ctx, ""); err != nil {
		return err
	}
	defer manager.startup.release()
	startedAt := time.Now()
	reloadCtx, cancel := context.WithTimeout(ctx, manager.currentInitTimeout())
	err := worker.Reload(reloadCtx)
	cancel()
	if err != nil {
		manager.requests.log(label, "WARN", "WAA Worker 重新载入页面失败", "duration", time.Since(startedAt), "error", err)
		return err
	}
	if err := manager.rememberPageHeaders(accountID, worker); err != nil {
		return err
	}
	if pageModel := worker.PageModel(); pageModel != "" {
		manager.requests.log(label, "INFO", "WAA Worker 页面已重新载入", "page_model", pageModel, "duration", time.Since(startedAt))
	} else {
		manager.requests.log(label, "INFO", "WAA Worker 页面已重新载入", "duration", time.Since(startedAt))
	}
	return nil
}

// loadTemporaryPage 以账户 runtime 临时载入页面，取得目录响应与公共头后关闭
func (manager *accountWorkerManager) loadTemporaryPage(ctx context.Context, accountID string) (camoufoxnative.PageCatalog, error) {
	preparer, err := manager.startAuthenticatedWorker(context.WithValue(ctx, temporaryPageKey{}, true), accountID)
	if err != nil {
		return camoufoxnative.PageCatalog{}, err
	}
	catalog := preparer.worker.PageCatalog()
	if !preparer.pending {
		return catalog, nil
	}
	if err := closePendingWorker(preparer); err != nil {
		return camoufoxnative.PageCatalog{}, err
	}
	manager.requests.logStage(preparer.account.label, "INFO", api.LogStage{Name: "WAA Worker 启动", State: "completed"}, "WAA Worker 临时页面已关闭",
		"page_model", preparer.pageModel, "duration", time.Since(preparer.startedAt))
	return catalog, nil
}

// rememberPageHeaders 记下账户最近一次页面载入的公共协议头，把载入期间收到的 Cookie 写回账户，并在后台记下页面得知的 Drive 授权状态
func (manager *accountWorkerManager) rememberPageHeaders(accountID string, worker managedWorker) error {
	headers, err := worker.ProtocolHeaders(context.Background(), accountID)
	if err != nil {
		return err
	}
	manager.headersMu.Lock()
	manager.pageHeaders[accountID] = headers
	manager.headersMu.Unlock()
	manager.saveReceivedCookies(accountID, worker)
	if native, ok := worker.(*aistudio.NativeWorker); ok && manager.pool != nil {
		manager.pool.ObservePageDriveAccess(accountID, native)
	}
	return nil
}

// lastPageHeaders 返回账户最近一次页面载入的公共协议头，没有载入过时返回 nil
func (manager *accountWorkerManager) lastPageHeaders(accountID string) http.Header {
	manager.headersMu.Lock()
	defer manager.headersMu.Unlock()
	return manager.pageHeaders[accountID].Clone()
}

func (manager *accountWorkerManager) accountLabel(accountID string) string {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return accountID
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.label
}

// readyWorker 检查账户是否已有就绪的常驻 Worker；正在关闭时返回未就绪，残留待清理资源时返回错误
func (manager *accountWorkerManager) readyWorker(accountID string) (aistudio.ProtectedPreparer, bool, error) {
	manager.mu.RLock()
	if manager.closed {
		manager.mu.RUnlock()
		return nil, false, fmt.Errorf("WAA worker manager 已关闭")
	}
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil, false, fmt.Errorf("账户不存在: %s", accountID)
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	manager.mu.RLock()
	active := !manager.closed && manager.accounts[accountID] == account
	manager.mu.RUnlock()
	if !active {
		return nil, false, fmt.Errorf("账户不存在: %s", accountID)
	}
	if account.closing != nil {
		return nil, false, nil
	}
	if accountWorkerCleanupPending(account) {
		return nil, false, fmt.Errorf("%w: %s", errAccountWorkerCleanupPending, accountID)
	}
	if account.worker != nil {
		phase := account.worker.State().Phase
		if phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy {
			return &accountWorkerPreparer{
				account: account, worker: account.worker, pageModel: account.worker.PageModel(),
			}, true, nil
		}
	}
	return nil, false, nil
}

// startReservedWorker 获取账户启动锁与跨进程 runtime 租约后冷启动 Worker
// 成功且新启动时返回 pending 为 true 的 preparer（仍持有 account.startupMu），复用已就绪实例或失败时释放锁
func (manager *accountWorkerManager) startReservedWorker(
	ctx context.Context,
	accountID string,
) (*accountWorkerPreparer, error) {
	manager.mu.RLock()
	if manager.closed {
		manager.mu.RUnlock()
		return nil, fmt.Errorf("WAA worker manager 已关闭")
	}
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	account.mu.Lock()
	manager.mu.RLock()
	active := !manager.closed && manager.accounts[accountID] == account
	manager.mu.RUnlock()
	if !active {
		account.mu.Unlock()
		account.startupMu.Unlock()
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	if accountWorkerCleanupPending(account) {
		account.mu.Unlock()
		account.startupMu.Unlock()
		return nil, fmt.Errorf("%w: %s", errAccountWorkerCleanupPending, accountID)
	}
	if account.worker != nil {
		phase := account.worker.State().Phase
		if phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy {
			preparer := &accountWorkerPreparer{
				account: account, worker: account.worker, pageModel: account.worker.PageModel(),
			}
			account.mu.Unlock()
			account.startupMu.Unlock()
			return preparer, nil
		}
	}
	startedAt := time.Now()
	label := account.label
	options := account.config
	runtimeLease := account.runtimeLease
	ownsLease := false
	account.mu.Unlock()
	if runtimeLease == nil {
		var err error
		runtimeLease, err = aistudio.AcquireAccountRuntimeLease(account.id)
		if errors.Is(err, aistudio.ErrAccountLeased) {
			account.startupMu.Unlock()
			return nil, manager.markRuntimeBusy(account, err)
		}
		if err != nil {
			account.startupMu.Unlock()
			manager.requests.logStage(label, "ERROR", api.LogStage{Name: "WAA Worker 启动", State: "failed"}, "WAA Worker 启动失败", "duration", time.Since(startedAt), "error", err)
			return nil, &accountWorkerInitError{err: err}
		}
		ownsLease = true
		manager.clearRuntimeBusy(account)
	}
	temporary := ""
	if page, _ := ctx.Value(temporaryPageKey{}).(bool); page {
		temporary = accountID
	}
	err := manager.startup.acquire(ctx, temporary)
	if reservation, ok := ctx.Value(startupReservationKey{}).(*startupReservation); ok {
		reservation.release()
	}
	if err != nil {
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		return nil, err
	}
	reload, _ := ctx.Value(workerReloadKey{}).(bool)
	logStep := func(step int, message string, attrs ...any) {
		if reload {
			manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动"}, fmt.Sprintf("重新载入：%s", message), attrs...)
			return
		}
		manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动", Step: step, Steps: 7}, message, attrs...)
	}
	logStep(1, "初始化页面")
	initCtx, cancel := context.WithTimeout(ctx, manager.currentInitTimeout())
	options.StartupProgress = func(stage camoufoxnative.StartupStage) {
		logStep(workerStartupProgress(stage))
	}
	options.PageReady, _ = ctx.Value(workerPageReadyKey{}).(func())
	if manager.refresher != nil {
		options.RefreshCookies = func(refreshCtx context.Context) error {
			return manager.refresher.ensureBoundAccount(refreshCtx, account.id)
		}
	}
	if manager.pool != nil {
		_, authGen, _ := manager.pool.StorageStateSnapshot(account.id)
		options.CookiesChanged = func(encoded []byte) { manager.saveBrowserCookies(account.id, authGen, encoded) }
	}
	worker, initErr := newWAAWorker(initCtx, account.id, options)
	if initErr == nil {
		if initErr = manager.rememberPageHeaders(account.id, worker); initErr != nil {
			initErr = errors.Join(initErr, worker.Close())
		}
	}
	cancel()
	manager.startup.release()
	if initErr != nil {
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		if err := ctx.Err(); err != nil {
			manager.requests.logStage(label, "WARN", api.LogStage{Name: "WAA Worker 启动", State: "cancelled"}, "WAA Worker 启动已取消",
				"duration", time.Since(startedAt))
			return nil, err
		}
		if manager.refresher != nil && !reload && aistudio.DefinitiveAuthenticationFailure(initErr) {
			manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动"}, "登录态失效，账户认证续签", "error", initErr)
			return nil, &accountWorkerInitError{err: initErr, proxy: options.Proxy}
		}
		manager.requests.logStage(label, "ERROR", api.LogStage{Name: "WAA Worker 启动", State: "failed"}, "WAA Worker 启动失败",
			"duration", time.Since(startedAt), "error", initErr)
		return nil, &accountWorkerInitError{err: initErr, proxy: options.Proxy}
	}
	pageModel := worker.PageModel()
	return &accountWorkerPreparer{
		account: account, worker: worker, pageModel: pageModel, manager: manager,
		runtimeLease: runtimeLease, ownsLease: ownsLease, startedAt: startedAt, options: options, pending: true,
	}, nil
}

// activateAccountWorker 将 pending Worker 发布到热池并释放 account.startupMu
// replacing 为 true 或发布后超出常驻目标时，就绪日志记录触发原因与当前热池占用
func activateAccountWorker(preparer *accountWorkerPreparer, replacing bool) error {
	if !preparer.pending {
		return nil
	}
	preparer.account.mu.Lock()
	preparer.manager.mu.RLock()
	active := !preparer.manager.closed && preparer.manager.accounts[preparer.account.id] == preparer.account
	preparer.manager.mu.RUnlock()
	if !active {
		preparer.account.mu.Unlock()
		return errors.Join(fmt.Errorf("账户不存在: %s", preparer.account.id), discardAccountWorker(preparer))
	}
	oldWorker := preparer.account.worker
	if oldWorker != nil {
		preparer.account.worker = nil
		if closeErr := preparer.manager.closeUnlocked(preparer.account, oldWorker); closeErr != nil {
			preparer.account.worker = oldWorker
			label := preparer.account.label
			preparer.account.mu.Unlock()
			cleanupErr := discardAccountWorker(preparer)
			preparer.manager.requests.log(label, "ERROR", "WAA Worker 旧实例停止失败", "error", closeErr)
			return errors.Join(closeErr, cleanupErr)
		}
	}
	preparer.account.worker = preparer.worker
	preparer.account.workerHeadless = preparer.options.Headless
	preparer.account.workerSharedBrowser = preparer.options.SharedBrowser
	if preparer.ownsLease {
		preparer.account.runtimeLease = preparer.runtimeLease
	}
	if oldWorker != nil {
		preparer.account.generation.Add(1)
	}
	preparer.account.warm.Store(true)
	preparer.account.readyAt.Store(time.Now().UnixNano())
	mismatch := preparer.account.camoufoxModeMismatchLocked()
	label := preparer.account.label
	preparer.account.mu.Unlock()
	preparer.manager.notifyScheduling()
	var attrs []any
	warm := len(preparer.manager.WarmAccountIDs())
	if replacing || warm > preparer.manager.warmLimit() {
		trigger := "scale_up"
		if replacing {
			trigger = "replace"
		}
		attrs = append(attrs, "trigger", trigger, "workers", fmt.Sprintf("%d/%d", warm, preparer.manager.activeLimit()))
	}
	preparer.manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动", State: "completed"}, "WAA Worker 就绪",
		append(attrs, "page_model", preparer.pageModel, "pid", preparer.worker.State().PID, "duration", time.Since(preparer.startedAt))...)
	preparer.pending = false
	preparer.account.startupMu.Unlock()
	if mismatch {
		preparer.manager.scheduleMismatchedReset(preparer.account.id)
	}
	return nil
}

// discardAccountWorker 关闭未发布的 pending Worker、释放 account.startupMu 并记录启动取消日志
func discardAccountWorker(preparer *accountWorkerPreparer) error {
	if !preparer.pending {
		return nil
	}
	cleanupErr := closePendingWorker(preparer)
	preparer.account.mu.Lock()
	label := preparer.account.label
	preparer.account.mu.Unlock()
	preparer.manager.requests.logStage(label, "WARN", api.LogStage{Name: "WAA Worker 启动", State: "cancelled"}, "WAA Worker 启动已取消",
		"page_model", preparer.pageModel, "duration", time.Since(preparer.startedAt))
	return cleanupErr
}

// closePendingWorker 关闭尚未发布的 Worker 并释放其 runtime 租约与账户启动锁，关闭失败的 Worker 与租约留待清理
func closePendingWorker(preparer *accountWorkerPreparer) error {
	workerErr := preparer.worker.Close()
	var leaseErr error
	if workerErr == nil && preparer.ownsLease {
		leaseErr = preparer.runtimeLease.Release()
	}
	cleanupErr := errors.Join(workerErr, leaseErr)
	if cleanupErr != nil {
		preparer.account.mu.Lock()
		if workerErr != nil {
			preparer.account.cleanupWorker = preparer.worker
		}
		if preparer.ownsLease {
			preparer.account.cleanupLease = preparer.runtimeLease
		}
		preparer.account.mu.Unlock()
	}
	preparer.pending = false
	preparer.account.startupMu.Unlock()
	return cleanupErr
}

// closeUnlocked 在持有账户启动锁与状态锁时等 Cookie 写回账户后关闭 worker，期间释放状态锁，其他账户的调度与本账户的状态读取不等这次关闭
func (manager *accountWorkerManager) closeUnlocked(account *accountWorker, worker managedWorker) error {
	account.closing = worker
	account.mu.Unlock()
	if manager.pool != nil {
		manager.pool.WaitCookieSaves(account.id)
	}
	err := worker.Close()
	account.mu.Lock()
	account.closing = nil
	return err
}

// accountWorkerCleanupPending 判断账户是否仍有未释放的 Worker 或 runtime 租约；调用方必须持有 account.mu
func accountWorkerCleanupPending(account *accountWorker) bool {
	if account.cleanupWorker != nil || account.cleanupLease != nil || account.worker == nil && account.runtimeLease != nil {
		return true
	}
	return account.worker != nil && account.worker.State().Phase == aistudio.WorkerClosing
}

func workerStartupProgress(stage camoufoxnative.StartupStage) (int, string) {
	switch stage {
	case camoufoxnative.StartupPreparingBrowser:
		return 2, "准备浏览器配置"
	case camoufoxnative.StartupLaunchingBrowser:
		return 3, "启动 Camoufox"
	case camoufoxnative.StartupConnectingBiDi:
		return 4, "连接 WebDriver BiDi"
	case camoufoxnative.StartupLoadingAIStudio:
		return 5, "载入 AI Studio"
	case camoufoxnative.StartupLocatingWAA:
		return 6, "定位 WAA 服务"
	case camoufoxnative.StartupBootstrappingWAA:
		return 7, "执行 WAA Bootstrap"
	}
	panic(fmt.Sprintf("未知 WAA Worker 启动阶段: %s", stage))
}

func (manager *accountWorkerManager) idleWarmVictim(excludeID string) string {
	return manager.idleWarmVictimFor(excludeID, "", false)
}

// reserveVictim 标记已被某次替换选中的旧 Worker
func (manager *accountWorkerManager) reserveVictim(accountID string) {
	manager.victimMu.Lock()
	manager.victims[accountID] = struct{}{}
	manager.victimMu.Unlock()
}

// releaseVictim 解除旧 Worker 的替换标记
func (manager *accountWorkerManager) releaseVictim(accountID string) {
	manager.victimMu.Lock()
	delete(manager.victims, accountID)
	manager.victimMu.Unlock()
}

func (manager *accountWorkerManager) victimReserved(accountID string) bool {
	manager.victimMu.Lock()
	defer manager.victimMu.Unlock()
	_, reserved := manager.victims[accountID]
	return reserved
}

// idleWarmVictimFor 选择空闲热 Worker，优先冷却中的账户，其次最久未用；coolingOnly 时只返回冷却中的账户
func (manager *accountWorkerManager) idleWarmVictimFor(excludeID string, modelID string, coolingOnly bool) string {
	return manager.idleWarmVictimMinCooldown(excludeID, modelID, coolingOnly, 0)
}

// idleWarmVictimMinCooldown 选择空闲热 Worker；minCooling 大于 0 时仅将剩余冷却超过该时长的账户视为冷却
func (manager *accountWorkerManager) idleWarmVictimMinCooldown(
	excludeID string,
	modelID string,
	coolingOnly bool,
	minCooling time.Duration,
) string {
	warm := manager.WarmAccountIDs()
	var selected string
	var selectedUsed time.Time
	selectedCooling := false
	for _, accountID := range warm {
		if accountID == excludeID || manager.victimReserved(accountID) {
			continue
		}
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account == nil {
			continue
		}
		account.mu.Lock()
		cleanupPending := accountWorkerCleanupPending(account)
		account.mu.Unlock()
		if cleanupPending {
			continue
		}
		busy, lastUsed := manager.pool.Activity(accountID)
		if busy {
			continue
		}
		until := manager.pool.AccountCooldownUntil(accountID, modelID)
		cooling := !until.IsZero() && (minCooling <= 0 || time.Until(until) > minCooling)
		if coolingOnly && !cooling {
			continue
		}
		if selected == "" || cooling && !selectedCooling || cooling == selectedCooling && lastUsed.Before(selectedUsed) {
			selected = accountID
			selectedUsed = lastUsed
			selectedCooling = cooling
		}
	}
	return selected
}

// evictIdleWorker 取得账户租约后关闭账户的空闲 Worker，trigger 为停止日志记录的起因
func (manager *accountWorkerManager) evictIdleWorker(ctx context.Context, accountID string, trigger string) (bool, error) {
	evictionCtx, cancel := context.WithTimeout(ctx, workerEvictionTimeout)
	defer cancel()
	lease, err := manager.pool.AcquireAccount(evictionCtx, accountID)
	if err != nil {
		if ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return false, nil
		}
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Join(err, lease.Release())
	}
	resetErr := manager.reset(accountID, trigger)
	releaseErr := lease.Release()
	return true, errors.Join(resetErr, releaseErr)
}
