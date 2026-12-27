package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/egress"
	"strings"
	"sync"
	"time"
)

// ensureWorker 返回账户就绪的 Worker；无就绪实例时在峰值上限内启动，满额时替换空闲热 Worker
// - warmOnly 为 true 时仅在常驻名额未满时启动，不驱逐其他账户 Worker
// - waitForOpening 为 false 时遇同账户正在启动或满额直接返回哨兵错误，ctx 缺租约时自动获取
func (manager *accountWorkerManager) ensureWorker(
	ctx context.Context,
	accountID string,
	modelID string,
	waitForOpening bool,
	warmOnly bool,
) (aistudio.ProtectedPreparer, error) {
	workerCtx, cancel := context.WithCancel(ctx)
	stopLifecycle := context.AfterFunc(manager.lifecycle, cancel)
	defer func() {
		stopLifecycle()
		cancel()
	}()
	ctx = workerCtx
	if _, leased := aistudio.AccountLeaseFromContext(ctx); !leased {
		lease, err := manager.pool.AcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID})
		if err != nil {
			return nil, err
		}
		defer lease.Release()
		ctx = aistudio.ContextWithAccountLease(ctx, lease)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		manager.rebalanceMu.Lock()
		if opening := manager.openings[accountID]; opening != nil {
			manager.rebalanceMu.Unlock()
			if !waitForOpening {
				return nil, errAccountWorkerOpening
			}
			endWait := beginOpeningWait(ctx)
			select {
			case <-ctx.Done():
				endWait()
				return nil, ctx.Err()
			case <-opening:
				endWait()
				continue
			}
		}
		preparer, ready, err := manager.readyWorker(accountID)
		if err != nil {
			manager.rebalanceMu.Unlock()
			return nil, err
		}
		if ready {
			manager.rebalanceMu.Unlock()
			return preparer, nil
		}
		occupancy := manager.occupiedWorkers()
		occupied := make(map[string]struct{}, len(occupancy.accountIDs)+len(manager.openings))
		for _, occupiedAccountID := range occupancy.accountIDs {
			occupied[occupiedAccountID] = struct{}{}
		}
		for openingAccountID := range manager.openings {
			occupied[openingAccountID] = struct{}{}
			occupancy.slots++
		}
		_, replacing := occupied[accountID]
		if warmOnly && (len(manager.WarmAccountIDs())+len(manager.openings) >= manager.warmLimit() || !replacing && occupancy.slots >= manager.activeLimit()) {
			manager.rebalanceMu.Unlock()
			return nil, errAccountWorkerCapacity
		}
		victim := ""
		if !replacing && occupancy.slots >= manager.activeLimit() {
			victim = manager.idleWarmVictimFor(accountID, modelID, len(manager.openings) > 0)
			if victim == "" {
				manager.rebalanceMu.Unlock()
				if !waitForOpening {
					return nil, errAccountWorkerCapacity
				}
				if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
					return nil, err
				}
				continue
			}
			manager.reserveVictim(victim)
		}
		opening := make(chan struct{})
		manager.openings[accountID] = opening
		reservation := manager.startup.reserve(accountID)
		manager.rebalanceMu.Unlock()
		return manager.detachStartup(context.WithValue(ctx, startupReservationKey{}, reservation), func(ctx context.Context) (*accountWorkerPreparer, error) {
			return manager.openWorker(ctx, accountID, modelID, opening, reservation, victim)
		})
	}
}

// openWorker 在已登记的 openings 占位上启动并发布 Worker，返回前总是清理占位并唤醒调度
// victim 非空表示峰值已满，须先回收该空闲 Worker（变忙时重选）再发布新 Worker
func (manager *accountWorkerManager) openWorker(
	ctx context.Context,
	accountID string,
	modelID string,
	opening chan struct{},
	reservation *startupReservation,
	victim string,
) (*accountWorkerPreparer, error) {
	defer reservation.release()
	replacing := victim != ""
	preparer, err := manager.startAuthenticatedWorker(ctx, accountID)
	if err == nil && replacing {
		victim, err = manager.evictForOpening(ctx, accountID, modelID, victim)
	}
	manager.releaseVictim(victim)
	if err == nil {
		err = ctx.Err()
		if err != nil {
			err = errors.Join(err, discardAccountWorker(preparer))
		} else {
			err = activateAccountWorker(preparer, replacing)
		}
	} else if preparer != nil {
		err = errors.Join(err, discardAccountWorker(preparer))
	}
	manager.rebalanceMu.Lock()
	manager.finishOpening(accountID, opening)
	manager.rebalanceMu.Unlock()
	if err != nil {
		return nil, err
	}
	return preparer, nil
}

// evictForOpening 回收一个空闲 Worker 为启动中的账户腾出名额，victim 为已预留的候选，回收前候选变忙时改选其他空闲 Worker，返回最后预留的候选
func (manager *accountWorkerManager) evictForOpening(ctx context.Context, accountID string, modelID string, victim string) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return victim, err
		}
		if victim == "" {
			manager.rebalanceMu.Lock()
			victim = manager.idleWarmVictimFor(accountID, modelID, false)
			if victim != "" {
				manager.reserveVictim(victim)
			}
			manager.rebalanceMu.Unlock()
		}
		if victim == "" {
			if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
				return "", err
			}
			continue
		}
		evicted, err := manager.evictIdleWorker(ctx, victim, "replace")
		if err != nil || evicted {
			return victim, err
		}
		manager.releaseVictim(victim)
		victim = ""
	}
}

// detachStartup 运行已占用启动名额的 Worker 启动，调用方离开后启动继续完成并发布到热池，启动结束前保持 ctx 中的账户租约
// ResetAll、换用新的系统代理或关闭时取消，返回 errAccountWorkerReplaced
func (manager *accountWorkerManager) detachStartup(
	ctx context.Context,
	start func(context.Context) (*accountWorkerPreparer, error),
) (aistudio.ProtectedPreparer, error) {
	startupCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(manager.backgroundContext(), cancel)
	release := func() error { return nil }
	lease, leased := aistudio.AccountLeaseFromContext(ctx)
	if leased {
		release = lease.Retain()
	}
	type startResult struct {
		preparer *accountWorkerPreparer
		err      error
	}
	done := make(chan startResult, 1)
	go func() {
		defer func() {
			stop()
			cancel()
			if err := release(); err != nil {
				manager.requests.log(lease.Account().Config.Label, "WARN", "账户租约释放失败", "error", err)
			}
		}()
		preparer, err := start(startupCtx)
		if err != nil && startupCtx.Err() != nil {
			err = errAccountWorkerReplaced
		}
		done <- startResult{preparer: preparer, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		return result.preparer, result.err
	}
}

// workerReloadKey 标记认证恢复后的重新载入，进度并入同一条启动日志
type workerReloadKey struct{}

// workerStartupRenewalKey 标记 Worker 启动中的认证续签，结果由启动日志报告
type workerStartupRenewalKey struct{}

// workerPageReadyKey 携带 Worker 启动的页面就绪回调，值为 func()，Worker 页面载入完成而 WAA 尚未就绪时调用，可重复调用
type workerPageReadyKey struct{}

// workerStartup 是一次 Worker 启动的结果：done 关闭后 err 为启动结果
type workerStartup struct {
	done chan struct{}
	err  error
}

func (startup *workerStartup) finished() bool {
	select {
	case <-startup.done:
		return true
	default:
		return false
	}
}

// startWorker 异步执行 Worker 启动 run 并返回结果句柄
// early 为 true 时在页面就绪回调触发后即返回（可提前上传附件），取 proof 前须再等 startup.done
func startWorker(ctx context.Context, early bool, run func(context.Context) error) *workerStartup {
	startup := &workerStartup{done: make(chan struct{})}
	ready := make(chan struct{})
	if early {
		var once sync.Once
		ctx = context.WithValue(ctx, workerPageReadyKey{}, func() { once.Do(func() { close(ready) }) })
	}
	go func() {
		startup.err = run(ctx)
		close(startup.done)
	}()
	select {
	case <-ready:
	case <-startup.done:
	}
	return startup
}

// holdStartup 记下提前交出的租约对应的 Worker 启动，awaitStartup 凭租约取用，租约归还后移除
func (manager *accountWorkerManager) holdStartup(lease *aistudio.AccountLease, startup *workerStartup) {
	manager.startups.Store(lease, startup)
	lease.AfterRelease(func() { manager.startups.Delete(lease) })
}

// awaitStartup 等 lease 对应的 Worker 启动结束并返回启动结果，lease 不是提前交出的租约时立即返回
func (manager *accountWorkerManager) awaitStartup(ctx context.Context, lease *aistudio.AccountLease) error {
	held, ok := manager.startups.Load(lease)
	if !ok {
		return nil
	}
	startup := held.(*workerStartup)
	select {
	case <-startup.done:
		return startup.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startAuthenticatedWorker 刷新即将到期的 DBSC 会话并冷启动 Worker
// 启动遇明确认证失败时在释放启动锁后执行一次认证恢复并重试启动，仍失败则标记 authHandled 避免上层重复续签
func (manager *accountWorkerManager) startAuthenticatedWorker(ctx context.Context, accountID string) (*accountWorkerPreparer, error) {
	lease, leased := aistudio.AccountLeaseFromContext(ctx)
	if !leased {
		var err error
		lease, err = manager.pool.AcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID})
		if err != nil {
			return nil, err
		}
		defer lease.Release()
		ctx = aistudio.ContextWithAccountLease(ctx, lease)
	}
	if _, busyErr := manager.runtimeAvailable([]string{accountID}); busyErr != nil {
		return nil, busyErr
	}
	generation := lease.AuthGeneration()
	var worker *accountWorkerPreparer
	var err error
	if manager.refresher != nil {
		err = manager.refresher.ensureBound(ctx)
	}
	started := err == nil
	if started {
		worker, err = manager.startReservedWorker(ctx, accountID)
	}
	if denial := aistudio.RestrictionDenial(err); denial != nil {
		return nil, errors.Join(err, manager.pool.MarkRestricted(accountID, denial))
	}
	if !aistudio.DefinitiveAuthenticationFailure(err) {
		return worker, err
	}
	if manager.refresher != nil {
		recoverCtx := context.WithValue(ctx, workerStartupRenewalKey{}, true)
		if recoverErr := manager.refresher.Recover(recoverCtx, err, generation); recoverErr == nil {
			worker, err = manager.startReservedWorker(context.WithValue(ctx, workerReloadKey{}, started), accountID)
			if err == nil {
				return worker, nil
			}
			if denial := aistudio.RestrictionDenial(err); denial != nil {
				return nil, errors.Join(err, manager.pool.MarkRestricted(accountID, denial))
			}
			err = manager.refresher.markAuthenticationRequired(ctx, err)
		} else {
			err = recoverErr
			manager.requests.logStage(lease.Account().Config.Label, "ERROR", api.LogStage{Name: "WAA Worker 启动", State: "failed"}, "WAA Worker 启动失败", "error", err)
		}
	} else if ctx.Err() == nil {
		err = errors.Join(err, lease.ConfirmAuthenticationFailure(ctx, err))
	}
	return nil, &accountWorkerInitError{err: err, authHandled: true}
}

func (manager *accountWorkerManager) withoutOpening(accountIDs []string) ([]string, bool) {
	manager.rebalanceMu.Lock()
	defer manager.rebalanceMu.Unlock()
	result := make([]string, 0, len(accountIDs))
	pending := false
	for _, accountID := range accountIDs {
		if manager.openings[accountID] != nil {
			pending = true
			continue
		}
		result = append(result, accountID)
	}
	return result, pending
}

// StartPrewarm 启动异步有界预热并返回首个结果通道（已有预热进行中时直接返回）
// 通道在首个 Worker 就绪、预热完成或无可用账户失败时收到结果并关闭
func (manager *accountWorkerManager) StartPrewarm(ctx context.Context) <-chan error {
	first := make(chan error, 1)
	manager.mu.RLock()
	closed := manager.closed
	manager.mu.RUnlock()
	if closed {
		first <- fmt.Errorf("WAA worker manager 已关闭")
		close(first)
		return first
	}
	if !manager.fillMu.TryLock() {
		if len(manager.WarmAccountIDs()) > 0 {
			first <- nil
		} else {
			first <- errPrewarmRunning
		}
		close(first)
		return first
	}
	manager.warming.Store(true)
	fillContext, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(manager.lifecycle, cancel)
	go manager.fillWarm(fillContext, first, func() {
		stop()
		cancel()
	})
	return first
}

// FirstWarmPending 返回是否有一轮预热已开始而还没有给出第一个结果
func (manager *accountWorkerManager) FirstWarmPending() bool {
	return manager.warming.Load()
}

// temporaryPageKey 是 context 中标记临时页面载入的键，临时页面载入只在除同账户预约外没有启动等待名额时取得名额
type temporaryPageKey struct{}

// startupReservationKey 是 context 中常驻或按需启动的启动名额预约的键，启动取得名额后结束预约
type startupReservationKey struct{}

var lookupEgress = egress.Lookup

const (
	egressNavIPTTL         = 5 * time.Minute
	egressNavLookupTimeout = 3 * time.Second
)

var egressNavIPFailTTL = 30 * time.Second

type egressNavIPCache struct {
	ip      string
	expires time.Time
}

// egressNavGate 串行化预热阶段同一出口公网 IP 的 AI Studio 页面导航，不同出口 IP 互不阻塞
// mu 保护 slots、ips（成功按 egressNavIPTTL、失败按 egressNavIPFailTTL 缓存）与 inflight（合并同代理并发出口 IP 查询）
type egressNavGate struct {
	mu       sync.Mutex
	slots    map[string]chan struct{}
	ips      map[string]egressNavIPCache
	inflight map[string]chan struct{}
}

func (g *egressNavGate) resolveIP(ctx context.Context, proxy string) string {
	key := strings.TrimSpace(proxy)
	for {
		now := time.Now()
		g.mu.Lock()
		if cached, ok := g.ips[key]; ok && now.Before(cached.expires) {
			g.mu.Unlock()
			return cached.ip
		}
		if wait, ok := g.inflight[key]; ok {
			g.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ""
			}
		}
		if g.inflight == nil {
			g.inflight = make(map[string]chan struct{})
		}
		wait := make(chan struct{})
		g.inflight[key] = wait
		g.mu.Unlock()

		lookupCtx, cancel := context.WithTimeout(ctx, egressNavLookupTimeout)
		exit, err := lookupEgress(lookupCtx, key)
		cancel()
		ip := ""
		if err == nil {
			ip = strings.TrimSpace(exit.IP)
		}
		g.mu.Lock()
		if g.ips == nil {
			g.ips = make(map[string]egressNavIPCache)
		}
		if ip != "" {
			g.ips[key] = egressNavIPCache{ip: ip, expires: time.Now().Add(egressNavIPTTL)}
		} else if ctx.Err() == nil {
			g.ips[key] = egressNavIPCache{ip: "", expires: time.Now().Add(egressNavIPFailTTL)}
		}
		delete(g.inflight, key)
		close(wait)
		g.mu.Unlock()
		return ip
	}
}

func (g *egressNavGate) acquire(ctx context.Context, proxy string, resolveIP bool) (func(), error) {
	key := "proxy:" + strings.TrimSpace(proxy)
	if resolveIP {
		if ip := g.resolveIP(ctx, proxy); ip != "" {
			key = "ip:" + ip
		}
	}
	g.mu.Lock()
	if g.slots == nil {
		g.slots = make(map[string]chan struct{})
	}
	slot := g.slots[key]
	if slot == nil {
		slot = make(chan struct{}, 1)
		g.slots[key] = slot
	}
	g.mu.Unlock()
	select {
	case slot <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-slot }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (manager *accountWorkerManager) accountProxy(accountID string) string {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return ""
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return strings.TrimSpace(account.config.Proxy)
}

func (manager *accountWorkerManager) hasMultipleAccountProxies() bool {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	first := ""
	hasFirst := false
	for _, account := range accounts {
		account.mu.Lock()
		proxy := strings.TrimSpace(account.config.Proxy)
		account.mu.Unlock()
		if !hasFirst {
			first = proxy
			hasFirst = true
		} else if proxy != first {
			return true
		}
	}
	return false
}

// fillWarm 按启动并发上限并行补足常驻 Worker，首个就绪后立即通知 first；调用方须先持有 fillMu，结束时释放
func (manager *accountWorkerManager) fillWarm(ctx context.Context, first chan<- error, cleanup func()) {
	startedAt := time.Now()
	defer cleanup()
	defer manager.fillMu.Unlock()
	defer close(first)
	notified := false
	notify := func(err error) {
		if notified {
			return
		}
		notified = true
		manager.warming.Store(false)
		manager.dispatch.wakeHeads()
		first <- err
	}
	var failures aistudio.GroupedErrors
	failedAccounts := make(map[string]struct{})
	starting := make(map[string]struct{})
	launched := 0
	results := make(chan warmResult)
	collect := func(result warmResult) {
		delete(starting, result.accountID)
		if result.err == nil {
			notify(nil)
			return
		}
		if ctx.Err() != nil {
			return
		}
		failures.Add(result.accountID, result.err)
		failedAccounts[result.accountID] = struct{}{}
	}
	waitResult := func() {
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
		case result := <-results:
			collect(result)
		case <-timer.C:
		}
		timer.Stop()
	}
	defer func() {
		for len(starting) > 0 {
			collect(<-results)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			notify(errors.Join(failures.Join(warmAccountError), err))
			return
		}
		warm := manager.WarmAccountIDs()
		limit := manager.warmLimit()
		if len(warm) >= limit {
			if launched > 0 {
				manager.requests.log("service", "INFO", "WAA Worker 预热完成",
					"workers", fmt.Sprintf("%d/%d", len(warm), manager.PrewarmTarget()), "duration", time.Since(startedAt))
			}
			notify(nil)
			return
		}
		opening := manager.openingCount()
		inFlight := max(opening, len(starting))
		concurrency := max(1, manager.startup.currentLimit())
		launch := min(limit-len(warm)-inFlight, concurrency-inFlight)
		if launch <= 0 {
			if len(starting) > 0 {
				waitResult()
				continue
			}
			if opening > 0 {
				if len(warm) > 0 {
					notify(nil)
				}
				if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
					notify(errors.Join(failures.Join(warmAccountError), err))
				}
				continue
			}
		}
		groups, err := manager.classifyBootstrapCandidates(ctx, warm)
		var runtimeBusyErr error
		if err != nil {
			failures.Add("", err)
		} else {
			groups.StandbyReady = excludeAccountIDs(excludeAccountIDs(groups.StandbyReady, failedAccounts), starting)
			groups.StandbyBusy = excludeAccountIDs(excludeAccountIDs(groups.StandbyBusy, failedAccounts), starting)
			var readyBusyErr, standbyBusyErr error
			groups.StandbyReady, readyBusyErr = manager.runtimeAvailable(groups.StandbyReady)
			groups.StandbyBusy, standbyBusyErr = manager.runtimeAvailable(groups.StandbyBusy)
			runtimeBusyErr = errors.Join(readyBusyErr, standbyBusyErr)
		}
		pendingBusy := err == nil && len(groups.StandbyBusy) > 0
		if err == nil {
			ready := groups.StandbyReady[:max(0, min(launch, len(groups.StandbyReady)))]
			resolveIP := len(ready) > 0 && manager.hasMultipleAccountProxies()
			for _, accountID := range ready {
				starting[accountID] = struct{}{}
				launched++
				proxy := manager.accountProxy(accountID)
				if resolveIP {
					go manager.egressNav.resolveIP(ctx, proxy)
				}
				warmCtx := camoufoxnative.WithPrewarmNavigateGate(ctx, func(navCtx context.Context) (func(), error) {
					return manager.egressNav.acquire(navCtx, proxy, resolveIP)
				})
				go func() {
					_, err := manager.Worker(warmCtx, accountID, "")
					results <- warmResult{accountID: accountID, err: err}
				}()
			}
			if len(ready) > 0 {
				continue
			}
		}
		if len(starting) > 0 {
			waitResult()
			continue
		}
		if pendingBusy {
			if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
				notify(errors.Join(failures.Join(warmAccountError), err))
			}
			continue
		}
		if opening > 0 {
			if len(warm) > 0 {
				notify(nil)
			}
			if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
				notify(errors.Join(failures.Join(warmAccountError), err))
			}
			continue
		}
		warm = manager.WarmAccountIDs()
		if len(warm) > 0 {
			if launched > 0 {
				manager.requests.log("service", "INFO", "WAA Worker 预热完成",
					"workers", fmt.Sprintf("%d/%d", len(warm), manager.PrewarmTarget()), "failed", len(failedAccounts), "duration", time.Since(startedAt))
			}
			notify(nil)
			return
		}
		if err == nil && runtimeBusyErr == nil && !groups.EarliestCooldown.Until.IsZero() {
			if !notified {
				manager.requests.log("service", "INFO", "WAA Worker 预热等待账户冷却", "until", groups.EarliestCooldown.Until.Local().Format(time.RFC3339))
			}
			notify(nil)
			if err := waitScheduling(ctx, nil, min(time.Until(groups.EarliestCooldown.Until), schedulingRecheck)); err != nil {
				return
			}
			continue
		}
		if runtimeBusyErr != nil {
			failures.Add("", runtimeBusyErr)
		}
		if len(failures) == 0 {
			failures.Add("", aistudio.ErrNoEligibleAccount)
		}
		notify(fmt.Errorf("没有可预热的账户: %w", failures.Join(warmAccountError)))
		return
	}
}

func (manager *accountWorkerManager) openingCount() int {
	manager.rebalanceMu.Lock()
	defer manager.rebalanceMu.Unlock()
	return len(manager.openings)
}

type warmResult struct {
	accountID string
	err       error
}

// warmAccountError 以“预热账户 <ID>: <原因>”写明预热失败的账户，供 GroupedErrors.Join 使用
func warmAccountError(accountIDs string, err error) error {
	return fmt.Errorf("预热账户 %s: %w", accountIDs, err)
}

func excludeAccountIDs(accountIDs []string, excluded map[string]struct{}) []string {
	result := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		if _, exists := excluded[accountID]; !exists {
			result = append(result, accountID)
		}
	}
	return result
}

func (manager *accountWorkerManager) waitPrewarm() {
	manager.fillMu.Lock()
	manager.fillMu.Unlock()
}

// Close 取消生命周期并关闭全部账户 Worker；须先释放 manager.mu 再等待续签、预热与各账户停机
func (manager *accountWorkerManager) Close() error {
	manager.mu.Lock()
	if manager.closed {
		manager.mu.Unlock()
		return nil
	}
	manager.closed = true
	manager.cancel()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.Unlock()
	manager.renewals.Wait()
	manager.waitPrewarm()
	closeResults := make(chan error, len(accounts))
	var closes sync.WaitGroup
	for _, account := range accounts {
		closes.Add(1)
		go func(account *accountWorker) {
			defer closes.Done()
			account.startupMu.Lock()
			defer account.startupMu.Unlock()
			account.mu.Lock()
			defer account.mu.Unlock()
			if account.worker != nil || account.cleanupWorker != nil || account.runtimeLease != nil || account.cleanupLease != nil {
				closeResults <- manager.closeAccountWorker(account)
			}
		}(account)
	}
	closes.Wait()
	close(closeResults)
	var closeErrors []error
	for closeErr := range closeResults {
		closeErrors = append(closeErrors, closeErr)
	}
	return errors.Join(closeErrors...)
}

// closeAccountWorker 在持有账户启动锁与状态锁时关闭账户的 Worker 并释放 runtime 租约，关闭期间释放状态锁
func (manager *accountWorkerManager) closeAccountWorker(account *accountWorker) error {
	var closeErrors []error
	if worker := account.worker; worker != nil {
		account.worker = nil
		if closeErr := manager.closeUnlocked(account, worker); closeErr != nil {
			account.worker = worker
			closeErrors = append(closeErrors, closeErr)
		} else {
			account.generation.Add(1)
		}
	}
	if worker := account.cleanupWorker; worker != nil {
		if closeErr := manager.closeUnlocked(account, worker); closeErr != nil {
			closeErrors = append(closeErrors, closeErr)
		} else {
			account.cleanupWorker = nil
		}
	}
	if account.cleanupWorker == nil && account.cleanupLease != nil {
		if releaseErr := account.cleanupLease.Release(); releaseErr != nil {
			closeErrors = append(closeErrors, releaseErr)
		} else {
			account.cleanupLease = nil
		}
	}
	if account.worker == nil && account.cleanupWorker == nil && account.cleanupLease == nil && account.runtimeLease != nil {
		if releaseErr := account.runtimeLease.Release(); releaseErr != nil {
			closeErrors = append(closeErrors, releaseErr)
		} else {
			account.runtimeLease = nil
		}
	}
	if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease == nil && account.cleanupLease == nil {
		account.warm.Store(false)
		manager.notifyScheduling()
	}
	return errors.Join(closeErrors...)
}
