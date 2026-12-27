package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func (service *trackedService) observedDataRequestContext(
	ctx context.Context,
	model string,
) (context.Context, context.CancelFunc, error) {
	api.SetAccessLogTarget(ctx, model, "")
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return nil, nil, err
	}
	observed := aistudio.ContextWithAccountSelectionObserver(requestCtx, func(lease *aistudio.AccountLease) {
		api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
		api.SetAccessLogTarget(requestCtx, model, lease.Account().Config.Label)
	})
	return observed, cancel, nil
}

// CountTokens 返回上游权威输入 token 数；模型组按成员顺序结合当前账户范围与支持情况选号，不在请求路径上逐个等待缺失成员探测
func (service *trackedService) CountTokens(ctx context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	if groupName, members, suffix, ok := service.modelGroupModels(request.Model); ok {
		api.SetAccessLogModelGroup(ctx, groupName)
		targets := service.visibleModels(service.modelSnapshot())
		var countOpts, visibleOpts []aistudio.AccountSelection
		for _, raw := range members {
			canonical := service.pool.CanonicalModelID(raw)
			if service.modelUnavailable(canonical) != nil {
				continue
			}
			model, exists := api.LookupPublicModel(targets, canonical)
			if !exists {
				continue
			}
			opt := aistudio.AccountSelection{ModelID: model.ID}
			visibleOpts = append(visibleOpts, opt)
			if slices.Contains(model.Methods, "countTokens") {
				countOpts = append(countOpts, opt)
			}
		}
		opts := countOpts
		if len(opts) == 0 {
			opts = visibleOpts
		}
		if len(opts) == 0 {
			return aistudio.TokenCount{}, fmt.Errorf("%w: %s", aistudio.ErrModelNotFound, groupName)
		}
		scoped := service.pool.ScopedSelection(ctx, aistudio.AccountSelection{Models: opts, Method: "countTokens"})
		lease, err := service.pool.AcquireFor(ctx, scoped)
		if err != nil {
			return aistudio.TokenCount{}, err
		}
		defer func() { _ = lease.Release() }()
		picked := lease.ModelID()
		if picked == "" {
			picked = opts[0].ModelID
		}
		model, _, err := aistudio.ApplyModelSuffix(picked+suffix, aistudio.GenerationConfig{})
		if err != nil {
			return aistudio.TokenCount{}, err
		}
		request.Model = service.pool.CanonicalModelID(model)
		return observedRequest(service, ctx, request.Model, func(reqCtx context.Context) (aistudio.TokenCount, error) {
			return service.service.CountTokens(aistudio.ContextWithAccountLease(reqCtx, lease), request)
		})
	}
	model, _, err := aistudio.ApplyModelSuffix(service.mappedModel(request.Model), aistudio.GenerationConfig{})
	if err != nil {
		return aistudio.TokenCount{}, err
	}
	request.Model = service.catalogModelID(ctx, model)
	if err := service.modelUnavailable(request.Model); err != nil {
		return aistudio.TokenCount{}, err
	}
	return observedRequest(service, ctx, request.Model, func(reqCtx context.Context) (aistudio.TokenCount, error) {
		return service.service.CountTokens(reqCtx, request)
	})
}

// GenerateTitle 生成试用页页头标题
func (service *trackedService) GenerateTitle(ctx context.Context, request aistudio.TitleRequest) (string, error) {
	request.Model = service.catalogModelID(ctx, service.mappedModel(request.Model))
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		return "", err
	}
	defer cancel()
	title, err := service.service.(aistudio.TitleService).GenerateTitle(requestCtx, request)
	return title, endedRequestError(requestCtx, err)
}

// GenerateImage 生成 Imagen 图片并登记请求目标与账户
func (service *trackedService) GenerateImage(ctx context.Context, request aistudio.ImageRequest) ([]aistudio.GeneratedImage, error) {
	request.Model = service.catalogModelID(ctx, service.mappedModel(request.Model))
	if err := service.modelUnavailable(request.Model); err != nil {
		return nil, err
	}
	return observedRequest(service, ctx, request.Model, func(reqCtx context.Context) ([]aistudio.GeneratedImage, error) {
		return service.service.(aistudio.ImageService).GenerateImage(reqCtx, request)
	})
}

// CreateDecision 回答决策问题并登记请求目标与账户，每次请求在运行日志中提醒该模型在 AI Studio 官网中隐藏
func (service *trackedService) CreateDecision(ctx context.Context, request aistudio.DecisionRequest) (aistudio.DecisionResult, error) {
	request.Model = service.catalogModelID(ctx, service.mappedModel(request.Model))
	if err := service.modelUnavailable(request.Model); err != nil {
		return aistudio.DecisionResult{}, err
	}
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, request.Model)
	if err != nil {
		return aistudio.DecisionResult{}, err
	}
	defer cancel()
	result, requestErr := service.service.(aistudio.DecisionService).CreateDecision(requestCtx, request)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	service.requests.log("service", "WARN", "Decision 请求使用 AI Studio 官网中隐藏的模型", "model", request.Model)
	return result, requestErr
}

// GenerateVideo 创建一个视频长任务
func (service *trackedService) GenerateVideo(ctx context.Context, request aistudio.VideoRequest) (aistudio.VideoOperation, error) {
	request.Model = service.mappedModel(request.Model)
	api.SetAccessLogTarget(ctx, request.Model, "")
	request.Model = service.catalogModelID(ctx, request.Model)
	if err := service.modelUnavailable(request.Model); err != nil {
		api.SetAccessLogError(ctx, err)
		return aistudio.VideoOperation{}, err
	}
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return aistudio.VideoOperation{}, err
	}
	defer cancel()
	if err := service.videoCooling(requestCtx, request); err != nil {
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(requestCtx, err)
		return aistudio.VideoOperation{}, err
	}
	requestCtx = aistudio.ContextWithAccountSelectionObserver(requestCtx, func(lease *aistudio.AccountLease) {
		api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
		api.SetAccessLogTarget(requestCtx, request.Model, lease.Account().Config.Label)
	})
	request.TaskContext = func() (context.Context, context.CancelFunc, error) {
		return service.dataRequestContext(context.Background())
	}
	operation, requestErr := service.service.(aistudio.VideoService).GenerateVideo(requestCtx, request)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	return operation, requestErr
}

// videoCooling 在视频任务的全部候选账户都冷却且最早恢复晚于排队上限时返回 AllCoolingError
func (service *trackedService) videoCooling(ctx context.Context, request aistudio.VideoRequest) error {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	groups, err := service.pool.ClassifyCandidates(ctx, aistudio.AccountSelection{
		ModelID: modelID, Method: "generateContent", AccountID: strings.TrimSpace(request.AccountID),
	}, nil)
	if err != nil {
		return err
	}
	available := len(groups.WarmReady) + len(groups.WarmAvailable) + len(groups.WarmBusy) +
		len(groups.StandbyReady) + len(groups.StandbyBusy)
	if available > 0 || groups.EarliestCooldown.Until.IsZero() || time.Until(groups.EarliestCooldown.Until) <= cooldownQueueLimit {
		return nil
	}
	return &aistudio.AllCoolingError{ModelID: modelID, Until: groups.EarliestCooldown.Until, Reason: groups.EarliestCooldown.Reason}
}

func needsWAARuntimeRecovery(cause error, workerFailed bool, workerReplaced bool) bool {
	return workerFailed || workerReplaced || aistudio.DefinitiveWAARuntimeFailure(cause)
}

// recoverWorkerOnce 对指定账户的失败 Worker 版本执行至多一次恢复
func (service *trackedService) recoverWorkerOnce(
	ctx context.Context,
	accountID string,
	expectedGeneration uint64,
	recoveredWorkers map[string]struct{},
	currentGenerationEligible bool,
	resetCurrentGeneration bool,
) (recovered bool, currentGeneration bool, err error) {
	if _, recovered := recoveredWorkers[accountID]; recovered {
		return false, false, nil
	}
	if service.workers.WorkerGeneration(accountID) != expectedGeneration {
		recoveredWorkers[accountID] = struct{}{}
		return true, false, nil
	}
	if !currentGenerationEligible {
		return false, false, nil
	}
	if resetCurrentGeneration {
		if err := service.workers.ResetIfGeneration(ctx, accountID, expectedGeneration); err != nil {
			return false, false, err
		}
	}
	recoveredWorkers[accountID] = struct{}{}
	return true, true, nil
}

// GetGenerateVideoOperation 读取视频长任务状态
func (service *trackedService) GetGenerateVideoOperation(ctx context.Context, operationID string) (aistudio.VideoOperation, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) (aistudio.VideoOperation, error) {
		return service.service.(aistudio.VideoService).GetGenerateVideoOperation(reqCtx, operationID)
	})
}

// ListVideos 列出视频任务
func (service *trackedService) ListVideos(ctx context.Context) ([]aistudio.VideoOperation, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) ([]aistudio.VideoOperation, error) {
		return service.service.(aistudio.VideoService).ListVideos(reqCtx)
	})
}

// DeleteVideo 删除视频任务及其结果文件
func (service *trackedService) DeleteVideo(ctx context.Context, operationID string) error {
	_, err := observedRequest(service, ctx, "", func(reqCtx context.Context) (struct{}, error) {
		return struct{}{}, service.service.(aistudio.VideoService).DeleteVideo(reqCtx, operationID)
	})
	return err
}

// DownloadFile 下载生成任务绑定的 Drive 文件
func (service *trackedService) DownloadFile(ctx context.Context, fileID string) (aistudio.MediaStream, error) {
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, "")
	if err != nil {
		return aistudio.MediaStream{}, err
	}
	media, requestErr := service.service.(aistudio.VideoService).DownloadFile(requestCtx, fileID)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	if requestErr != nil {
		cancel()
		return aistudio.MediaStream{}, requestErr
	}
	media.Body = &trackedMediaReadCloser{body: media.Body, ctx: requestCtx, cancel: cancel}
	return media, requestErr
}

type trackedMediaReadCloser struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	err    error
}

func (closer *trackedMediaReadCloser) Read(target []byte) (int, error) {
	read, err := closer.body.Read(target)
	if err != io.EOF {
		err = endedRequestError(closer.ctx, err)
	}
	return read, err
}

func (closer *trackedMediaReadCloser) Close() error {
	closer.once.Do(func() {
		closer.err = closer.body.Close()
		closer.cancel()
	})
	return closer.err
}

// pageReadyLeaseKey 标记请求带有要上传的附件，acquireWarmLease 对冷启动的 Worker 在页面载入完成时就交出租约，附件上传与 WAA 启动同时进行
type pageReadyLeaseKey struct{}

// acquireWarmLease 取得 Worker 已就绪的账户租约，可用账户重叠的同条件请求按到达先后取用共同的账户
// ctx 带 pageReadyLeaseKey 时冷启动的租约在 Worker 页面载入完成、WAA 尚未就绪时返回，runAttempt 在取 proof 前等 Worker 启动结束
// 全部账户冷却时排队等待恢复，一个请求累计等待不超过 cooldownQueueLimit，cooled 是它已等的时长
// 最早恢复的是权限拒绝冷却或晚于请求期限时不排队
// quotaFallback 为 true 时停止排队后改用套餐限额、每日限额或权限拒绝冷却中的账户
// 冷 Worker 启动失败后换到其他账户计入 failures，超过换号上限时返回启动失败
func (service *trackedService) acquireWarmLease(ctx context.Context, selection aistudio.AccountSelection, quotaFallback bool, failures *int, cooled *time.Duration) (*aistudio.AccountLease, error) {
	fixedAccount := strings.TrimSpace(selection.AccountID) != "" || strings.TrimSpace(selection.ResourceID) != ""
	failedWorkers := make(map[string]struct{})
	var promoteFailure error
	dispatch := service.workers.dispatch
	// scoped 是并入请求指定账户、API key 与模型绑定账户后的选择，没有账户可用时按它写明原因
	scoped := service.pool.ScopedSelection(ctx, selection)
	waiter := dispatch.join(ctx, scoped, *cooled)
	defer dispatch.leave(waiter)
	wait := func(delay time.Duration) error {
		return waitScheduling(ctx, waiter.wake, delay)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reserved, ok := dispatch.turn(waiter, service.usableAccounts)
		if !ok {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		warm := service.workers.ReadyWarmAccountIDs()
		active := service.workers.WarmAccountIDs()
		groups, err := service.pool.ClassifyCandidates(ctx, selection, warm)
		if err != nil {
			return nil, err
		}
		// 预热给出第一个结果之前，未指定账户的请求等它的第一个 Worker，不另起冷启动
		if len(warm) == 0 && !fixedAccount && service.workers.FirstWarmPending() {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		groups.WarmReady = excludeAccountIDs(groups.WarmReady, failedWorkers)
		groups.WarmAvailable = excludeAccountIDs(groups.WarmAvailable, failedWorkers)
		groups.WarmBusy = excludeAccountIDs(groups.WarmBusy, failedWorkers)
		groups.StandbyReady = excludeAccountIDs(groups.StandbyReady, failedWorkers)
		groups.StandbyBusy = excludeAccountIDs(groups.StandbyBusy, failedWorkers)
		var readyBusyErr, standbyBusyErr error
		groups.StandbyReady, readyBusyErr = service.workers.runtimeAvailable(groups.StandbyReady)
		groups.StandbyBusy, standbyBusyErr = service.workers.runtimeAvailable(groups.StandbyBusy)
		runtimeBusyErr := errors.Join(readyBusyErr, standbyBusyErr)
		candidates := len(groups.WarmReady) + len(groups.WarmAvailable) + len(groups.WarmBusy) +
			len(groups.StandbyReady) + len(groups.StandbyBusy)
		groups.WarmReady = excludeAccountIDs(groups.WarmReady, reserved)
		groups.WarmAvailable = excludeAccountIDs(groups.WarmAvailable, reserved)
		groups.StandbyReady = excludeAccountIDs(groups.StandbyReady, reserved)
		standbyReady, opening := service.workers.withoutOpening(groups.StandbyReady)
		groups.StandbyReady = standbyReady
		// preferred 是 -build 对话 trajectory 所在、尚未载入 Worker 的空闲账户，先于已载入 Worker 的账户使用以续接对话
		preferred := ""
		if selection.PreferredAccountID != "" && slices.Contains(groups.StandbyReady, selection.PreferredAccountID) && service.pool.AssistantModel(selection.ModelID) &&
			(len(active) < service.workers.activeLimit() || service.workers.idleWarmVictim("") != "") {
			preferred = selection.PreferredAccountID
		}
		warmAvailable := append(append([]string(nil), groups.WarmReady...), groups.WarmAvailable...)
		if len(warmAvailable) > 0 && preferred == "" {
			if !fixedAccount && len(groups.StandbyReady) > 0 {
				if bgStandby := service.workers.withoutExpandBackoff(groups.StandbyReady); len(bgStandby) > 0 &&
					service.pool.RoundRobinStandbyNext(selection, warmAvailable, bgStandby[0]) {
					coolingVictim := len(active) >= service.workers.activeLimit() &&
						service.workers.idleWarmVictimMinCooldown("", selection.ModelID, true, cooldownQueueLimit) != ""
					if len(active)+service.workers.openingCount() < service.workers.activeLimit() || coolingVictim {
						standby := bgStandby
						if cold := service.workers.coldAccounts(standby); len(cold) > 0 {
							standby = cold
						}
						service.workers.expandInBackground(standby[0], selection.ModelID)
					}
				}
			}
			candidate := selection
			candidate.AllowedAccountIDs = warmAvailable
			// 会话粘性没有指定账户时先选有空闲页面、没有请求在等待或生成 proof 的账户，不等开页与同账户的 proof
			// fill-first 只在首选账户正在新开页面的几秒内先用下一个账户
			var lease *aistudio.AccountLease
			var acquireErr error
			hasPreferred := false
			if selection.PreferIdlePage {
				hasPreferred = service.pool.HasPreferredIdlePage(selection, warmAvailable)
			} else if selection.PreferredAccountID != "" {
				hasPreferred = slices.Contains(warmAvailable, selection.PreferredAccountID)
			}
			if !hasPreferred {
				idle := service.pool.WithIdlePage(warmAvailable, service.pool.RoutingStrategy() != "round-robin")
				if len(idle) == 0 {
					idle = warmAvailable
				}
				if proofless := service.pool.WithoutPendingProofs(idle); len(proofless) > 0 {
					idle = proofless
				}
				if len(idle) < len(warmAvailable) {
					candidate.AllowedAccountIDs = idle
					lease, _, acquireErr = service.pool.TryAcquireFor(ctx, candidate)
					candidate.AllowedAccountIDs = warmAvailable
				}
			}
			if lease == nil && acquireErr == nil {
				lease, _, acquireErr = service.pool.TryAcquireFor(ctx, candidate)
			}
			if errors.Is(acquireErr, aistudio.ErrAccountNotFound) && !fixedAccount {
				continue
			}
			if lease != nil && acquireErr == nil {
				service.sparePage(lease, warmAvailable)
			}
			if lease != nil || acquireErr != nil {
				return lease, acquireErr
			}
		}
		if len(groups.StandbyReady) == 0 && opening {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		warmCandidates := len(warmAvailable) + len(groups.WarmBusy)
		coolingVictim := len(active) >= service.workers.activeLimit() &&
			service.workers.idleWarmVictimFor("", selection.ModelID, true) != ""
		standbyCandidates := groups.StandbyReady
		if warmCandidates > 0 && !fixedAccount && preferred == "" {
			standbyCandidates = service.workers.withoutExpandBackoff(standbyCandidates)
		}
		if len(standbyCandidates) > 0 && (len(active) < service.workers.activeLimit() || coolingVictim) && warmCandidates > 0 && !fixedAccount && preferred == "" {
			standby := standbyCandidates
			if cold := service.workers.coldAccounts(standby); len(cold) > 0 {
				standby = cold
			}
			service.workers.expandInBackground(standby[0], selection.ModelID)
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		if len(standbyCandidates) > 0 && (len(active) < service.workers.activeLimit() ||
			(warmCandidates == 0 || preferred != "") && service.workers.idleWarmVictim("") != "") {
			standby := standbyCandidates
			if len(active) < service.workers.activeLimit() {
				if cold := service.workers.coldAccounts(standby); len(cold) > 0 {
					standby = cold
				}
			}
			accountID := cmp.Or(preferred, standby[0])
			candidate := selection
			candidate.AccountID = accountID
			lease, _, acquireErr := service.pool.TryAcquireFor(ctx, candidate)
			if acquireErr != nil {
				if errors.Is(acquireErr, aistudio.ErrAccountNotFound) && !fixedAccount {
					continue
				}
				return nil, acquireErr
			}
			if lease == nil {
				if err := wait(schedulingRecheck); err != nil {
					return nil, err
				}
				continue
			}
			workersChanged := service.workers.schedulingChanged()
			dispatch.setStarting(waiter, true)
			starting := startWorker(aistudio.ContextWithAccountLease(ctx, lease), ctx.Value(pageReadyLeaseKey{}) != nil, func(startCtx context.Context) error {
				_, err := service.workers.ensureWorker(startCtx, accountID, selection.ModelID, false, false)
				return err
			})
			dispatch.setStarting(waiter, false)
			if !starting.finished() {
				service.workers.holdStartup(lease, starting)
				return lease, nil
			}
			promoteErr := starting.err
			if promoteErr == nil {
				return lease, nil
			}
			if releaseErr := lease.Release(); releaseErr != nil {
				return nil, errors.Join(promoteErr, releaseErr)
			}
			if errors.Is(promoteErr, errAccountWorkerOpening) || errors.Is(promoteErr, errAccountWorkerReplaced) && service.workers.lifecycle.Err() == nil {
				continue
			}
			if errors.Is(promoteErr, errAccountWorkerCapacity) {
				if err := waitScheduling(ctx, workersChanged, schedulingRecheck); err != nil {
					return nil, err
				}
				continue
			}
			var startup *accountWorkerInitError
			if errors.As(promoteErr, &startup) && proxyNetworkError(ctx, promoteErr) {
				service.reportProxyFailure(startup.proxy, lease.Account().Config.Label, promoteErr)
			}
			if fixedAccount {
				return nil, promoteErr
			}
			failedWorkers[accountID] = struct{}{}
			dispatch.update(waiter, func(demand *dispatchDemand) { demand.failed = maps.Clone(failedWorkers) })
			promoteFailure = promoteErr
			if !service.countSwitchFailure(failures, nil, nil, promoteErr) {
				return nil, promotionFailure(service.pool, scoped, promoteErr)
			}
			if waitErr := service.waitSwitchInterval(ctx, "", time.Now()); waitErr != nil {
				return nil, waitErr
			}
			continue
		}
		// 还有未冷却的候选账户时等它空闲或让出 Worker，不改用冷却中的账户
		if len(groups.WarmBusy) > 0 || len(groups.StandbyBusy) > 0 || opening || candidates > 0 {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		if !groups.EarliestCooldown.Until.IsZero() {
			// 改用额度冷却中的账户后仍接不了的，是近期拒绝过同样大小请求或另有冷却的账户，拒绝记录到期不等于额度恢复，不排队等它
			if selection.IgnoreQuotaCooldown {
				return nil, &aistudio.AllCoolingError{ModelID: selection.ModelID, Until: groups.EarliestCooldown.Until, Reason: groups.EarliestCooldown.Reason}
			}
			if err := aistudio.QueuedCoolingError(ctx, selection.ModelID, groups.EarliestCooldown, *cooled); err != nil {
				if quotaFallback {
					selection.IgnoreQuotaCooldown = true
					dispatch.update(waiter, func(demand *dispatchDemand) { demand.selection.IgnoreQuotaCooldown = true })
					continue
				}
				return nil, err
			}
			waitStarted := time.Now()
			if err := wait(min(time.Until(groups.EarliestCooldown.Until), schedulingRecheck)); err != nil {
				return nil, err
			}
			*cooled += time.Since(waitStarted)
			dispatch.update(waiter, func(demand *dispatchDemand) { demand.cooled = *cooled })
			continue
		}
		if promoteFailure != nil {
			return nil, promotionFailure(service.pool, scoped, promoteFailure)
		}
		if runtimeBusyErr != nil {
			return nil, runtimeBusyErr
		}
		return nil, service.pool.NoEligibleError(scoped)
	}
}

// usableAccounts 返回一个取号请求此刻能用的账户：未冷却且可调度的账户，含正被占用与正在启动 Worker 的
// 一个都没有而请求可以等冷却恢复时，返回它等得到的冷却中账户
func (service *trackedService) usableAccounts(demand *dispatchDemand) []string {
	groups := service.pool.PeekCandidates(demand.selection)
	open, _ := service.workers.runtimeAvailable(excludeAccountIDs(append(groups.StandbyReady, groups.StandbyBusy...), demand.failed))
	if len(open) > 0 || len(groups.Cooling) == 0 || !demand.waitsFor(groups.EarliestCooldown) {
		return open
	}
	for _, cooling := range groups.Cooling {
		if demand.waitsFor(cooling.Cooldown) {
			open = append(open, cooling.AccountID)
		}
	}
	return open
}

// waitsFor 判断请求是否会排队等 cooldown 恢复，已改用额度冷却中的账户的请求不等
func (demand *dispatchDemand) waitsFor(cooldown aistudio.CooldownState) bool {
	return !demand.selection.IgnoreQuotaCooldown && aistudio.QueuedCoolingError(demand.ctx, demand.selection.ModelID, cooldown, demand.cooled) == nil
}

// sparePage 在 lease 的请求发完后检查 accountIDs，其中没有账户还有空闲页面时在后台为 lease 的账户备一页，fill-first 只看 lease 的账户
func (service *trackedService) sparePage(lease *aistudio.AccountLease, accountIDs []string) {
	accountID, modelID := lease.Account().ID, lease.ModelID()
	if lease.Channel() == aistudio.ChannelAssistant {
		modelID = ""
	}
	if service.pool.RoutingStrategy() != "round-robin" {
		accountIDs = []string{accountID}
	}
	lease.AfterSend(func() {
		if len(service.pool.WithIdlePage(accountIDs, false)) == 0 {
			service.pool.PreparePage(accountID, modelID, 1)
		}
	})
}

// promotionFailure 返回冷 Worker 启动失败时请求的错误，登录失效时附上没有可用账户的原因
func promotionFailure(pool *aistudio.AccountPool, selection aistudio.AccountSelection, err error) error {
	if aistudio.DefinitiveAuthenticationFailure(err) {
		return errors.Join(pool.NoEligibleError(selection), err)
	}
	return err
}

// schedulingRecheck 为等待调度信号时的定时复查间隔
const schedulingRecheck = time.Second

// cooldownQueueLimit 为全部候选账户冷却时一个请求排队等待恢复的累计上限，覆盖分钟限额窗口
const cooldownQueueLimit = aistudio.CooldownQueueLimit

// waitScheduling 等待账户或 Worker 可调度状态变化、定时复查或请求取消
func waitScheduling(ctx context.Context, changed <-chan struct{}, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	case <-timer.C:
		return nil
	}
}

// waitAllCooling 在候选账户全部冷却时等到最早恢复或下一次复查，等待时长计入 cooled
// 无冷却候选时返回 ErrNoEligibleAccount，超过排队上限或不可排队时返回 AllCoolingError
func waitAllCooling(ctx context.Context, modelID string, cooldown aistudio.CooldownState, cooled *time.Duration) error {
	if cooldown.Until.IsZero() {
		return aistudio.ErrNoEligibleAccount
	}
	if err := aistudio.QueuedCoolingError(ctx, modelID, cooldown, *cooled); err != nil {
		return err
	}
	started := time.Now()
	err := waitScheduling(ctx, nil, min(time.Until(cooldown.Until), schedulingRecheck))
	*cooled += time.Since(started)
	return err
}

// streamStallThreshold 是排队、准备或流式等待首次输出告警日志的时长阈值
const streamStallThreshold = 15 * time.Second

// waitReportInterval 是等待超过 streamStallThreshold 后重复记录仍在等待的间隔
const waitReportInterval = 30 * time.Second

// waitReporter 在等待达到 streamStallThreshold 时与之后每隔 waitReportInterval 记录一次已等待时长
type waitReporter struct {
	stop     chan struct{}
	done     chan struct{}
	reported bool
}

// startWaitReporter 开始计时，report 收到自开始起已等待的时长
func startWaitReporter(report func(waited time.Duration)) *waitReporter {
	reporter := &waitReporter{stop: make(chan struct{}), done: make(chan struct{})}
	started := time.Now()
	go func() {
		defer close(reporter.done)
		timer := time.NewTimer(streamStallThreshold)
		defer timer.Stop()
		for {
			select {
			case <-reporter.stop:
				return
			case <-timer.C:
				reporter.reported = true
				report(time.Since(started).Round(time.Second))
				timer.Reset(waitReportInterval)
			}
		}
	}()
	return reporter
}

// finish 停止计时，返回等待期间是否记录过
func (reporter *waitReporter) finish() bool {
	close(reporter.stop)
	<-reporter.done
	return reporter.reported
}

type upstreamActivity struct {
	bytes    atomic.Int64
	lastNano atomic.Int64
}

// requestPreparationTiming 累计单次请求在 WAA 准备与等待上游响应头两阶段的耗时，全部字段由 mu 保护
type requestPreparationTiming struct {
	mu             sync.Mutex
	phase          aistudio.RequestPhase
	phaseStarted   time.Time
	waa            time.Duration
	responseHeader time.Duration
}

func newRequestPreparationTiming(startedAt time.Time) *requestPreparationTiming {
	return &requestPreparationTiming{phase: aistudio.RequestPhasePreparingWAA, phaseStarted: startedAt}
}

func (timing *requestPreparationTiming) observe(phase aistudio.RequestPhase) {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	if phase == timing.phase {
		return
	}
	now := time.Now()
	timing.finishPhaseLocked(now)
	timing.phase = phase
	timing.phaseStarted = now
}

func (timing *requestPreparationTiming) snapshot(now time.Time) (string, time.Duration, time.Duration) {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	waa, responseHeader := timing.phaseElapsed(now)
	waa += timing.waa
	responseHeader += timing.responseHeader
	current := string(timing.phase)
	switch timing.phase {
	case aistudio.RequestPhasePreparingWAA:
		current = "WAA proof"
	case aistudio.RequestPhaseSendingUpstream:
		current = "等待上游响应头"
	case aistudio.RequestPhaseStreaming:
		current = "流已建立"
	}
	return current, waa, responseHeader
}

// awaitingHeader 返回本次发送已等响应头的时长，第二个返回值表示当前是否在等响应头
func (timing *requestPreparationTiming) awaitingHeader(now time.Time) (time.Duration, bool) {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	return now.Sub(timing.phaseStarted), timing.phase == aistudio.RequestPhaseSendingUpstream
}

// finishPhaseLocked 把当前阶段到 now 的耗时计入请求准备或等待响应头；调用方持有 mu
func (timing *requestPreparationTiming) finishPhaseLocked(now time.Time) {
	waa, responseHeader := timing.phaseElapsed(now)
	timing.waa += waa
	timing.responseHeader += responseHeader
}

// phaseElapsed 将当前阶段至 now 的耗时归入 WAA 准备或等待上游响应头；调用方必须持有 mu
// 发送上游阶段计入响应头耗时，流已建立后两者归零，其余阶段（含 Camoufox 界面步骤）计入 WAA 准备
func (timing *requestPreparationTiming) phaseElapsed(now time.Time) (waa time.Duration, responseHeader time.Duration) {
	elapsed := now.Sub(timing.phaseStarted)
	switch timing.phase {
	case aistudio.RequestPhaseSendingUpstream:
		return 0, elapsed
	case aistudio.RequestPhaseStreaming:
		return 0, 0
	}
	return elapsed, 0
}

func (activity *upstreamActivity) observe(count int) {
	if count <= 0 {
		return
	}
	now := time.Now().UnixNano()
	activity.lastNano.Store(now)
	activity.bytes.Add(int64(count))
}

// logFields 返回已收到的网络字节数与距最近一次收到数据的时长，用作日志字段
func (activity *upstreamActivity) logFields(now time.Time) []any {
	lastNano := activity.lastNano.Load()
	if lastNano == 0 {
		return []any{"network_bytes", 0}
	}
	return []any{"network_bytes", activity.bytes.Load(), "network_idle", now.Sub(time.Unix(0, lastNano))}
}

// inlineMediaInput 统计规范消息中的内联附件数量和原始大小
func inlineMediaInput(contents []aistudio.Content) (int, int64) {
	count := 0
	var bytes int64
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData == nil {
				continue
			}
			count++
			bytes += int64(part.InlineData.Size())
		}
	}
	return count, bytes
}

// requestInputBytes 返回请求系统指令、各轮文本、函数调用参数、函数结果与内联附件的字节数，作为同一账户额度拒绝比较请求大小的依据
func requestInputBytes(request aistudio.GenerateRequest) int64 {
	var size int64
	for _, text := range request.System {
		size += int64(len(text))
	}
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			size += int64(len(part.Text))
			if part.InlineData != nil {
				size += int64(part.InlineData.Size())
			}
			if part.FunctionCall != nil {
				size += int64(len(part.FunctionCall.Arguments))
			}
			if part.FunctionResult != nil {
				size += int64(len(part.FunctionResult.Content))
			}
		}
	}
	return size
}
