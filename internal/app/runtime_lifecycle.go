package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"net/http"
	"time"
)

// serviceStoppedError 表示生成服务未运行，launching 表示正在启动，camoufox 是 Camoufox 后端正在准备 Camoufox 的进度或准备失败的原因
type serviceStoppedError struct {
	launching bool
	camoufox  error
}

var errServiceTransitioning = errors.New("生成服务正在切换状态")

// 生成服务生命周期状态：STOPPED <-> LAUNCHING -> RUNNING -> STOPPED，状态跃迁受 lifecycleMu 保护
const (
	serviceStopped int32 = iota
	serviceLaunching
	serviceRunning
	modelCatalogRetryInterval        = 30 * time.Second
	accountStateRefreshInterval      = 24 * time.Hour
	missingModelCatalogInterval      = 10 * time.Minute
	missingModelProbeReuse           = time.Minute
	idleResourceReclaimInterval      = 10 * time.Minute
	modelCatalogShutdownTimeout      = 2 * time.Second
	serviceTransitionShutdownTimeout = modelCatalogShutdownTimeout + aistudio.CookieSaveWait + camoufoxnative.CloseTimeout
)

func (e *serviceStoppedError) Error() string {
	switch {
	case e.launching && e.camoufox != nil:
		return "AIStudio2API 生成服务正在启动：" + e.camoufox.Error()
	case e.launching:
		return "AIStudio2API 生成服务正在启动"
	case e.camoufox != nil:
		return "AIStudio2API 生成服务已停止：" + e.camoufox.Error()
	}
	return "AIStudio2API 生成服务已停止：在管理页面点击“启动服务”，或在服务配置中开启“自动启动生成服务”"
}

func (*serviceStoppedError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

func (e *serviceStoppedError) ErrorCode() string {
	if e.launching {
		return "service_starting"
	}
	return "service_stopped"
}

// RetryAt 在 Camoufox 正在下载且能估计剩余时间时返回预计下载完成的时刻，其余情况返回 now
func (e *serviceStoppedError) RetryAt(now time.Time) time.Time {
	var preparing *camoufoxnative.PreparingError
	if errors.As(e.camoufox, &preparing) {
		return now.Add(preparing.Remaining)
	}
	return now
}

// stoppedError 返回生成服务未运行的错误：Camoufox 后端启动期间带上 Camoufox 的准备进度，停止时带上 Camoufox 准备失败的原因
func (service *trackedService) stoppedError() error {
	err := &serviceStoppedError{launching: service.state.Load() == serviceLaunching}
	if service.camoufoxWait == nil {
		return err
	}
	_, camoufox := camoufoxnative.ReadyPath()
	var preparing *camoufoxnative.PreparingError
	if err.launching || camoufox != nil && !errors.As(camoufox, &preparing) {
		err.camoufox = camoufox
	}
	return err
}

// prepareCamoufox 在 Camoufox 后端有启用的账户时等 Camoufox 就绪，需要下载时先关闭 camoufoxWait 放行等待启动的公开请求
func (service *trackedService) prepareCamoufox(ctx context.Context) error {
	if service.camoufoxWait == nil {
		return nil
	}
	if len(service.pool.EnabledAccounts()) == 0 {
		return nil
	}
	if camoufoxnative.PreparationState().Ready {
		_, err := camoufoxnative.Prepare(ctx, service.currentCamoufoxProxy())
		return err
	}
	select {
	case <-service.camoufoxWait:
	default:
		close(service.camoufoxWait)
	}
	startedAt := time.Now()
	service.enterLaunchStep("wait_camoufox")
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动"}, "等待 Camoufox 下载")
	if _, err := camoufoxnative.Prepare(ctx, service.currentCamoufoxProxy()); err != nil {
		return err
	}
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动"}, "Camoufox 已就绪", "duration", time.Since(startedAt))
	return nil
}

// Running 返回公开生成服务是否接受请求
func (service *trackedService) Running() bool {
	return service.state.Load() == serviceRunning
}

// State 返回生成服务生命周期状态
func (service *trackedService) State() string {
	switch service.state.Load() {
	case serviceLaunching:
		return "LAUNCHING"
	case serviceRunning:
		return "RUNNING"
	default:
		return "STOPPED"
	}
}

// Start 启动公开生成服务并返回初始目录与本次是否新启动
// 已运行时直接返回当前目录；正在启动或清理未结束时返回 errServiceTransitioning
func (service *trackedService) Start(ctx context.Context, launching func()) ([]aistudio.Model, bool, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() == serviceRunning {
		service.lifecycleMu.Unlock()
		return service.modelSnapshot(), false, nil
	}
	if service.state.Load() == serviceLaunching || service.transitionDone != nil {
		service.lifecycleMu.Unlock()
		return service.modelSnapshot(), false, errServiceTransitioning
	}
	dataContext, dataCancel := context.WithCancel(service.lifecycle)
	transitionDone := make(chan struct{})
	service.dataContext = dataContext
	service.dataCancel = dataCancel
	service.transitionDone = transitionDone
	service.transitionErr = nil
	service.transitionTimedOut = false
	service.state.Store(serviceLaunching)
	service.lifecycleMu.Unlock()
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动"}, "开始启动生成服务", "accounts", len(service.pool.EnabledAccounts()))
	stopCaller := context.AfterFunc(ctx, dataCancel)
	service.replaceModelSnapshot(service.catalog.CachedModels())
	launching()
	service.probeProxyPool(dataContext)
	if err := service.prepareCamoufox(dataContext); err != nil {
		stopCaller()
		return nil, false, service.finishLaunch(transitionDone, dataCancel, nil, err)
	}
	models := service.modelSnapshot()
	cached := len(models) > 0
	var catalogSynced, catalogDone <-chan struct{}
	if cached {
		service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", Step: 1, Steps: 2}, "准备模型目录", "cached_models", len(models))
	} else {
		service.enterLaunchStep("wait_catalog")
		service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", Step: 1, Steps: 2}, "等待首个账户读取模型目录")
		var catalogReady <-chan error
		catalogReady, catalogSynced, catalogDone = service.startLaunchCatalogRefresh(dataContext)
		select {
		case <-dataContext.Done():
			stopCaller()
			return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, dataContext.Err())
		case err := <-catalogReady:
			if err != nil {
				stopCaller()
				return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, err)
			}
		}
		models = service.modelSnapshot()
		if len(models) == 0 {
			stopCaller()
			return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, aistudio.ErrNoEligibleAccount)
		}
	}
	service.enterLaunchStep("start_prewarm")
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", Step: 2, Steps: 2}, "预热 WAA Worker",
		"models", len(models), "target_workers", service.workers.PrewarmTarget())
	if !stopCaller() {
		return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, ctx.Err())
	}
	var round chan struct{}
	if cached {
		round = service.beginCatalogRound()
	}
	firstWarm := service.startPrewarm(dataContext)
	models, err := service.finishModelLaunch(dataContext, transitionDone)
	if err != nil {
		if round != nil {
			service.endCatalogRound(round)
		}
		return models, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, err)
	}
	service.publishStatus()
	go service.warmAfterLaunch(dataContext, firstWarm, round, catalogSynced)
	return models, true, nil
}

// warmAfterLaunch 在服务进入运行态后跟进首个预热 Worker 的结果
// - 以缓存目录启动时，round 为提前登记的一轮目录读取，待首个 Worker 有结果后启动实际同步
// - 若预热在首轮目录同步完成前失败，待目录同步完成或换用新的系统代理后补预热一次，仍失败则记入告警日志
func (service *trackedService) warmAfterLaunch(dataContext context.Context, firstWarm <-chan error, round chan struct{}, catalogSynced <-chan struct{}) {
	synced, warmErr := waitFirstWarm(dataContext, firstWarm, catalogSynced)
	if round != nil {
		if dataContext.Err() != nil {
			service.endCatalogRound(round)
			return
		}
		_, catalogSynced, _ = service.startLaunchCatalogRefresh(dataContext)
	}
	if warmErr != nil && !synced && dataContext.Err() == nil {
		watched, stopped := service.watchSystemProxy(dataContext)
		select {
		case <-watched.Done():
		case <-catalogSynced:
		}
		stopped()
		if dataContext.Err() == nil {
			_, warmErr = waitFirstWarm(dataContext, service.startPrewarm(dataContext), catalogSynced)
		}
	}
	if warmErr != nil && dataContext.Err() == nil {
		service.requests.log("service", "WARN", "WAA Worker 预热失败", "error", warmErr)
		service.retryPrewarm(dataContext, warmErr)
	}
	// 只有一个账户时没有其他账户的页面可用，SpiderMonkey 就绪后即备好第二页
	if accounts := service.pool.EnabledAccounts(); len(accounts) == 1 && service.workers.camoufox == "" {
		service.pool.PreparePage(accounts[0], "", 2)
	}
}

// prewarmRetryLimit 是启动时网络不通后重试预热与自动启动的最长间隔
const prewarmRetryLimit = 30 * time.Second

// networkCheckInterval 是启动时网络不通后检查网络的间隔
const networkCheckInterval = 5 * time.Second

// systemProxyInterval 是启动预热期间读取系统代理的间隔
const systemProxyInterval = time.Second

// watchSystemProxy 返回在系统代理出现或更换、换用新出口后取消的 context，换用时一并取消还在旧出口上启动的 Worker；stopped 结束观察并返回是否换过出口，每次观察都须调用
func (service *trackedService) watchSystemProxy(ctx context.Context) (watched context.Context, stopped func() bool) {
	watched, cancel := context.WithCancel(ctx)
	stop, switched := make(chan struct{}), make(chan bool, 1)
	go func() {
		ticker := time.NewTicker(systemProxyInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				switched <- false
				return
			case <-ticker.C:
			}
			if service.refreshSystemProxy() {
				service.workers.cancelBackgroundStartups()
				cancel()
				switched <- true
				return
			}
		}
	}()
	return watched, func() bool {
		close(stop)
		return <-switched
	}
}

// startPrewarm 开始一轮预热并返回接收首个结果的通道；首个结果之前系统代理出现或更换时放弃这一轮，以新出口重来
func (service *trackedService) startPrewarm(ctx context.Context) <-chan error {
	watched, stopped := service.watchSystemProxy(ctx)
	round := service.workers.StartPrewarm(watched)
	first := make(chan error, 1)
	go func() {
		defer close(first)
		for {
			err := <-round
			if !stopped() || ctx.Err() != nil {
				first <- err
				return
			}
			service.workers.waitPrewarm()
			watched, stopped = service.watchSystemProxy(ctx)
			round = service.workers.StartPrewarm(watched)
		}
	}()
	return first
}

// retryPrewarm 在预热因网络不通失败后定时检查网络，连通或换用新的系统代理后重新预热，直到有 Worker 就绪或失败与网络无关
// 网络连通而预热仍因网络失败时间隔倍增，最长 prewarmRetryLimit
func (service *trackedService) retryPrewarm(ctx context.Context, err error) {
	for delay := networkCheckInterval; err != nil && (proxyNetworkError(ctx, err) || errors.Is(err, errPrewarmRunning)); delay = min(2*delay, prewarmRetryLimit) {
		for wait := delay; ; wait = networkCheckInterval {
			watched, stopped := service.watchSystemProxy(ctx)
			reachable := waitScheduling(watched, nil, wait) == nil && service.networkReachable(watched)
			if stopped() || reachable {
				break
			}
			if ctx.Err() != nil {
				return
			}
		}
		err = <-service.startPrewarm(ctx)
	}
}

// startLaunchCatalogRefresh 开始本次启动的模型目录同步，并记录其结束信号供停止服务时等待
func (service *trackedService) startLaunchCatalogRefresh(dataContext context.Context) (<-chan error, <-chan struct{}, <-chan struct{}) {
	ready, synced, done := service.startModelCatalogRefresh(dataContext)
	service.lifecycleMu.Lock()
	if service.dataContext == dataContext {
		service.modelRefreshDone = done
	}
	service.lifecycleMu.Unlock()
	return ready, synced, done
}

// waitFirstWarm 等待一轮预热 firstWarm 给出首个 Worker 的结果，同时返回结束时首轮目录同步是否已完成
func waitFirstWarm(ctx context.Context, firstWarm <-chan error, catalogSynced <-chan struct{}) (bool, error) {
	var warmErr error
	select {
	case <-ctx.Done():
		return true, ctx.Err()
	case warmErr = <-firstWarm:
	}
	select {
	case <-catalogSynced:
		return true, warmErr
	default:
		return false, warmErr
	}
}

// finishModelLaunch 持 modelSyncMu -> modelChangeMu -> lifecycleMu 核对启动期目录无新变更后原子切入 RUNNING
func (service *trackedService) finishModelLaunch(
	dataContext context.Context,
	transitionDone chan struct{},
) ([]aistudio.Model, error) {
	service.modelSyncMu.Lock()
	defer service.modelSyncMu.Unlock()
	for {
		modelRevision := service.currentModelRevision()
		models := service.catalog.CachedModels()
		service.replaceModelSnapshot(models)
		if len(models) == 0 {
			return models, aistudio.ErrNoEligibleAccount
		}
		service.modelChangeMu.Lock()
		if service.modelRevision != modelRevision {
			service.modelChangeMu.Unlock()
			continue
		}
		service.lifecycleMu.Lock()
		if service.transitionDone != transitionDone || service.state.Load() != serviceLaunching || dataContext.Err() != nil {
			launchErr := dataContext.Err()
			if launchErr == nil {
				launchErr = context.Canceled
			}
			service.lifecycleMu.Unlock()
			service.modelChangeMu.Unlock()
			return service.modelSnapshot(), launchErr
		}
		service.modelApplied = modelRevision
		service.state.Store(serviceRunning)
		service.storeStep("")
		service.transitionDone = nil
		close(transitionDone)
		service.lifecycleMu.Unlock()
		service.modelChangeMu.Unlock()
		return service.modelSnapshot(), nil
	}
}

func (service *trackedService) finishLaunch(
	transitionDone chan struct{},
	dataCancel context.CancelFunc,
	modelRefreshDone <-chan struct{},
	launchErr error,
) error {
	dataCancel()
	return errors.Join(launchErr, service.cleanup(transitionDone, modelRefreshDone))
}

// cleanup 等待目录同步与短冷却刷新结束并关闭全部 Worker，随后切回 STOPPED 并关闭 transitionDone
// 由 Stop 触发且未超时返回时，各阶段日志归入 stopStage
func (service *trackedService) cleanup(transitionDone chan struct{}, modelRefreshDone <-chan struct{}) error {
	service.lifecycleMu.Lock()
	stopping := service.state.Load() == serviceStopped && !service.transitionTimedOut
	service.lifecycleMu.Unlock()
	if unfinished(modelRefreshDone) {
		service.enterStopStep(stopping, "wait_catalog_stop", "等待模型目录同步停止")
	}
	refreshErr := waitServiceTransition(modelRefreshDone, modelCatalogShutdownTimeout, "模型目录刷新停止")
	service.shortQuotaRefreshes.Wait()
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.transitionErr = refreshErr
	}
	service.lifecycleMu.Unlock()
	service.enterStopStep(stopping, "close_workers", "关闭 WAA Worker", "workers", len(service.workers.WarmAccountIDs()))
	service.workers.waitPrewarm()
	resetErr := service.workers.ResetAll()
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.state.Store(serviceStopped)
		service.storeStep("")
		service.dataContext = nil
		service.dataCancel = nil
		service.modelRefreshDone = nil
		service.transitionErr = errors.Join(refreshErr, resetErr)
		service.transitionDone = nil
		close(transitionDone)
	}
	service.lifecycleMu.Unlock()
	service.publishStatus()
	return errors.Join(refreshErr, resetErr)
}

func waitServiceTransition(done <-chan struct{}, timeout time.Duration, operation string) error {
	if done == nil {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("%s超时", operation)
	}
}

func (service *trackedService) markModelAccessVerifiedAsync(
	accountID string,
	accountLabel string,
	modelID string,
	accessGeneration uint64,
	checkedAt time.Time,
) {
	go func() {
		changed, err := service.pool.MarkModelAccessVerifiedIfGeneration(
			accountID, modelID, accessGeneration, checkedAt,
		)
		if err != nil {
			service.requests.log(accountLabel, "ERROR", "模型资格保存失败", "model", modelID, "error", err)
			return
		}
		if changed {
			service.publishModelAccess()
		}
	}()
}

// Stop 停止公开生成服务、取消在途请求并等待后台清理（超时上限 serviceTransitionShutdownTimeout）
// 返回调用前服务是否非 STOPPED；若上次停止曾超时，下次 Stop 会取回残留清理错误
func (service *trackedService) Stop() (bool, error) {
	service.lifecycleMu.Lock()
	state := service.state.Load()
	if state == serviceStopped {
		done := service.transitionDone
		if done == nil && service.transitionTimedOut {
			cleanupErr := service.transitionErr
			service.transitionErr = nil
			service.transitionTimedOut = false
			service.lifecycleMu.Unlock()
			return false, cleanupErr
		}
		service.lifecycleMu.Unlock()
		transitionErr := waitServiceTransition(done, serviceTransitionShutdownTimeout, "生成服务切换停止")
		if done != nil {
			return false, service.finishTransitionWait(transitionErr)
		}
		resetErr := service.workers.ResetAll()
		service.lifecycleMu.Lock()
		service.transitionErr = resetErr
		service.transitionTimedOut = false
		service.lifecycleMu.Unlock()
		return false, resetErr
	}
	dataCancel := service.dataCancel
	if state == serviceLaunching {
		done := service.transitionDone
		service.state.Store(serviceStopped)
		service.storeStep("cancel_requests")
		service.lifecycleMu.Unlock()
		service.publishStatus()
		service.requests.logStage("service", "INFO", api.LogStage{Name: stopStage}, "停止在途请求", "requests", service.requests.count())
		dataCancel()
		transitionErr := waitServiceTransition(done, serviceTransitionShutdownTimeout, "生成服务启动停止")
		service.requests.cancelAll()
		return true, service.finishTransitionWait(transitionErr)
	}
	transitionDone := make(chan struct{})
	service.transitionDone = transitionDone
	service.state.Store(serviceStopped)
	service.storeStep("cancel_requests")
	modelRefreshDone := service.modelRefreshDone
	service.lifecycleMu.Unlock()
	service.publishStatus()
	service.requests.logStage("service", "INFO", api.LogStage{Name: stopStage}, "停止在途请求", "requests", service.requests.count())
	dataCancel()
	go service.finishStop(transitionDone, modelRefreshDone)
	transitionErr := waitServiceTransition(transitionDone, serviceTransitionShutdownTimeout, "生成服务停止")
	return true, service.finishTransitionWait(transitionErr)
}

// finishTransitionWait 在服务切换等待结束后记下是否超时并清除已完成切换的残留错误，返回等待错误与切换清理错误的合并
func (service *trackedService) finishTransitionWait(transitionErr error) error {
	service.lifecycleMu.Lock()
	cleanupErr := service.transitionErr
	if transitionErr == nil {
		service.transitionErr = nil
		service.transitionTimedOut = false
	} else {
		service.transitionTimedOut = true
	}
	service.lifecycleMu.Unlock()
	return errors.Join(transitionErr, cleanupErr)
}

func (service *trackedService) finishStop(transitionDone chan struct{}, modelRefreshDone <-chan struct{}) {
	service.requests.cancelAll()
	_ = service.cleanup(transitionDone, modelRefreshDone)
}
