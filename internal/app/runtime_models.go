package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Models 返回已启用通道可以提供的公开目录，生成服务未运行且目录为空时返回服务停止错误
func (service *trackedService) Models(context.Context) ([]aistudio.Model, error) {
	models := service.modelSnapshot()
	if len(models) == 0 && service.state.Load() != serviceRunning {
		return nil, service.stoppedError()
	}
	return service.withAliases(service.visibleModels(service.pool.PublicModels(models))), nil
}

// withAliases 把 MODEL_MAPPING 中目标在目录内的别名加入公开目录，字段取自目标模型，与目录 ID 同名的别名替换该条目，同名别名以先写的为准
func (service *trackedService) withAliases(models []aistudio.Model) []aistudio.Model {
	index := make(map[string]int, len(models))
	for i, model := range models {
		index[model.ID] = i
	}
	targets := slices.Clone(models)
	done := make(map[string]bool)
	for _, alias := range service.aliases() {
		if done[alias.Alias] {
			continue
		}
		done[alias.Alias] = true
		target, _, _ := aistudio.ApplyModelSuffix(alias.Model, aistudio.GenerationConfig{})
		model, ok := api.LookupPublicModel(targets, target)
		if !ok {
			continue
		}
		model.ID = alias.Alias
		if i, ok := index[alias.Alias]; ok {
			models[i] = model
			continue
		}
		index[alias.Alias] = len(models)
		models = append(models, model)
	}
	for _, group := range service.groups() {
		if done[group.Name] {
			continue
		}
		var template aistudio.Model
		found := false
		hasGenerate, hasCount := false, false
		for _, member := range group.Models {
			if service.modelUnavailable(member) != nil {
				continue
			}
			model, ok := api.LookupPublicModel(targets, member)
			if !ok {
				continue
			}
			if !found {
				template = model
				found = true
			}
			if slices.Contains(model.Methods, "generateContent") {
				hasGenerate = true
			}
			if slices.Contains(model.Methods, "countTokens") {
				hasCount = true
			}
		}
		if !found || (!hasGenerate && !hasCount) {
			continue
		}
		var methods []string
		if hasGenerate {
			methods = append(methods, "generateContent")
		}
		if hasCount {
			methods = append(methods, "countTokens")
		}
		template.Methods = methods
		done[group.Name] = true
		template.ID = group.Name
		if i, ok := index[group.Name]; ok {
			models[i] = template
			continue
		}
		index[group.Name] = len(models)
		models = append(models, template)
	}
	return models
}

// mappedModel 返回 MODEL_MAPPING 中别名映射到的模型名，别名带思考后缀时该后缀替换目标自带的后缀，不是别名时原样返回；完整名称不是别名时去掉末尾的 [1m] 再映射
func (service *trackedService) mappedModel(name string) string {
	if target, ok := service.resolveModelAlias(name); ok {
		return target
	}
	base, _ := aistudio.CutOneMillionContext(strings.TrimSpace(name))
	return base
}

// catalogModels 返回管理页使用的完整目录与各模型可用通道
func (service *trackedService) catalogModels() []aistudio.Model {
	return service.pool.CatalogModels(service.modelSnapshot())
}

func (service *trackedService) modelSnapshot() []aistudio.Model {
	service.modelsMu.RLock()
	models := append([]aistudio.Model{}, service.models...)
	service.modelsMu.RUnlock()
	return models
}

func (service *trackedService) publishModelAccess() {
	if service.lifecycle.Err() != nil {
		return
	}
	service.requests.publishAccounts(service.pool, service.store)
	service.requests.publish(api.AdminEvent{Type: "models", Data: map[string]any{"models": service.catalogModels()}})
}

type accountModelRefreshResult struct {
	accountID string
	models    []aistudio.Model
	err       error
	skipped   bool
}

// startModelCatalogRefresh 刷新目录缓存缺失或已满 accountStateRefreshInterval 的账户目录并持续处理失败目录
func (service *trackedService) startModelCatalogRefresh(ctx context.Context) (<-chan error, <-chan struct{}, <-chan struct{}) {
	ready := make(chan error, 1)
	synced := make(chan struct{})
	done := make(chan struct{})
	accountIDs := service.modelCatalogAccountIDs()
	cached := len(accountIDs)
	accountIDs = service.staleCatalogAccountIDs(accountIDs)
	cached -= len(accountIDs)
	round := service.beginCatalogRound()
	go func() {
		defer close(done)
		startedAt := time.Now()
		firstReady := false
		synchronized := 0
		refreshed := 0
		var failures aistudio.GroupedErrors
		authRequiredBefore := service.authRequiredAccountIDs()
		for result := range service.refreshAccountModelCatalogs(ctx, accountIDs, false) {
			if result.err != nil {
				failures.Add(result.accountID, result.err)
				continue
			}
			synchronized++
			if len(result.models) == 0 {
				continue
			}
			refreshed++
			if ctx.Err() == nil {
				service.applyCachedModelCatalog()
				service.publishModelAccess()
			}
			if !firstReady && ctx.Err() == nil {
				ready <- nil
				firstReady = true
			}
		}
		if !firstReady {
			launchErr := ctx.Err()
			if launchErr == nil && len(failures) > 0 {
				launchErr = failures.Join(aistudio.AccountError)
			}
			if launchErr == nil {
				launchErr = aistudio.ErrNoEligibleAccount
			}
			ready <- launchErr
		}
		close(ready)
		close(synced)
		service.endCatalogRound(round)
		if ctx.Err() != nil {
			return
		}
		if !maps.Equal(service.authRequiredAccountIDs(), authRequiredBefore) {
			service.publishModelAccess()
		}
		service.requests.log("service", "INFO", "模型目录后台同步完成",
			"cached_accounts", cached, "synced_accounts", synchronized, "nonempty_accounts", refreshed,
			"models", len(service.modelSnapshot()), "retry_accounts", service.pendingModelRetryCount(), "duration", time.Since(startedAt))
		service.retryModelCatalogs(ctx, startedAt)
	}()
	return ready, synced, done
}

// modelCatalogAccountIDs 返回读取目录的就绪、正忙与冷却中的启用账户，权益高的在前，同权益按 ID 排列
func (service *trackedService) modelCatalogAccountIDs() []string {
	statuses := service.pool.Status()
	accountIDs := make([]string, 0, len(statuses))
	for _, status := range statuses {
		if status.Enabled && (status.State == aistudio.AccountReady || status.State == aistudio.AccountBusy || status.State == aistudio.AccountCooldown) {
			accountIDs = append(accountIDs, status.ID)
		}
	}
	sort.Strings(accountIDs)
	return service.pool.ByBenefitTier(accountIDs)
}

// staleCatalogAccountIDs 筛出 accountIDs 中需要重新读取目录的账户
// 包括无目录缓存、上次同步已满 accountStateRefreshInterval，或与隐藏模型探测开关不一致者
func (service *trackedService) staleCatalogAccountIDs(accountIDs []string) []string {
	now := time.Now()
	fresh := make(map[string]bool)
	discoverHidden := service.isDiscoverHiddenModels()
	for _, status := range service.pool.Status() {
		fresh[status.ID] = len(status.Models) > 0 && now.Sub(status.CatalogSyncedAt) < accountStateRefreshInterval &&
			status.HiddenDiscovered == discoverHidden && (discoverHidden || status.HiddenModels == 0)
	}
	return slices.DeleteFunc(accountIDs, func(accountID string) bool { return fresh[accountID] })
}

// refreshAccountModelCatalogs 同步账户目录并按完成顺序发出结果：还没有目录的账户并发载入页面，已有目录的账户逐个载入
func (service *trackedService) refreshAccountModelCatalogs(
	ctx context.Context,
	accountIDs []string,
	pendingOnly bool,
) <-chan accountModelRefreshResult {
	results := make(chan accountModelRefreshResult, len(accountIDs))
	refresh := func(accountID string) {
		if pendingOnly && !service.modelRetryPending(accountID) {
			results <- accountModelRefreshResult{accountID: accountID, skipped: true}
			return
		}
		models, err := service.refreshAccountModelCatalog(ctx, accountID, pendingOnly)
		results <- accountModelRefreshResult{accountID: accountID, models: models, err: err}
	}
	catalogued := make(map[string]bool)
	for _, status := range service.pool.Status() {
		catalogued[status.ID] = len(status.Models) > 0
	}
	var refreshes sync.WaitGroup
	var known []string
	for _, accountID := range accountIDs {
		if catalogued[accountID] {
			known = append(known, accountID)
			continue
		}
		refreshes.Go(func() { refresh(accountID) })
	}
	refreshes.Go(func() {
		for _, accountID := range known {
			refresh(accountID)
		}
	})
	go func() {
		refreshes.Wait()
		close(results)
	}()
	return results
}

// refreshAccountModelCatalog 以账户页面响应同步权益与模型目录，reload 为 true 时强制重载页面
// 失败或目录为空时登记 30 秒后重试（出口地区不受支持除外）
func (service *trackedService) refreshAccountModelCatalog(ctx context.Context, accountID string, reload bool) ([]aistudio.Model, error) {
	requestCtx, cancel := service.lifecycleRequestContext(ctx)
	defer cancel()
	models, err := service.catalog.RefreshAccountModels(requestCtx, accountID, reload)
	service.modelRetriesMu.Lock()
	if err != nil {
		if errors.Is(err, camoufoxnative.ErrRegionNotSupported) {
			delete(service.modelRetries, accountID)
		} else if ctx.Err() == nil {
			service.modelRetries[accountID] = struct{}{}
		}
		service.modelRetriesMu.Unlock()
		if ctx.Err() == nil {
			service.requests.log(accountID, "WARN", "模型目录同步失败", "error", err)
		}
		return nil, err
	}
	if len(models) == 0 {
		service.modelRetries[accountID] = struct{}{}
	} else {
		delete(service.modelRetries, accountID)
	}
	service.modelRetriesMu.Unlock()
	if len(models) == 0 && ctx.Err() == nil {
		service.requests.log(accountID, "WARN", "模型目录为空，等待重新同步")
	}
	return models, nil
}

func (service *trackedService) applyCachedModelCatalog() {
	service.replaceModelSnapshot(service.catalog.CachedModels())
	service.lifecycleMu.Lock()
	state := service.state.Load()
	dataContext := service.dataContext
	running := state == serviceRunning && dataContext != nil && dataContext.Err() == nil
	service.lifecycleMu.Unlock()
	if running {
		service.workers.StartPrewarm(dataContext)
	}
}

func (service *trackedService) SetAPIKeyAccounts(accounts map[string][]string) {
	service.pool.SetAPIKeyAccounts(accounts)
}

// ApplyCapacity 让容量设置作用于后续调度，常驻 Worker 数调高时补足预热
func (service *trackedService) ApplyCapacity(warmTarget int, maxActive int, startupConcurrency int, perAccountConcurrency int) {
	service.pool.SetPerAccountConcurrency(perAccountConcurrency)
	service.workers.SetCapacity(warmTarget, maxActive, startupConcurrency)
	service.lifecycleMu.Lock()
	dataContext := service.dataContext
	running := service.state.Load() == serviceRunning && dataContext != nil && dataContext.Err() == nil
	service.lifecycleMu.Unlock()
	if running && len(service.workers.WarmAccountIDs()) < warmTarget {
		service.workers.StartPrewarm(dataContext)
	}
}

func (service *trackedService) syncAccountModels(ctx context.Context, accountID string) ([]aistudio.Model, error) {
	models, err := service.refreshAccountModelCatalog(ctx, accountID, false)
	service.modelSyncMu.Lock()
	service.applyCachedModelCatalog()
	service.modelSyncMu.Unlock()
	return models, err
}

// verifyAccount 在服务生命周期中同步账户目录并发一次生成请求核对验证状态，刷新目录快照并发布状态
func (service *trackedService) verifyAccount(ctx context.Context, accountID string) error {
	requestCtx, cancel := service.lifecycleRequestContext(ctx)
	defer cancel()
	var err error
	if verifier, ok := service.catalog.(interface {
		VerifyAccount(context.Context, string) error
	}); ok {
		err = verifier.VerifyAccount(requestCtx, accountID)
	} else {
		_, err = service.refreshAccountModelCatalog(requestCtx, accountID, true)
	}
	service.modelSyncMu.Lock()
	service.applyCachedModelCatalog()
	service.modelSyncMu.Unlock()
	service.publishModelAccess()
	return err
}

// retryModelCatalogs 启动 24 小时账户状态巡检、30 秒目录失败重试与 10 分钟到期资源回收
// 到期资源在循环启动时先立即清理一次
func (service *trackedService) retryModelCatalogs(ctx context.Context, startedAt time.Time) {
	var patrol sync.WaitGroup
	defer patrol.Wait()
	patrol.Go(func() { service.patrolAccountStates(ctx, startedAt) })
	service.reclaimExpiredResources(ctx)
	ticker := time.NewTicker(modelCatalogRetryInterval)
	defer ticker.Stop()
	reclaimTicker := time.NewTicker(idleResourceReclaimInterval)
	defer reclaimTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-reclaimTicker.C:
			service.reclaimExpiredResources(ctx)
		case <-ticker.C:
			if !service.retryAccountModelCatalogs(ctx) {
				return
			}
		}
	}
}

// reclaimExpiredResources 删除到期的内联附件、上传文件、生成视频与 Live 续接绑定，失败的留待下一轮
func (service *trackedService) reclaimExpiredResources(ctx context.Context) {
	if err := service.catalog.ReclaimExpiredResources(ctx); err != nil && ctx.Err() == nil {
		service.requests.log("service", "WARN", "到期资源删除失败", "error", err)
	}
}

// patrolAccountStates 自 startedAt 起每 24 小时开始一轮账户状态巡检，请求缺少模型时排定的一轮立即开始，下一轮从最近一轮开始时计时
func (service *trackedService) patrolAccountStates(ctx context.Context, startedAt time.Time) {
	service.catalogRoundMu.Lock()
	service.catalogRoundAt = startedAt
	service.catalogRoundMu.Unlock()
	defer func() {
		service.catalogRoundMu.Lock()
		service.catalogRoundAt = time.Time{}
		select {
		case <-service.catalogRoundWake:
		default:
		}
		service.catalogRoundMu.Unlock()
	}()
	timer := time.NewTimer(time.Until(startedAt.Add(accountStateRefreshInterval)))
	defer timer.Stop()
	for {
		read := ""
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case read = <-service.catalogRoundWake:
		}
		round := time.Now()
		done := service.beginCatalogRound()
		service.catalogRoundMu.Lock()
		service.catalogRoundAt = round
		service.catalogRoundMu.Unlock()
		service.refreshAccountStates(ctx, read)
		service.endCatalogRound(done)
		timer.Reset(time.Until(round.Add(accountStateRefreshInterval)))
	}
}

// catalogModelID 返回请求模型在实时目录中的正式 ID；目录中没有该模型时先等 awaitCatalogModel 再查找
func (service *trackedService) catalogModelID(ctx context.Context, model string) string {
	if service.pool.MissingModel(model) {
		service.awaitCatalogModel(ctx, model)
	}
	return service.pool.CanonicalModelID(model)
}

// missingModelProbe 是为目录中缺少的一个模型名重新读取账户目录的开始时间，done 在读完时关闭
type missingModelProbe struct {
	at   time.Time
	done chan struct{}
}

// awaitCatalogModel 等目录出现 model、账户目录读取结束或等满 REQUEST_TIMEOUT，同一模型名 missingModelCatalogInterval 内只读取一次，missingModelProbeReuse 内已为其他模型名开始的读取直接共用
// 约束：读取不随发起请求取消，由 refreshAccountState 的 REQUEST_TIMEOUT 与服务生命周期结束
func (service *trackedService) awaitCatalogModel(ctx context.Context, model string) {
	now := time.Now()
	service.catalogRoundMu.Lock()
	probe, probed := service.missingModelProbes[model]
	switch {
	case probed && now.Sub(probe.at) < missingModelCatalogInterval:
	case now.Sub(service.lastMissingModelProbe.at) < missingModelProbeReuse:
		probe = service.lastMissingModelProbe
	default:
		maps.DeleteFunc(service.missingModelProbes, func(_ string, probe missingModelProbe) bool {
			return now.Sub(probe.at) >= missingModelCatalogInterval
		})
		probe = missingModelProbe{at: now, done: make(chan struct{})}
		service.missingModelProbes[model], service.lastMissingModelProbe = probe, probe
		go service.probeMissingModel(context.WithoutCancel(ctx), model, probe.done)
	}
	service.catalogRoundMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, service.requestTimeout())
	defer cancel()
	for {
		changed := service.pool.Changed()
		if !service.pool.MissingModel(model) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-probe.done:
			return
		case <-changed:
		}
	}
}

// probeMissingModel 重新读取一个权益最高的账户的目录后关闭 done，同权益账户中先读有空闲槽位的，都没有时等第一个空闲
// 读到 model 或距上一轮目录读取满 missingModelCatalogInterval 时，让巡检循环在后台为其余账户读一轮
func (service *trackedService) probeMissingModel(ctx context.Context, model string, done chan struct{}) {
	read, busy := "", ""
	for _, accountID := range service.highestTierAccountIDs() {
		refresh, err := service.refreshAccountState(ctx, accountID, false)
		if refresh.Skipped {
			busy = cmp.Or(busy, accountID)
		} else if err == nil {
			read = accountID
			break
		}
	}
	if read == "" && busy != "" {
		if _, err := service.refreshAccountState(ctx, busy, true); err == nil {
			read = busy
		}
	}
	close(done)
	service.catalogRoundMu.Lock()
	stale := !service.catalogRoundAt.IsZero() && time.Since(service.catalogRoundAt) >= missingModelCatalogInterval
	service.catalogRoundMu.Unlock()
	if stale || !service.pool.MissingModel(model) {
		select {
		case service.catalogRoundWake <- read:
		default:
		}
	}
}

// highestTierAccountIDs 返回可读取目录的账户中权益最高的一档
func (service *trackedService) highestTierAccountIDs() []string {
	tiers := make(map[string]string)
	for _, status := range service.pool.Status() {
		tiers[status.ID] = status.BenefitTier
	}
	accountIDs := service.modelCatalogAccountIDs()
	return slices.DeleteFunc(accountIDs, func(accountID string) bool { return tiers[accountID] != tiers[accountIDs[0]] })
}

// awaitCatalogSync 在进行中的一轮目录读取还有启用账户没有目录时，等到账户池变化或这一轮结束并返回 true；没有这样的一轮或 ctx 结束时返回 false
func (service *trackedService) awaitCatalogSync(ctx context.Context) bool {
	changed := service.pool.Changed()
	service.catalogRoundMu.Lock()
	done := service.catalogRoundDone
	service.catalogRoundMu.Unlock()
	if done == nil || !slices.ContainsFunc(service.pool.Status(), func(status aistudio.AccountStatus) bool {
		return status.Enabled && len(status.Models) == 0
	}) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-done:
	case <-changed:
	}
	return true
}

// beginCatalogRound 登记一轮进行中的目录读取，返回这一轮结束时由 endCatalogRound 关闭的通道
func (service *trackedService) beginCatalogRound() chan struct{} {
	service.catalogRoundMu.Lock()
	defer service.catalogRoundMu.Unlock()
	service.catalogRoundDone = make(chan struct{})
	return service.catalogRoundDone
}

// endCatalogRound 结束 done 对应的一轮目录读取并关闭通道以放行等待请求
func (service *trackedService) endCatalogRound(done chan struct{}) {
	service.catalogRoundMu.Lock()
	if service.catalogRoundDone == done {
		service.catalogRoundDone = nil
		close(done)
	}
	service.catalogRoundMu.Unlock()
}

// refreshAccountStates 逐个重新载入 read 以外的启用账户的页面读取权益与模型目录，没有空闲槽位或正在冷却的账户在本轮最后等到槽位空闲再读
func (service *trackedService) refreshAccountStates(ctx context.Context, read string) {
	var busy []string
	for _, accountID := range service.modelCatalogAccountIDs() {
		if ctx.Err() != nil {
			return
		}
		if accountID == read {
			continue
		}
		if refresh, _ := service.refreshAccountState(ctx, accountID, false); refresh.Skipped {
			busy = append(busy, accountID)
		}
	}
	for _, accountID := range busy {
		if ctx.Err() != nil {
			return
		}
		_, _ = service.refreshAccountState(ctx, accountID, true)
	}
}

// refreshAccountState 重新载入账户页面读取权益与模型目录，失败或变化时发布账户与模型事件并记录日志，失败的账户登记 30 秒后重试目录（出口地区不受支持除外）
func (service *trackedService) refreshAccountState(ctx context.Context, accountID string, wait bool) (aistudio.AccountRefresh, error) {
	requestCtx, cancel := service.lifecycleRequestContext(ctx)
	defer cancel()
	refresh, err := service.catalog.RefreshAccountState(requestCtx, accountID, wait)
	if ctx.Err() != nil || refresh.Skipped {
		return refresh, err
	}
	if err != nil {
		service.modelRetriesMu.Lock()
		if errors.Is(err, camoufoxnative.ErrRegionNotSupported) {
			delete(service.modelRetries, accountID)
		} else {
			service.modelRetries[accountID] = struct{}{}
		}
		service.modelRetriesMu.Unlock()
		service.publishModelAccess()
		service.requests.log(accountID, "WARN", "账户状态刷新失败", "error", err)
		return refresh, err
	}
	if refresh.PreviousTier == refresh.Tier && !refresh.ModelsChanged {
		return refresh, nil
	}
	service.modelSyncMu.Lock()
	service.applyCachedModelCatalog()
	service.modelSyncMu.Unlock()
	service.publishModelAccess()
	var changes []any
	if refresh.PreviousTier != refresh.Tier {
		changes = append(changes, "tier", fmt.Sprintf("%s → %s", refresh.PreviousTier, refresh.Tier))
	}
	if refresh.ModelsChanged {
		changes = append(changes, "models", fmt.Sprintf("%d → %d", refresh.PreviousModels, refresh.Models))
	}
	service.requests.log(accountID, "INFO", "账户状态已更新", changes...)
	return refresh, nil
}

// refreshContext 返回后台状态刷新使用的上下文：服务运行中优先使用 dataContext，未启动时回退 lifecycle
func (service *trackedService) refreshContext() context.Context {
	service.lifecycleMu.Lock()
	ctx := service.dataContext
	service.lifecycleMu.Unlock()
	if ctx != nil {
		return ctx
	}
	return service.lifecycle
}

// refreshAccountStateAfterShortQuota 在账户收到不带详情的 429 后于后台刷新一次权益与目录，同一账户在节流间隔内只触发一次
func (service *trackedService) refreshAccountStateAfterShortQuota(accountID string) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || service.catalog == nil {
		return
	}
	ctx := service.refreshContext()
	if ctx == nil || ctx.Err() != nil {
		return
	}
	interval := service.shortQuotaRefreshInterval
	if interval <= 0 {
		interval = defaultShortQuotaRefreshInterval
	}
	now := time.Now()
	service.shortQuotaRefreshMu.Lock()
	if service.shortQuotaRefreshAt == nil {
		service.shortQuotaRefreshAt = make(map[string]time.Time)
	}
	if last, ok := service.shortQuotaRefreshAt[accountID]; ok && now.Sub(last) < interval {
		service.shortQuotaRefreshMu.Unlock()
		return
	}
	service.shortQuotaRefreshAt[accountID] = now
	service.shortQuotaRefreshMu.Unlock()
	service.shortQuotaRefreshes.Add(1)
	go func() {
		defer service.shortQuotaRefreshes.Done()
		_, _ = service.refreshAccountState(ctx, accountID, true)
	}()
}

func (service *trackedService) retryAccountModelCatalogs(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	accountIDs := service.pendingModelRetryIDs()
	authRequiredBefore := service.authRequiredAccountIDs()
	for result := range service.refreshAccountModelCatalogs(ctx, accountIDs, true) {
		if ctx.Err() != nil {
			return false
		}
		if !result.skipped && result.err == nil && len(result.models) > 0 {
			service.applyCachedModelCatalog()
			service.publishModelAccess()
			service.requests.log(result.accountID, "INFO", "模型目录已更新", "models", len(result.models))
		}
	}
	authChanged := !maps.Equal(service.authRequiredAccountIDs(), authRequiredBefore)
	if authChanged {
		service.publishModelAccess()
	}
	return true
}

func (service *trackedService) removeAccountModelRetry(accountID string) {
	service.modelRetriesMu.Lock()
	delete(service.modelRetries, accountID)
	service.modelRetriesMu.Unlock()
}

// pendingModelRetryIDs 清理失效账户并返回当前可同步的重试任务
func (service *trackedService) pendingModelRetryIDs() []string {
	states := make(map[string]aistudio.AccountState)
	for _, status := range service.pool.Status() {
		if status.Enabled {
			states[status.ID] = status.State
		}
	}
	service.modelRetriesMu.Lock()
	accountIDs := make([]string, 0, len(service.modelRetries))
	for accountID := range service.modelRetries {
		switch states[accountID] {
		case aistudio.AccountReady, aistudio.AccountBusy:
			accountIDs = append(accountIDs, accountID)
		case aistudio.AccountCooldown:
		default:
			delete(service.modelRetries, accountID)
		}
	}
	service.modelRetriesMu.Unlock()
	sort.Strings(accountIDs)
	return accountIDs
}

func (service *trackedService) pendingModelRetryCount() int {
	service.pendingModelRetryIDs()
	service.modelRetriesMu.Lock()
	pending := len(service.modelRetries)
	service.modelRetriesMu.Unlock()
	return pending
}

func (service *trackedService) modelRetryPending(accountID string) bool {
	service.modelRetriesMu.Lock()
	_, pending := service.modelRetries[accountID]
	service.modelRetriesMu.Unlock()
	return pending
}

func (service *trackedService) authRequiredAccountIDs() map[string]struct{} {
	accountIDs := make(map[string]struct{})
	for _, status := range service.pool.Status() {
		if status.State == aistudio.AccountAuthRequired {
			accountIDs[status.ID] = struct{}{}
		}
	}
	return accountIDs
}

func (service *trackedService) replaceModelSnapshot(models []aistudio.Model) {
	service.modelsMu.Lock()
	service.models = append([]aistudio.Model(nil), models...)
	service.modelsMu.Unlock()
}

// changeModels 原子登记影响模型目录的账户变化
func (service *trackedService) changeModels(update func() error) error {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	err := update()
	service.modelRevision++
	return err
}

// SyncModels 合并刷新已登记的模型目录变化
func (service *trackedService) SyncModels(ctx context.Context) error {
	service.modelSyncMu.Lock()
	defer service.modelSyncMu.Unlock()
	return service.syncPendingModels(ctx)
}

// syncPendingModels 刷新当前生命周期内尚未提交的模型变化；调用方必须持有 modelSyncMu
func (service *trackedService) syncPendingModels(ctx context.Context) error {
	service.lifecycleMu.Lock()
	state := service.state.Load()
	if state == serviceLaunching {
		service.lifecycleMu.Unlock()
		return nil
	}
	if state != serviceRunning {
		service.lifecycleMu.Unlock()
		service.replaceModelSnapshot(service.catalog.CachedModels())
		service.applyModelRevision(service.currentModelRevision())
		return nil
	}
	dataContext := service.dataContext
	service.lifecycleMu.Unlock()
	for {
		modelRevision, modelApplied := service.modelRevisions()
		if modelApplied >= modelRevision {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dataContext.Err(); err != nil {
			return err
		}
		service.replaceModelSnapshot(service.catalog.CachedModels())
		service.applyModelRevision(modelRevision)
	}
	service.lifecycleMu.Lock()
	running := service.state.Load() == serviceRunning && service.dataContext == dataContext
	service.lifecycleMu.Unlock()
	if running {
		service.workers.StartPrewarm(dataContext)
	}
	return nil
}

func (service *trackedService) currentModelRevision() uint64 {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	return service.modelRevision
}

func (service *trackedService) modelRevisions() (uint64, uint64) {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	return service.modelRevision, service.modelApplied
}

// applyModelRevision 单调推进已提交的模型目录版本号
func (service *trackedService) applyModelRevision(revision uint64) {
	service.modelChangeMu.Lock()
	if service.modelApplied < revision {
		service.modelApplied = revision
	}
	service.modelChangeMu.Unlock()
}
