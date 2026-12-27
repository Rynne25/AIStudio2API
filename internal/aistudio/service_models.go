package aistudio

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

func (s *PooledService) Models(ctx context.Context) ([]Model, error) {
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		return s.modelsForLease(ctx, lease, false)
	}
	statuses := s.pool.Status()
	targets := make([]AccountStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.Enabled && (status.State == AccountReady || status.State == AccountBusy) {
			targets = append(targets, status)
		}
	}
	var lists [][]Model
	available := 0
	var failures GroupedErrors
	for _, result := range s.refreshModelCatalogs(ctx, targets) {
		lists = append(lists, result.models)
		if result.available {
			available++
		}
		if result.err != nil {
			failures.Add(result.accountID, result.err)
		}
	}
	if ctx.Err() != nil {
		failures.Add("", ctx.Err())
	}
	if available == 0 {
		if len(failures) > 0 {
			return nil, failures.Join(AccountError)
		}
		return nil, ErrNoEligibleAccount
	}
	return mergeModels(lists...), nil
}

// RefreshAccountModels 占用指定账户的一个普通槽位刷新其权益与模型目录，不受账户启用、调度状态与冷却限制；reload 为 true 时重新载入账户页面
func (s *PooledService) RefreshAccountModels(ctx context.Context, accountID string, reload bool) ([]Model, error) {
	accountID = strings.TrimSpace(accountID)
	enter := s.refreshSteps(ctx, accountID, true)
	lease, err := s.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID, anyState: true})
	if err != nil {
		return nil, err
	}
	enter(AccountStepCatalog)
	models, requestErr := s.modelsForLease(ContextWithAccountLease(ctx, lease), lease, reload)
	releaseErr := lease.Release()
	if requestErr != nil {
		return nil, fmt.Errorf("刷新模型目录: %w", errors.Join(requestErr, releaseErr))
	}
	if releaseErr != nil {
		return models, fmt.Errorf("释放模型目录租约: %w", releaseErr)
	}
	return models, nil
}

// AccountRefresh 为一次账户状态刷新前后的权益与模型数，ModelsChanged 表示该账户的目录条目有变化
type AccountRefresh struct {
	PreviousTier   BenefitTier
	Tier           BenefitTier
	PreviousModels int
	Models         int
	ModelsChanged  bool
	Skipped        bool
}

// RefreshAccountState 重新载入账户页面读取权益与模型目录，登录失效时标记需要登录
// - 因上游要求验证而受限的账户在常驻 Worker 页面读目录后，追加一次最小生成请求核对状态
// - wait 为 true 时等待该账户的一个普通槽位且忽略调度状态，否则仅使用就绪账户的空闲槽位
func (s *PooledService) RefreshAccountState(ctx context.Context, accountID string, wait bool) (AccountRefresh, error) {
	accountID = strings.TrimSpace(accountID)
	enter := s.refreshSteps(ctx, accountID, wait)
	var lease *AccountLease
	var err error
	if wait {
		lease, err = s.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID, anyState: true})
	} else {
		lease, _, err = s.pool.TryAcquireFor(ctx, AccountSelection{AccountID: accountID})
	}
	if lease == nil {
		return AccountRefresh{Skipped: err == nil}, err
	}
	account := lease.Account()
	s.pool.mu.Lock()
	refresh := AccountRefresh{PreviousTier: account.BenefitTier, PreviousModels: len(account.Models)}
	previous := slices.Clone(account.Models)
	s.pool.mu.Unlock()
	catalogCtx := ctx
	if s.pool.verificationRestricted(accountID) {
		catalogCtx = ContextWithResidentCatalog(ctx)
	}
	enter(AccountStepCatalog)
	models, err := s.modelsForLease(ContextWithAccountLease(catalogCtx, lease), lease, true)
	if err == nil && s.pool.verificationRestricted(accountID) {
		enter(AccountStepVerifying)
		verifyCtx, cancel := context.WithTimeout(ctx, accountVerificationTimeout)
		err = verificationTimeout(ctx, verifyCtx, AccountStepVerifying, s.checkAccountVerification(verifyCtx, lease))
		cancel()
	}
	if err != nil {
		return refresh, errors.Join(err, lease.Release())
	}
	s.pool.mu.Lock()
	refresh.Tier = account.BenefitTier
	refresh.ModelsChanged = !reflect.DeepEqual(previous, account.Models)
	s.pool.mu.Unlock()
	refresh.Models = len(models)
	return refresh, lease.Release()
}

type refreshStepsContextKey struct{}

// ContextWithRefreshSteps 让账户刷新与目录同步在进入每一步时调用 report，index 从 1 开始，total 为这次操作的步数
func ContextWithRefreshSteps(ctx context.Context, report func(step AccountStep, index, total int)) context.Context {
	return context.WithValue(ctx, refreshStepsContextKey{}, report)
}

// refreshSteps 返回向 ctx 中的步骤回调报告进入一步的函数；wait 为 true 且账户没有空闲槽位时先报告等待在途请求
// 步数为读取目录一步，加上等待与因要求验证而受限时的核对各一步
func (s *PooledService) refreshSteps(ctx context.Context, accountID string, wait bool) func(AccountStep) {
	report, _ := ctx.Value(refreshStepsContextKey{}).(func(AccountStep, int, int))
	if report == nil {
		return func(AccountStep) {}
	}
	waiting := wait && s.pool.SlotBusy(accountID)
	steps, done := 1, 0
	if waiting {
		steps++
	}
	if s.pool.verificationRestricted(accountID) {
		steps++
	}
	enter := func(step AccountStep) {
		done++
		report(step, done, max(steps, done))
	}
	if waiting {
		enter(AccountStepWaiting)
	}
	return enter
}

// accountVerificationTimeout 是一次验证核对从等待槽位、读取目录到生成请求结束的最长用时
var accountVerificationTimeout = 3 * time.Minute

// AccountVerificationTimeoutError 表示验证核对停在 Step 这一步，到 Limit 仍没有结果
type AccountVerificationTimeoutError struct {
	Step  AccountStep
	Limit time.Duration
}

func (e *AccountVerificationTimeoutError) Error() string {
	switch e.Step {
	case AccountStepWaiting:
		return fmt.Sprintf("核对验证状态 %d 分钟没有结果：一直在等这个账户的在途请求结束", int(e.Limit.Minutes()))
	case AccountStepCatalog:
		return fmt.Sprintf("核对验证状态 %d 分钟没有结果：账户页面一直没有载入完成", int(e.Limit.Minutes()))
	}
	return fmt.Sprintf("核对验证状态 %d 分钟没有结果：核对用的生成请求一直没有返回", int(e.Limit.Minutes()))
}

// verificationTimeout 在 bounded 到期而 parent 仍有效时把 err 换成停在 step 的 AccountVerificationTimeoutError
func verificationTimeout(parent context.Context, bounded context.Context, step AccountStep, err error) error {
	if err != nil && parent.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
		return &AccountVerificationTimeoutError{Step: step, Limit: accountVerificationTimeout}
	}
	return err
}

// VerifyAccount 占用指定账户的一个普通槽位同步目录并发一次最小生成请求核对验证状态，正常时解除受限、上游要求验证时标为需要验证
// 整个核对以 accountVerificationTimeout 为限，到期时返回停在哪一步的 AccountVerificationTimeoutError
func (s *PooledService) VerifyAccount(ctx context.Context, accountID string) error {
	accountID = strings.TrimSpace(accountID)
	enter := s.verifySteps(ctx, accountID)
	verifyCtx, cancel := context.WithTimeout(ctx, accountVerificationTimeout)
	defer cancel()
	lease, err := s.pool.AcquireFor(verifyCtx, AccountSelection{AccountID: accountID, anyState: true})
	if err != nil {
		return verificationTimeout(ctx, verifyCtx, AccountStepWaiting, err)
	}
	enter(AccountStepCatalog)
	step := AccountStepCatalog
	_, err = s.modelsForLease(ContextWithAccountLease(ContextWithResidentCatalog(verifyCtx), lease), lease, true)
	if err == nil {
		enter(AccountStepVerifying)
		step = AccountStepVerifying
		err = s.checkAccountVerification(verifyCtx, lease)
	}
	return errors.Join(verificationTimeout(ctx, verifyCtx, step, err), lease.Release())
}

// verifySteps 返回验证核对流程的步骤报告函数，总步数包含目录读取、生成核对以及等待在途请求
func (s *PooledService) verifySteps(ctx context.Context, accountID string) func(AccountStep) {
	report, _ := ctx.Value(refreshStepsContextKey{}).(func(AccountStep, int, int))
	if report == nil {
		return func(AccountStep) {}
	}
	waiting := s.pool.SlotBusy(accountID)
	steps, done := 2, 0
	if waiting {
		steps++
	}
	enter := func(step AccountStep) {
		done++
		report(step, done, max(steps, done))
	}
	if waiting {
		enter(AccountStepWaiting)
	}
	return enter
}

// checkAccountVerification 在租约内以目录选出的大额度低价对话模型发起最小生成请求核对验证状态
// - 首次遇上游 403/code 7 拒绝时同账户重试一次；成功则解除受限
// - 上游仍拒绝账户时按对应原因保持受限，其余失败保持受限并返回原错误
func (s *PooledService) checkAccountVerification(ctx context.Context, lease *AccountLease) error {
	accountID := lease.Account().ID
	model, err := s.pool.VerificationModel(accountID)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		err = s.verificationGeneration(ctx, lease, model)
		if _, rejected := AccountRejectionCooldown(err); !rejected {
			break
		}
	}
	if denial := RestrictionDenial(err); denial != nil {
		return s.pool.MarkRestricted(accountID, denial)
	}
	if err != nil {
		return err
	}
	return s.pool.clearRestriction(accountID)
}

// verificationGeneration 在租约内以 model 发一次最小生成请求并读完响应，返回生成或读取中的错误
func (s *PooledService) verificationGeneration(ctx context.Context, lease *AccountLease, model string) error {
	events, err := s.Generate(ContextWithAccountLease(ctx, lease), GenerateRequest{
		Model: model, AccountID: lease.Account().ID, Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "Hi"}}}},
	})
	if err != nil {
		return err
	}
	for event := range events {
		if event.Kind == EventError {
			err = event.Err
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// CachedModels 返回启用账户最近同步目录的并集
func (s *PooledService) CachedModels() []Model {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	lists := make([][]Model, 0, len(s.pool.accounts)+1)
	var common []Model
	sameShared := true
	for _, account := range s.pool.accounts {
		if account != nil && account.Config.Enabled && len(account.Models) > 0 {
			lists = append(lists, account.Models)
			if common == nil {
				common = account.Models
			} else if len(account.Models) != len(common) || &account.Models[0] != &common[0] {
				sameShared = false
			}
		}
	}
	buildOnly := s.pool.buildOnlyModelsLocked()
	if len(buildOnly) == 0 && len(common) > 0 && sameShared && isSharedModelSlice(common) {
		return common
	}
	return mergeModels(append(lists, buildOnly)...)
}

type accountModelsResult struct {
	accountID string
	models    []Model
	available bool
	err       error
}

// modelCatalogRefreshConcurrency 是同时刷新模型目录的账户数上限
const modelCatalogRefreshConcurrency = 32

// refreshModelCatalogs 并发刷新各账户的模型目录，结果按 statuses 的顺序排列
func (s *PooledService) refreshModelCatalogs(ctx context.Context, statuses []AccountStatus) []accountModelsResult {
	results := make([]accountModelsResult, len(statuses))
	limit := make(chan struct{}, modelCatalogRefreshConcurrency)
	var refreshes sync.WaitGroup
	for index, status := range statuses {
		limit <- struct{}{}
		refreshes.Go(func() {
			defer func() { <-limit }()
			results[index] = s.modelsForStatus(ctx, status)
		})
	}
	refreshes.Wait()
	return results
}

func (s *PooledService) modelsForStatus(ctx context.Context, status AccountStatus) accountModelsResult {
	cached := s.cachedModels(status.ID)
	if status.State == AccountBusy {
		if len(cached) > 0 {
			return accountModelsResult{models: cached, available: true}
		}
		return accountModelsResult{accountID: status.ID, err: errors.New("正在使用且没有缓存模型目录")}
	}
	lease, err := s.pool.AcquireFor(ctx, AccountSelection{AccountID: status.ID})
	if err != nil {
		return accountModelsResult{
			accountID: status.ID, models: cached, available: len(cached) > 0,
			err: fmt.Errorf("获取模型目录租约: %w", err),
		}
	}
	accountModels, requestErr := s.modelsForLease(ContextWithAccountLease(ctx, lease), lease, false)
	releaseErr := lease.Release()
	if requestErr != nil {
		failure := fmt.Errorf("刷新模型目录: %w", errors.Join(requestErr, releaseErr))
		return accountModelsResult{accountID: status.ID, models: cached, available: len(cached) > 0, err: failure}
	}
	if releaseErr != nil {
		return accountModelsResult{
			accountID: status.ID, models: accountModels, available: true,
			err: fmt.Errorf("释放模型目录租约: %w", releaseErr),
		}
	}
	return accountModelsResult{models: accountModels, available: true}
}

func (s *PooledService) cachedModels(accountID string) []Model {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	account := s.pool.byID[accountID]
	if account == nil {
		return nil
	}
	return cloneModels(account.Models)
}

// Model 返回租约账户实时目录中的模型
func (l *AccountLease) Model(modelID string) (Model, bool) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return Model{}, false
	}
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	for _, model := range l.account.Models {
		if modelMatchesID(model, modelID) {
			return cloneModel(model), true
		}
	}
	return Model{}, false
}

// InteractionRoute 返回模型在租约账户与当前通道上的 Interaction 选路
func (l *AccountLease) InteractionRoute(modelID string) InteractionRouting {
	model, ok := l.Model(modelID)
	if !ok {
		return ResolveInteractionRouting(0, false)
	}
	return l.routeFor(interactionRouting(model, GenerationDefaults{}, l.Channel()))
}

// DefinitiveAuthenticationFailure 判断上游是否明确要求重新认证，合并错误中任一子错误满足即返回 true
func DefinitiveAuthenticationFailure(err error) bool {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			return slices.ContainsFunc(joined.Unwrap(), DefinitiveAuthenticationFailure)
		}
	}
	if errors.Is(err, camoufoxnative.ErrAuthenticationRequired) {
		return true
	}
	var rpcError *RPCError
	return errors.As(err, &rpcError) && !driveAuthorizationMissing(err) &&
		(rpcError.StatusCode == http.StatusUnauthorized || rpcError.Code == 16)
}

// DefinitiveWAARuntimeFailure 判断上游是否明确拒绝当前 WAA 运行态
func DefinitiveWAARuntimeFailure(err error) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && modelBoundRPCMethod(rpcError.Method) &&
		rpcError.StatusCode == http.StatusNotFound && rpcError.Code == 5 &&
		strings.Contains(rpcError.Message, "Ambiguous request for service ''")
}

func modelBoundRPCMethod(method string) bool {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "generatecontent", "generatevideo", "bidigeneratecontent":
		return true
	default:
		return false
	}
}

const (
	transientOverloadCooldown       = 1500 * time.Millisecond
	pinnedTransientOverloadAttempts = 2
	maxUnpinnedOverloadAttempts     = 12
	maxUnpinnedOverloadBudget       = 45 * time.Second
)

// isTransientOverloadError 判断上游错误是否为模型级瞬时过载（HTTP 502/503/504/529 或 gRPC UNAVAILABLE），
// 避免把上游高峰期误判为账户自身故障并施加 30 秒冷却。
func isTransientOverloadError(err error) bool {
	var rpcError *RPCError
	if !errors.As(err, &rpcError) {
		return false
	}
	switch rpcError.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	default:
		return rpcError.Code == 14
	}
}

func transientOverloadBackoff(attempt int, err error) time.Duration {
	var rpcError *RPCError
	if errors.As(err, &rpcError) && rpcError.RetryDelay > 0 && rpcError.RetryDelay <= 10*time.Second {
		return rpcError.RetryDelay
	}
	steps := [...]time.Duration{
		1200 * time.Millisecond,
		2400 * time.Millisecond,
		4000 * time.Millisecond,
		6000 * time.Millisecond,
		8500 * time.Millisecond,
	}
	idx := attempt
	if idx < 0 {
		idx = 0
	}
	if idx >= len(steps) {
		idx = len(steps) - 1
	}
	base := steps[idx]
	jitter := time.Duration(time.Now().UnixNano()%1000) * (base / 4) / 1000
	return base + jitter
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// markRetryableFailure 记录可换号的失败：认证失败时确认账户会话，发送前冷却与续签没有完成时账户状态不变，瞬时过载仅短冷却避免锁死账号池，其余失败以收到失败的时刻为检查时刻按额度或 30 秒冷却该账户
func (s *PooledService) markRetryableFailure(ctx context.Context, lease *AccountLease, modelAccessScope string, err error) error {
	accountID := lease.Account().ID
	if DefinitiveAuthenticationFailure(err) {
		return lease.ConfirmAuthenticationFailure(ctx, err)
	}
	if errors.Is(err, ErrAccountCoolingDown) || errors.Is(err, ErrRenewalUnfinished) {
		return nil
	}
	now := time.Now()
	if isTransientOverloadError(err) {
		cooldown := QuotaCooldown{Until: now.Add(transientOverloadCooldown), Reason: err.Error()}
		_, _, markErr := s.pool.MarkQuotaCooldownIfGeneration(accountID, modelAccessScope, lease.ModelAccessGeneration(), now, cooldown)
		return markErr
	}
	cooldown, ok := QuotaCooldownForError(err, now)
	if !ok {
		cooldown = QuotaCooldown{Until: now.Add(30 * time.Second), Reason: err.Error()}
	}
	if cooldown.SearchOnly {
		modelAccessScope = SearchCooldownScope
	} else if cooldown.Global {
		modelAccessScope = ""
	}
	_, _, markErr := s.pool.MarkQuotaCooldownIfGeneration(accountID, modelAccessScope, lease.ModelAccessGeneration(), now, cooldown)
	return markErr
}

// modelsForLease 以账户会话页面载入时的响应更新权益与模型目录，reload 为 true 时重新载入页面
func (s *PooledService) modelsForLease(ctx context.Context, lease *AccountLease, reload bool) ([]Model, error) {
	account := lease.Account()
	leaseCtx := ContextWithAccountLease(ctx, lease)
	tier, models, err := s.client.loadPageCatalog(leaseCtx, account.ID, reload)
	if err != nil {
		return nil, s.catalogFailure(leaseCtx, lease, err)
	}
	opts := s.requestOptions()
	var hidden map[string]string
	if opts.DiscoverHiddenModels {
		if hidden, err = s.client.DiscoverHiddenModels(leaseCtx, account.ID); err != nil {
			slog.Warn("探测官网隐藏模型失败", "account", account.ID, "error", err)
		}
		models = s.client.accountModels(account.ID)
	}
	if err := s.pool.SetHiddenModels(account.ID, hidden, opts.DiscoverHiddenModels && err == nil); err != nil {
		return nil, err
	}
	buildEnabled := s.pool.BuildEnabled()
	var buildModels []Model
	var buildErr error
	if buildEnabled {
		buildModels, buildErr = s.client.BuildModelsForAccount(leaseCtx, account.ID)
	}
	if err := errors.Join(
		lease.MarkAuthenticationValid(),
		s.pool.ClearPageCooldownIfGeneration(account.ID, lease.ModelAccessGeneration(), lease.CheckedAt()),
	); err != nil {
		return nil, err
	}
	if err := s.pool.SetCatalog(account.ID, tier, models); err != nil {
		return nil, err
	}
	s.pool.SetDefaultModel(account.ID, s.client.modelCatalogDefaultModel(account.ID))
	if buildEnabled && buildErr == nil {
		if err := s.pool.SetBuildCatalog(account.ID, buildModels); err != nil {
			return models, err
		}
	}
	if err := s.pool.SaveCatalogCache(account.ID, s.client.modelCatalogSource(account.ID)); err != nil {
		slog.Warn("账户模型目录缓存保存失败", "account", account.ID, "error", err)
	} else {
		s.client.clearModelCatalogSource(account.ID)
	}
	if buildEnabled && buildErr != nil {
		err := fmt.Errorf("读取 Build 模型目录: %w", buildErr)
		if !errors.Is(buildErr, context.Canceled) {
			s.pool.recordCatalogFailure(account.ID, err)
		}
		return models, err
	}
	return models, nil
}

// catalogFailure 按失败类型更新账户状态：认证失败确认会话，Google 拒绝标为服务受限
// 其余非 context.Canceled 错误记为账户最近一次目录读取失败
func (s *PooledService) catalogFailure(ctx context.Context, lease *AccountLease, err error) error {
	if DefinitiveAuthenticationFailure(err) {
		return errors.Join(err, lease.ConfirmAuthenticationFailure(ctx, err))
	}
	if denial := RestrictionDenial(err); denial != nil {
		return errors.Join(err, s.pool.MarkRestricted(lease.Account().ID, denial))
	}
	if !errors.Is(err, context.Canceled) {
		s.pool.recordCatalogFailure(lease.Account().ID, err)
	}
	return err
}

// CountTokens 占用支持目标模型的账户并发槽位按客户端对话计数
// 仅含系统指令时改以 user 轮计数，再扣除角色 token 还原为系统指令明细
