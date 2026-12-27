package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"os"
	"slices"
	"strings"
	"time"
)

// UpdateAccount 在提交时的生成服务保存账户配置，启用账户并同时修改其他配置时在提交结束、释放账户读锁后同步模型目录
func (admin *runtimeAdmin) UpdateAccount(ctx context.Context, accountID string, input api.AccountInput) (api.AdminAccount, error) {
	target, done := admin.accountCommit()
	updated, enabled, err := target.saveAccountConfig(ctx, accountID, input)
	done()
	if err != nil || enabled == nil {
		return updated, err
	}
	return target.syncedAccount(enabled)
}

// SetAccountState 在提交时的生成服务切换账户状态，仅接受 disabled 或 ready
// ready 会启用已停用账户并清除服务受限、全局冷却与需重新登录标记（保留单模型冷却），由后续请求重新判定
func (admin *runtimeAdmin) SetAccountState(_ context.Context, accountID string, state string) (api.AdminAccount, error) {
	target, done := admin.accountCommit()
	defer done()
	switch state {
	case "disabled":
		return target.setAccountEnabled(accountID, false)
	case string(aistudio.AccountReady):
		return target.restoreAccount(accountID)
	}
	return api.AdminAccount{}, invalidAccount(fmt.Errorf("账户状态只能改为 ready 或 disabled: %q", state))
}

// restoreAccount 启用停用的账户并清除它的服务受限、全局冷却与需要重新登录的标记，已启用而没有模型目录的账户在后台同步目录；写一条日志并推送冷却、目录与账户状态
func (admin *runtimeAdmin) restoreAccount(accountID string) (api.AdminAccount, error) {
	current, err := admin.account(accountID)
	if err != nil {
		return api.AdminAccount{}, err
	}
	if !current.Enabled {
		if _, err := admin.setAccountEnabled(accountID, true); err != nil {
			return api.AdminAccount{}, err
		}
	}
	if err := admin.pool.ClearAccountState(accountID); err != nil {
		return api.AdminAccount{}, accountOperationError(err)
	}
	if current.Enabled && len(current.Models) == 0 {
		account, err := admin.pool.Account(accountID)
		if err != nil {
			return api.AdminAccount{}, accountOperationError(err)
		}
		if _, err := admin.syncedAccount(account); err != nil {
			return api.AdminAccount{}, err
		}
	}
	admin.requests.log(current.Label, "INFO", "账户状态已改为就绪", "previous", current.State)
	cooldowns, _ := admin.Cooldowns(admin.lifecycle)
	admin.requests.publish(api.AdminEvent{Type: "cooldowns", Data: cooldowns})
	admin.syncModelCache()
	return admin.account(accountID)
}

// saveAccountConfig 保存账户配置并返回账户，启用账户并同时修改其他配置时另返回需要同步模型目录的账户
func (admin *runtimeAdmin) saveAccountConfig(ctx context.Context, accountID string, input api.AccountInput) (api.AdminAccount, *aistudio.Account, error) {
	if !strings.EqualFold(strings.TrimSpace(input.Label), strings.TrimSpace(accountID)) {
		return api.AdminAccount{}, nil, invalidAccount(fmt.Errorf("账户邮箱不可修改"))
	}
	accountConfig := aistudio.DefaultAccountConfig(strings.ToLower(strings.TrimSpace(accountID)))
	accountConfig.Note = strings.TrimSpace(input.Note)
	accountConfig.Enabled = input.Enabled
	accountConfig.Proxy = strings.TrimSpace(input.Proxy)
	accountConfig.Locale = strings.TrimSpace(input.Locale)
	timezone, err := accountTimezone(input.Timezone)
	if err != nil {
		return api.AdminAccount{}, nil, invalidAccount(err)
	}
	accountConfig.Timezone = timezone
	if err := accountConfig.Validate(); err != nil {
		return api.AdminAccount{}, nil, invalidAccount(err)
	}
	current, err := admin.account(accountID)
	if err != nil {
		return api.AdminAccount{}, nil, err
	}
	if current.Proxy == accountConfig.Proxy && current.Locale == accountConfig.Locale && current.Timezone == accountConfig.Timezone {
		if current.Note != accountConfig.Note {
			if _, err := admin.pool.SetNote(accountID, accountConfig.Note); err != nil {
				return api.AdminAccount{}, nil, accountOperationError(err)
			}
		}
		if current.Enabled != accountConfig.Enabled {
			updated, err := admin.setAccountEnabled(accountID, accountConfig.Enabled)
			return updated, nil, err
		}
		if current.Note != accountConfig.Note {
			admin.requests.log("auth", "INFO", "账户配置已更新", "account", accountConfig.Label)
			admin.publishRuntimeSnapshot(admin.lifecycle)
		}
		updated, err := admin.account(accountID)
		return updated, nil, err
	}
	lease, err := admin.acquireAccount(ctx, accountID)
	if err != nil {
		return api.AdminAccount{}, nil, accountOperationError(err)
	}
	account := lease.Account()
	accountConfig.AuthUser = account.Config.AuthUser
	enabling := accountConfig.Enabled && !account.Config.Enabled
	if accountConfig.Proxy == "" && !admin.proxies.Available(account.PoolProxy("")) {
		account.SetPoolProxy(admin.proxies.Next())
	}
	workerUpdate, err := admin.workers.prepareUpdate(account, accountConfig)
	if err != nil {
		return api.AdminAccount{}, nil, errors.Join(err, lease.Release())
	}
	if err := ctx.Err(); err != nil {
		workerUpdate.Discard()
		return api.AdminAccount{}, nil, errors.Join(err, lease.Release())
	}
	if err := admin.service.changeModels(func() error {
		return lease.SaveConfig(accountConfig)
	}); err != nil {
		workerUpdate.Discard()
		return api.AdminAccount{}, nil, errors.Join(err, lease.Release())
	}
	workerUpdate.Commit()
	if err := lease.Release(); err != nil {
		return api.AdminAccount{}, nil, err
	}
	if _, err := admin.proxies.Assign(); err != nil {
		return api.AdminAccount{}, nil, err
	}
	admin.syncModelCache()
	admin.requests.log("auth", "INFO", "账户配置已更新", "account", accountConfig.Label)
	if enabling {
		return api.AdminAccount{}, account, nil
	}
	updated, err := admin.account(account.ID)
	return updated, nil, err
}

// setAccountEnabled 立即保存账户启用状态并返回，等待在途请求、关闭 Worker 与同步模型目录转入后台，阶段显示在账户状态上
func (admin *runtimeAdmin) setAccountEnabled(accountID string, enabled bool) (api.AdminAccount, error) {
	admin.cancelTransition(accountID)
	var account *aistudio.Account
	if err := admin.service.changeModels(func() (err error) {
		account, err = admin.pool.SetEnabled(accountID, enabled)
		return err
	}); err != nil {
		return api.AdminAccount{}, accountOperationError(err)
	}
	if enabled {
		admin.startTransition(accountID, aistudio.AccountSyncing, func(ctx context.Context) { admin.finishEnable(ctx, account) })
	} else {
		admin.startTransition(accountID, aistudio.AccountDraining, func(ctx context.Context) { admin.finishDisable(ctx, account) })
	}
	admin.requests.log("auth", "INFO", "账户配置已更新", "account", account.Config.Label)
	return admin.account(accountID)
}

// startTransition 设置账户后台收尾阶段并在生命周期内异步执行 run，结束后清除阶段并推送状态
// 约束：调用方必须先以 cancelTransition 结束该账户进行中的收尾
func (admin *runtimeAdmin) startTransition(accountID string, stage aistudio.AccountTransition, run func(context.Context)) {
	admin.pool.SetTransition(accountID, stage, "")
	ctx, cancel := context.WithCancel(admin.lifecycle)
	transition := &accountTransition{cancel: cancel, done: make(chan struct{})}
	admin.transitionMu.Lock()
	if admin.transitions == nil {
		admin.transitions = make(map[string]*accountTransition)
	}
	admin.transitions[accountID] = transition
	admin.transitionMu.Unlock()
	go func() {
		defer close(transition.done)
		defer cancel()
		run(ctx)
		admin.pool.SetTransition(accountID, "", "")
		admin.transitionMu.Lock()
		if admin.transitions[accountID] == transition {
			delete(admin.transitions, accountID)
		}
		admin.transitionMu.Unlock()
		admin.publishRuntimeSnapshot(admin.lifecycle)
	}()
	admin.publishRuntimeSnapshot(admin.lifecycle)
}

// finishDisable 等账户在途请求结束后关闭 Worker 并刷新目录
func (admin *runtimeAdmin) finishDisable(ctx context.Context, account *aistudio.Account) {
	startedAt := time.Now()
	lease, err := admin.pool.AcquireAccount(ctx, account.ID)
	if err != nil {
		if ctx.Err() == nil {
			admin.requests.log("auth", "ERROR", "账户停用收尾失败", "account", account.ID, "error", err)
		}
		return
	}
	if err := errors.Join(admin.workers.Reset(account.ID), lease.Release()); err != nil {
		admin.requests.log("auth", "ERROR", "账户停用收尾失败", "account", account.ID, "error", err)
	} else {
		admin.requests.log("auth", "INFO", "账户停用完成", "account", account.ID, "duration", time.Since(startedAt))
	}
	admin.syncModelCache()
}

// finishEnable 为启用的账户分配代理池出口、刷新目录并同步账户模型目录
func (admin *runtimeAdmin) finishEnable(ctx context.Context, account *aistudio.Account) {
	if strings.TrimSpace(account.Config.Proxy) == "" && !admin.proxies.Available(account.PoolProxy("")) {
		account.SetPoolProxy(admin.proxies.Next())
	}
	if _, err := admin.proxies.Assign(); err != nil {
		admin.requests.log("auth", "ERROR", "账户启用收尾失败", "account", account.ID, "error", err)
	}
	admin.syncModelCache()
	admin.syncAccountModelCatalog(ctx, account)
}

// acquireAccount 结束账户进行中的后台收尾并取得账户独占
// 账户有在途请求或其他操作时，等待期间账户显示等待阶段，日志记下开始等待
func (admin *runtimeAdmin) acquireAccount(ctx context.Context, accountID string) (*aistudio.AccountLease, error) {
	admin.cancelTransition(accountID)
	if busy, _ := admin.pool.Activity(accountID); busy {
		admin.pool.SetTransition(accountID, aistudio.AccountSaving, aistudio.AccountStepWaiting)
		defer admin.pool.SetTransition(accountID, "", "")
		admin.requests.log("auth", "INFO", refreshStepMessages[aistudio.AccountStepWaiting], "account", accountID)
	}
	return admin.pool.AcquireAccount(ctx, accountID)
}

// cancelTransition 取消账户进行中的后台收尾并等待它结束
func (admin *runtimeAdmin) cancelTransition(accountID string) {
	admin.transitionMu.Lock()
	transition := admin.transitions[accountID]
	admin.transitionMu.Unlock()
	if transition != nil {
		transition.cancel()
		<-transition.done
	}
}

// DeleteAccount 删除账户与它的目录，无法载入的账户目录直接删除
func (admin *runtimeAdmin) DeleteAccount(ctx context.Context, accountID string) error {
	if failed, err := admin.store.DeleteFailure(accountID); failed {
		if err == nil {
			admin.requests.log("auth", "INFO", "无法载入的账户目录已删除", "account", accountID)
		}
		return err
	}
	admin.cancelTransition(accountID)
	account, err := admin.account(accountID)
	if err != nil {
		return err
	}
	defer admin.syncModelCache()
	err = admin.service.changeModels(func() error {
		_, removeErr := admin.pool.Remove(accountID, func(account *aistudio.Account) error {
			if workerErr := admin.workers.Reset(account.ID); workerErr != nil {
				return workerErr
			}
			if deleteErr := admin.store.Delete(account); deleteErr != nil {
				return deleteErr
			}
			clearPairingRenewalCache(account.Directory)
			return nil
		})
		return removeErr
	})
	if err == nil {
		admin.service.removeAccountModelRetry(accountID)
		err = admin.workers.Remove(accountID)
	}
	if err != nil {
		admin.requests.log("auth", "ERROR", "账户删除失败", "account", account.Label, "error", err)
		return accountOperationError(err)
	}
	admin.requests.log("auth", "INFO", "账户已删除", "account", account.Label)
	return nil
}

func (admin *runtimeAdmin) LoginAccount(ctx context.Context, accountID string, view *camoufoxnative.LiveView) (_ api.AdminAccount, err error) {
	account, err := admin.pool.Account(accountID)
	if err != nil {
		return api.AdminAccount{}, accountOperationError(err)
	}
	directory, cleanupLoginDir, err := camoufoxnative.CreateLoginTempDir()
	if err != nil {
		return api.AdminAccount{}, err
	}
	defer func() { _ = cleanupLoginDir() }()
	if err := camoufoxnative.PersistAccountFingerprint(account.Directory, directory); err != nil {
		return api.AdminAccount{}, err
	}
	startedAt := time.Now()
	label := account.Config.Label
	defer func() {
		if err != nil {
			admin.requests.logStage(label, "ERROR", api.LogStage{Name: "账户登录", State: "failed"}, "账户登录失败", "duration", time.Since(startedAt), "error", err)
		}
	}()
	admin.requests.logStage(label, "INFO", api.LogStage{Name: "账户登录", Step: 1, Steps: 3}, "等待隔离登录")
	api.ReportTaskStep(ctx, api.TaskStepLogin)
	request := admin.loginRequest(account, directory)
	request.View = view
	saveAccount := func(saveCtx context.Context, logged aistudio.IsolatedLoginResult) (*runtimeAdmin, *aistudio.Account, error) {
		if !strings.EqualFold(strings.TrimSpace(logged.Email), account.ID) {
			return nil, nil, invalidAccount(fmt.Errorf("登录邮箱与账户不一致: %s", logged.Email))
		}
		if logged.DriveError != "" {
			admin.requests.logStage(label, "WARN", api.LogStage{Name: "账户登录"}, "Drive 授权失败", "error", logged.DriveError)
		}
		admin.requests.logStage(label, "INFO", api.LogStage{Name: "账户登录", Step: 2, Steps: 3}, "保存认证状态")
		api.ReportTaskStep(ctx, api.TaskStepSaving)
		if _, authErr := aistudio.NewSigner().Authorization(logged.StorageState); authErr != nil {
			return nil, nil, fmt.Errorf("认证状态无法用于 AI Studio: %w", authErr)
		}
		target, done := admin.accountCommit()
		saved, saveErr := target.saveLogin(saveCtx, accountID, logged.StorageState, directory)
		done()
		if saveErr != nil {
			return nil, nil, saveErr
		}
		return target, saved, nil
	}
	request.OnLoggedIn = func(saveCtx context.Context, logged aistudio.IsolatedLoginResult) error {
		target, _, saveErr := saveAccount(saveCtx, logged)
		if saveErr != nil {
			return saveErr
		}
		target.publishRuntimeSnapshot(target.lifecycle)
		return nil
	}
	window := &windowCheck{}
	request.CheckVerification = func(checkCtx context.Context, updated aistudio.StorageState) (bool, error) {
		return window.check(func() (bool, error) {
			return admin.checkAccountVerification(checkCtx, api.LogStage{Name: "账户登录", Step: 3, Steps: 3}, label, accountID, updated)
		})
	}
	request.OnVerifyStep = func(step string) { window.step(ctx, step) }
	result, err := admin.login.Login(ctx, request)
	if err != nil {
		return api.AdminAccount{}, err
	}
	if result.CloseError != "" {
		admin.requests.logStage(label, "WARN", api.LogStage{Name: "账户登录"}, "关闭 Camoufox 失败", "error", result.CloseError)
	}
	var saved api.AdminAccount
	if result.Saved {
		if result.VerificationError != "" {
			admin.requests.logStage(label, "WARN", api.LogStage{Name: "账户登录"}, "账户验证核对失败", "error", result.VerificationError)
		} else if result.VerificationPending && ctx.Err() == nil {
			reportAccountVerifyStep(ctx, "verifying")
			_, _ = admin.checkAccountVerification(ctx, api.LogStage{Name: "账户登录", Step: 3, Steps: 3}, label, accountID, aistudio.StorageState{})
		}
		target, done := admin.accountCommit()
		saved, err = target.account(accountID)
		done()
	} else {
		var target *runtimeAdmin
		target, account, err = saveAccount(ctx, result)
		if err == nil {
			saved, err = target.verifiedAccount(account)
		}
	}
	if err != nil {
		return api.AdminAccount{}, err
	}
	admin.requests.logStage(label, "INFO", api.LogStage{Name: "账户登录", State: "completed"}, "账户登录完成", "duration", time.Since(startedAt))
	admin.emitAccountSaved(ctx, saved.ID)
	return saved, nil
}

// VerifyAccount 打开停在官网验证页的 Camoufox 窗口供用户完成验证，并在页面变化、定时或用户关闭窗口时再核对，验证通过后恢复就绪
func (admin *runtimeAdmin) VerifyAccount(ctx context.Context, accountID string, view *camoufoxnative.LiveView) (_ api.AdminAccount, err error) {
	account, err := admin.pool.Account(accountID)
	if err != nil {
		return api.AdminAccount{}, accountOperationError(err)
	}
	verifier, ok := admin.login.(aistudio.AccountVerifyDriver)
	if !ok {
		return api.AdminAccount{}, fmt.Errorf("当前登录驱动不支持打开验证窗口")
	}
	state, loadErr := aistudio.LoadStorageState(account.StoragePath)
	if loadErr != nil {
		state = account.StorageState
	}
	if len(state.Cookies) == 0 {
		return api.AdminAccount{}, fmt.Errorf("账户没有可用于验证的 Cookie")
	}
	directory, err := os.MkdirTemp("", "aistudio2api-account-verify-*")
	if err != nil {
		return api.AdminAccount{}, fmt.Errorf("创建隔离验证目录: %w", err)
	}
	defer os.RemoveAll(directory)
	if err := camoufoxnative.PersistAccountFingerprint(account.Directory, directory); err != nil {
		return api.AdminAccount{}, err
	}
	startedAt := time.Now()
	label := account.Config.Label
	defer func() {
		if err != nil {
			admin.requests.logStage(label, "ERROR", api.LogStage{Name: "账户验证", State: "failed"}, "账户验证失败", "duration", time.Since(startedAt), "error", err)
		}
	}()
	admin.requests.logStage(label, "INFO", api.LogStage{Name: "账户验证", Step: 1, Steps: 2}, "等待完成账户验证")
	api.ReportTaskStep(ctx, api.TaskStepVerify)
	window := &windowCheck{}
	pending, err := verifier.Verify(ctx, aistudio.AccountVerifyRequest{
		Directory:    directory,
		StorageState: state,
		AuthUser:     account.Config.AuthUser,
		Proxy:        account.EffectiveProxy(admin.currentGlobalProxy()),
		Locale:       account.Config.Locale,
		Timezone:     account.Config.Timezone,
		View:         view,
		CheckVerification: func(checkCtx context.Context, updated aistudio.StorageState) (bool, error) {
			return window.check(func() (bool, error) {
				return admin.checkAccountVerification(checkCtx, api.LogStage{Name: "账户验证", Step: 2, Steps: 2}, label, accountID, updated)
			})
		},
		OnVerifyStep: func(step string) { window.step(ctx, step) },
	})
	if err != nil {
		return api.AdminAccount{}, err
	}
	if pending && ctx.Err() == nil {
		reportAccountVerifyStep(ctx, "verifying")
		if needVerify, checkErr := admin.checkAccountVerification(ctx, api.LogStage{Name: "账户验证", Step: 2, Steps: 2}, label, accountID, aistudio.StorageState{}); checkErr == nil {
			pending = needVerify
		}
	}
	target, done := admin.accountCommit()
	current, err := target.account(accountID)
	done()
	if err != nil {
		return api.AdminAccount{}, err
	}
	message := "账户验证完成"
	if pending || current.VerificationRequired {
		message = "账户验证窗口已关闭，账户仍需要验证"
	}
	admin.requests.logStage(label, "INFO", api.LogStage{Name: "账户验证", State: "completed"}, message, "duration", time.Since(startedAt))
	target.emitAccountSaved(ctx, current.ID)
	return current, nil
}

func (admin *runtimeAdmin) emitAccountSaved(ctx context.Context, accountID string) {
	if shouldSkipSyncNotify(ctx) || admin.onAccountSaved == nil || accountID == "" {
		return
	}
	admin.onAccountSaved(accountID)
}

func reportAccountVerifyStep(ctx context.Context, step string) {
	switch step {
	case "verifying":
		api.ReportTaskStep(ctx, api.TaskStepVerifying)
	case "verify":
		api.ReportTaskStep(ctx, api.TaskStepVerify)
	}
}

// windowCheck 是验证窗口开着时的自动核对：一次核对超时后，同一窗口不再自动核对，直接返回那次的原因
// 约束：只在窗口的核对循环中顺序调用；关闭窗口后的核对由调用方直接发起
type windowCheck struct {
	timedOut error
}

// check 执行一次自动核对，已有核对超时时跳过
func (window *windowCheck) check(run func() (bool, error)) (bool, error) {
	if window.timedOut != nil {
		return true, window.timedOut
	}
	needVerify, err := run()
	var timeout *aistudio.AccountVerificationTimeoutError
	if errors.As(err, &timeout) {
		window.timedOut = err
	}
	return needVerify, err
}

// step 报告窗口的核对步骤，自动核对停止后不再进入核对步骤
func (window *windowCheck) step(ctx context.Context, step string) {
	if window.timedOut != nil && step == "verifying" {
		return
	}
	reportAccountVerifyStep(ctx, step)
}

// checkAccountVerification 执行一次账户验证状态核对，核对本身失败时写入 WARN 日志
func (admin *runtimeAdmin) checkAccountVerification(checkCtx context.Context, stage api.LogStage, label string, accountID string, updated aistudio.StorageState) (bool, error) {
	admin.requests.logStage(label, "INFO", stage, "核对账户验证状态")
	target, done := admin.accountCommit()
	defer done()
	needVerify, err := target.verifyAccountNow(checkCtx, accountID, updated)
	if err != nil && checkCtx.Err() == nil {
		admin.requests.logStage(label, "WARN", stage, "账户验证核对失败", "error", err)
		api.ReportTaskNote(checkCtx, err.Error())
	} else if err == nil {
		api.ReportTaskNote(checkCtx, "")
	}
	return needVerify, err
}

// defaultVerifyStaggerInterval 是同一出口上相邻两次导入后后台验证核对的最短间隔，单位为时间（默认 1.5 s）
const defaultVerifyStaggerInterval = 1500 * time.Millisecond

// reserveVerifySlot 为 egress 预约下一个后台验证核对时刻并返回需等待的时长
func (admin *runtimeAdmin) reserveVerifySlot(egress string) time.Duration {
	now := time.Now()
	admin.verifyMu.Lock()
	defer admin.verifyMu.Unlock()
	if admin.verifyNext == nil {
		admin.verifyNext = make(map[string]time.Time)
	}
	at := now
	if next := admin.verifyNext[egress]; next.After(at) {
		at = next
	}
	admin.verifyNext[egress] = at.Add(admin.verifyStagger)
	return at.Sub(now)
}

// verifiedAccount 在后台同步账户目录并核对一次验证状态，立即返回账户；同一出口的多次核对按 admin.verifyStagger 错开进行
func (admin *runtimeAdmin) verifiedAccount(account *aistudio.Account) (api.AdminAccount, error) {
	egress := strings.TrimSpace(account.Config.Proxy)
	if egress == "" {
		egress = account.PoolProxy(admin.effectiveProxy(""))
	}
	delay := admin.reserveVerifySlot(egress)
	admin.cancelTransition(account.ID)
	admin.startTransition(account.ID, aistudio.AccountSyncing, func(ctx context.Context) {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
		verifyCtx := aistudio.ContextWithRefreshSteps(ctx, func(step aistudio.AccountStep, _, _ int) {
			if step == aistudio.AccountStepWaiting {
				admin.requests.log("auth", "INFO", refreshStepMessages[step], "account", account.ID)
			}
			admin.pool.SetTransition(account.ID, aistudio.AccountSyncing, step)
			admin.publishRuntimeSnapshot(admin.lifecycle)
		})
		if err := admin.service.verifyAccount(verifyCtx, account.ID); err != nil {
			if ctx.Err() == nil {
				admin.requests.log(account.Config.Label, "WARN", "账户验证核对失败", "error", err)
			}
			return
		}
		if admin.pool.VerificationRequired(account.ID) {
			admin.requests.log(account.Config.Label, "WARN", "账户需要验证")
			return
		}
		admin.requests.log(account.Config.Label, "INFO", "账户核对完成")
	})
	return admin.account(account.ID)
}

// verifyAccountNow 在账户行显示核对步骤并执行一次目录同步与生成核对，返回账户是否仍需要验证
func (admin *runtimeAdmin) verifyAccountNow(ctx context.Context, accountID string, updated aistudio.StorageState) (bool, error) {
	admin.cancelTransition(accountID)
	if len(updated.Cookies) > 0 {
		if err := admin.syncVerifiedCookies(ctx, accountID, updated); err != nil {
			return admin.pool.VerificationRequired(accountID), err
		}
	}
	admin.pool.SetTransition(accountID, aistudio.AccountSyncing, aistudio.AccountStepCatalog)
	admin.publishRuntimeSnapshot(admin.lifecycle)
	verifyCtx := aistudio.ContextWithRefreshSteps(ctx, func(step aistudio.AccountStep, _, _ int) {
		if step == aistudio.AccountStepWaiting {
			admin.requests.log("auth", "INFO", refreshStepMessages[step], "account", accountID)
		}
		admin.pool.SetTransition(accountID, aistudio.AccountSyncing, step)
		admin.publishRuntimeSnapshot(admin.lifecycle)
	})
	err := admin.service.verifyAccount(verifyCtx, accountID)
	admin.pool.SetTransition(accountID, "", "")
	admin.publishRuntimeSnapshot(admin.lifecycle)
	return admin.pool.VerificationRequired(accountID), err
}

// syncVerifiedCookies 把验证浏览器导出的最新 Cookie 写回账户（保留原 AuthExtension），认证签名 Cookie 变化时重置 Worker
func (admin *runtimeAdmin) syncVerifiedCookies(ctx context.Context, accountID string, updated aistudio.StorageState) error {
	if len(updated.Cookies) == 0 {
		return nil
	}
	lease, err := admin.pool.AcquireAccount(ctx, accountID)
	if err != nil {
		return err
	}
	currentState, err := lease.ReloadStorageState()
	if err != nil {
		return errors.Join(err, lease.Release())
	}
	previous := currentState.Cookies
	if slices.Equal(previous, updated.Cookies) {
		return lease.Release()
	}
	changed := signingCookiesChanged(previous, updated.Cookies)
	err = lease.ReplaceCookies(updated.Cookies)
	releaseErr := lease.Release()
	if err = errors.Join(err, releaseErr); err != nil {
		return err
	}
	if changed {
		return admin.workers.Reset(accountID)
	}
	return nil
}

// signingCookiesChanged 判断两次 Cookie 集合中 Google 认证签名 Cookie 是否变化
func signingCookiesChanged(previous, next []aistudio.StateCookie) bool {
	names := []string{"SAPISID", "__Secure-1PAPISID", "__Secure-3PAPISID", "__Secure-1PSID", "__Secure-3PSID"}
	lookup := func(list []aistudio.StateCookie, name string) string {
		for _, cookie := range list {
			if cookie.Name == name && cookie.Domain == ".google.com" {
				return cookie.Value
			}
		}
		return ""
	}
	for _, name := range names {
		if lookup(previous, name) != lookup(next, name) {
			return true
		}
	}
	return false
}

// saveLogin 替换账户登录状态与指纹，关闭旧 Worker、归零 AuthUser 并清空模型资格与目录缓存
func (admin *runtimeAdmin) saveLogin(ctx context.Context, accountID string, state aistudio.StorageState, fingerprintDirectory string) (*aistudio.Account, error) {
	return admin.replaceLogin(ctx, accountID, 0, "", state, fingerprintDirectory, func(account *aistudio.Account) error {
		return errors.Join(
			admin.pool.MarkReady(account.ID),
			admin.pool.ResetModelAccess(account.ID),
			admin.pool.SetCatalog(account.ID, account.BenefitTier, nil),
		)
	})
}

// replaceAccountState 以新登录状态替换账户的认证状态，fingerprintDirectory 非空时一并替换 Camoufox 指纹
func replaceAccountState(lease *aistudio.AccountLease, state aistudio.StorageState, fingerprintDirectory string) error {
	account := lease.Account()
	if fingerprintDirectory != "" {
		if err := camoufoxnative.PersistAccountFingerprint(fingerprintDirectory, account.Directory); err != nil {
			return err
		}
	}
	return lease.SaveStorageState(state)
}

// setImportedAccountConfig 在重新导入时同步会话序号，并在原备注为空时填入 defaultNote
func setImportedAccountConfig(lease *aistudio.AccountLease, authUser int, defaultNote string, prepare func(*aistudio.Account, aistudio.AccountConfig) (*accountWorkerUpdate, error)) error {
	account := lease.Account()
	fillNote := strings.TrimSpace(account.Config.Note) == "" && strings.TrimSpace(defaultNote) != ""
	if account.Config.AuthUser == authUser && !fillNote {
		return nil
	}
	accountConfig := account.Config
	authUserChanged := accountConfig.AuthUser != authUser
	accountConfig.AuthUser = authUser
	if fillNote {
		accountConfig.Note = aistudio.TruncateAccountNote(defaultNote)
	}
	if !authUserChanged {
		return lease.SaveConfig(accountConfig)
	}
	workerUpdate, err := prepare(account, accountConfig)
	if err != nil {
		return err
	}
	if err := lease.SaveConfig(accountConfig); err != nil {
		workerUpdate.Discard()
		return err
	}
	workerUpdate.Commit()
	return nil
}

// refreshStepMessages 是立即刷新、目录同步与账户保存各步骤写入日志的说明
var refreshStepMessages = map[aistudio.AccountStep]string{
	aistudio.AccountStepWaiting:   "等待账户的在途请求结束",
	aistudio.AccountStepCatalog:   "读取权益与模型目录",
	aistudio.AccountStepVerifying: "发送一次生成请求核对验证状态",
}

// RefreshAccount 在服务生命周期中立即读取账户权益与模型目录，管理页断开不中止
// 每进入一步把步骤写入账户的后台阶段与日志，结束时日志写明账户是否解除服务受限
func (admin *runtimeAdmin) RefreshAccount(_ context.Context, accountID string) (api.AdminAccountRefresh, error) {
	startedAt := time.Now()
	stage := func(level string, stage api.LogStage, message string, attrs ...any) {
		stage.Name = "账户刷新"
		admin.requests.logStage(accountID, level, stage, message, attrs...)
	}
	before, _ := admin.account(accountID)
	ctx := aistudio.ContextWithRefreshSteps(admin.service.lifecycle, func(step aistudio.AccountStep, index, total int) {
		admin.pool.SetRefreshStep(accountID, step, index, total)
		stage("INFO", api.LogStage{Step: index, Steps: total}, refreshStepMessages[step])
	})
	refresh, err := admin.service.refreshAccountState(ctx, accountID, true)
	admin.pool.SetRefreshStep(accountID, "", 0, 0)
	if err != nil {
		stage("ERROR", api.LogStage{State: "failed"}, "账户刷新失败", "duration", time.Since(startedAt), "error", err)
		return api.AdminAccountRefresh{}, accountOperationError(err)
	}
	account, err := admin.account(accountID)
	if err != nil {
		return api.AdminAccountRefresh{}, err
	}
	message := "账户刷新完成"
	switch {
	case account.State == string(aistudio.AccountRestricted):
		message = "账户刷新完成，账户仍为服务受限"
	case before.State == string(aistudio.AccountRestricted) && account.Enabled:
		message = "账户刷新完成，已解除服务受限"
	}
	stage("INFO", api.LogStage{State: "completed"}, message, "duration", time.Since(startedAt))
	return api.AdminAccountRefresh{
		Account: account, PreviousTier: refresh.PreviousTier.String(), Tier: refresh.Tier.String(),
		PreviousModels: refresh.PreviousModels, Models: refresh.Models,
	}, nil
}
