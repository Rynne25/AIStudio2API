package aistudio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

func NewAccountPool(accounts []*Account, perAccountConcurrency int) *AccountPool {
	p := &AccountPool{
		accounts: append([]*Account(nil), accounts...), byID: make(map[string]*Account, len(accounts)),
		resources: make(map[string]string), perAccountConcurrency: perAccountConcurrency, changed: make(chan struct{}),
		routingStrategy: "round-robin",
		lastUsed:        make(map[string]map[channelUseKey]time.Time),
	}
	for _, account := range p.accounts {
		if account.runtime.Cooldowns == nil {
			account.runtime.Cooldowns = make(map[string]CooldownState)
		}
		if account.runtime.Resources == nil {
			account.runtime.Resources = make(map[string]ResourceBinding)
		}
		if account.runtime.ModelAccess == nil {
			account.runtime.ModelAccess = make(map[string]ModelAccess)
		}
		p.byID[account.ID] = account
		for resourceID := range account.runtime.Resources {
			p.resources[resourceID] = account.ID
		}
	}
	return p
}

// Account 返回稳定 ID 对应的账户
func (p *AccountPool) Account(accountID string) (*Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	return account, nil
}

// EffectiveProxy 在池锁内返回账户固定代理、代理池绑定或全局代理
func (p *AccountPool) EffectiveProxy(accountID string, globalProxy string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return "", fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	return account.EffectiveProxy(globalProxy), nil
}

// isCurrentAccount 判断 account 是否仍为池中该 ID 当前有效的账户实例
func (p *AccountPool) isCurrentAccount(account *Account) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[account.ID] == account
}

// Add 将新账户加入当前调度池
func (p *AccountPool) Add(account *Account) (resultErr error) {
	if account.ConfigPath != "" {
		if !account.persistenceLocked.Load() {
			leaseLock, err := acquireAccountFileLease(account.StoragePath)
			if errors.Is(err, ErrAccountLeased) {
				return fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
			}
			if err != nil {
				return err
			}
			defer func() {
				if leaseLock != nil {
					resultErr = errors.Join(resultErr, leaseLock.Unlock())
				}
			}()
			account.runtimeMu.Lock()
			defer account.runtimeMu.Unlock()
			runtimeLock, err := lockRuntimeState(context.Background(), account)
			if err != nil {
				return err
			}
			defer func() {
				if runtimeLock != nil {
					resultErr = errors.Join(resultErr, runtimeLock.Unlock())
				}
			}()
		}
		if err := validatePersistentAccountFiles(account); err != nil {
			return err
		}
		runtimeState, err := readRuntime(account.RuntimePath)
		if err != nil {
			return err
		}
		account.runtime = runtimeState
		account.BenefitTier = runtimeState.BenefitTier
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.byID[account.ID]; exists {
		return fmt.Errorf("账户已存在: %s", account.ID)
	}
	if account.runtime.Cooldowns == nil {
		account.runtime.Cooldowns = make(map[string]CooldownState)
	}
	if account.runtime.Resources == nil {
		account.runtime.Resources = make(map[string]ResourceBinding)
	}
	if account.runtime.ModelAccess == nil {
		account.runtime.ModelAccess = make(map[string]ModelAccess)
	}
	for resourceID := range account.runtime.Resources {
		if owner, exists := p.resources[resourceID]; exists {
			return fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
	}
	p.accounts = append(p.accounts, account)
	p.byID[account.ID] = account
	for resourceID := range account.runtime.Resources {
		p.resources[resourceID] = account.ID
	}
	p.notifyLocked()
	return nil
}

// Remove 在账户空闲时删除持久目录并移出调度池
func (p *AccountPool) Remove(accountID string, deleteDirectory func(*Account) error) (*Account, error) {
	p.mu.Lock()
	accountID = strings.TrimSpace(accountID)
	account := p.byID[accountID]
	if account == nil {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	if account.exclusive || account.exclusiveWaiters > 0 || account.active > 0 {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountLeased, accountID)
	}
	account.exclusive = true
	p.notifyLocked()
	p.mu.Unlock()
	leaseLock, err := acquireAccountFileLease(account.StoragePath)
	if err != nil {
		p.mu.Lock()
		account.exclusive = false
		p.notifyLocked()
		p.mu.Unlock()
		if errors.Is(err, ErrAccountLeased) {
			return nil, fmt.Errorf("%w: %s", ErrAccountLeased, accountID)
		}
		return nil, err
	}
	account.runtimeMu.Lock()
	runtimeLock, err := lockRuntimeState(context.Background(), account)
	if err != nil {
		account.runtimeMu.Unlock()
		if leaseLock != nil {
			_ = leaseLock.Unlock()
		}
		p.mu.Lock()
		account.exclusive = false
		p.notifyLocked()
		p.mu.Unlock()
		return nil, err
	}
	account.persistenceLocked.Store(true)
	deleteErr := deleteDirectory(account)
	account.persistenceLocked.Store(false)
	var releaseErr error
	if runtimeLock != nil {
		releaseErr = runtimeLock.Unlock()
	}
	account.runtimeMu.Unlock()
	if leaseLock != nil {
		releaseErr = errors.Join(releaseErr, leaseLock.Unlock())
	}
	if deleteErr != nil {
		p.mu.Lock()
		account.exclusive = false
		p.notifyLocked()
		p.mu.Unlock()
		return nil, errors.Join(deleteErr, releaseErr)
	}
	p.mu.Lock()
	for resourceID, owner := range p.resources {
		if owner == accountID {
			delete(p.resources, resourceID)
		}
	}
	delete(p.byID, accountID)
	delete(p.driveFull, accountID)
	for index, candidate := range p.accounts {
		if candidate.ID == accountID {
			p.accounts = append(p.accounts[:index], p.accounts[index+1:]...)
			break
		}
	}
	p.notifyLocked()
	p.mu.Unlock()
	return account, releaseErr
}

// BeginExclusiveAccount 立即登记指定账户的独占等待者以阻挡后续新普通租约，返回完成独占获取的函数
// 调用方必须调用返回函数（或在不再等待时传已取消的 ctx 调用）以释放等待计数
func (p *AccountPool) BeginExclusiveAccount(accountID string) (func(context.Context) (*AccountLease, error), error) {
	accountID = strings.TrimSpace(accountID)
	p.mu.Lock()
	waitingAccount := p.byID[accountID]
	if waitingAccount == nil {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	waitingAccount.exclusiveWaiters++
	p.notifyLocked()
	p.mu.Unlock()
	var releaseOnce sync.Once
	releaseWaiter := func() {
		releaseOnce.Do(func() {
			p.mu.Lock()
			waitingAccount.exclusiveWaiters--
			p.notifyLocked()
			p.mu.Unlock()
		})
	}
	return func(ctx context.Context) (*AccountLease, error) {
		defer releaseWaiter()
		return p.waitExclusiveAccount(ctx, accountID)
	}, nil
}

// AcquireAccount 为管理操作获取指定账户的独占租约，等待在途请求与认证刷新结束，不受调度状态与冷却限制
func (p *AccountPool) AcquireAccount(ctx context.Context, accountID string) (*AccountLease, error) {
	wait, err := p.BeginExclusiveAccount(accountID)
	if err != nil {
		return nil, err
	}
	return wait(ctx)
}

// waitExclusiveAccount 在已登记 exclusiveWaiters 的前提下等待在途请求与认证刷新结束并获取账户独占租约
func (p *AccountPool) waitExclusiveAccount(ctx context.Context, accountID string) (*AccountLease, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		account := p.byID[accountID]
		if account == nil {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
		}
		if !account.exclusive && account.authRefreshers == 0 && account.active == 0 {
			checkedAt := time.Now().UTC()
			leaseLock, err := acquireAccountFileLease(account.StoragePath)
			if err == nil {
				account.exclusive = true
				account.leaseLock = leaseLock
				p.mu.Unlock()
				lease := &AccountLease{
					pool: p, account: account, exclusive: true, authGeneration: account.authGeneration,
					modelAccessGeneration: account.modelAccessGeneration, checkedAt: checkedAt,
				}
				if err := p.refreshAccountRuntime(ctx, account); err != nil {
					releaseErr := lease.Release()
					if errors.Is(err, ErrAccountNotFound) {
						p.markStaleAccountUnavailable(account)
					}
					return nil, errors.Join(err, releaseErr)
				}
				p.mu.Lock()
				lease.modelAccessGeneration = account.modelAccessGeneration
				p.mu.Unlock()
				return lease, nil
			}
			if !errors.Is(err, ErrAccountLeased) {
				p.mu.Unlock()
				return nil, err
			}
		}
		changed := p.changed
		p.mu.Unlock()

		timer := time.NewTimer(externalLeasePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// AcquireFor 按模型、方法、账户或资源粘性获取账户并发槽位，无空闲槽位或冷却中时阻塞等待至可用或 ctx 取消
func (p *AccountPool) AcquireFor(ctx context.Context, selection AccountSelection) (*AccountLease, error) {
	selection = p.ScopedSelection(ctx, selection)
	if selection.ResourceID != "" {
		if err := p.refreshSelectionResource(ctx, selection); err != nil {
			return nil, err
		}
	}
	refreshedCandidates := false
	for {
		p.mu.Lock()
		if err := p.validateSelectionLocked(selection); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		lease, earliest, waitable, err := p.tryAcquireLocked(selection, time.Now())
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if lease != nil {
			p.mu.Unlock()
			eligible, refreshErr := p.refreshAndValidateLease(ctx, lease, selection)
			if refreshErr != nil {
				releaseErr := lease.Release()
				if errors.Is(refreshErr, ErrAccountNotFound) {
					p.markStaleAccountUnavailable(lease.account)
					if selection.AccountID == "" && selection.ResourceID == "" {
						if releaseErr != nil {
							return nil, releaseErr
						}
						continue
					}
				}
				return nil, errors.Join(refreshErr, releaseErr)
			}
			if eligible {
				return lease, nil
			}
			if err := lease.Release(); err != nil {
				return nil, err
			}
			continue
		}
		if !refreshedCandidates && (!waitable || !earliest.IsZero()) {
			p.mu.Unlock()
			if err := p.refreshSelectionRuntimes(ctx, selection); err != nil {
				return nil, err
			}
			refreshedCandidates = true
			continue
		}
		if !waitable {
			err := p.noEligibleErrorLocked(selection)
			p.mu.Unlock()
			return nil, err
		}
		changed := p.changed
		p.mu.Unlock()

		if earliest.IsZero() {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-changed:
			}
			continue
		}
		delay := time.Until(earliest)
		if delay <= 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// resourceOwners 返回持有已绑定资源的账户
func (p *AccountPool) resourceOwners() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var owners []string
	for _, owner := range p.resources {
		if !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
	}
	return owners
}

// TryAcquireFor 非阻塞尝试获取账户并发槽位，返回的 bool 表示当前是否存在可等待的合格候选账户
func (p *AccountPool) TryAcquireFor(ctx context.Context, selection AccountSelection) (*AccountLease, bool, error) {
	selection = p.ScopedSelection(ctx, selection)
	if selection.ResourceID != "" {
		if err := p.refreshSelectionResource(ctx, selection); err != nil {
			return nil, false, err
		}
	}
	refreshedCandidates := false
	for {
		p.mu.Lock()
		if err := p.validateSelectionLocked(selection); err != nil {
			p.mu.Unlock()
			return nil, false, err
		}
		lease, earliest, waitable, err := p.tryAcquireLocked(selection, time.Now())
		p.mu.Unlock()
		if err != nil {
			return nil, waitable, err
		}
		if lease == nil && !refreshedCandidates && (!waitable || !earliest.IsZero()) {
			if err := p.refreshSelectionRuntimes(ctx, selection); err != nil {
				return nil, false, err
			}
			refreshedCandidates = true
			continue
		}
		if lease == nil {
			return lease, waitable, err
		}
		eligible, refreshErr := p.refreshAndValidateLease(ctx, lease, selection)
		if refreshErr != nil {
			releaseErr := lease.Release()
			if errors.Is(refreshErr, ErrAccountNotFound) {
				p.markStaleAccountUnavailable(lease.account)
				if selection.AccountID == "" && selection.ResourceID == "" {
					if releaseErr != nil {
						return nil, false, releaseErr
					}
					continue
				}
			}
			return nil, false, errors.Join(refreshErr, releaseErr)
		}
		if eligible {
			return lease, waitable, nil
		}
		if err := lease.Release(); err != nil {
			return nil, false, err
		}
	}
}

func (p *AccountPool) refreshAndValidateLease(
	ctx context.Context,
	lease *AccountLease,
	selection AccountSelection,
) (bool, error) {
	if lease.refreshRuntime {
		if err := p.refreshAccountRuntime(ctx, lease.account); err != nil {
			return false, err
		}
		lease.refreshRuntime = false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := lease.account
	if p.byID[account.ID] != account {
		return false, ErrNoEligibleAccount
	}
	lease.modelAccessGeneration = account.modelAccessGeneration
	if resourceID := strings.TrimSpace(selection.ResourceID); resourceID != "" {
		if owner, exists := p.resources[resourceID]; !exists || owner != account.ID {
			return false, ErrResourceNotFound
		}
	}
	if len(selection.Models) > 0 {
		var matched AccountSelection
		found := false
		for _, opt := range selectionOptions(selection) {
			if opt.ModelID == lease.modelID {
				matched = opt
				found = true
				break
			}
		}
		if !found || !p.modelAllowedForAccountLocked(account, matched) || !p.channelSupportsLocked(account, lease.Channel(), matched) {
			return false, nil
		}
		// 模型组下文件绑定只固定账户，不跳过该账户内的成员冷却判断
		if !selection.anyState {
			if _, active := selectionCooldown(account, lease.CooldownScope(selectionAccessScope(matched)), matched, time.Now()); active {
				return false, nil
			}
		}
		return true, nil
	}
	if selection.ModelID != "" && !p.channelSupportsLocked(account, lease.Channel(), selection) {
		return false, nil
	}
	if selection.ResourceID == "" && !selection.anyState {
		if _, active := selectionCooldown(account, lease.CooldownScope(selectionAccessScope(selection)), selection, time.Now()); active {
			return false, nil
		}
	}
	return true, nil
}

// NoEligibleError 返回列出候选账户不可调度原因的无账户错误
func (p *AccountPool) NoEligibleError(selection AccountSelection) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.noEligibleErrorLocked(selection)
}

func (p *AccountPool) noEligibleErrorLocked(selection AccountSelection) error {
	if len(p.accounts) == 0 {
		return errNoAccounts
	}
	var scope []string
	var bound bool
	if len(selection.Models) == 0 {
		selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
		scope, bound = p.modelScopeLocked(selection.ModelID)
		if err := p.scopedModelAccessErrorLocked(selection, scope, bound); err != nil {
			return err
		}
	}
	var reasons []string
	var states []AccountState
	for _, account := range p.accounts {
		if account.Config.Enabled && account.State == AccountReady || bound && !slices.Contains(scope, account.ID) {
			continue
		}
		if (len(selection.Models) > 0 || selection.ModelID != "") && !p.accountSupportsAnyChannelLocked(account, selection) {
			continue
		}
		reasons = append(reasons, accountStateReason(account))
		state := account.State
		if !account.Config.Enabled {
			state = AccountDisabled
		}
		states = append(states, state)
	}
	if len(reasons) == 0 && bound {
		return fmt.Errorf("%w：模型 %s 绑定的账户都无法调用", ErrNoEligibleAccount, selection.ModelID)
	}
	if len(reasons) == 0 {
		return ErrNoEligibleAccount
	}
	return &AccountsNotReadyError{Reasons: reasons, States: states}
}

// scopedModelAccessErrorLocked 返回请求限定的账户（按请求指定、key 绑定或模型绑定）只因权益不足而无法调用模型时写明账户与所需权益的错误
func (p *AccountPool) scopedModelAccessErrorLocked(selection AccountSelection, scope []string, bound bool) error {
	pinned := strings.TrimSpace(selection.AccountID)
	if selection.ModelID == "" || pinned == "" && selection.AllowedAccountIDs == nil && !bound {
		return nil
	}
	anyTier := selection
	anyTier.anyTier = true
	var accounts []string
	var modes []int64
	for _, account := range p.accounts {
		if !account.Config.Enabled || pinned != "" && account.ID != pinned || bound && !slices.Contains(scope, account.ID) ||
			selection.AllowedAccountIDs != nil && !slices.Contains(selection.AllowedAccountIDs, account.ID) {
			continue
		}
		if p.accountSupportsAnyChannelLocked(account, selection) {
			return nil
		}
		if !p.accountSupportsAnyChannelLocked(account, anyTier) {
			continue
		}
		accounts = append(accounts, account.ID)
		for _, model := range account.Models {
			if modelMatchesID(model, selection.ModelID) {
				modes = unionInt64(modes, model.AccessModes)
			}
		}
	}
	if len(accounts) == 0 {
		return nil
	}
	return &ModelAccessError{Model: selection.ModelID, AccessModes: modes, Accounts: accounts}
}

func (p *AccountPool) markStaleAccountUnavailable(account *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] == account {
		account.State = AccountUnavailable
		account.stateMessage = ErrAccountNotFound.Error()
		for resourceID, owner := range p.resources {
			if owner == account.ID {
				delete(p.resources, resourceID)
			}
		}
		clear(account.runtime.Resources)
		p.notifyLocked()
	}
}

func (p *AccountPool) validateSelectionLocked(selection AccountSelection) error {
	if len(selection.Models) > 0 {
		var firstErr error
		for _, opt := range selectionOptions(selection) {
			if opt.AccountID == "" && opt.ResourceID == "" {
				if scope, bound := p.modelScopeLocked(opt.ModelID); bound {
					opt.AllowedAccountIDs = narrowedAccounts(opt.AllowedAccountIDs, scope)
				}
			}
			err := p.validateSelectionLocked(opt)
			if err == nil {
				return nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if modelID == "" {
		return nil
	}
	if !p.hasModelCatalogLocked() {
		return ErrNoEligibleAccount
	}
	if !p.hasModelLocked(modelID) {
		return fmt.Errorf("%w: %s", ErrModelNotFound, modelID)
	}
	if selection.Method != "" && !p.hasModelMethodLocked(modelID, selection.Method) {
		return &modelMethodError{Model: modelID, Method: selection.Method}
	}
	if selection.Capability != "" && !p.hasModelCapabilityLocked(modelID, selection.Capability) {
		return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrModelNotFound, modelID, selection.Capability)
	}
	if limited, ok := p.modelChannels[modelID]; ok && limited != ChannelPlayground && selection.Method == "generateContent" &&
		(strings.TrimSpace(selection.ResourceID) != "" || selection.PlaygroundOnly) {
		return fmt.Errorf("%w: 模型 %s 限定使用 %s 通道，此请求含文件引用或只有 Playground 支持的参数，只能经 Playground 发送", ErrInvalidArgument, modelID, limited)
	}
	return p.modelAccessErrorLocked(selection)
}

// modelAccessErrorLocked 返回只因启用账户权益不足而无法调用模型时的错误
func (p *AccountPool) modelAccessErrorLocked(selection AccountSelection) error {
	if p.enabledAccountSupportsLocked(selection) {
		return nil
	}
	selection.anyTier = true
	if !p.enabledAccountSupportsLocked(selection) {
		return nil
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	var modes []int64
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) {
				modes = unionInt64(modes, model.AccessModes)
			}
		}
	}
	return &ModelAccessError{Model: modelID, AccessModes: modes}
}

func (p *AccountPool) enabledAccountSupportsLocked(selection AccountSelection) bool {
	for _, account := range p.accounts {
		if account.Config.Enabled && p.accountSupportsAnyChannelLocked(account, selection) {
			return true
		}
	}
	return false
}

// AcquireResource 获取创建资源的固定账户
func (p *AccountPool) AcquireResource(ctx context.Context, resourceID string) (*AccountLease, error) {
	return p.AcquireFor(ctx, AccountSelection{ResourceID: resourceID})
}

// Account 返回当前租约持有的账户
