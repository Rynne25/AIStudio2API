package aistudio

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

func (p *AccountPool) SetCatalog(accountID string, tier BenefitTier, models []Model) error {
	fingerprint, err := accountCatalogFingerprint(tier, models)
	if err != nil {
		return err
	}
	_, err = p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		previousGeneration := account.modelAccessGeneration
		firstCatalog := account.initializedAt.IsZero()
		tierChanged := account.BenefitTier != tier
		catalogChanged := !firstCatalog && catalogEntriesChanged(account.Models, models)
		runtimeChanged := runtimeState.CatalogFingerprint != fingerprint || runtimeState.BenefitTier != tier
		persistedCatalogChanged := firstCatalog && runtimeState.CatalogFingerprint != fingerprint
		if tierChanged || persistedCatalogChanged {
			runtimeChanged = runtimeChanged || len(runtimeState.ModelAccess) > 0
			clear(runtimeState.ModelAccess)
		} else if !firstCatalog {
			for modelID := range runtimeState.ModelAccess {
				catalogModelID := modelAccessCatalogModelID(account.Models, models, modelID)
				if modelCatalogEntryChanged(account.Models, models, catalogModelID) && catalogChanged {
					delete(runtimeState.ModelAccess, modelID)
					runtimeChanged = true
				}
			}
		}
		if tierChanged {
			for scope, state := range runtimeState.Cooldowns {
				switch {
				case strings.HasPrefix(state.Reason, ShortLimitKind+": "):
					delete(runtimeState.Cooldowns, scope)
					runtimeChanged = true
				case state.Fallback != nil && strings.HasPrefix(state.Fallback.Reason, ShortLimitKind+": "):
					state.Fallback = nil
					runtimeState.Cooldowns[scope] = state
					runtimeChanged = true
				}
			}
		}
		runtimeState.BenefitTier = tier
		runtimeState.CatalogFingerprint = fingerprint
		if runtimeState.Restricted != "" && !verificationRestriction(runtimeState.Restricted) {
			runtimeState.Restricted = ""
			runtimeChanged = true
		}
		restricted := runtimeState.Restricted
		return runtimeChanged, func(account *Account) {
			if (firstCatalog || tierChanged || catalogChanged) && account.modelAccessGeneration == previousGeneration {
				account.modelAccessGeneration++
			}
			account.BenefitTier = tier
			if isSharedModelSlice(models) {
				account.Models = models
			} else {
				account.Models = cloneModels(models)
			}
			account.catalogErr = nil
			account.initializedAt = time.Now()
			switch {
			case restricted != "" && account.Config.Enabled:
				account.State, account.stateMessage = AccountRestricted, restricted
			case account.State == AccountUnavailable || account.State == AccountRestricted:
				account.State, account.stateMessage = AccountReady, ""
			}
		}, nil
	})
	return err
}

// ForgetModelAccessVerifiedIfGeneration 删除当前目录版本下过期的模型成功记录
func (p *AccountPool) ForgetModelAccessVerifiedIfGeneration(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, error) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return false, fmt.Errorf("模型 ID 不能为空")
	}
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return false, fmt.Errorf("模型资格检查时间不能为空")
	}
	forgotten := false
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		canonicalModelID := canonicalAccountModelID(account, modelID)
		current := runtimeState.ModelAccess[canonicalModelID]
		if !current.CheckedAt.Before(checkedAt) {
			return false, nil, nil
		}
		forgotten = current.State == ModelAccessVerified
		runtimeState.ModelAccess[canonicalModelID] = ModelAccess{CheckedAt: checkedAt}
		return true, nil, nil
	})
	return forgotten, err
}

// MarkModelAccessVerifiedIfGeneration 保存当前目录版本下的模型生成成功记录
func (p *AccountPool) MarkModelAccessVerifiedIfGeneration(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, error) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return false, fmt.Errorf("模型 ID 不能为空")
	}
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return false, fmt.Errorf("模型资格检查时间不能为空")
	}
	p.mu.Lock()
	account := p.byID[accountID]
	if account == nil {
		p.mu.Unlock()
		return false, fmt.Errorf("账户不存在: %s", accountID)
	}
	canonicalModelID := canonicalAccountModelID(account, modelID)
	current := account.runtime.ModelAccess[canonicalModelID]
	_, cooling := account.runtime.Cooldowns[canonicalModelID]
	_, globalCooling := account.runtime.Cooldowns[globalCooldownKey]
	if generation == account.modelAccessGeneration && current.State == ModelAccessVerified && !cooling && !globalCooling {
		account.deferVerified(generation, canonicalModelID, checkedAt)
		account.deferVerified(generation, globalCooldownKey, checkedAt)
		p.mu.Unlock()
		return false, nil
	}
	p.mu.Unlock()
	changed := false
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		canonicalModelID := canonicalAccountModelID(account, modelID)
		current := runtimeState.ModelAccess[canonicalModelID]
		runtimeChanged := false
		if !current.CheckedAt.After(checkedAt) {
			if current.CheckedAt.Before(checkedAt) || current.State != ModelAccessVerified {
				runtimeChanged = true
			}
			if _, exists := runtimeState.Cooldowns[canonicalModelID]; exists {
				runtimeChanged = true
			}
			changed = modelAccessState(account, canonicalModelID) != ModelAccessVerified
			runtimeState.ModelAccess[canonicalModelID] = ModelAccess{
				State: ModelAccessVerified, CheckedAt: checkedAt.UTC(),
			}
			delete(runtimeState.Cooldowns, canonicalModelID)
		}
		globalAccess := runtimeState.ModelAccess[globalCooldownKey]
		if !globalAccess.CheckedAt.After(checkedAt) {
			if globalAccess.CheckedAt.Before(checkedAt) {
				runtimeChanged = true
			}
			if _, exists := runtimeState.Cooldowns[globalCooldownKey]; exists {
				runtimeChanged = true
			}
			globalAccess.CheckedAt = checkedAt.UTC()
			runtimeState.ModelAccess[globalCooldownKey] = globalAccess
			delete(runtimeState.Cooldowns, globalCooldownKey)
		}
		return runtimeChanged, nil, nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// deferVerified 在内存中推进已验证模型的成功检查时间，留到下一次写回 runtime-state 时一并写入
func (account *Account) deferVerified(generation uint64, key string, checkedAt time.Time) {
	if account.verifiedGeneration != generation {
		account.verifiedAt, account.verifiedGeneration = nil, generation
	}
	if account.verifiedAt == nil {
		account.verifiedAt = map[string]time.Time{}
	}
	if checkedAt.After(account.verifiedAt[key]) {
		account.verifiedAt[key] = checkedAt
	}
}

// applyVerified 把内存中较新的成功检查时间并入读出的运行状态，返回是否改变了检查时间以外的状态
func (account *Account) applyVerified(runtimeState *accountRuntimeState) bool {
	if account.verifiedGeneration != account.modelAccessGeneration {
		account.verifiedAt = nil
		return false
	}
	changed := false
	for key, checkedAt := range account.verifiedAt {
		access := runtimeState.ModelAccess[key]
		if access.CheckedAt.After(checkedAt) {
			continue
		}
		if _, exists := runtimeState.Cooldowns[key]; exists {
			delete(runtimeState.Cooldowns, key)
			changed = true
		}
		if key != globalCooldownKey && access.State != ModelAccessVerified {
			access.State = ModelAccessVerified
			changed = true
		}
		access.CheckedAt = checkedAt
		if runtimeState.ModelAccess == nil {
			runtimeState.ModelAccess = map[string]ModelAccess{}
		}
		runtimeState.ModelAccess[key] = access
	}
	return changed
}

// ResetModelAccess 清空账户的实测模型资格
func (p *AccountPool) ResetModelAccess(accountID string) error {
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if len(runtimeState.ModelAccess) == 0 {
			return false, func(account *Account) { account.modelAccessGeneration++ }, nil
		}
		clear(runtimeState.ModelAccess)
		return true, func(account *Account) { account.modelAccessGeneration++ }, nil
	})
	return err
}

// CandidateStates 返回候选账户的模型资格状态
func (p *AccountPool) CandidateStates(accountIDs []string, modelID string) map[string]AccountCandidateState {
	return p.CandidateStatesForScope(accountIDs, modelID, "")
}

// CandidateStatesForScope 返回指定资格范围的候选账户状态
func (p *AccountPool) CandidateStatesForScope(
	accountIDs []string,
	modelID string,
	modelAccessScope string,
) map[string]AccountCandidateState {
	result := make(map[string]AccountCandidateState, len(accountIDs))
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = modelID
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account == nil {
			continue
		}
		result[accountID] = AccountCandidateState{ModelAccess: modelAccessState(account, modelAccessScope)}
	}
	return result
}

// ByBenefitTier 把账户按权益从高到低稳定排序，同权益保持传入顺序
func (p *AccountPool) ByBenefitTier(accountIDs []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	priority := func(accountID string) int {
		if account := p.byID[accountID]; account != nil {
			return benefitTierPriority(account.BenefitTier)
		}
		return -1
	}
	ordered := slices.Clone(accountIDs)
	slices.SortStableFunc(ordered, func(left, right string) int {
		return priority(right) - priority(left)
	})
	return ordered
}

// SeedUsage 把启动或换代时从请求账本读回的最近使用时间与当日请求数注入账户池
func (p *AccountPool) SeedUsage(seed AccountUsageSeed) {
	p.mu.Lock()
	defer p.mu.Unlock()
	byLabel := make(map[string]*Account, len(p.accounts))
	for _, account := range p.accounts {
		if label := strings.TrimSpace(account.Config.Label); label != "" {
			if _, exists := byLabel[label]; !exists {
				byLabel[label] = account
			}
		}
	}
	resolve := func(name string) *Account {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil
		}
		if account := p.byID[name]; account != nil {
			return account
		}
		return byLabel[name]
	}
	for _, entry := range seed.Entries {
		account := resolve(entry.Account)
		if account == nil || entry.LastUsed.IsZero() {
			continue
		}
		at := entry.LastUsed.UTC()
		if at.After(account.LastUsed) {
			account.LastUsed = at
		}
		if at.After(p.lastPickTime) {
			p.lastPickTime = at
		}
		scope := strings.TrimPrefix(strings.TrimSpace(entry.Model), "models/")
		if scope == "" {
			continue
		}
		channel := Channel(strings.TrimSpace(string(entry.Channel)))
		if channel == "" {
			channel = ChannelPlayground
		}
		byPair := p.lastUsed[scope]
		if byPair == nil {
			byPair = make(map[channelUseKey]time.Time)
			p.lastUsed[scope] = byPair
		}
		key := channelUseKey{accountID: account.ID, channel: channel}
		if at.After(byPair[key]) {
			byPair[key] = at
		}
	}
	if !seed.QuotaDayStart.IsZero() && len(seed.QuotaDayRequests) > 0 {
		totals := make(map[string]int64, len(seed.QuotaDayRequests))
		for name, count := range seed.QuotaDayRequests {
			if count <= 0 {
				continue
			}
			if account := resolve(name); account != nil {
				totals[account.ID] += count
			}
		}
		for accountID, count := range totals {
			account := p.byID[accountID]
			if !account.quotaDayStart.Equal(seed.QuotaDayStart) {
				account.quotaDayStart = seed.QuotaDayStart
				account.quotaDayRequests = count
			} else if count > account.quotaDayRequests {
				account.quotaDayRequests = count
			}
		}
	}
}

// accountGenerateCoverage 返回账户目录中可调用 generateContent 的模型数，与逐个模型调用 SupportsMethod 的结果相同
func accountGenerateCoverage(account *Account) int {
	// verdict 记录按目录顺序第一个能决定结果的模型对其 ID 与别名的判定，1 为支持，-1 为不支持，没有记录表示还没有决定
	verdict := make(map[string]int8, len(account.Models))
	record := func(key string, result int8) {
		if _, decided := verdict[key]; !decided {
			verdict[key] = result
		}
	}
	for i := range account.Models {
		model := &account.Models[i]
		result := int8(-1)
		if modelAllowedByTier(*model, account.BenefitTier) {
			if !hasMethod(*model, "generateContent") {
				continue
			}
			result = 1
		}
		record(model.ID, result)
		for _, alias := range model.CapabilityOptions["aliases"] {
			record(alias, result)
		}
	}
	coverage := 0
	for i := range account.Models {
		if verdict[strings.TrimPrefix(strings.TrimSpace(account.Models[i].ID), "models/")] == 1 {
			coverage++
		}
	}
	return coverage
}

// PreferWarmPool 按权益分层轮选初始热账户，优先热账户较少的权益层
// 同层按模型覆盖度降序，round-robin 次按当日请求数与最久未用优先，fill-first 按 ACCOUNT_ORDER 排序
func (p *AccountPool) PreferWarmPool(accountIDs []string, warm []string) []string {
	type warmCandidate struct {
		id               string
		coverage         int
		quotaDayRequests int64
		lastUsed         time.Time
	}
	today := QuotaDayStart(time.Now())
	p.mu.Lock()
	roundRobin := p.routingStrategy == "round-robin"
	warmByPriority := make(map[int]int)
	for _, accountID := range warm {
		if account := p.byID[accountID]; account != nil {
			warmByPriority[benefitTierPriority(account.BenefitTier)]++
		}
	}
	groups := make(map[int][]warmCandidate)
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account == nil {
			continue
		}
		coverage := accountGenerateCoverage(account)
		requests := int64(0)
		if account.quotaDayStart.Equal(today) {
			requests = account.quotaDayRequests
		}
		priority := benefitTierPriority(account.BenefitTier)
		groups[priority] = append(groups[priority], warmCandidate{
			id:               accountID,
			coverage:         coverage,
			quotaDayRequests: requests,
			lastUsed:         account.LastUsed,
		})
	}
	p.mu.Unlock()
	priorities := make([]int, 0, len(groups))
	for priority, candidates := range groups {
		priorities = append(priorities, priority)
		sort.SliceStable(candidates, func(left int, right int) bool {
			if candidates[left].coverage != candidates[right].coverage {
				return candidates[left].coverage > candidates[right].coverage
			}
			if !roundRobin {
				return false
			}
			if candidates[left].quotaDayRequests != candidates[right].quotaDayRequests {
				return candidates[left].quotaDayRequests < candidates[right].quotaDayRequests
			}
			if diff := compareLastUsed(candidates[left].lastUsed, candidates[right].lastUsed); diff != 0 {
				return diff < 0
			}
			return candidates[left].id < candidates[right].id
		})
		groups[priority] = candidates
	}
	sort.Slice(priorities, func(left, right int) bool {
		leftP, rightP := priorities[left], priorities[right]
		if warmByPriority[leftP] != warmByPriority[rightP] {
			return warmByPriority[leftP] < warmByPriority[rightP]
		}
		if roundRobin {
			leftTop, rightTop := groups[leftP][0], groups[rightP][0]
			if leftTop.quotaDayRequests != rightTop.quotaDayRequests {
				return leftTop.quotaDayRequests < rightTop.quotaDayRequests
			}
			if diff := compareLastUsed(leftTop.lastUsed, rightTop.lastUsed); diff != 0 {
				return diff < 0
			}
		}
		return leftP < rightP
	})
	result := make([]string, 0, len(accountIDs))
	for len(result) < len(accountIDs) {
		added := false
		for _, priority := range priorities {
			candidates := groups[priority]
			if len(candidates) == 0 {
				continue
			}
			result = append(result, candidates[0].id)
			groups[priority] = candidates[1:]
			added = true
		}
		if !added {
			break
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.routingStrategy != "round-robin" {
		sort.SliceStable(result, func(left int, right int) bool {
			return p.accountRankLocked(result[left]) < p.accountRankLocked(result[right])
		})
	}
	return result
}

// MarkCooldownIfGeneration 保存当前目录版本下的作用域冷却，同范围已有更晚恢复的冷却时保留它
func (p *AccountPool) MarkCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	until time.Time,
	reason string,
) error {
	if !until.After(time.Now()) {
		return fmt.Errorf("冷却期限必须在未来")
	}
	_, _, err := p.MarkQuotaCooldownIfGeneration(accountID, modelAccessScope, generation, checkedAt, QuotaCooldown{Until: until, Reason: reason})
	return err
}

// MarkQuotaCooldownIfGeneration 保存当前目录版本下 checkedAt 时刻的额度冷却，返回生效恢复时刻与是否变化
// 规则：递增冷却基于同范围上次冷却计算；同范围已有更晚恢复或相差不足 1 分钟的套餐限额冷却时保留原冷却
// 套餐或每日限额冷却期间收到其他额度失败时仅写入 Fallback 以冷却回退选号；已存检查时间不早于 checkedAt 时不改变冷却，返回同范围仍有效的恢复时刻
func (p *AccountPool) MarkQuotaCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	cooldown QuotaCooldown,
) (time.Time, bool, error) {
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return time.Time{}, false, fmt.Errorf("冷却检查时间不能为空")
	}
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = globalCooldownKey
	}
	var until time.Time
	changed := false
	applied := false
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		modelAccessScope = canonicalAccountModelID(account, modelAccessScope)
		currentAccess := runtimeState.ModelAccess[modelAccessScope]
		now := time.Now()
		previous, exists := runtimeState.Cooldowns[modelAccessScope]
		// layered 表示回退选号在套餐限额或每日限额冷却期间收到其他额度失败，按 previous.Fallback 计算回退选号的冷却
		layered := exists && previous.Active(now) && RequestQuotaCooldown(previous.Reason) && !RequestQuotaCooldown(cooldown.Reason)
		base, baseExists := previous, exists
		if layered {
			base, baseExists = CooldownState{}, previous.Fallback != nil
			if baseExists {
				base = *previous.Fallback
			}
		}
		if !currentAccess.CheckedAt.Before(checkedAt) {
			if baseExists && base.Active(now) {
				until = base.Until
			}
			return false, nil, nil
		}
		next := CooldownState{Until: cooldown.Until.UTC(), Reason: cooldown.Reason}
		switch {
		case cooldown.Escalate && strings.HasPrefix(cooldown.Reason, AccountRejectionKind) && !(baseExists && strings.HasPrefix(base.Reason, AccountRejectionKind)):
			next = CooldownState{Until: now.UTC(), Reason: cooldown.Reason}
		case cooldown.Escalate:
			next = planLimitCooldown(base, baseExists, now, cooldown.Reason)
		}
		if baseExists && base.Active(now) && (!next.Until.After(base.Until) || samePlanWindow(base, next)) {
			next = base
		}
		if RequestQuotaCooldown(cooldown.Reason) {
			next = next.withRejection(previous, cooldown.RequestSize, now)
		}
		until = next.Until
		if layered && next.Until.Before(previous.Until) {
			changed = !baseExists || !next.Until.Equal(base.Until)
			fallback := next
			previous.Fallback = &fallback
			next = previous
		} else {
			if previous.Fallback != nil && previous.Fallback.Active(now) {
				next.Fallback = previous.Fallback
			}
			changed = !exists || !next.Until.Equal(previous.Until)
		}
		currentAccess.CheckedAt = checkedAt
		runtimeState.ModelAccess[modelAccessScope] = currentAccess
		runtimeState.Cooldowns[modelAccessScope] = next
		applied = true
		return true, nil, nil
	})
	if err == nil && applied && cooldown.ShouldRefreshBenefitTier() {
		if observer := p.shortQuotaObserver.Load(); observer != nil && *observer != nil {
			(*observer)(accountID)
		}
	}
	return until, changed, err
}

// ClearCooldownIfGeneration 清除当前目录版本下的作用域冷却
func (p *AccountPool) ClearCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
) error {
	return p.clearCooldownIfGeneration(accountID, modelAccessScope, generation, checkedAt, false)
}

// ClearPageCooldownIfGeneration 在账户页面载入成功后清除当前目录版本下的全局冷却，上游额度冷却保留到恢复时间
func (p *AccountPool) ClearPageCooldownIfGeneration(accountID string, generation uint64, checkedAt time.Time) error {
	return p.clearCooldownIfGeneration(accountID, "", generation, checkedAt, true)
}

func (p *AccountPool) clearCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	keepQuota bool,
) error {
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return fmt.Errorf("冷却检查时间不能为空")
	}
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = globalCooldownKey
	}
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		modelAccessScope = canonicalAccountModelID(account, modelAccessScope)
		if keepQuota && quotaCooldownReason(runtimeState.Cooldowns[modelAccessScope].Reason) {
			return false, nil, nil
		}
		currentAccess := runtimeState.ModelAccess[modelAccessScope]
		changed := false
		if !currentAccess.CheckedAt.After(checkedAt) {
			_, cooling := runtimeState.Cooldowns[modelAccessScope]
			if currentAccess.CheckedAt.Before(checkedAt) || cooling {
				changed = true
				currentAccess.CheckedAt = checkedAt
				runtimeState.ModelAccess[modelAccessScope] = currentAccess
				delete(runtimeState.Cooldowns, modelAccessScope)
			}
		}
		if modelAccessScope != globalCooldownKey {
			globalAccess := runtimeState.ModelAccess[globalCooldownKey]
			if !globalAccess.CheckedAt.After(checkedAt) {
				_, cooling := runtimeState.Cooldowns[globalCooldownKey]
				if globalAccess.CheckedAt.Before(checkedAt) || cooling {
					changed = true
					globalAccess.CheckedAt = checkedAt
					runtimeState.ModelAccess[globalCooldownKey] = globalAccess
					delete(runtimeState.Cooldowns, globalCooldownKey)
				}
			}
		}
		return changed, nil, nil
	})
	return err
}

// ClearCooldown 清除账户在作用域上的冷却，作用域为全局 *、模型 ID 或 build:<模型 ID>
func (p *AccountPool) ClearCooldown(accountID string, scope string) error {
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if _, exists := runtimeState.Cooldowns[scope]; !exists {
			return false, nil, nil
		}
		delete(runtimeState.Cooldowns, scope)
		return true, nil, nil
	})
	return err
}

// BindResourceKind 将带类型的资源 ID 固定到创建账户
