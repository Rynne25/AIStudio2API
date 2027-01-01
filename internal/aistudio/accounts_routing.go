package aistudio

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

func (p *AccountPool) PeekCandidates(selection AccountSelection) AccountCandidateGroups {
	selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	p.mu.Lock()
	defer p.mu.Unlock()
	groups, err := p.classifyCandidatesLocked(selection, nil)
	if err != nil {
		return AccountCandidateGroups{}
	}
	return groups
}

// ClassifyCandidates 按 warm 集合分类目标请求的候选账户
func (p *AccountPool) ClassifyCandidates(
	ctx context.Context,
	selection AccountSelection,
	warmAccountIDs []string,
) (AccountCandidateGroups, error) {
	selection = p.ScopedSelection(ctx, selection)
	selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if selection.ResourceID != "" {
		if err := p.refreshSelectionResource(ctx, selection); err != nil {
			return AccountCandidateGroups{}, err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		p.mu.Lock()
		groups, err := p.classifyCandidatesLocked(selection, warmAccountIDs)
		p.mu.Unlock()
		if err != nil {
			return AccountCandidateGroups{}, err
		}
		available := len(groups.WarmReady)+len(groups.WarmAvailable)+len(groups.WarmBusy)+
			len(groups.StandbyReady)+len(groups.StandbyBusy) > 0
		if attempt == 0 && (!groups.Eligible || !available && !groups.EarliestCooldown.Until.IsZero()) {
			if err := p.refreshSelectionRuntimes(ctx, selection); err != nil {
				return AccountCandidateGroups{}, err
			}
			continue
		}
		return groups, nil
	}
	return AccountCandidateGroups{}, ErrNoEligibleAccount
}

func (p *AccountPool) classifyCandidatesLocked(
	selection AccountSelection,
	warmAccountIDs []string,
) (AccountCandidateGroups, error) {
	if len(p.accounts) == 0 {
		return AccountCandidateGroups{}, errNoAccounts
	}
	modelID := selection.ModelID
	if len(selection.Models) > 0 {
		if err := p.validateSelectionLocked(selection); err != nil {
			return AccountCandidateGroups{}, err
		}
	} else if modelID != "" {
		if !p.hasModelCatalogLocked() {
			return AccountCandidateGroups{}, ErrNoEligibleAccount
		}
		if !p.hasModelLocked(modelID) {
			return AccountCandidateGroups{}, fmt.Errorf("%w: %s", ErrModelNotFound, modelID)
		}
		if selection.Method != "" && !p.hasModelMethodLocked(modelID, selection.Method) {
			return AccountCandidateGroups{}, &modelMethodError{Model: modelID, Method: selection.Method}
		}
		if err := p.modelAccessErrorLocked(selection); err != nil {
			return AccountCandidateGroups{}, err
		}
	}
	indices, err := p.selectionIndicesLocked(selection)
	if err != nil {
		return AccountCandidateGroups{}, err
	}
	warm := make(map[string]struct{}, len(warmAccountIDs))
	for _, accountID := range warmAccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			warm[accountID] = struct{}{}
		}
	}
	now := time.Now()
	groups := AccountCandidateGroups{}
	for _, index := range indices {
		account := p.accounts[index]
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if (len(selection.Models) > 0 || modelID != "") && !p.accountSupportsAnyChannelLocked(account, selection) {
			continue
		}
		groups.Eligible = true
		if cooldown, active := p.accountChannelCooldownLocked(account, selection, now); active {
			if selection.QuotaHits != nil {
				if _, hit := selection.QuotaHits.Load(account.ID); hit {
					continue
				}
			}
			if groups.EarliestCooldown.Until.IsZero() || cooldown.Until.Before(groups.EarliestCooldown.Until) {
				groups.EarliestCooldown = cooldown
			}
			groups.Cooling = append(groups.Cooling, AccountCooling{AccountID: account.ID, Cooldown: cooldown})
			continue
		}
		_, isWarm := warm[account.ID]
		assistantBusy := p.assistantBusyLocked(account, selection)
		switch {
		case isWarm && !assistantBusy && !account.exclusive && account.exclusiveWaiters == 0 && account.authRefreshers == 0 && account.active == 0:
			groups.WarmReady = append(groups.WarmReady, account.ID)
		case isWarm && !assistantBusy && !account.exclusive && account.exclusiveWaiters == 0 && account.authRefreshers == 0 && account.active < p.perAccountConcurrency:
			groups.WarmAvailable = append(groups.WarmAvailable, account.ID)
		case isWarm:
			groups.WarmBusy = append(groups.WarmBusy, account.ID)
		case assistantBusy || account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0:
			groups.StandbyBusy = append(groups.StandbyBusy, account.ID)
		default:
			groups.StandbyReady = append(groups.StandbyReady, account.ID)
		}
	}
	return groups, nil
}

func (p *AccountPool) tryAcquireLocked(selection AccountSelection, now time.Time) (*AccountLease, time.Time, bool, error) {
	indices, err := p.selectionIndicesLocked(selection)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if len(selection.Models) > 0 {
		return p.tryAcquireGroupLocked(indices, selection, now)
	}
	waitable := false
	var earliest time.Time
	candidates := p.channelCandidatesLocked(indices, selection)
	if selection.IgnoreQuotaCooldown {
		sort.SliceStable(candidates, func(left, right int) bool {
			return p.quotaHeadroomLocked(candidates[left], selection, now) > p.quotaHeadroomLocked(candidates[right], selection, now)
		})
	}
	if selection.PreferDrive {
		sort.SliceStable(candidates, func(left, right int) bool {
			return p.driveRankLocked(p.accounts[candidates[left].index], now) < p.driveRankLocked(p.accounts[candidates[right].index], now)
		})
	}
	if len(selection.PreferredAccountIDs) > 0 || selection.PreferredAccountID != "" {
		sort.SliceStable(candidates, func(left, right int) bool {
			return preferredRankLocked(p.accounts[candidates[left].index], selection) < preferredRankLocked(p.accounts[candidates[right].index], selection)
		})
	}
	for _, candidate := range candidates {
		account := p.accounts[candidate.index]
		if !selection.anyState && (!account.Config.Enabled || account.State != AccountReady) {
			continue
		}
		if selection.ModelID != "" && !p.channelSupportsLocked(account, candidate.channel, selection) {
			continue
		}
		waitable = true
		if account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active >= p.perAccountConcurrency ||
			candidate.channel == ChannelAssistant && account.assistantBusy {
			continue
		}
		if selection.ResourceID == "" && !selection.anyState {
			if cooldown, active := selectionCooldown(account, ChannelCooldownScope(candidate.channel, selectionAccessScope(selection)), selection, now); active {
				if earliest.IsZero() || cooldown.Until.Before(earliest) {
					earliest = cooldown.Until
				}
				continue
			}
		}
		if candidate.channel != selection.PreferredChannel && p.preferredChannelOpenLocked(account, selection, now) {
			continue
		}
		lease, err := p.checkoutLeaseLocked(account, selection, candidate.channel, now, &earliest)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if lease != nil {
			return lease, time.Time{}, true, nil
		}
	}
	return nil, earliest, waitable, nil
}

// tryAcquireGroupLocked 对模型组按账户顺序逐个调用 accountOptionPickLocked 选择首个可用且受支持的 (member, channel)
// 文件绑定只固定账户，不跳过该账户内的成员冷却判断；确定候选后按成员自身的 Drive、额度余量与账户偏好排序，租约冲突时继续尝试后续候选
func (p *AccountPool) tryAcquireGroupLocked(indices []int, selection AccountSelection, now time.Time) (*AccountLease, time.Time, bool, error) {
	waitable := false
	var earliest time.Time
	withoutDrive := 0
	ordered := slices.Clone(indices)
	if p.routingStrategy == "round-robin" && len(ordered) > 1 {
		sort.SliceStable(ordered, func(left, right int) bool {
			leftAcc := p.accounts[ordered[left]]
			rightAcc := p.accounts[ordered[right]]
			if diff := compareLastUsed(leftAcc.LastUsed, rightAcc.LastUsed); diff != 0 {
				return diff < 0
			}
			return leftAcc.ID < rightAcc.ID
		})
	}
	type pickedCandidate struct {
		index   int
		account *Account
		opt     AccountSelection
		channel Channel
	}
	var eligible []pickedCandidate
	for _, index := range ordered {
		account := p.accounts[index]
		if !selection.anyState && (!account.Config.Enabled || account.State != AccountReady) {
			continue
		}
		pickedOpt, ch, cd, supported, driveSkipped := p.accountOptionPickLocked(account, selection, now, !selection.anyState)
		if !supported {
			if driveSkipped {
				withoutDrive++
			}
			continue
		}
		waitable = true
		if ch == "" {
			if earliest.IsZero() || cd.Until.Before(earliest) {
				earliest = cd.Until
			}
			continue
		}
		if account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active >= p.perAccountConcurrency ||
			ch == ChannelAssistant && account.assistantBusy {
			continue
		}
		eligible = append(eligible, pickedCandidate{index: index, account: account, opt: pickedOpt, channel: ch})
	}
	if len(eligible) == 0 {
		if !waitable && withoutDrive > 0 {
			return nil, time.Time{}, false, ErrNoDriveAccount
		}
		return nil, earliest, waitable, nil
	}
	if len(eligible) > 1 {
		sort.SliceStable(eligible, func(left, right int) bool {
			l, r := eligible[left], eligible[right]
			if l.opt.IgnoreQuotaCooldown && r.opt.IgnoreQuotaCooldown {
				lh := p.quotaHeadroomLocked(channelCandidate{index: l.index, channel: l.channel}, l.opt, now)
				rh := p.quotaHeadroomLocked(channelCandidate{index: r.index, channel: r.channel}, r.opt, now)
				if lh != rh {
					return lh > rh
				}
			}
			if l.opt.PreferDrive && r.opt.PreferDrive {
				ld, rd := p.driveRankLocked(l.account, now), p.driveRankLocked(r.account, now)
				if ld != rd {
					return ld < rd
				}
			}
			return preferredRankLocked(l.account, l.opt) < preferredRankLocked(r.account, r.opt)
		})
	}
	for _, cand := range eligible {
		lease, err := p.checkoutLeaseLocked(cand.account, cand.opt, cand.channel, now, &earliest)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if lease != nil {
			return lease, time.Time{}, true, nil
		}
	}
	return nil, earliest, waitable, nil
}

// preferredRankLocked 返回账户在 selection 偏好账户中的次序，不在其中或 PreferIdlePage 时没有空闲页面的账户排在偏好账户之后，selection 没有偏好账户时排在最后
func preferredRankLocked(account *Account, selection AccountSelection) int {
	preferred := selection.PreferredAccountIDs
	if len(preferred) == 0 && selection.PreferredAccountID != "" {
		preferred = []string{selection.PreferredAccountID}
	}
	if len(preferred) == 0 {
		return math.MaxInt
	}
	index := slices.Index(preferred, account.ID)
	if index < 0 || selection.PreferIdlePage && !accountHasIdlePageLocked(account) {
		return len(preferred)
	}
	return index
}

// checkoutLeaseLocked 占用账户并发槽位与文件租约并返回 AccountLease，外部占用冲突时更新 earliest 并返回 nil
func (p *AccountPool) checkoutLeaseLocked(account *Account, opt AccountSelection, ch Channel, now time.Time, earliest *time.Time) (*AccountLease, error) {
	refreshRuntime := false
	if account.active == 0 {
		leaseLock, err := acquireAccountFileLease(account.StoragePath)
		if errors.Is(err, ErrAccountLeased) {
			pollAt := now.Add(externalLeasePoll)
			if earliest.IsZero() || pollAt.Before(*earliest) {
				*earliest = pollAt
			}
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		account.leaseLock = leaseLock
		refreshRuntime = leaseLock != nil
	}
	account.active++
	proofPending := opt.Method == "generateContent"
	if proofPending {
		account.pendingProofs++
	}
	if ch == ChannelAssistant {
		account.assistantBusy = true
	}
	usedAt := now
	if !usedAt.After(p.lastPickTime) {
		usedAt = p.lastPickTime.Add(time.Nanosecond)
	}
	p.lastPickTime = usedAt
	account.LastUsed = usedAt
	p.recordSelectionUseLocked(opt, account, ch, usedAt)
	return &AccountLease{
		pool: p, account: account, authGeneration: account.authGeneration,
		modelAccessGeneration: account.modelAccessGeneration, refreshRuntime: refreshRuntime, checkedAt: now.UTC(),
		channel: ch, modelID: opt.ModelID, googleSearch: opt.GoogleSearch,
		ignoreQuotaCooldown: opt.IgnoreQuotaCooldown, requestSize: opt.RequestSize,
		proofPending: proofPending,
	}, nil
}

// accountHasIdlePageLocked 非阻塞判断账户是否有空闲页面，无常驻 Worker 时按 active==0 判定；调用方须持有 pool.mu
func accountHasIdlePageLocked(account *Account) bool {
	if worker := pageWorker(account.ID); worker != nil {
		return worker.HasIdlePage(account.active)
	}
	return account.active == 0
}

// WithIdlePage 返回 accountIDs 中有空闲页面的账户，保持原顺序，没有登记页面的账户视为有空闲页面
// opening 为 true 时没有空闲页面的账户只在正在新开页面期间排除
func (p *AccountPool) WithIdlePage(accountIDs []string, opening bool) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		account, worker := p.byID[accountID], pageWorker(accountID)
		if account == nil || worker == nil || worker.HasIdlePage(account.active) || opening && !worker.OpeningPage() {
			idle = append(idle, accountID)
		}
	}
	return idle
}

// HasPreferredIdlePage 判断 selection 的偏好账户中是否有任一账户位于 candidates 内且当前有空闲页面
func (p *AccountPool) HasPreferredIdlePage(selection AccountSelection, candidates []string) bool {
	preferred := selection.PreferredAccountIDs
	if len(preferred) == 0 && selection.PreferredAccountID != "" {
		preferred = []string{selection.PreferredAccountID}
	}
	if len(preferred) == 0 || len(candidates) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, accountID := range preferred {
		if !slices.Contains(candidates, accountID) {
			continue
		}
		if account := p.byID[accountID]; account != nil && accountHasIdlePageLocked(account) {
			return true
		}
	}
	return false
}

func (p *AccountPool) hasModelLocked(modelID string) bool {
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) {
				return true
			}
		}
	}
	return p.hasBuildModelLocked(modelID, "")
}

func (p *AccountPool) hasModelCatalogLocked() bool {
	for _, account := range p.accounts {
		if len(account.Models) > 0 {
			return true
		}
	}
	return false
}

func (p *AccountPool) hasModelMethodLocked(modelID string, method string) bool {
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && hasMethod(model, method) {
				return true
			}
		}
	}
	return p.hasBuildModelLocked(modelID, method)
}

func (p *AccountPool) hasModelCapabilityLocked(modelID string, capability string) bool {
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && model.Capabilities[capability] {
				return true
			}
		}
	}
	return false
}

// BootstrapModels 返回账户实时目录中的页面初始化候选对话模型，按官网默认模型开关、目录首个可用对话模型排序
func (p *AccountPool) BootstrapModels(accountID string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	models := accountBootstrapModels(account)
	if len(models) == 0 {
		return nil, fmt.Errorf("账户 %s 的实时目录没有可用 WAA 初始化模型", account.ID)
	}
	return models, nil
}

// VerificationModel 从账户实时目录选用官网默认模型开关的模型，不合格时取目录首个可用对话模型用于验证状态核对
func (p *AccountPool) VerificationModel(accountID string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return "", fmt.Errorf("账户不存在: %s", accountID)
	}
	if account.defaultModel != "" {
		for _, model := range account.Models {
			if modelMatchesID(model, account.defaultModel) && verificationModelEligible(account, model) {
				return model.ID, nil
			}
		}
	}
	for _, model := range account.Models {
		if verificationModelEligible(account, model) {
			return model.ID, nil
		}
	}
	return "", fmt.Errorf("账户 %s 的实时目录没有可用于验证核对的对话模型", account.ID)
}

func verificationModelEligible(account *Account, model Model) bool {
	if model.Hidden || !hasMethod(model, "generateContent") || !modelAllowedByTier(model, account.BenefitTier) ||
		!model.Capabilities["chat_model"] || model.Capabilities["assistant_route"] {
		return false
	}
	for _, excluded := range []string{"image_route", "video_route", "speech_route", "music_route", "transcription_output"} {
		if model.Capabilities[excluded] {
			return false
		}
	}
	return !interactionRouting(model, GenerationDefaults{}, ChannelPlayground).IsAgent()
}

func accountBootstrapModels(account *Account) []string {
	models := make([]string, 0, len(account.Models))
	seen := make(map[string]struct{}, len(account.Models))
	appendModel := func(modelID string) {
		if modelID == "" {
			return
		}
		if _, exists := seen[modelID]; exists || !waaBootstrapModelEligible(account, modelID) {
			return
		}
		seen[modelID] = struct{}{}
		models = append(models, modelID)
	}
	appendModel(account.defaultModel)
	for _, model := range account.Models {
		appendModel(model.ID)
	}
	return models
}

func waaBootstrapModelEligible(account *Account, modelID string) bool {
	for _, model := range account.Models {
		if !modelMatchesID(model, modelID) || !hasMethod(model, "generateContent") ||
			!modelAllowedByTier(model, account.BenefitTier) || !model.Capabilities["chat_model"] || model.Capabilities["assistant_route"] {
			continue
		}
		return true
	}
	return false
}

// needsDriveLocked 判断 selection 在 account 上生成时要写入 Drive，调用方持有 p.mu
func (p *AccountPool) needsDriveLocked(account *Account, selection AccountSelection) bool {
	return selection.RequireDrive || selection.CopyResourceID != "" && p.resources[selection.CopyResourceID] != account.ID ||
		selection.RequireInteractionDrive && p.interactionRouteLocked(account, selection.ModelID)
}

func (p *AccountPool) selectionIndicesLocked(selection AccountSelection) ([]int, error) {
	var allowed map[string]struct{}
	if selection.AllowedAccountIDs != nil {
		allowed = make(map[string]struct{}, len(selection.AllowedAccountIDs))
		for _, accountID := range selection.AllowedAccountIDs {
			if accountID = strings.TrimSpace(accountID); accountID != "" {
				allowed[accountID] = struct{}{}
			}
		}
	}
	accountID := strings.TrimSpace(selection.AccountID)
	if selection.ResourceID != "" {
		owner, exists := p.resources[selection.ResourceID]
		if !exists || selection.keyAllowed != nil && !slices.Contains(selection.keyAllowed, owner) {
			return nil, ErrResourceNotFound
		}
		if accountID != "" && accountID != owner {
			return nil, resourceOwnerError(selection.ResourceID, owner, accountID)
		}
		if account := p.byID[owner]; accountID == "" && selection.RequireDrive && account != nil && p.driveRankLocked(account, time.Now()) == driveRankUnavailable {
			return nil, ErrNoDriveAccount
		}
		accountID = owner
	}
	if accountID != "" {
		for index, account := range p.accounts {
			if account.ID == accountID {
				if allowed != nil {
					if _, exists := allowed[accountID]; !exists {
						return nil, fmt.Errorf("%w：账户 %s 不在本次请求可用的账户中", ErrNoEligibleAccount, accountID)
					}
				}
				return []int{index}, nil
			}
		}
		return nil, fmt.Errorf("%w：账户 %s 不存在", ErrNoEligibleAccount, accountID)
	}
	indices := make([]int, 0, len(p.accounts))
	now := time.Now()
	withoutDrive := 0
	for index, account := range p.accounts {
		if allowed != nil {
			if _, exists := allowed[account.ID]; !exists {
				continue
			}
		}
		if len(selection.Models) == 0 && p.needsDriveLocked(account, selection) && p.driveRankLocked(account, now) == driveRankUnavailable {
			withoutDrive++
			continue
		}
		indices = append(indices, index)
	}
	if len(indices) == 0 && withoutDrive > 0 {
		return nil, ErrNoDriveAccount
	}
	if p.routingStrategy == "round-robin" {
		scope := selectionAccessScope(selection)
		channels := p.selectionChannelsLocked(selection)
		sort.Slice(indices, func(left, right int) bool {
			leftAccount, rightAccount := p.accounts[indices[left]], p.accounts[indices[right]]
			if diff := compareLastUsed(p.accountLastUsedLocked(scope, leftAccount.ID, channels), p.accountLastUsedLocked(scope, rightAccount.ID, channels)); diff != 0 {
				return diff < 0
			}
			return leftAccount.ID < rightAccount.ID
		})
		return indices, nil
	}
	sort.Slice(indices, func(left, right int) bool {
		return p.accounts[indices[left]].ID < p.accounts[indices[right]].ID
	})
	sort.SliceStable(indices, func(left, right int) bool {
		return p.accountRankLocked(p.accounts[indices[left]].ID) < p.accountRankLocked(p.accounts[indices[right]].ID)
	})
	return indices, nil
}

// recordSelectionUseLocked 更新账户在作用域与通道上的最近使用时刻及当前配额日请求数
func (p *AccountPool) recordSelectionUseLocked(selection AccountSelection, account *Account, channel Channel, usedAt time.Time) {
	scope := selectionAccessScope(selection)
	byPair := p.lastUsed[scope]
	if byPair == nil {
		byPair = make(map[channelUseKey]time.Time)
		p.lastUsed[scope] = byPair
	}
	byPair[channelUseKey{accountID: account.ID, channel: channel}] = usedAt
	if selection.ModelID != "" || selection.Method != "" {
		today := QuotaDayStart(usedAt)
		if !account.quotaDayStart.Equal(today) {
			account.quotaDayStart = today
			account.quotaDayRequests = 0
		}
		account.quotaDayRequests++
	}
}

// accountLastUsedLocked 返回账户在作用域可选通道中最早的最近使用时刻，读不到记录时返回零值
func (p *AccountPool) accountLastUsedLocked(scope string, accountID string, channels []Channel) time.Time {
	byPair := p.lastUsed[scope]
	if len(byPair) == 0 {
		return time.Time{}
	}
	if len(channels) == 0 {
		return byPair[channelUseKey{accountID: accountID, channel: ChannelPlayground}]
	}
	earliest := byPair[channelUseKey{accountID: accountID, channel: channels[0]}]
	for _, channel := range channels[1:] {
		if at := byPair[channelUseKey{accountID: accountID, channel: channel}]; compareLastUsed(at, earliest) < 0 {
			earliest = at
		}
	}
	return earliest
}

// compareLastUsed 比较两个最近使用时刻，零值表示未用过并排在最前
func compareLastUsed(left, right time.Time) int {
	switch {
	case left.IsZero() && right.IsZero():
		return 0
	case left.IsZero():
		return -1
	case right.IsZero():
		return 1
	default:
		return left.Compare(right)
	}
}

// accountRankLocked 返回账户在 ACCOUNT_ORDER 中的位置，未列出的账户排在最后
func (p *AccountPool) accountRankLocked(accountID string) int {
	if rank, listed := p.accountOrder[accountID]; listed {
		return rank
	}
	return math.MaxInt
}

// SetRoutingStrategy 设置账户轮询或优先填满策略
func (p *AccountPool) SetRoutingStrategy(strategy string) {
	p.mu.Lock()
	p.routingStrategy = strategy
	p.mu.Unlock()
}

// RoutingStrategy 返回当前账户调度策略（round-robin 或 fill-first）
func (p *AccountPool) RoutingStrategy() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.routingStrategy
}

// SetSessionCheck 设置认证失败后确认账户会话是否失效的检查
func (p *AccountPool) SetSessionCheck(check func(context.Context, *Account) error) {
	p.mu.Lock()
	p.sessionCheck = check
	p.mu.Unlock()
}

// SetPerAccountConcurrency 设置单账户并发槽位上限（须 >= 1）并唤醒等待中的请求
func (p *AccountPool) SetPerAccountConcurrency(limit int) {
	p.mu.Lock()
	p.perAccountConcurrency = limit
	p.notifyLocked()
	p.mu.Unlock()
}

// OrderCandidates 按当前策略排列候选账户而不推进轮询位置
func (p *AccountPool) OrderCandidates(accountIDs []string, modelAccessScope string) []string {
	if len(accountIDs) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	indices, _ := p.selectionIndicesLocked(AccountSelection{AllowedAccountIDs: accountIDs, ModelAccessScope: modelAccessScope})
	ordered := make([]string, 0, len(indices))
	for _, index := range indices {
		ordered = append(ordered, p.accounts[index].ID)
	}
	return ordered
}

// RoundRobinStandbyNext 判断 round-robin 下在本次取用首个热账户后，standbyID 是否会排在剩余热账户之前或并列最前
func (p *AccountPool) RoundRobinStandbyNext(selection AccountSelection, warmAvailable []string, standbyID string) bool {
	if standbyID == "" || len(warmAvailable) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.routingStrategy != "round-robin" {
		return false
	}
	if len(warmAvailable) == 1 {
		return true
	}
	scope := selectionAccessScope(selection)
	channels := p.selectionChannelsLocked(selection)
	standbyAt := p.accountLastUsedLocked(scope, standbyID, channels)
	nextWarmAt := p.accountLastUsedLocked(scope, warmAvailable[1], channels)
	return compareLastUsed(standbyAt, nextWarmAt) <= 0
}

func (p *AccountPool) setAccountState(accountID string, state AccountState, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return fmt.Errorf("账户不存在: %s", accountID)
	}
	if !account.Config.Enabled {
		account.State = AccountDisabled
	} else {
		account.State = state
	}
	account.stateMessage = strings.TrimSpace(reason)
	if state == AccountReady || state == AccountAuthRequired {
		account.authCheckedAt = time.Now().UTC()
	}
	p.notifyLocked()
	return nil
}

// EnabledAccounts 返回所有已启用账户的 ID
func (p *AccountPool) EnabledAccounts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.accounts))
	for _, account := range p.accounts {
		if account.Config.Enabled {
			ids = append(ids, account.ID)
		}
	}
	return ids
}

// UnusableAccounts 返回 accountIDs 中停用、需要重新登录或服务受限的账户，保持原顺序
func (p *AccountPool) UnusableAccounts(accountIDs []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var unusable []string
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account != nil && (!account.Config.Enabled || account.State == AccountAuthRequired || account.State == AccountRestricted) {
			unusable = append(unusable, accountID)
		}
	}
	return unusable
}

// MarkLoginExpiring 标记账户当前认证的续签材料已被 Google 拒绝，写入新认证后标记失效
func (p *AccountPool) MarkLoginExpiring(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[accountID]; account != nil {
		account.loginExpiringAt = account.authGeneration + 1
		p.notifyLocked()
	}
}

// InteractionModel 判断是否有账户按自己的目录与发送方式设置经 Interaction 接口发送该模型或 agent（图片保持内联）
func (p *AccountPool) InteractionModel(modelID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(p.accounts, func(account *Account) bool { return p.interactionRouteLocked(account, modelID) })
}

// SlotBusy 表示账户此刻没有空闲的普通槽位，取槽位的操作要等在途请求结束；账户不存在时为 false
func (p *AccountPool) SlotBusy(accountID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	return account != nil && (account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active >= p.perAccountConcurrency)
}

// Activity 返回账户是否存在活动租约或独占操作及最近使用时间
func (p *AccountPool) Activity(accountID string) (bool, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return false, time.Time{}
	}
	return account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0, account.LastUsed
}

// Changed 返回账户池下一次租约或状态变化时关闭的通道
func (p *AccountPool) Changed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

func (p *AccountPool) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// loadAccount 载入账户目录，catalogs 不为 nil 时保存本次载入已解析的目录缓存，内容与权益等级相同的账户共用一次解析
