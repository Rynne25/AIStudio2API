package aistudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gofrs/flock"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/mail"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

func readAccountConfig(filePath string) (AccountConfig, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return AccountConfig{}, fmt.Errorf("读取 %s: %w", accountConfigName, err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var value AccountConfig
	if err := decoder.Decode(&value); err != nil {
		return AccountConfig{}, fmt.Errorf("解析 %s: %w", accountConfigName, err)
	}
	if err := ensureJSONEnd(decoder); err != nil {
		return AccountConfig{}, fmt.Errorf("解析 %s: %w", accountConfigName, err)
	}
	value.Timezone = NormalizeTimezone(value.Timezone)
	if err := value.Validate(); err != nil {
		return AccountConfig{}, err
	}
	if strings.EqualFold(value.Timezone, "local") || !validIANATimezone(value.Timezone) {
		slog.Warn("配置项取值无效，按默认值启动", "account", value.Label, "key", "timezone", "value", value.Timezone, "default", "UTC")
		value.Timezone = "UTC"
	}
	return value, nil
}

func validIANATimezone(zone string) bool {
	_, err := time.LoadLocation(zone)
	return err == nil
}

// NormalizeTimezone 去掉时区名两端的空白与其中的 Unicode 格式字符，如零宽空格、BOM 与方向标记
func NormalizeTimezone(value string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, value))
}

func writeAccountConfig(filePath string, value AccountConfig) error {
	if err := value.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 %s: %w", accountConfigName, err)
	}
	return atomicWriteFile(filePath, append(data, '\n'), 0o600)
}

func readRuntime(filePath string) (accountRuntimeState, error) {
	data, err := readRuntimeData(filePath)
	if err != nil {
		return accountRuntimeState{}, err
	}
	return decodeRuntime(data)
}

// readRuntimeData 读取 runtime-state.json 的内容，文件不存在时返回 nil
func readRuntimeData(filePath string) ([]byte, error) {
	data, err := os.ReadFile(filePath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", runtimeStateName, err)
	}
	return data, nil
}

// decodeRuntime 解析 runtime-state.json 的内容，nil 为空运行态
func decodeRuntime(data []byte) (accountRuntimeState, error) {
	value := accountRuntimeState{
		Cooldowns:   make(map[string]CooldownState),
		Resources:   make(map[string]ResourceBinding),
		ModelAccess: make(map[string]ModelAccess),
	}
	if data == nil {
		return value, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return accountRuntimeState{}, fmt.Errorf("解析 %s: %w", runtimeStateName, err)
	}
	if err := ensureJSONEnd(decoder); err != nil {
		return accountRuntimeState{}, fmt.Errorf("解析 %s: %w", runtimeStateName, err)
	}
	return value, nil
}

// writeRuntime 原子写入 runtime-state.json 并返回写入的内容，路径为空时不写
func writeRuntime(filePath string, value accountRuntimeState) ([]byte, error) {
	if filePath == "" {
		return nil, nil
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("编码 %s: %w", runtimeStateName, err)
	}
	data = append(data, '\n')
	return data, atomicWriteFile(filePath, data, 0o600)
}

type runtimeStateMutation func(*Account, *accountRuntimeState) (bool, func(*Account), error)

func (p *AccountPool) updateRuntime(accountID string, mutate runtimeStateMutation) (changed bool, resultErr error) {
	return p.updateRuntimeContext(context.Background(), accountID, mutate)
}

// updateRuntimeContext 按 runtimeMu -> runtime.lock -> mu 顺序执行运行态读改写事务
// 仅在 mutate 报告变化或合并了内存 verifiedAt 时落盘，并同步回池内缓存与资源索引
func (p *AccountPool) updateRuntimeContext(
	ctx context.Context,
	accountID string,
	mutate runtimeStateMutation,
) (changed bool, resultErr error) {
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	p.mu.Unlock()
	if account == nil {
		return false, fmt.Errorf("账户不存在: %s", accountID)
	}

	account.runtimeMu.Lock()
	defer account.runtimeMu.Unlock()
	p.mu.Lock()
	currentAccount := p.byID[account.ID]
	p.mu.Unlock()
	if currentAccount != account {
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	runtimeLock, err := lockRuntimeState(ctx, account)
	if err != nil {
		return false, err
	}
	defer func() {
		if runtimeLock != nil {
			resultErr = errors.Join(resultErr, runtimeLock.Unlock())
		}
	}()
	if err := validatePersistentAccountFiles(account); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(account)
		}
		return false, err
	}

	current := cloneRuntime(account.runtime)
	var data []byte
	if account.RuntimePath == "" {
		current.BenefitTier = account.BenefitTier
	} else {
		if data, err = readRuntimeData(account.RuntimePath); err != nil {
			return false, err
		}
		if current, err = decodeRuntime(data); err != nil {
			return false, err
		}
	}
	p.mu.Lock()
	if p.byID[account.ID] != account {
		p.mu.Unlock()
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	verified := account.applyVerified(&current)
	applied := maps.Clone(account.verifiedAt)
	refreshed, err := p.syncAccountRuntimeLocked(account, current)
	if err != nil {
		p.mu.Unlock()
		return false, err
	}
	working := cloneRuntime(current)
	changed, apply, err := mutate(account, &working)
	p.mu.Unlock()
	if err != nil {
		return false, err
	}
	if changed || verified {
		if data, err = writeRuntime(account.RuntimePath, working); err != nil {
			return false, err
		}
		p.mu.Lock()
		for key, checkedAt := range applied {
			if !account.verifiedAt[key].After(checkedAt) {
				delete(account.verifiedAt, key)
			}
		}
		p.mu.Unlock()
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	synced, err := p.syncAccountRuntimeLocked(account, working)
	if err != nil {
		return false, err
	}
	account.runtimeData = data
	if apply != nil {
		apply(account)
	}
	if changed || refreshed || synced || apply != nil {
		p.notifyLocked()
	}
	return changed, nil
}

func (p *AccountPool) syncAccountRuntimeLocked(account *Account, runtimeState accountRuntimeState) (bool, error) {
	for resourceID := range runtimeState.Resources {
		if owner, exists := p.resources[resourceID]; exists && owner != account.ID {
			return false, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
	}
	changed := account.BenefitTier != runtimeState.BenefitTier || !reflect.DeepEqual(account.runtime, runtimeState)
	if !changed {
		for resourceID := range runtimeState.Resources {
			if p.resources[resourceID] != account.ID {
				changed = true
				break
			}
		}
	}
	if !changed {
		for resourceID, owner := range p.resources {
			if owner == account.ID {
				if _, exists := runtimeState.Resources[resourceID]; !exists {
					changed = true
					break
				}
			}
		}
	}
	if !changed {
		return false, nil
	}
	for resourceID, owner := range p.resources {
		if owner == account.ID {
			delete(p.resources, resourceID)
		}
	}
	catalogChanged := account.runtime.BenefitTier != runtimeState.BenefitTier ||
		account.runtime.CatalogFingerprint != runtimeState.CatalogFingerprint
	if account.runtime.Restricted != runtimeState.Restricted && account.Config.Enabled {
		if runtimeState.Restricted != "" {
			account.State, account.stateMessage = AccountRestricted, runtimeState.Restricted
		} else if account.State == AccountRestricted {
			account.State, account.stateMessage = AccountReady, ""
		}
	}
	account.runtime = cloneRuntime(runtimeState)
	account.BenefitTier = runtimeState.BenefitTier
	for resourceID := range runtimeState.Resources {
		p.resources[resourceID] = account.ID
	}
	if catalogChanged {
		account.modelAccessGeneration++
	}
	return true, nil
}

func lockRuntimeState(ctx context.Context, account *Account) (*flock.Flock, error) {
	if account.RuntimePath == "" {
		return nil, nil
	}
	leaseDirectory := filepath.Join(filepath.Dir(account.Directory), ".leases")
	if err := os.MkdirAll(leaseDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("创建账户状态锁目录: %w", err)
	}
	lock := flock.New(filepath.Join(leaseDirectory, filepath.Base(account.Directory)+".runtime.lock"))
	_, err := lock.TryLockContext(ctx, runtimeLockPoll)
	if err != nil {
		return nil, fmt.Errorf("锁定账户运行状态: %w", err)
	}
	return lock, nil
}

func validatePersistentAccountFiles(account *Account) error {
	if account.ConfigPath == "" {
		return nil
	}
	for _, filePath := range []string{account.ConfigPath, account.StoragePath} {
		info, err := os.Stat(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
			}
			return fmt.Errorf("读取账户持久文件: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
		}
	}
	return nil
}

func (p *AccountPool) refreshAccountRuntime(ctx context.Context, account *Account) (resultErr error) {
	account.runtimeMu.Lock()
	defer account.runtimeMu.Unlock()
	p.mu.Lock()
	currentAccount := p.byID[account.ID]
	p.mu.Unlock()
	if currentAccount != account {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
	}
	runtimeLock, err := lockRuntimeState(ctx, account)
	if err != nil {
		return err
	}
	defer func() {
		if runtimeLock != nil {
			resultErr = errors.Join(resultErr, runtimeLock.Unlock())
		}
	}()
	if err := validatePersistentAccountFiles(account); err != nil {
		return err
	}
	var current accountRuntimeState
	var data []byte
	if account.RuntimePath == "" {
		current = cloneRuntime(account.runtime)
		current.BenefitTier = account.BenefitTier
	} else {
		if data, err = readRuntimeData(account.RuntimePath); err != nil {
			return err
		}
		if account.runtimeData != nil && bytes.Equal(data, account.runtimeData) {
			return nil
		}
		if current, err = decodeRuntime(data); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
	}
	changed, err := p.syncAccountRuntimeLocked(account, current)
	if err == nil {
		account.runtimeData = data
	}
	if changed {
		p.notifyLocked()
	}
	return err
}

// GroupedErrors 按原因文字归并错误：原因相同的只保留一条并记下因它失败的账户，按原因首次出现的顺序排列
type GroupedErrors []groupedError

type groupedError struct {
	accountIDs []string
	err        error
}

// Add 记录 accountID 因 err 失败，accountID 为空时只记录原因
func (groups *GroupedErrors) Add(accountID string, err error) {
	index := slices.IndexFunc(*groups, func(group groupedError) bool { return group.err.Error() == err.Error() })
	if index < 0 {
		*groups = append(*groups, groupedError{err: err})
		index = len(*groups) - 1
	}
	if accountID != "" {
		(*groups)[index].accountIDs = append((*groups)[index].accountIDs, accountID)
	}
}

// AccountError 以“账户 <ID>: <原因>”写明失败的账户，供 GroupedErrors.Join 使用
func AccountError(accountIDs string, err error) error {
	return fmt.Errorf("账户 %s: %w", accountIDs, err)
}

// Join 合并为一个错误，每种原因一条，记有账户的原因由 wrap 写明因它失败的全部账户
func (groups GroupedErrors) Join(wrap func(accountIDs string, err error) error) error {
	errs := make([]error, 0, len(groups))
	for _, group := range groups {
		if len(group.accountIDs) == 0 {
			errs = append(errs, group.err)
			continue
		}
		errs = append(errs, wrap(strings.Join(group.accountIDs, ", "), group.err))
	}
	return errors.Join(errs...)
}

type accountRuntimeRefreshResult struct {
	account *Account
	err     error
}

func (p *AccountPool) refreshAccountRuntimes(ctx context.Context, accounts []*Account) []accountRuntimeRefreshResult {
	results := make([]accountRuntimeRefreshResult, len(accounts))
	var refreshes sync.WaitGroup
	for index, account := range accounts {
		refreshes.Add(1)
		go func(index int, account *Account) {
			defer refreshes.Done()
			results[index] = accountRuntimeRefreshResult{account: account, err: p.refreshAccountRuntime(ctx, account)}
		}(index, account)
	}
	refreshes.Wait()
	return results
}

func (p *AccountPool) refreshResource(ctx context.Context, resourceID string) error {
	return p.refreshScopedResource(ctx, resourceID, false, nil)
}

func (p *AccountPool) refreshSelectionResource(ctx context.Context, selection AccountSelection) error {
	if selection.keyAllowed == nil {
		return p.refreshResource(ctx, selection.ResourceID)
	}
	return p.refreshScopedResource(ctx, selection.ResourceID, true, accountSet(selection.keyAllowed))
}

func (p *AccountPool) refreshScopedResource(ctx context.Context, resourceID string, bound bool, allowed map[string]struct{}) error {
	resourceID = strings.TrimSpace(resourceID)
	p.mu.Lock()
	ownerID, exists := p.resources[resourceID]
	owner := p.byID[ownerID]
	p.mu.Unlock()
	if exists {
		if bound && !accountAllowed(allowed, ownerID) {
			return fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
		}
		if owner != nil {
			if err := p.refreshAccountRuntime(ctx, owner); err != nil {
				if errors.Is(err, ErrAccountNotFound) {
					p.markStaleAccountUnavailable(owner)
					return fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
				}
				return err
			}
			return nil
		}
	}
	refreshErr := p.refreshRuntimes(ctx, bound, allowed)
	p.mu.Lock()
	ownerID, found := p.resources[resourceID]
	p.mu.Unlock()
	if found && (!bound || accountAllowed(allowed, ownerID)) {
		return nil
	}
	return refreshErr
}

func (p *AccountPool) refreshSelectionRuntimes(ctx context.Context, selection AccountSelection) error {
	allowed := make(map[string]struct{}, len(selection.AllowedAccountIDs))
	for _, accountID := range selection.AllowedAccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			allowed[accountID] = struct{}{}
		}
	}
	requestedAccountID := strings.TrimSpace(selection.AccountID)
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	p.mu.Lock()
	accounts := make([]*Account, 0, len(p.accounts))
	for _, account := range p.accounts {
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if requestedAccountID != "" && account.ID != requestedAccountID {
			continue
		}
		if selection.AllowedAccountIDs != nil {
			if _, exists := allowed[account.ID]; !exists {
				continue
			}
		}
		if modelID != "" {
			supported := false
			for _, model := range account.Models {
				if modelMatchesID(model, modelID) &&
					(strings.TrimSpace(selection.Method) == "" || hasMethod(model, selection.Method)) {
					supported = true
					break
				}
			}
			if !supported {
				continue
			}
		}
		accounts = append(accounts, account)
	}
	p.mu.Unlock()
	var failures []error
	for _, result := range p.refreshAccountRuntimes(ctx, accounts) {
		if result.err == nil {
			continue
		}
		if errors.Is(result.err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(result.account)
			continue
		}
		failures = append(failures, result.err)
	}
	return errors.Join(failures...)
}

func cloneRuntime(value accountRuntimeState) accountRuntimeState {
	result := accountRuntimeState{
		Cooldowns:          make(map[string]CooldownState, len(value.Cooldowns)),
		Resources:          make(map[string]ResourceBinding, len(value.Resources)),
		ModelAccess:        make(map[string]ModelAccess, len(value.ModelAccess)),
		BenefitTier:        value.BenefitTier,
		CatalogFingerprint: value.CatalogFingerprint,
		Proxy:              value.Proxy,
		Restricted:         value.Restricted,
		Drive:              value.Drive,
	}
	if value.Assistant != nil {
		applet := *value.Assistant
		applet.Trajectories = slices.Clone(applet.Trajectories)
		result.Assistant = &applet
	}
	for key, cooldown := range value.Cooldowns {
		result.Cooldowns[key] = cooldown
	}
	for key, binding := range value.Resources {
		if binding.Video != nil {
			metadata := *binding.Video
			binding.Video = &metadata
		}
		result.Resources[key] = binding
	}
	for key, access := range value.ModelAccess {
		result.ModelAccess[key] = access
	}
	return result
}

// accountCatalogFingerprint 返回权益等级与 ListModels 目录的指纹，官网隐藏模型不计入
func accountCatalogFingerprint(tier BenefitTier, models []Model) (string, error) {
	catalog := slices.DeleteFunc(cloneModels(models), func(model Model) bool { return model.Hidden })
	sort.Slice(catalog, func(left int, right int) bool {
		return catalog[left].ID < catalog[right].ID
	})
	data, err := json.Marshal(struct {
		Tier   BenefitTier `json:"tier"`
		Models []Model     `json:"models"`
	}{Tier: tier, Models: catalog})
	if err != nil {
		return "", fmt.Errorf("编码账户模型目录指纹: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// quotaHeadroomLocked 返回回退选号的额度余量（有效拒绝记录的最小字节数，无记录为 MaxInt64），调用方须持有 mu
func (p *AccountPool) quotaHeadroomLocked(candidate channelCandidate, selection AccountSelection, now time.Time) int64 {
	account := p.accounts[candidate.index]
	cooldown, exists := account.runtime.Cooldowns[ChannelCooldownScope(candidate.channel, selectionAccessScope(selection))]
	if !exists || !cooldown.Active(now) || !now.Before(cooldown.RejectedUntil) {
		return math.MaxInt64
	}
	return cooldown.RejectedSize
}

// selectionCooldown 返回账户在全局或 scope 上对 selection 生效的冷却
// GoogleSearch 为真时同时检查账户级搜索额度冷却键
// IgnoreQuotaCooldown 为真时忽略权限拒绝、套餐限额与每日限额冷却，仅保留非权限拒绝 Fallback 与大小匹配的有效拒绝记录
// 拒绝过同样大小请求的账户取冷却恢复时刻，递增冷却的恢复时刻是估计值，取它与 RejectedUntil 的较早者；与 Fallback 并存时取较晚结束者
func selectionCooldown(account *Account, scope string, selection AccountSelection, now time.Time) (CooldownState, bool) {
	var selected CooldownState
	keys := []string{globalCooldownKey, scope}
	if selection.GoogleSearch {
		keys = append(keys, SearchCooldownScope)
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		cooldown, exists := account.runtime.Cooldowns[key]
		if !exists || !cooldown.Active(now) || selection.IgnoreQuotaCooldown && strings.HasPrefix(cooldown.Reason, AccountRejectionKind) {
			continue
		}
		if selection.IgnoreQuotaCooldown && RequestQuotaCooldown(cooldown.Reason) {
			blocking := CooldownState{}
			if cooldown.rejects(selection.RequestSize, now) {
				blocking = cooldown
				if cooldown.Level > 0 && cooldown.RejectedUntil.Before(cooldown.Until) {
					blocking.Until = cooldown.RejectedUntil
				}
			}
			if fallback := cooldown.Fallback; fallback != nil && fallback.Active(now) && !strings.HasPrefix(fallback.Reason, AccountRejectionKind) && fallback.Until.After(blocking.Until) {
				blocking = *fallback
			}
			if blocking.Until.IsZero() {
				continue
			}
			cooldown = blocking
		}
		if selected.Until.IsZero() || cooldown.Until.After(selected.Until) {
			selected = cooldown
		}
	}
	return selected, !selected.Until.IsZero()
}

func accountCooldown(account *Account, modelID string, now time.Time) (CooldownState, bool) {
	return selectionCooldown(account, modelID, AccountSelection{}, now)
}

func selectionAccessScope(selection AccountSelection) string {
	if scope := strings.TrimSpace(selection.ModelAccessScope); scope != "" {
		return scope
	}
	return strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
}

func ensureJSONEnd(decoder *json.Decoder) error {
	var trailing any
	err := decoder.Decode(&trailing)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("文件包含多个 JSON 值")
	}
	return err
}

func accountEmailID(accountConfig AccountConfig, state StorageState) (string, error) {
	candidate := accountConfig.Label
	if extension, exists, err := state.AuthExtension(); err != nil {
		return "", err
	} else if exists && strings.TrimSpace(extension.Source.Email) != "" {
		candidate = extension.Source.Email
	}
	return normalizeAccountEmail(candidate)
}

func normalizeAccountEmail(candidate string) (string, error) {
	candidate = strings.TrimSpace(candidate)
	address, err := mail.ParseAddress(candidate)
	if err != nil || !strings.EqualFold(address.Address, candidate) {
		return "", fmt.Errorf("账户必须填写 Google 邮箱")
	}
	id := strings.ToLower(address.Address)
	if strings.ContainsAny(id, `<>:"/\|?*`) {
		return "", fmt.Errorf("账户邮箱不能用作目录名: %s", id)
	}
	return id, nil
}

func canonicalAccountModelID(account *Account, modelID string) string {
	for _, model := range account.Models {
		if modelMatchesID(model, modelID) {
			return model.ID
		}
	}
	return modelID
}

func modelAccessState(account *Account, modelID string) ModelAccessState {
	return account.runtime.ModelAccess[canonicalAccountModelID(account, modelID)].State
}

func modelCatalogEntryChanged(current []Model, next []Model, modelID string) bool {
	currentModel, currentFound := findCatalogModel(current, modelID)
	nextModel, nextFound := findCatalogModel(next, modelID)
	return currentFound != nextFound || !reflect.DeepEqual(currentModel, nextModel)
}

func modelAccessCatalogModelID(current []Model, next []Model, modelAccessScope string) string {
	if _, found := findCatalogModel(current, modelAccessScope); found {
		return modelAccessScope
	}
	if _, found := findCatalogModel(next, modelAccessScope); found {
		return modelAccessScope
	}
	separator := strings.LastIndex(modelAccessScope, ":")
	if separator < 0 || separator+1 >= len(modelAccessScope) {
		return modelAccessScope
	}
	modelID := modelAccessScope[separator+1:]
	if _, found := findCatalogModel(current, modelID); found {
		return modelID
	}
	if _, found := findCatalogModel(next, modelID); found {
		return modelID
	}
	return modelAccessScope
}

func catalogEntriesChanged(current []Model, next []Model) bool {
	for _, model := range current {
		if modelCatalogEntryChanged(current, next, model.ID) {
			return true
		}
	}
	for _, model := range next {
		if modelCatalogEntryChanged(current, next, model.ID) {
			return true
		}
	}
	return false
}

func findCatalogModel(models []Model, modelID string) (Model, bool) {
	for _, model := range models {
		if modelMatchesID(model, modelID) {
			return model, true
		}
	}
	return Model{}, false
}

func benefitTierPriority(tier BenefitTier) int {
	switch tier {
	case BenefitTierFree:
		return 0
	case BenefitTierPlus:
		return 1
	case BenefitTierPro:
		return 2
	case BenefitTierUltra:
		return 3
	default:
		return 4
	}
}

func cloneCooldowns(cooldowns map[string]CooldownState) map[string]CooldownState {
	if len(cooldowns) == 0 {
		return nil
	}
	return maps.Clone(cooldowns)
}

func fileExists(filePath string) bool {
	info, err := os.Stat(filePath)
	return err == nil && !info.IsDir()
}

func timePointer(value time.Time) *time.Time {
	copy := value
	return &copy
}
