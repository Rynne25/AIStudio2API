package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"net/http"
	"sync"
	"time"
)

// continuationAccount 在续写轮失败后记录尝试、按需冷却并释放当前租约，换取未失败账户的新租约与上下文
// 换号计数同时校验非额度与额度上限，超限时返回 ErrNoEligibleAccount
func (service *trackedService) continuationAccount(ctx context.Context, requestID string, modelID string, attempt *generateAttempt, failed map[string]struct{}, err error) (context.Context, error) {
	current := attempt.serving.Load()
	label := current.Account().Config.Label
	api.AddAccessLogAttempt(ctx, api.RequestAttempt{Account: label, Tier: current.BenefitTier().String(), Model: modelID, Channel: string(current.Channel()), Error: err.Error()})
	failed[current.Account().ID] = struct{}{}
	if denial := aistudio.RestrictionDenial(err); denial != nil {
		if stateErr := service.pool.MarkRestricted(current.Account().ID, denial); stateErr != nil {
			return nil, stateErr
		}
	}
	cooldown, quota := aistudio.QuotaCooldownForError(err, time.Now())
	cooling := quota
	if !cooling {
		cooldown, cooling = aistudio.AccountRejectionCooldown(err)
	}
	if !cooling {
		cooldown, cooling = aistudio.RegionRejectionCooldown(err)
	}
	if cooling {
		until, stateErr := service.markQuotaCooldown(requestID, modelID, current, cooldown)
		if stateErr != nil {
			return nil, stateErr
		}
		if quota && !until.IsZero() {
			recordQuotaHit(attempt.selection.QuotaHits, current.Account().ID, &quotaCooldownError{err: err, reason: cooldown.Reason, until: until})
			attempt.quota = earliestQuotaHit(attempt.selection.QuotaHits)
		}
	}
	if releaseErr := current.Release(); releaseErr != nil {
		return nil, releaseErr
	}
	if !service.countSwitchFailure(&attempt.failures, &attempt.quotaFailures, &attempt.highDemandFailures, err) {
		return nil, aistudio.ErrNoEligibleAccount
	}
	if waitErr := service.waitSwitchInterval(ctx, requestID, time.Now()); waitErr != nil {
		return nil, waitErr
	}
	selection := aistudio.AccountSelection{ModelID: modelID, GoogleSearch: attempt.selection.GoogleSearch || attempt.lease.GoogleSearch(), Method: "generateContent", PlaygroundOnly: true, AllowedAccountIDs: []string{}}
	for _, accountID := range service.pool.EnabledAccounts() {
		if _, exists := failed[accountID]; !exists {
			selection.AllowedAccountIDs = append(selection.AllowedAccountIDs, accountID)
		}
	}
	lease, acquireErr := service.acquireWarmLease(ctx, selection, false, &attempt.failures, new(time.Duration))
	if acquireErr != nil {
		if aistudio.NoMoreEligibleAccounts(acquireErr) {
			return nil, aistudio.ErrNoEligibleAccount
		}
		var others *aistudio.AllCoolingError
		if attempt.quota != nil && errors.As(acquireErr, &others) {
			others = attempt.quota.allCooling(others)
			attempt.quota = &quotaCooldownError{err: others, reason: others.Reason, until: others.Until}
			return nil, aistudio.ErrNoEligibleAccount
		}
		return nil, acquireErr
	}
	attempt.serving.Store(lease)
	service.requests.logRequestProgress(requestID, label, "WARN", "续写轮账号切换", attemptFields(modelID, err)...)
	service.markAttemptAccount(ctx, requestID, modelID, lease)
	next := aistudio.ContextWithAccountLease(ctx, lease)
	return aistudio.ContextWithUpstreamModeObserver(next, service.upstreamModeObserver(requestID, lease, "")), nil
}

// markQuotaCooldown 以收到失败的时刻按额度失败冷却租约账户在该模型、搜索或全局范围上的调度，冷却改变时记入请求日志，返回该范围生效的恢复时刻
func (service *trackedService) markQuotaCooldown(requestID, modelID string, lease *aistudio.AccountLease, cooldown aistudio.QuotaCooldown) (time.Time, error) {
	scope := lease.CooldownScope(modelID)
	scopeLabel := scope
	if cooldown.SearchOnly {
		scope, scopeLabel = aistudio.SearchCooldownScope, "搜索"
	} else if cooldown.Global {
		scope, scopeLabel = "", "全局"
	}
	until, changed, err := service.pool.MarkQuotaCooldownIfGeneration(lease.Account().ID, scope, lease.ModelAccessGeneration(), time.Now(), cooldown)
	if err == nil && changed {
		service.requests.logRequestProgress(requestID, lease.Account().Config.Label, "WARN", "账号冷却",
			"kind", cooldown.Kind, "scope", scopeLabel, "until", until.Local().Format(time.RFC3339))
	}
	return until, err
}

// quotaCooldownError 是一个账户的额度失败，带它的冷却原因与恢复时刻
type quotaCooldownError struct {
	err    error
	reason string
	until  time.Time
}

// recordQuotaHit 把账户的额度失败记入本次请求撞限的账户，该账户上次的冷却还没结束时保留恢复较早的一次
func recordQuotaHit(hits *sync.Map, accountID string, failure *quotaCooldownError) {
	last, exists := hits.Load(accountID)
	if !exists || !last.(*quotaCooldownError).until.After(time.Now()) || failure.until.Before(last.(*quotaCooldownError).until) {
		hits.Store(accountID, failure)
	}
}

// earliestQuotaHit 返回本次请求撞限的账户中最早恢复的一个，没有撞限时返回 nil
func earliestQuotaHit(hits *sync.Map) (earliest *quotaCooldownError) {
	hits.Range(func(_, hit any) bool {
		if failure := hit.(*quotaCooldownError); earliest == nil || failure.until.Before(earliest.until) {
			earliest = failure
		}
		return true
	})
	return earliest
}

// allCooling 返回该账户额度失败、其余账户都在冷却时的错误，原因与恢复时刻取自其中最早恢复的额度冷却
func (err *quotaCooldownError) allCooling(others *aistudio.AllCoolingError) *aistudio.AllCoolingError {
	if others.HTTPStatus() == http.StatusTooManyRequests && others.Until.Before(err.until) {
		return others
	}
	return &aistudio.AllCoolingError{ModelID: others.ModelID, Until: err.until, Reason: err.reason}
}

func (err *quotaCooldownError) Error() string {
	return err.err.Error()
}

func (err *quotaCooldownError) Unwrap() error {
	return err.err
}

// RetryAt 返回该账户的冷却恢复时刻
func (err *quotaCooldownError) RetryAt(time.Time) time.Time {
	return err.until
}

// keepFallback 记下没有其他账户可换时重试的账户，已记下或已重试过时不变
func (retry *generateRetry) keepFallback(accountID string, accountLabel string) {
	if !retry.fallbackRetried && retry.fallbackAccountID == "" {
		retry.fallbackAccountID, retry.fallbackAccountLabel = accountID, accountLabel
	}
}

// retryFallbackAccount 在没有其他账户可换时把 fallbackAccountID 排为下一次尝试，返回是否已排入
func (service *trackedService) retryFallbackAccount(requestID string, modelID string, retry *generateRetry, err error) bool {
	accountID := retry.fallbackAccountID
	if accountID == "" {
		return false
	}
	retry.recoveryAccountID = accountID
	delete(retry.attempted, accountID)
	retry.maxAttempts++
	service.requests.logRequestProgress(requestID, retry.fallbackAccountLabel, "WARN", "没有其他账户可换，同账户重试当前请求", attemptFields(modelID, err)...)
	retry.fallbackAccountID, retry.fallbackAccountLabel, retry.fallbackRetried = "", "", true
	return true
}

// accountsUnavailableError 是最后一次失败为上游暂时拒绝账户（403、协议错误码 7）或认证失败（401）的请求交给客户端的 503
type accountsUnavailableError struct {
	rpc   *aistudio.RPCError
	err   error
	until time.Time
}

// accountsUnavailable 把最后一次失败为上游 403 协议错误码 7 或 401 的错误改为 503，until 为被拒账户最早的冷却恢复时刻；其余错误原样返回
func accountsUnavailable(err error, until time.Time) error {
	var rpcError *aistudio.RPCError
	if !errors.As(err, &rpcError) {
		return err
	}
	if _, rejected := aistudio.AccountRejectionCooldown(err); !rejected && aistudio.RestrictionDenial(err) == nil && rpcError.StatusCode != http.StatusUnauthorized {
		return err
	}
	return &accountsUnavailableError{rpc: rpcError, err: err, until: until}
}

// Error 返回上游方法、gRPC 状态名、协议错误码与原因
func (err *accountsUnavailableError) Error() string {
	return err.rpc.StatusError()
}

func (err *accountsUnavailableError) Unwrap() error {
	return err.err
}

func (err *accountsUnavailableError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

// ErrorCode 返回 OpenAI 兼容的账户暂时不可用错误代码
func (err *accountsUnavailableError) ErrorCode() string {
	return "account_unavailable"
}

// RetryAt 返回被拒账户最早的冷却恢复时刻，晚于 cooldownQueueLimit 时返回零值
func (err *accountsUnavailableError) RetryAt(now time.Time) time.Time {
	if err.until.Sub(now) > cooldownQueueLimit {
		return time.Time{}
	}
	return err.until
}

// settleAttempt 处理失败的尝试：在正在生成回答的账户上记录访问日志、冷却与认证失败，释放其租约，mayRecover 为真时按需重建 Worker
func (service *trackedService) settleAttempt(
	requestCtx context.Context,
	requestID string,
	modelID string,
	attempt *generateAttempt,
	retry *generateRetry,
	mayRecover bool,
) attemptOutcome {
	err := attempt.err
	retry.mediaNote = service.settleStalledMedia(requestCtx, requestID, modelID, attempt)
	lease := attempt.serving.Load()
	accountID, accountLabel := lease.Account().ID, lease.Account().Config.Label
	proxy, workerGeneration := attempt.proxy, attempt.workerGeneration
	if lease != attempt.lease {
		proxy, workerGeneration = service.proxies.Binding(accountID), service.workers.WorkerGeneration(accountID)
	}
	missingInlineMedia := false
	if attempt.copies != nil {
		err = errors.Join(err, attempt.copies.Cleanup())
		if !retry.missingInlineMedia && requestCtx.Err() == nil {
			var forgetErr error
			missingInlineMedia, forgetErr = attempt.copies.ForgetMissingInlineMedia(requestCtx, attempt.err)
			err = errors.Join(err, forgetErr)
		}
	}
	api.AddAccessLogAttempt(requestCtx, api.RequestAttempt{
		Account: accountLabel, Tier: lease.BenefitTier().String(), Model: modelID, Channel: string(lease.Channel()), Error: err.Error(),
		DurationMS: time.Since(attempt.startedAt).Milliseconds(), Hedge: attempt.hedge,
	})
	var policy *aistudio.ContentPolicyError
	var abnormal *aistudio.AbnormalFinishError
	var feedback *aistudio.PromptFeedbackError
	switch {
	case errors.As(err, &policy) && policy.Usage != nil:
		api.SetAccessLogGenerationResult(requestCtx, policy.Usage, 0)
	case errors.As(err, &abnormal) && abnormal.Usage != nil:
		api.SetAccessLogGenerationResult(requestCtx, abnormal.Usage, 0)
	case errors.As(err, &feedback) && feedback.Usage != nil:
		api.SetAccessLogGenerationResult(requestCtx, feedback.Usage, 0)
	}
	if proxyNetworkError(requestCtx, err) {
		service.reportProxyFailure(proxy, accountLabel, err)
	}
	workerFailed := service.workers.WorkerFailed(accountID)
	waaRuntimeFailed := aistudio.DefinitiveWAARuntimeFailure(err)
	workerReplaced := errors.Is(err, errAccountWorkerReplaced)
	protectedTransport := errors.Is(err, aistudio.ErrProtectedTransport) && requestCtx.Err() == nil
	if protectedTransport && attempt.headerWait >= protectedReplayLimit {
		protectedTransport = false
		retry.keepFallback(accountID, accountLabel)
	}
	localWorkerFailure := (workerFailed || workerReplaced) && requestCtx.Err() == nil
	retryable := retryableGenerateAccountError(requestCtx, err) || localWorkerFailure
	if aistudio.DefinitiveAuthenticationFailure(err) {
		if stateErr := lease.ConfirmAuthenticationFailure(requestCtx, err); stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		}
	}
	// cooledUntil 是这次失败使账户在该模型上冷却到的时刻
	var cooledUntil time.Time
	sameAccountChannel := false
	cooldown, quotaFailure := aistudio.QuotaCooldownForError(err, time.Now())
	if quotaFailure {
		cooldown.RequestSize = attempt.selection.RequestSize
		until, stateErr := service.markQuotaCooldown(requestID, modelID, lease, cooldown)
		if stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		} else {
			cooledUntil = until
			if !until.IsZero() {
				failure := &quotaCooldownError{err: err, reason: cooldown.Reason, until: until}
				recordQuotaHit(attempt.selection.QuotaHits, accountID, failure)
				err = failure
			}
			if !cooldown.Global && !cooldown.SearchOnly && service.pool.AccountChannelAvailable(accountID, attempt.selection) {
				sameAccountChannel = true
				if len(attempt.selection.Models) > 0 && attempt.selection.AccountID == "" {
					retry.sameAccountID = accountID
					retry.sameAccountQuotaErr = err
				}
				delete(retry.attempted, accountID)
				retry.maxAttempts++
			}
		}
	}
	denial := aistudio.RestrictionDenial(err)
	if denial != nil {
		if stateErr := service.pool.MarkRestricted(accountID, denial); stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		}
	}
	if region, unsupported := aistudio.RegionRejectionCooldown(err); unsupported {
		if _, stateErr := service.markQuotaCooldown(requestID, modelID, lease, region); stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		}
	}
	rejection, rejected := aistudio.AccountRejectionCooldown(err)
	if rejected {
		until, stateErr := service.markQuotaCooldown(requestID, modelID, lease, rejection)
		if stateErr == nil {
			cooledUntil = until
		}
		switch {
		case stateErr != nil:
			err = errors.Join(err, stateErr)
			retryable = false
		case !until.After(time.Now()):
			retry.keepFallback(accountID, accountLabel)
		case retry.rejectionUntil.IsZero() || until.Before(retry.rejectionUntil):
			retry.rejectionUntil = until
		}
	}
	var rpcErr *aistudio.RPCError
	buildRejected := lease.Channel() == aistudio.ChannelBuild && service.pool.PlaygroundEnabled() && requestCtx.Err() == nil &&
		errors.As(err, &rpcErr) && rpcErr.StatusCode == http.StatusBadRequest && rpcErr.Code == 3 && !retry.buildOnly &&
		!rpcErr.ContextOverflow() && !aistudio.BuildGenerationDisabled(err)
	if buildRejected {
		retry.buildRejection = &rejectedBuildAttempt{
			accountID: accountID, generation: lease.ModelAccessGeneration(), checkedAt: lease.CheckedAt(), err: err,
		}
		playground := attempt.selection
		playground.PlaygroundOnly = true
		if service.pool.AccountChannelAvailable(accountID, playground) {
			retry.recoveryAccountID = accountID
		}
		delete(retry.attempted, accountID)
		retry.maxAttempts++
		retryable = true
	}
	if missingInlineMedia {
		retry.missingInlineMedia = true
		retry.recoveryAccountID = accountID
		delete(retry.attempted, accountID)
		retry.maxAttempts++
		retryable = true
	}
	// coolingDown 表示租约账户在发送前进入冷却、请求没有发往上游，该账户不计为已尝试
	coolingDown := errors.Is(err, aistudio.ErrAccountCoolingDown)
	if coolingDown {
		delete(retry.attempted, accountID)
		retry.maxAttempts++
	}
	if !quotaFailure && !buildRejected && !coolingDown {
		retry.attemptFailure = err
	}
	if releaseErr := lease.Release(); releaseErr != nil {
		return attemptOutcome{err: errors.Join(err, releaseErr), failedAt: time.Now(), accountID: accountID, accountLabel: accountLabel}
	}
	if !retry.continuesInteraction && service.modelRemoved(requestCtx, accountID, modelID, err, retry.attempted) {
		return attemptOutcome{err: fmt.Errorf("%w: %s", aistudio.ErrModelNotFound, modelID), failedAt: time.Now(), accountID: accountID, accountLabel: accountLabel}
	}
	if service.switchInterval() == 0 {
		service.workers.spareForCooling(requestCtx, attempt.selection, accountID, cooledUntil)
	}
	recoverWorker := false
	var firstEventTimedOut *firstEventTimeoutError
	// 上游以额度、权限拒绝、服务受限或首字超时结束尝试时不重建 Worker 重放，直接换号
	if requestCtx.Err() == nil && mayRecover && !quotaFailure && !rejected && denial == nil && !errors.As(err, &firstEventTimedOut) && !isEmptyStreamError(err) {
		var resetErr error
		recoverWorker, _, resetErr = service.recoverWorkerOnce(
			requestCtx, accountID, workerGeneration, retry.recoveredWorker,
			needsWAARuntimeRecovery(err, workerFailed, workerReplaced) || protectedTransport,
			workerFailed || waaRuntimeFailed,
		)
		if resetErr != nil {
			err = errors.Join(err, resetErr)
			retryable = false
		}
	}
	exhausted := false
	if retryable && !buildRejected && !missingInlineMedia && !recoverWorker && !sameAccountChannel {
		retryable = service.countSwitchFailure(&retry.failures, &retry.quotaFailures, &retry.highDemandFailures, err)
		exhausted = !retryable
	}
	return attemptOutcome{
		err: err, retryable: retryable, exhausted: exhausted, recoverWorker: recoverWorker,
		sameAccount: recoverWorker || buildRejected || missingInlineMedia || coolingDown || sameAccountChannel,
		failedAt:    time.Now(), accountID: accountID, accountLabel: accountLabel,
	}
}

// countSwitchFailure 判断 err 引起的换号是否仍在上限内并递增对应计数
// 登录失效与发送前冷却不计数；额度失败按 MAX_QUOTA_SWITCHES（默认不限），上游 503 设了 MAX_HIGH_DEMAND_SWITCHES 时按它，其余按 MAX_ACCOUNT_SWITCHES
func (service *trackedService) countSwitchFailure(failures *int, quotaFailures *int, highDemandFailures *int, err error) bool {
	if aistudio.DefinitiveAuthenticationFailure(err) || errors.Is(err, aistudio.ErrRenewalUnfinished) || errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return true
	}
	if _, quota := aistudio.QuotaCooldownForError(err, time.Now()); quota {
		encoded := service.quotaSwitchLimit.Load()
		if encoded <= 0 || quotaFailures == nil {
			return true
		}
		*quotaFailures++
		return int64(*quotaFailures) <= encoded-1
	}
	if encoded := service.highDemandSwitchLimit.Load(); encoded > 0 && highDemandFailures != nil && aistudio.UpstreamHighDemand(err) {
		*highDemandFailures++
		return int64(*highDemandFailures) <= encoded-1
	}
	*failures++
	return int64(*failures) <= service.maxAccountSwitches.Load()
}

// rejectedBuildAttempt 表示 Build 以参数错误拒绝、改由 Playground 重试的尝试
type rejectedBuildAttempt struct {
	accountID  string
	generation uint64
	checkedAt  time.Time
	err        error
}

// coolRejectedBuild 在 Playground 对被 Build 拒绝的请求返回首个事件后递增冷却被拒账户该模型的 Build 通道
func (service *trackedService) coolRejectedBuild(requestID string, rejection *rejectedBuildAttempt, modelID string, accountLabel string) {
	cooldown, ok := aistudio.BuildRejectionCooldown(rejection.err)
	if !ok {
		return
	}
	scope := aistudio.ChannelCooldownScope(aistudio.ChannelBuild, modelID)
	until, changed, err := service.pool.MarkQuotaCooldownIfGeneration(rejection.accountID, scope, rejection.generation, rejection.checkedAt, cooldown)
	if err != nil {
		service.requests.logRequestProgress(requestID, accountLabel, "WARN", "账号冷却失败", "kind", cooldown.Kind, "scope", scope, "error", err)
		return
	}
	if !changed {
		return
	}
	service.requests.logRequestProgress(requestID, accountLabel, "WARN", "账号冷却",
		"kind", cooldown.Kind, "scope", scope, "until", until.Local().Format(time.RFC3339))
}
