package aistudio

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/gofrs/flock"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func (l *AccountLease) Account() *Account {
	return l.account
}

// GoogleSearch 返回本次租约选中的请求是否启用了 Google 搜索
func (l *AccountLease) GoogleSearch() bool {
	return l != nil && l.googleSearch
}

// ModelID 返回本次租约选中的模型 ID，未指定模型或租约为空时返回空
func (l *AccountLease) ModelID() string {
	if l == nil {
		return ""
	}
	return l.modelID
}

// BenefitTier 返回账户当前的权益档位
func (l *AccountLease) BenefitTier() BenefitTier {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.account.BenefitTier
}

// ModelAccessGeneration 返回租约开始时的模型资格目录版本号
func (l *AccountLease) ModelAccessGeneration() uint64 {
	return l.modelAccessGeneration
}

// CheckedAt 返回当前账户请求取得租约的时间
func (l *AccountLease) CheckedAt() time.Time {
	return l.checkedAt
}

// MarkAuthenticationValid 保存当前租约确认的认证成功状态
func (l *AccountLease) MarkAuthenticationValid() error {
	return l.markAuthenticationStateAt(false, "", l.CheckedAt())
}

// ConfirmAuthenticationFailure 在官网页面确认账户会话失效时保存 cause 对应的认证失败状态，会话有效时账户状态不变
func (l *AccountLease) ConfirmAuthenticationFailure(ctx context.Context, cause error) error {
	return l.confirmAuthenticationFailureAt(ctx, cause, l.CheckedAt())
}

// markAuthenticationValidAt 保存长连接中指定轮次的认证成功状态
func (l *AccountLease) markAuthenticationValidAt(checkedAt time.Time) error {
	return l.markAuthenticationStateAt(false, "", checkedAt)
}

// confirmAuthenticationFailureAt 在账户会话失效时保存长连接中指定轮次的认证失败状态，会话检查被转到 Google 受限页时把账户标为服务受限
func (l *AccountLease) confirmAuthenticationFailureAt(ctx context.Context, cause error, checkedAt time.Time) error {
	l.pool.mu.Lock()
	check := l.pool.sessionCheck
	l.pool.mu.Unlock()
	if check != nil && !errors.Is(cause, camoufoxnative.ErrAuthenticationRequired) {
		l.sessionOnce.Do(func() {
			_, l.sessionErr, _ = l.pool.sessions.Do(l.account.ID, func() (any, error) {
				err := check(ctx, l.account)
				if err != nil && !errors.Is(err, camoufoxnative.ErrAuthenticationRequired) {
					slog.Warn("账户会话检查失败", "account", l.account.ID, "error", err)
				}
				return nil, err
			})
		})
		if denial := RestrictionDenial(l.sessionErr); denial != nil {
			return l.pool.MarkRestricted(l.account.ID, denial)
		}
		if !errors.Is(l.sessionErr, camoufoxnative.ErrAuthenticationRequired) {
			return nil
		}
	}
	return l.markAuthenticationStateAt(true, cause.Error(), checkedAt)
}

// CoolingDown 返回租约账户当前是否处于全局或指定模型的冷却
func (l *AccountLease) CoolingDown(modelID string) bool {
	scope := l.CooldownScope(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"))
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	account := l.pool.byID[l.account.ID]
	if account == nil {
		return false
	}
	_, active := selectionCooldown(account, scope, AccountSelection{IgnoreQuotaCooldown: l.ignoreQuotaCooldown, RequestSize: l.requestSize, GoogleSearch: l.googleSearch}, time.Now())
	return active
}

// AccountCooldownUntil 返回账户当前全局或指定模型冷却的结束时刻，未冷却时返回零值
func (p *AccountPool) AccountCooldownUntil(accountID string, modelID string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return time.Time{}
	}
	state, active := accountCooldown(account, strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), time.Now())
	if !active {
		return time.Time{}
	}
	return state.Until
}

// markAuthenticationStateAt 写回指定顺序时间的账户认证状态
func (l *AccountLease) markAuthenticationStateAt(required bool, reason string, checkedAt time.Time) error {
	l.operation.Lock()
	authGeneration := l.authGeneration
	l.operation.Unlock()
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.pool.byID[l.account.ID] != l.account || authGeneration != l.account.authGeneration ||
		checkedAt.Before(l.account.authCheckedAt) {
		return nil
	}
	l.account.authCheckedAt = checkedAt
	if !l.account.Config.Enabled {
		l.account.State = AccountDisabled
	} else if required {
		l.account.State = AccountAuthRequired
	} else if l.account.State == AccountAuthRequired {
		l.account.State = AccountReady
	}
	if required {
		l.account.stateMessage = strings.TrimSpace(reason)
	} else if l.account.State == AccountReady {
		l.account.stateMessage = ""
	}
	l.pool.notifyLocked()
	return nil
}

// ModelAccessGeneration 返回账户当前模型资格目录版本号
func (p *AccountPool) ModelAccessGeneration(accountID string) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return 0
	}
	return account.modelAccessGeneration
}

// SaveStorageState 在租约内原子写回认证状态
func (l *AccountLease) SaveStorageState(state StorageState) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.commitStorageState(state)
}

// commitStorageState 原子写回认证状态并递增认证版本号，调用方持有 operation 与账户的 storageMu
func (l *AccountLease) commitStorageState(state StorageState) error {
	if err := WriteStorageState(l.account.StoragePath, state); err != nil {
		return err
	}
	info, _ := os.Stat(l.account.StoragePath)
	l.pool.mu.Lock()
	l.account.StorageState = state
	l.account.storageStatInfo = info
	l.account.authGeneration++
	l.authGeneration = l.account.authGeneration
	l.account.authCheckedAt = time.Time{}
	l.pool.mu.Unlock()
	return nil
}

// AuthGeneration 返回账户当前的认证版本号
func (l *AccountLease) AuthGeneration() uint64 {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.account.authGeneration
}

// StorageState 返回池内缓存的账户认证状态副本
func (l *AccountLease) StorageState() StorageState {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.account.StorageState
}

// CachedStorageState 在磁盘 storage-state.json 未变化时返回内存缓存，磁盘变化或尚未缓存时从磁盘重新加载，不等后台的 Cookie 写回
func (l *AccountLease) CachedStorageState() (StorageState, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return StorageState{}, fmt.Errorf("账户租约已释放")
	}
	return l.pool.cachedStorageState(l.account)
}

// WaitForAuthRefresh 等待其他正常请求释放，或等到 generation 之后已经提交的新认证；等待 Worker 启动占位的租约不算正常请求
func (l *AccountLease) WaitForAuthRefresh(ctx context.Context, generation uint64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.pool.mu.Lock()
		ready := l.exclusive || generation != l.account.authGeneration || l.account.active <= l.account.authRefreshers+l.account.openingWaiters
		changed := l.pool.changed
		l.pool.mu.Unlock()
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// BeginOpeningWait 把租约标记为等待 Worker 启动占位，返回的函数在等待结束后撤销标记
func (l *AccountLease) BeginOpeningWait() func() {
	l.pool.mu.Lock()
	l.account.openingWaiters++
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
	return func() {
		l.pool.mu.Lock()
		l.account.openingWaiters--
		l.pool.notifyLocked()
		l.pool.mu.Unlock()
	}
}

// RefreshStorageState 为 generation 下失效的认证提交一次新认证，generation 之后已有提交时直接复用；prepareCommit 在写入新认证前执行
func (l *AccountLease) RefreshStorageState(
	generation uint64,
	update func(*StorageState) error,
	prepareCommit func() error,
) error {
	return l.atGeneration(generation, func() error {
		state, err := LoadStorageState(l.account.StoragePath)
		if err != nil {
			return err
		}
		if err := update(&state); err != nil {
			return err
		}
		if err := prepareCommit(); err != nil {
			return err
		}
		return l.commitStorageState(state)
	})
}

// atGeneration 在认证版本号仍为 generation 时独占执行 apply，已有更新的版本时直接沿用
func (l *AccountLease) atGeneration(generation uint64, apply func() error) error {
	l.pool.WaitCookieSaves(l.account.ID)
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	l.pool.mu.Lock()
	currentGeneration := l.account.authGeneration
	l.pool.mu.Unlock()
	if generation != currentGeneration {
		l.authGeneration = currentGeneration
		return nil
	}
	return apply()
}

// RecoverRuntime 在 generation 未变时执行 recover 并递增认证版本号，使同时等待恢复的同账户请求结束等待并复用恢复后的运行时
func (l *AccountLease) RecoverRuntime(generation uint64, recover func() error) error {
	return l.atGeneration(generation, func() error {
		if err := recover(); err != nil {
			return err
		}
		l.pool.mu.Lock()
		defer l.pool.mu.Unlock()
		l.account.authGeneration++
		l.authGeneration = l.account.authGeneration
		l.account.authCheckedAt = time.Time{}
		l.pool.notifyLocked()
		return nil
	})
}

// BeginAuthRefresh 进入账户认证刷新阶段并阻止分配新的普通槽位，返回退出函数
// 租约已释放或账户处于管理独占时返回 false；依据见 docs/protocol.md「2. SAPISID、Chrome DBSC、Cookie 与账户状态」
func (l *AccountLease) BeginAuthRefresh() (func(), bool) {
	l.operation.Lock()
	defer l.operation.Unlock()
	l.pool.mu.Lock()
	if l.released {
		l.pool.mu.Unlock()
		return nil, false
	}
	if l.exclusive {
		l.pool.mu.Unlock()
		return func() {}, true
	}
	if l.account.exclusive {
		l.pool.mu.Unlock()
		return nil, false
	}
	l.account.authRefreshers++
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
	return func() {
		l.pool.mu.Lock()
		l.account.authRefreshers--
		l.pool.notifyLocked()
		l.pool.mu.Unlock()
	}, true
}

// SaveConfig 在租约内原子写回账户固定配置
func (l *AccountLease) SaveConfig(value AccountConfig) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	if value.AddedAt.IsZero() {
		value.AddedAt = l.account.Config.AddedAt
	}
	if err := writeAccountConfig(l.account.ConfigPath, value); err != nil {
		return err
	}
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	l.pool.applyConfigLocked(l.account, value)
	return nil
}

func (p *AccountPool) applyConfigLocked(account *Account, value AccountConfig) {
	account.Config = value
	if !value.AddedAt.IsZero() {
		account.AddedAt = value.AddedAt
	}
	p.applyEnabledLocked(account)
}

// applyEnabledLocked 按启用状态调整账户状态
func (p *AccountPool) applyEnabledLocked(account *Account) {
	if !account.Config.Enabled {
		account.State = AccountDisabled
		account.stateMessage = ""
	} else if account.State == AccountDisabled {
		account.State = initialAccountState(account.Config, account.StorageState, account.runtime)
		account.stateMessage = account.runtime.Restricted
	}
	p.notifyLocked()
}

// updateAccountConfig 在账户存储锁内按 mutate 改写账户配置并写回磁盘，成功后在池锁内调用 applyLocked 更新内存中的配置
func (p *AccountPool) updateAccountConfig(accountID string, mutate func(*AccountConfig) error, applyLocked func(*Account)) (*Account, error) {
	accountID = strings.TrimSpace(accountID)
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	p.mu.Lock()
	value := account.Config
	p.mu.Unlock()
	if err := mutate(&value); err != nil {
		return nil, err
	}
	if err := writeAccountConfig(account.ConfigPath, value); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	applyLocked(account)
	return account, nil
}

// SetNote 写回账户备注并立即生效，不等待账户上的在途请求
func (p *AccountPool) SetNote(accountID string, note string) (*Account, error) {
	note = strings.TrimSpace(note)
	return p.updateAccountConfig(accountID, func(cfg *AccountConfig) error {
		cfg.Note = note
		return cfg.Validate()
	}, func(account *Account) {
		account.Config.Note = note
	})
}

// SetEnabled 写回账户启用状态并立即生效，不等待账户上的在途请求
func (p *AccountPool) SetEnabled(accountID string, enabled bool) (*Account, error) {
	return p.updateAccountConfig(accountID, func(cfg *AccountConfig) error {
		cfg.Enabled = enabled
		return nil
	}, func(account *Account) {
		account.Config.Enabled = enabled
		p.applyEnabledLocked(account)
	})
}

// SetTransition 记录停用收尾、目录同步或账户保存进行到的步骤，operation 为空表示结束
func (p *AccountPool) SetTransition(accountID string, operation AccountTransition, step AccountStep) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[strings.TrimSpace(accountID)]; account != nil {
		p.setProgressLocked(&account.transition, accountProgress{operation: operation, step: step})
	}
}

// SetRefreshStep 记录立即刷新进入第 index 步 step，共 total 步，step 为空表示刷新结束
func (p *AccountPool) SetRefreshStep(accountID string, step AccountStep, index, total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[strings.TrimSpace(accountID)]; account != nil {
		next := accountProgress{step: step, index: index, total: total}
		if step != "" {
			next.operation = AccountRefreshing
		}
		p.setProgressLocked(&account.refresh, next)
	}
}

// setProgressLocked 在操作或步骤变化时记下新进度与进入时刻并通知账户池的订阅者
func (p *AccountPool) setProgressLocked(current *accountProgress, next accountProgress) {
	if current.operation == next.operation && current.step == next.step {
		return
	}
	next.since = time.Now()
	*current = next
	p.notifyLocked()
}

// ReloadStorageState 重新读取账户的认证状态

func acquireAccountFileLease(storagePath string) (*flock.Flock, error) {
	if storagePath == "" {
		return nil, nil
	}
	accountDirectory := filepath.Dir(storagePath)
	leaseDirectory := filepath.Join(filepath.Dir(accountDirectory), ".leases")
	if err := os.MkdirAll(leaseDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("创建账户租约目录: %w", err)
	}
	leaseLock := flock.New(filepath.Join(leaseDirectory, filepath.Base(accountDirectory)+".lock"))
	locked, err := leaseLock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("锁定账户租约: %w", err)
	}
	if !locked {
		return nil, ErrAccountLeased
	}
	return leaseLock, nil
}

func acquireAccountPublishLease(account *Account, validate bool) (*AccountPublishLease, error) {
	requestLock, err := acquireAccountFileLease(account.StoragePath)
	if errors.Is(err, ErrAccountLeased) {
		return nil, fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
	}
	if err != nil {
		return nil, err
	}
	account.runtimeMu.Lock()
	runtimeLock, err := lockRuntimeState(context.Background(), account)
	if err != nil {
		account.runtimeMu.Unlock()
		if requestLock != nil {
			_ = requestLock.Unlock()
		}
		return nil, err
	}
	if validate {
		if err := validatePersistentAccountFiles(account); err != nil {
			if runtimeLock != nil {
				_ = runtimeLock.Unlock()
			}
			account.runtimeMu.Unlock()
			if requestLock != nil {
				_ = requestLock.Unlock()
			}
			return nil, err
		}
	}
	account.persistenceLocked.Store(true)
	return &AccountPublishLease{account: account, requestLock: requestLock, runtimeLock: runtimeLock}, nil
}

// Release 结束新账户运行时发布窗口
func (lease *AccountPublishLease) Release() error {
	lease.once.Do(func() {
		lease.account.persistenceLocked.Store(false)
		if lease.runtimeLock != nil {
			lease.err = lease.runtimeLock.Unlock()
		}
		lease.account.runtimeMu.Unlock()
		if lease.requestLock != nil {
			lease.err = errors.Join(lease.err, lease.requestLock.Unlock())
		}
	})
	return lease.err
}

// AcquireAccountRuntimeLease 为账户获取跨进程非阻塞 WAA runtime 文件锁，已被占用时返回 ErrAccountLeased
func AcquireAccountRuntimeLease(accountID string) (*AccountRuntimeLease, error) {
	accountID, err := normalizeAccountEmail(accountID)
	if err != nil {
		return nil, err
	}
	cacheRoot, err := userCacheRoot()
	if err != nil {
		return nil, fmt.Errorf("读取用户缓存目录: %w", err)
	}
	directory := filepath.Join(cacheRoot, "AIStudio2API", "runtime-leases")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("创建 WAA runtime 租约目录: %w", err)
	}
	lock := flock.New(filepath.Join(directory, accountID+".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("锁定账户 WAA runtime: %w", err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s 已由另一个 AIStudio2API runtime 使用", ErrAccountLeased, accountID)
	}
	return &AccountRuntimeLease{lock: lock}, nil
}

// userCacheRoot 返回当前用户的缓存目录，目录环境变量缺失时按系统账户主目录推导同一位置
func userCacheRoot() (string, error) {
	if directory, err := os.UserCacheDir(); err == nil {
		return directory, nil
	}
	current, err := user.Current()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(current.HomeDir) {
		return "", fmt.Errorf("当前用户主目录无效: %q", current.HomeDir)
	}
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(current.HomeDir, "AppData", "Local"), nil
	case "darwin", "ios":
		return filepath.Join(current.HomeDir, "Library", "Caches"), nil
	default:
		return filepath.Join(current.HomeDir, ".cache"), nil
	}
}

// Release 释放账户 WAA runtime 锁
func (lease *AccountRuntimeLease) Release() error {
	lease.once.Do(func() {
		lease.err = lease.lock.Unlock()
	})
	return lease.err
}
