package aistudio

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"slices"
	"strings"
	"time"
	"unsafe"
)

func (p *AccountPool) BindResourceKind(resourceID string, accountID string, kind string) error {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return fmt.Errorf("资源 ID 不能为空")
	}
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[resourceID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
		if _, exists := runtimeState.Resources[resourceID]; exists {
			return false, nil, nil
		}
		runtimeState.Resources[resourceID] = ResourceBinding{Kind: strings.TrimSpace(kind), CreatedAt: time.Now().UTC()}
		return true, nil, nil
	})
	return err
}

func (p *AccountPool) bindVideoOperation(
	ctx context.Context,
	resourceID string,
	accountID string,
	metadata VideoResourceMetadata,
) (ResourceBinding, error) {
	resourceID = strings.TrimSpace(resourceID)
	metadata.Model = strings.TrimSpace(metadata.Model)
	metadata.Seconds = strings.TrimSpace(metadata.Seconds)
	metadata.Size = strings.TrimSpace(metadata.Size)
	if resourceID == "" || metadata.Model == "" || metadata.Seconds == "" || metadata.Size == "" {
		return ResourceBinding{}, fmt.Errorf("视频任务元数据不完整")
	}
	var bound ResourceBinding
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[resourceID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
		if existing, exists := runtimeState.Resources[resourceID]; exists {
			if existing.Kind != "video-operation" || existing.Video == nil {
				return false, nil, fmt.Errorf("资源 %s 不是视频任务", resourceID)
			}
			bound = existing
			return false, nil, nil
		}
		bound = ResourceBinding{
			Kind: "video-operation", CreatedAt: time.Now().UTC(), Video: &metadata,
		}
		runtimeState.Resources[resourceID] = bound
		return true, nil, nil
	})
	if err != nil {
		return ResourceBinding{}, err
	}
	return bound, nil
}

func (p *AccountPool) bindVideoResult(ctx context.Context, operationID string, fileID string, accountID string) error {
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[fileID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", fileID, owner)
		}
		operation, exists := runtimeState.Resources[operationID]
		if !exists || operation.Kind != "video-operation" || operation.Video == nil {
			return false, nil, fmt.Errorf("%w: %s", ErrResourceNotFound, operationID)
		}
		metadata := *operation.Video
		metadata.File = fileID
		metadata.CompletedAt = time.Now().Unix()
		operation.Video = &metadata
		runtimeState.Resources[operationID] = operation
		if _, exists := runtimeState.Resources[fileID]; !exists {
			runtimeState.Resources[fileID] = ResourceBinding{Kind: "video-file", CreatedAt: time.Now().UTC()}
		}
		return true, nil, nil
	})
	return err
}

func (p *AccountPool) replaceResource(previousResourceID string, resourceID string, accountID string, kind string) error {
	previousResourceID = strings.TrimSpace(previousResourceID)
	resourceID = strings.TrimSpace(resourceID)
	kind = strings.TrimSpace(kind)
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		for _, candidate := range []string{previousResourceID, resourceID} {
			if candidate == "" {
				continue
			}
			if owner, exists := p.resources[candidate]; exists && owner != accountID {
				return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", candidate, owner)
			}
		}
		changed := false
		if previousResourceID != "" && previousResourceID != resourceID {
			if _, exists := runtimeState.Resources[previousResourceID]; exists {
				delete(runtimeState.Resources, previousResourceID)
				changed = true
			}
		}
		binding, exists := runtimeState.Resources[resourceID]
		if !exists {
			runtimeState.Resources[resourceID] = ResourceBinding{Kind: kind, CreatedAt: time.Now().UTC()}
			return true, nil, nil
		}
		if binding.Kind == "" && kind != "" {
			binding.Kind = kind
			runtimeState.Resources[resourceID] = binding
			changed = true
		}
		return changed, nil, nil
	})
	return err
}

func (p *AccountPool) unbindResourceContext(ctx context.Context, resourceID string) error {
	p.mu.Lock()
	accountID, exists := p.resources[resourceID]
	p.mu.Unlock()
	if !exists {
		if err := p.refreshResource(ctx, resourceID); err != nil {
			return err
		}
		p.mu.Lock()
		accountID, exists = p.resources[resourceID]
		p.mu.Unlock()
	}
	if !exists {
		return ErrResourceNotFound
	}
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if _, exists := runtimeState.Resources[resourceID]; !exists {
			return false, nil, ErrResourceNotFound
		}
		delete(runtimeState.Resources, resourceID)
		return true, nil, nil
	})
	return err
}

// unbindResourcesContext 在单次运行状态事务中批量解除同一账户下的多个资源绑定
func (p *AccountPool) unbindResourcesContext(ctx context.Context, accountID string, resourceIDs []string) error {
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := false
		for _, resourceID := range resourceIDs {
			if _, exists := runtimeState.Resources[resourceID]; exists {
				delete(runtimeState.Resources, resourceID)
				changed = true
			}
		}
		return changed, nil, nil
	})
	return err
}

// MarkAuthRequired 将账户标记为需要重新登录
func (p *AccountPool) MarkAuthRequired(accountID string, reason string) error {
	return p.setAccountState(accountID, AccountAuthRequired, reason)
}

// verificationDenial 是上游要求验证账户时的服务受限原因，官网页面与目录读取照常成功，只有生成请求返回它
var verificationDenial = (&camoufoxnative.AccessDenial{Err: camoufoxnative.ErrAccountVerification, URL: camoufoxnative.AccountVerificationURL}).Error()

func verificationRestriction(reason string) bool {
	return reason == verificationDenial
}

// VerificationRequired 判断账户是否因上游要求验证而受限
func (p *AccountPool) VerificationRequired(accountID string) bool {
	return p.verificationRestricted(accountID)
}

func (p *AccountPool) verificationRestricted(accountID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	return account != nil && verificationRestriction(account.runtime.Restricted)
}

// clearRestriction 解除账户的服务受限并删除 runtime-state.json 中的记录
func (p *AccountPool) clearRestriction(accountID string) error {
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if runtimeState.Restricted == "" {
			return false, nil, nil
		}
		runtimeState.Restricted = ""
		return true, func(account *Account) {
			if account.State == AccountRestricted {
				account.State, account.stateMessage = AccountReady, ""
			}
		}, nil
	})
	return err
}

// ClearAccountState 清除账户服务受限、全局冷却与需重登标记并清理 runtime-state.json 对应记录
// 各模型冷却保留，已启用账户恢复为 AccountReady
func (p *AccountPool) ClearAccountState(accountID string) error {
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		_, cooling := runtimeState.Cooldowns[globalCooldownKey]
		changed := runtimeState.Restricted != "" || cooling
		runtimeState.Restricted = ""
		delete(runtimeState.Cooldowns, globalCooldownKey)
		return changed, func(account *Account) {
			if account.Config.Enabled {
				account.State, account.stateMessage = AccountReady, ""
				account.authCheckedAt = time.Now().UTC()
			}
		}, nil
	})
	return err
}

// MarkRestricted 将账户标为服务受限并持久化到 runtime-state.json，之后不再为该账户载入页面
// 普通受限在目录同步成功后恢复，上游要求验证的受限仅在刷新核对生成通过后恢复
func (p *AccountPool) MarkRestricted(accountID string, denial *camoufoxnative.AccessDenial) error {
	reason := denial.Error()
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := runtimeState.Restricted != reason
		runtimeState.Restricted = reason
		return changed, func(account *Account) {
			if account.Config.Enabled {
				account.State = AccountRestricted
			}
			account.stateMessage = reason
		}, nil
	})
	return err
}

// RestrictionDenial 返回错误中 Google 拒绝该账户本身使用 AI Studio 的原因，出口地区不受支持与其他错误返回 nil
func RestrictionDenial(err error) *camoufoxnative.AccessDenial {
	var denial *camoufoxnative.AccessDenial
	if !errors.As(err, &denial) || errors.Is(denial, camoufoxnative.ErrRegionNotSupported) {
		return nil
	}
	return denial
}

// recordCatalogFailure 记录账户最近一次权益或目录读取失败的原因
func (p *AccountPool) recordCatalogFailure(accountID string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[accountID]; account != nil {
		account.catalogErr = err
		p.notifyLocked()
	}
}

// MarkReady 将账户恢复为可调度状态
func (p *AccountPool) MarkReady(accountID string) error {
	return p.setAccountState(accountID, AccountReady, "")
}

// Status 返回账户池的脱敏状态
func (p *AccountPool) Status() []AccountStatus {
	return p.status("", false)
}

// AdminStatus 返回账户池的脱敏状态，每个账户带有按选号的同一判定可以调用的模型，供管理端显示
func (p *AccountPool) AdminStatus() []AccountStatus {
	return p.status("", true)
}

// AdminAccountStatus 返回单个账户的脱敏状态，带有按选号的同一判定可以调用的模型，供管理端单账户接口使用
func (p *AccountPool) AdminAccountStatus(accountID string) (AccountStatus, bool) {
	statuses := p.status(accountID, true)
	if len(statuses) == 0 {
		return AccountStatus{}, false
	}
	return statuses[0], true
}

// sortedModelIDsLocked 返回账户模型与已迁移模型的只读共享有序 ID 切片，底层切片未变时复用缓存；调用方不得修改返回切片
func (account *Account) sortedModelIDsLocked() ([]string, []string) {
	ptr := unsafe.SliceData(account.Models)
	n := len(account.Models)
	if account.cachedModelIDs == nil || account.cachedModelsPtr != ptr || account.cachedModelsLen != n {
		models := make([]string, 0, n)
		var migrated []string
		for i := range account.Models {
			m := &account.Models[i]
			models = append(models, m.ID)
			if m.Capabilities["interaction_model"] && m.Capabilities["interaction_task"] {
				migrated = append(migrated, m.ID)
			}
		}
		slices.Sort(models)
		slices.Sort(migrated)
		account.cachedModelsPtr = ptr
		account.cachedModelsLen = n
		account.cachedModelIDs = models
		account.cachedMigrated = migrated
	}
	return account.cachedModelIDs, account.cachedMigrated
}

// deviceBoundLocked 返回账户是否处于设备绑定会话，认证代数与凭据切片未变时复用缓存；调用方须持有 pool.mu
func (account *Account) deviceBoundLocked() bool {
	cookiesPtr := unsafe.SliceData(account.StorageState.Cookies)
	cookiesLen := len(account.StorageState.Cookies)
	ext := account.StorageState.extra[authExtensionKey]
	extPtr := unsafe.SliceData(ext)
	extLen := len(ext)
	if !account.cachedDeviceBoundValid ||
		account.cachedAuthGen != account.authGeneration ||
		account.cachedCookiesPtr != cookiesPtr ||
		account.cachedCookiesLen != cookiesLen ||
		account.cachedAuthExtPtr != extPtr ||
		account.cachedAuthExtLen != extLen {
		account.cachedDeviceBound = account.StorageState.DeviceBoundSession()
		account.cachedAuthGen = account.authGeneration
		account.cachedCookiesPtr = cookiesPtr
		account.cachedCookiesLen = cookiesLen
		account.cachedAuthExtPtr = extPtr
		account.cachedAuthExtLen = extLen
		account.cachedDeviceBoundValid = true
	}
	return account.cachedDeviceBound
}

// status 返回账户池的脱敏状态，filterID 非空时只返回该账户，withCallable 为 true 时填写目标账户的 CallableModels
func (p *AccountPool) status(filterID string, withCallable bool) []AccountStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	targets := p.accounts
	if filterID != "" {
		account := p.byID[filterID]
		if account == nil {
			return nil
		}
		targets = []*Account{account}
	}
	now := time.Now()
	var callable map[string][]string
	if withCallable {
		callable = p.callableModelsLocked(targets)
	}
	statuses := make([]AccountStatus, 0, len(targets))
	for _, account := range targets {
		state := account.State
		_, active := accountCooldown(account, "", now)
		if !account.Config.Enabled {
			state = AccountDisabled
		} else if state == AccountReady && (account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0) {
			state = AccountBusy
		} else if state == AccountReady && active {
			state = AccountCooldown
		}
		models, migrated := account.sortedModelIDsLocked()
		tier := account.BenefitTier.String()
		message := account.stateMessage
		if account.runtime.CatalogFingerprint == "" {
			tier = "Unknown"
		}
		catalogError := ""
		switch {
		case account.catalogErr == nil:
		case account.runtime.CatalogFingerprint != "" && !errors.Is(account.catalogErr, camoufoxnative.ErrRegionNotSupported):
			catalogError = account.catalogErr.Error()
		case message == "":
			message = account.catalogErr.Error()
		}
		progress := account.transition
		if progress.operation == "" {
			progress = account.refresh
		}
		status := AccountStatus{
			ID:          account.ID,
			Label:       account.Config.Label,
			Note:        account.Config.Note,
			State:       state,
			Enabled:     account.Config.Enabled,
			Proxy:       account.Config.Proxy,
			Egress:      account.EffectiveProxy(""),
			Locale:      account.Config.Locale,
			Timezone:    account.Config.Timezone,
			Models:      models,
			BenefitTier: tier,
			Cooldowns:   cloneCooldowns(account.runtime.Cooldowns),
			Message:     message,
			Directory:   account.Directory,

			Transition:           progress.operation,
			TransitionStep:       progress.step,
			TransitionIndex:      progress.index,
			TransitionTotal:      progress.total,
			TransitionSince:      progress.since,
			CatalogError:         catalogError,
			ActiveRequests:       account.active,
			CatalogSyncedAt:      account.catalogSyncedAt,
			HiddenDiscovered:     account.hiddenDiscovered,
			HiddenModels:         len(account.hiddenModels),
			VerificationRequired: state == AccountRestricted && verificationRestriction(account.runtime.Restricted),
			DeviceBoundSession:   account.deviceBoundLocked(),
			LoginExpiring:        account.loginExpiringAt == account.authGeneration+1,
			MigratedModels:       migrated,
			CallableModels:       callable[account.ID],
		}
		if !account.AddedAt.IsZero() {
			status.AddedAt = timePointer(account.AddedAt)
		}
		if !account.LastUsed.IsZero() {
			status.LastUsed = timePointer(account.LastUsed)
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// PeekCandidates 按内存中的账户状态分类已收窄账户范围的选择的候选账户，不区分有无 Worker、不读取磁盘，选择无效时没有候选
