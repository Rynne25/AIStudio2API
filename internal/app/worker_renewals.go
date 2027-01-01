package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
)

// workerIdleTimeout 为超出热池目标的 Worker 空闲多久后关闭
const workerIdleTimeout = 5 * time.Minute

// boundRenewInterval 是后台维护账户会话的周期
// 详见 docs/protocol.md「Windows Chrome DBSC 导入」
var boundRenewInterval = 30 * time.Second

const (
	// boundInitialBackoff 是后台 DBSC 刷新出现瞬时错误后的初始退避时长
	boundInitialBackoff = 5 * time.Minute
	// boundMaxBackoff 是后台 DBSC 刷新退避的上限
	boundMaxBackoff = 30 * time.Minute
)

// boundCaptchaBackoff 是后台 DBSC 刷新触发人机验证后的退避时长
var boundCaptchaBackoff = time.Hour

// renewBackoffRandN 是退避抖动所用的随机源，默认使用 math/rand/v2
var renewBackoffRandN = rand.N[time.Duration]

// renewBackoffDelay 对普通瞬时错误退避施加最多 20% 向下随机抖动（与 Chromium DBSC 一致），防止多账户同刻失败后挤在同一轮重试
func renewBackoffDelay(delay time.Duration) time.Duration {
	return delay - renewBackoffRandN(delay/5+1)
}

// boundRenewState 记录单个常驻账户在后台 DBSC 刷新中的被拒与退避状态
type boundRenewState struct {
	workerGen  uint64
	authGen    uint64
	refreshGen uint64
	rejected   bool
	captcha    bool
	backoff    time.Duration
	nextAt     time.Time
}

// agingRenewGap 是开始维护会话后首次提前续签、两次提前续签之间，以及账户最近一次请求到提前续签之间的最短间隔
const agingRenewGap = 5 * time.Minute

// backgroundRenewTimeout 为后台巡检中单个账户执行一次会话刷新或轮换的超时上限，沿用 oauthClientTimeout
var backgroundRenewTimeout = 30 * time.Second

// renewSessions 按 interval 在后台维护账户会话
// 每轮把页面收到的 Cookie 写回账户，再为常驻 Worker 续签 DBSC 会话与轮换非绑定会话，最后提前续签一个签发已久的会话
func (manager *accountWorkerManager) renewSessions(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	bound := make(map[string]*boundRenewState)
	lastAging, tried := time.Now(), make(map[string]time.Time)
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-ticker.C:
			for _, accountID := range manager.WarmAccountIDs() {
				if worker := manager.residentWorker(accountID); worker != nil {
					manager.saveReceivedCookies(accountID, worker)
				}
			}
			manager.renewBoundOnceClock(bound, time.Now)
			manager.renewUnboundOnce()
			lastAging = manager.renewAgingOnce(time.Now(), lastAging, tried)
		}
	}
}

// saveReceivedCookies 把 Worker 页面收到的 Cookie 写回账户，失败时记日志
func (manager *accountWorkerManager) saveReceivedCookies(accountID string, worker managedWorker) {
	if manager.refresher == nil || manager.pool == nil {
		return
	}
	_, authGen, ok := manager.pool.StorageStateSnapshot(accountID)
	if !ok {
		return
	}
	if err := manager.refresher.saveCookies(accountID, authGen, worker.TakeReceivedCookies()); err != nil {
		manager.requests.log(manager.accountLabel(accountID), "WARN", "页面 Cookie 写回失败", "error", err)
	}
}

// saveBrowserCookies 把 Camoufox 中变化后的 Cookie 写回账户，认证版本号已不是 authGen 时丢弃
func (manager *accountWorkerManager) saveBrowserCookies(accountID string, authGen uint64, encoded []byte) {
	var cookies []aistudio.StateCookie
	err := json.Unmarshal(encoded, &cookies)
	if err == nil {
		err = manager.pool.ReplaceCookiesForGeneration(accountID, authGen, cookies)
	}
	if err != nil {
		manager.requests.log(manager.accountLabel(accountID), "WARN", "页面 Cookie 写回失败", "error", err)
	}
}

// recoverSession 为后台发现会话失效的账户恢复一次登录，有 Worker 时先重新载入页面确认，Google 拒绝登录材料时账户转为需要登录
// 忽略额度冷却以免处于冷却的空闲账户无法恢复；账户正忙时返回包装 ErrRenewalUnfinished 的错误供后台稍后重试
func (manager *accountWorkerManager) recoverSession(accountID string, cause error) error {
	ctx, cancel := context.WithTimeout(manager.lifecycle, manager.currentInitTimeout())
	defer cancel()
	lease, waitable, err := manager.pool.TryAcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID, IgnoreQuotaCooldown: true})
	if err != nil {
		return errors.Join(cause, err)
	}
	if lease == nil {
		if waitable {
			return unfinishedRenewalError{err: cause}
		}
		return cause
	}
	defer lease.Release()
	ctx = aistudio.ContextWithAccountLease(ctx, lease)
	if manager.residentWorker(accountID) != nil {
		_, err := manager.PageCatalog(ctx, accountID, true)
		if err != nil && !aistudio.DefinitiveAuthenticationFailure(err) && renewalInterrupted(err) {
			return unfinishedRenewalError{err: err}
		}
		return err
	}
	return manager.refresher.Recover(ctx, cause, lease.AuthGeneration())
}

// renewAgingOnce 在 now 为至多一个签发已久的会话提前重新签发登录，返回这次续签的时间，没有续签时返回 last
// last 是上一次提前续签或开始维护会话的时间，距它不足 agingRenewGap 时不处理；tried 是各账户上一次提前续签的时间，24 小时内不再尝试
func (manager *accountWorkerManager) renewAgingOnce(now time.Time, last time.Time, tried map[string]time.Time) time.Time {
	if manager.refresher == nil || manager.pool == nil || now.Sub(last) < agingRenewGap {
		return last
	}
	for _, accountID := range manager.pool.EnabledAccounts() {
		if now.Sub(tried[accountID]) < 24*time.Hour || !manager.refresher.sessionAging(accountID, now) {
			continue
		}
		if busy, used := manager.pool.Activity(accountID); busy || now.Sub(used) < agingRenewGap {
			continue
		}
		if !manager.renewAging(accountID) {
			continue
		}
		tried[accountID] = now
		return now
	}
	return last
}

// renewAging 为账户提前重新签发登录并重建原有的 Worker，续签失败时现有会话继续使用；未拿到租约时返回 false
func (manager *accountWorkerManager) renewAging(accountID string) bool {
	ctx, cancel := context.WithTimeout(manager.lifecycle, manager.currentInitTimeout())
	defer cancel()
	lease, _, err := manager.pool.TryAcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID, IgnoreQuotaCooldown: true})
	if err != nil || lease == nil {
		return false
	}
	defer lease.Release()
	ctx = aistudio.ContextWithAccountLease(ctx, lease)
	resident := manager.residentWorker(accountID) != nil
	err = manager.refresher.Refresh(ctx, lease.AuthGeneration())
	if errors.Is(err, chromeauth.ErrCredentialsRejected) {
		manager.pool.MarkLoginExpiring(accountID)
	}
	if err == nil && resident {
		_, _ = manager.PageCatalog(ctx, accountID, false)
	}
	return true
}

// renewUnboundOnce 对运行中的 SpiderMonkey 非设备绑定 Worker 在空闲期执行到期 RotateCookies
// Camoufox 后端由浏览器自行维护
func (manager *accountWorkerManager) renewUnboundOnce() {
	if manager.refresher == nil || manager.pool == nil {
		return
	}
	warm := manager.WarmAccountIDs()
	manager.refresher.pruneUnboundSchedules(warm)
	if len(warm) == 0 {
		return
	}
	for _, accountID := range warm {
		if manager.lifecycle.Err() != nil {
			return
		}
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account == nil {
			continue
		}
		account.mu.Lock()
		worker := account.worker
		generation := account.generation.Load()
		label := account.label
		account.mu.Unlock()
		if worker == nil || !worker.IsSpiderMonkey() {
			continue
		}
		state, authGen, ok := manager.pool.StorageStateSnapshot(accountID)
		if !ok {
			continue
		}
		err := manager.refresher.renewUnboundWorkerState(manager.lifecycle, accountID, state, authGen, generation, worker.PageLoadedAt(), worker.RotateSessionCookies)
		if err == nil {
			continue
		}
		if manager.lifecycle.Err() != nil {
			return
		}
		_, latestAuthGen, ok := manager.pool.StorageStateSnapshot(accountID)
		if !ok || manager.WorkerGeneration(accountID) != generation || latestAuthGen != authGen {
			manager.refresher.resetUnboundSchedule(accountID)
			continue
		}
		if aistudio.DefinitiveAuthenticationFailure(err) {
			err = manager.recoverSession(accountID, err)
			if err == nil {
				manager.refresher.resetUnboundSchedule(accountID)
				continue
			}
			if errors.Is(err, aistudio.ErrRenewalUnfinished) {
				manager.refresher.recordUnboundFailure(accountID, authGen, generation, err, time.Now())
			}
		}
		if err != nil {
			if manager.lifecycle.Err() != nil {
				return
			}
			manager.requests.log(label, "WARN", "后台轮换非绑定会话 Cookie 失败", "error", err)
		}
	}
}

// boundRenewBackoff 返回本次 DBSC 刷新失败后的基础退避时长及是否属于人机验证退避
func boundRenewBackoff(previous *boundRenewState, err error) (time.Duration, bool) {
	if errors.Is(err, chromeauth.ErrBoundCaptcha) || errors.Is(err, aistudio.ErrSessionCaptcha) {
		return boundCaptchaBackoff, true
	}
	if previous == nil || previous.captcha || previous.backoff < boundInitialBackoff {
		return boundInitialBackoff, false
	}
	return min(previous.backoff*2, boundMaxBackoff), false
}

// renewBoundOnceClock 以 nowFn 为每个账户分别取当前时刻执行一轮后台 DBSC 刷新，会话被拒的代际跳过重试，瞬时失败按指数退避重试
func (manager *accountWorkerManager) renewBoundOnceClock(states map[string]*boundRenewState, nowFn func() time.Time) {
	warm := manager.WarmAccountIDs()
	if len(warm) == 0 || manager.refresher == nil || manager.pool == nil {
		clear(states)
		return
	}
	for id := range states {
		if !slices.Contains(warm, id) {
			delete(states, id)
		}
	}
	for _, accountID := range warm {
		if manager.lifecycle.Err() != nil {
			return
		}
		now := nowFn()
		generation := manager.WorkerGeneration(accountID)
		_, authGen, ok := manager.pool.StorageStateSnapshot(accountID)
		if !ok {
			delete(states, accountID)
			continue
		}
		refreshGen := manager.refresher.boundRefreshGen(accountID)
		entry := states[accountID]
		if entry != nil && (entry.workerGen != generation || entry.authGen != authGen || entry.refreshGen != refreshGen) {
			delete(states, accountID)
			entry = nil
		}
		if entry != nil && (entry.rejected || now.Before(entry.nextAt)) {
			continue
		}
		renewCtx, cancel := context.WithTimeout(manager.lifecycle, backgroundRenewTimeout)
		err := manager.refresher.ensureBoundAccount(renewCtx, accountID)
		cancel()
		if err == nil {
			delete(states, accountID)
			continue
		}
		if manager.lifecycle.Err() != nil {
			return
		}
		// 刷新在途若账户已重新登录、Worker 已重建或请求路径已成功刷新，丢弃旧代际错误，避免对新会话误触发恢复或退避
		_, latestAuthGen, ok := manager.pool.StorageStateSnapshot(accountID)
		latestRefreshGen := manager.refresher.boundRefreshGen(accountID)
		if !ok || manager.WorkerGeneration(accountID) != generation || latestAuthGen != authGen || latestRefreshGen != refreshGen {
			delete(states, accountID)
			continue
		}
		if errors.Is(err, camoufoxnative.ErrAuthenticationRequired) {
			if err = manager.recoverSession(accountID, err); err == nil {
				delete(states, accountID)
				continue
			}
			if !errors.Is(err, aistudio.ErrRenewalUnfinished) {
				states[accountID] = &boundRenewState{workerGen: generation, authGen: authGen, refreshGen: refreshGen, rejected: true}
				manager.requests.log(manager.accountLabel(accountID), "WARN", "后台刷新绑定会话失败", "error", err)
				continue
			}
		}
		backoff, captcha := boundRenewBackoff(entry, err)
		delay := backoff
		if !captcha {
			delay = renewBackoffDelay(backoff)
		}
		states[accountID] = &boundRenewState{
			workerGen:  generation,
			authGen:    authGen,
			refreshGen: refreshGen,
			captcha:    captcha,
			backoff:    backoff,
			nextAt:     nowFn().Add(delay),
		}
		manager.requests.log(manager.accountLabel(accountID), "WARN", "后台刷新绑定会话失败", "error", err)
	}
}

// reapIdleWorkers 定期关闭不可用账户的 Worker，以及超出热池目标且空闲超时的 Worker
func (manager *accountWorkerManager) reapIdleWorkers() {
	ticker := time.NewTicker(workerIdleTimeout / 10)
	defer ticker.Stop()
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-ticker.C:
			manager.reapUnusableWorkers()
			for manager.reapIdleWorker(time.Now().Add(-workerIdleTimeout)) {
			}
		}
	}
}

// reapUnusableWorkers 关闭停用、需要重新登录或服务受限的账户的空闲 Worker，并用可用账户补足常驻名额
func (manager *accountWorkerManager) reapUnusableWorkers() {
	reaped := false
	for _, accountID := range manager.pool.UnusableAccounts(manager.WarmAccountIDs()) {
		if busy, _ := manager.pool.Activity(accountID); busy || manager.victimReserved(accountID) {
			continue
		}
		manager.reserveVictim(accountID)
		evicted, err := manager.evictIdleWorker(manager.lifecycle, accountID, "account_unusable")
		manager.releaseVictim(accountID)
		if err != nil {
			manager.requests.log(accountID, "WARN", "WAA Worker 空闲回收失败", "error", err)
			continue
		}
		reaped = reaped || evicted
	}
	if reaped {
		manager.StartPrewarm(manager.backgroundContext())
	}
}

// reapIdleWorker 关闭一个多余的空闲 Worker 并返回是否关闭：超出峰值上限时立即关闭，否则只关闭最近使用早于 before 的
func (manager *accountWorkerManager) reapIdleWorker(before time.Time) bool {
	manager.rebalanceMu.Lock()
	warm := len(manager.WarmAccountIDs())
	if len(manager.openings) > 0 || warm <= manager.warmLimit() {
		manager.rebalanceMu.Unlock()
		return false
	}
	victim := manager.idleWarmVictim("")
	if victim == "" {
		manager.rebalanceMu.Unlock()
		return false
	}
	manager.mu.RLock()
	account := manager.accounts[victim]
	manager.mu.RUnlock()
	_, lastUsed := manager.pool.Activity(victim)
	if warm <= manager.activeLimit() &&
		(lastUsed.After(before) || account != nil && time.Unix(0, account.readyAt.Load()).After(before)) {
		manager.rebalanceMu.Unlock()
		return false
	}
	manager.reserveVictim(victim)
	manager.rebalanceMu.Unlock()
	evicted, err := manager.evictIdleWorker(manager.lifecycle, victim, "idle_reclaim")
	manager.releaseVictim(victim)
	if err != nil {
		manager.requests.log(victim, "WARN", "WAA Worker 空闲回收失败", "error", err)
		return false
	}
	return evicted
}

// forwardPoolChanges 在账户池租约或状态变化后唤醒排队请求
func (manager *accountWorkerManager) forwardPoolChanges() {
	changed := manager.pool.Changed()
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-changed:
			// 先取下一次变化的通道，唤醒期间的变化才不会漏掉
			changed = manager.pool.Changed()
			manager.dispatch.wakeHeads()
		}
	}
}

// schedulingChanged 返回下一次 Worker 容量或热池状态变化时关闭的通道
func (manager *accountWorkerManager) schedulingChanged() <-chan struct{} {
	manager.signalMu.Lock()
	defer manager.signalMu.Unlock()
	return manager.signal
}

// notifyScheduling 在 Worker 容量或热池变化后唤醒等待请求
func (manager *accountWorkerManager) notifyScheduling() {
	manager.signalMu.Lock()
	close(manager.signal)
	manager.signal = make(chan struct{})
	manager.signalMu.Unlock()
	manager.dispatch.wakeHeads()
}

// finishOpening 结束账户 Worker 启动占位并唤醒等待容量的请求；调用方必须持有 rebalanceMu
func (manager *accountWorkerManager) finishOpening(accountID string, opening chan struct{}) {
	delete(manager.openings, accountID)
	close(opening)
	manager.notifyScheduling()
}

func (manager *accountWorkerManager) Add(account *aistudio.Account) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed {
		return fmt.Errorf("WAA worker manager 已关闭")
	}
	if _, exists := manager.accounts[account.ID]; exists {
		return fmt.Errorf("WAA worker 账户已存在: %s", account.ID)
	}
	manager.accounts[account.ID] = manager.newAccountWorker(account)
	return nil
}

// Reset 关闭账户当前 WAA worker 并保留重建配置
func (manager *accountWorkerManager) Reset(accountID string) error {
	return manager.reset(accountID, "")
}

// reset 关闭账户当前 WAA worker 并保留重建配置，trigger 为停止日志记录的起因，为空时不记录
func (manager *accountWorkerManager) reset(accountID string, trigger string) error {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	return manager.stopAccountWorker(account, trigger)
}

// stopAccountWorker 关闭账户当前 Worker 并记录停止阶段日志，调用方必须持有 account.startupMu 与 account.mu
// trigger 为 idle_reclaim 时结束日志附带关闭后的热池 Worker 数
func (manager *accountWorkerManager) stopAccountWorker(account *accountWorker, trigger string) error {
	if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease == nil && account.cleanupLease == nil {
		return nil
	}
	startedAt := time.Now()
	pid := 0
	if account.worker != nil {
		pid = account.worker.State().PID
	} else if account.cleanupWorker != nil {
		pid = account.cleanupWorker.State().PID
	}
	stage := api.LogStage{Name: "WAA Worker 停止"}
	var attrs []any
	if trigger != "" {
		attrs = append(attrs, "trigger", trigger)
	}
	manager.requests.logStage(account.label, "INFO", stage, "WAA Worker 停止", append(attrs, "pid", pid)...)
	if err := manager.closeAccountWorker(account); err != nil {
		stage.State = "failed"
		manager.requests.logStage(account.label, "ERROR", stage, "WAA Worker 停止失败", append(attrs, "pid", pid, "duration", time.Since(startedAt), "error", err)...)
		return err
	}
	if trigger == "idle_reclaim" {
		attrs = append(attrs, "workers", fmt.Sprintf("%d/%d", len(manager.WarmAccountIDs()), manager.activeLimit()))
	}
	stage.State = "completed"
	manager.requests.logStage(account.label, "INFO", stage, "WAA Worker 已停止", append(attrs, "pid", pid, "duration", time.Since(startedAt))...)
	return nil
}

// MergeCookies 把账户在页面之外取得的响应 Cookie 写入账户当前 Worker 的页面，没有 Worker 时直接返回
func (manager *accountWorkerManager) MergeCookies(ctx context.Context, accountID string, headers []string, requestURL string) error {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil
	}
	account.mu.Lock()
	worker := account.worker
	account.mu.Unlock()
	if worker == nil {
		return nil
	}
	return worker.MergeSetCookieHeaders(ctx, headers, requestURL)
}

// WorkerGeneration 返回账户当前 Worker 代际号，账户不存在时返回 0
func (manager *accountWorkerManager) WorkerGeneration(accountID string) uint64 {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return 0
	}
	return account.generation.Load()
}

// currentWorkerGeneration 返回账户当前运行中 Worker 的版本号，没有运行中 Worker 时 ok 为 false
func (manager *accountWorkerManager) currentWorkerGeneration(accountID string) (uint64, bool) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return 0, false
	}
	account.mu.Lock()
	running := account.worker != nil
	generation := account.generation.Load()
	account.mu.Unlock()
	return generation, running
}

// WorkerBrowserStorageState 返回账户当前运行中 Worker 的浏览器 Cookie 状态与版本号，没有运行中 Worker 时 running 为 false
func (manager *accountWorkerManager) WorkerBrowserStorageState(ctx context.Context, accountID string) (aistudio.StorageState, uint64, bool, error) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return aistudio.StorageState{}, 0, false, nil
	}
	account.mu.Lock()
	worker := account.worker
	generation := account.generation.Load()
	account.mu.Unlock()
	if worker == nil {
		return aistudio.StorageState{}, generation, false, nil
	}
	state, err := worker.BrowserStorageState(ctx)
	return state, generation, true, err
}

// ResetForGeneration 在调用方已持有认证刷新窗口时，仅关闭版本号仍为 generation 的运行中 Worker
func (manager *accountWorkerManager) ResetForGeneration(accountID string, generation uint64) error {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.worker == nil || account.generation.Load() != generation {
		return nil
	}
	account.worker.Retire()
	return manager.stopAccountWorker(account, "cookie_recovery")
}

// ResetIfGeneration 等待活动请求结束后仅关闭产生当前失败的 Worker
func (manager *accountWorkerManager) ResetIfGeneration(ctx context.Context, accountID string, generation uint64) (err error) {
	lease, err := manager.pool.AcquireAccount(ctx, accountID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Release()) }()
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.generation.Load() != generation {
		return nil
	}
	if account.worker != nil {
		account.worker.Retire()
	}
	return manager.stopAccountWorker(account, "")
}

// prepareUpdate 关闭账户旧 Worker 并持 account.startupMu 返回待发布更新
// 调用方必须随后调用 Commit 或 Discard 释放启动锁
func (manager *accountWorkerManager) prepareUpdate(
	account *aistudio.Account,
	config aistudio.AccountConfig,
) (*accountWorkerUpdate, error) {
	manager.mu.RLock()
	worker := manager.accounts[account.ID]
	manager.mu.RUnlock()
	if worker == nil {
		return nil, fmt.Errorf("WAA worker 账户不存在: %s", account.ID)
	}
	update := &accountWorkerUpdate{
		account: worker, config: manager.workerConfigFor(account, config), label: config.Label,
	}
	worker.startupMu.Lock()
	worker.mu.Lock()
	if worker.worker != nil || worker.cleanupWorker != nil || worker.runtimeLease != nil || worker.cleanupLease != nil {
		if err := manager.closeAccountWorker(worker); err != nil {
			worker.mu.Unlock()
			worker.startupMu.Unlock()
			return nil, err
		}
	}
	worker.mu.Unlock()
	return update, nil
}

// Commit 写入已准备的 Worker 配置与标签并释放 account.startupMu
func (update *accountWorkerUpdate) Commit() {
	update.account.mu.Lock()
	update.account.config = update.config
	update.account.label = update.label
	update.account.mu.Unlock()
	update.account.startupMu.Unlock()
}

// Discard 放弃已准备的 Worker 更新并释放 account.startupMu
func (update *accountWorkerUpdate) Discard() {
	update.account.startupMu.Unlock()
}

// ResetAll 关闭全部账户当前 worker 并保留后续按需重建能力
func (manager *accountWorkerManager) ResetAll() error {
	manager.cancelBackgroundStartups()
	manager.mu.RLock()
	accountIDs := make([]string, 0, len(manager.accounts))
	for accountID := range manager.accounts {
		accountIDs = append(accountIDs, accountID)
	}
	manager.mu.RUnlock()
	resetResults := make(chan error, len(accountIDs))
	var resets sync.WaitGroup
	for _, accountID := range accountIDs {
		resets.Add(1)
		go func(accountID string) {
			defer resets.Done()
			resetResults <- manager.Reset(accountID)
		}(accountID)
	}
	resets.Wait()
	close(resetResults)
	var resetErrors []error
	for resetErr := range resetResults {
		resetErrors = append(resetErrors, resetErr)
	}
	return errors.Join(resetErrors...)
}

// Remove 从管理器摘除账户配置并关闭其 Worker；先在 rebalanceMu 与 mu 下摘除，释锁后再关闭
func (manager *accountWorkerManager) Remove(accountID string) error {
	manager.rebalanceMu.Lock()
	manager.mu.Lock()
	account := manager.accounts[accountID]
	if account == nil {
		manager.mu.Unlock()
		manager.rebalanceMu.Unlock()
		return fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	delete(manager.accounts, accountID)
	manager.mu.Unlock()
	manager.rebalanceMu.Unlock()

	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	return manager.closeAccountWorker(account)
}
