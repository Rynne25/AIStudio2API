package app

import (
	"context"
	"errors"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// resolveProxyConfig 解析全局代理配置，空时回退系统代理，返回代理池列表、默认出口、展示串与是否来自系统代理
func resolveProxyConfig(raw string) (proxyList []string, globalProxy string, activeProxy string, fromSystem bool) {
	proxyList = config.ProxyList(raw)
	if len(proxyList) == 0 {
		if system := systemProxy(); system != "" {
			proxyList = []string{system}
			fromSystem = true
		}
	}
	if len(proxyList) > 0 {
		globalProxy = proxyList[0]
	}
	activeProxy = strings.Join(proxyList, ",")
	return proxyList, globalProxy, activeProxy, fromSystem
}

// newRuntime 装配单代生成服务的账户池、Worker 管理器与协议客户端，返回服务、管理接口与清理闭包
func newRuntime(
	launchCtx context.Context,
	lifecycle context.Context,
	cfg config.Config,
	requests *requestRegistry,
) (*trackedService, *runtimeAdmin, func() error, error) {
	if err := launchCtx.Err(); err != nil {
		return nil, nil, nil, err
	}
	startedAt := time.Now()
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 1, Steps: 3}, "载入账户")
	store := aistudio.NewAccountStore(strings.Split(cfg.AuthStates, ",")...)
	accounts, err := store.Load()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, failure := range store.Failures() {
		requests.log("auth", "WARN", "账户目录无法载入，已跳过", "account", failure.ID, "error", failure.Err)
	}
	if err := launchCtx.Err(); err != nil {
		return nil, nil, nil, err
	}
	egress := []any{"egress", "直连"}
	proxyList, globalProxy, activeProxy, fromSystem := resolveProxyConfig(cfg.Proxy)
	followSystem := fromSystem || len(proxyList) == 0
	if len(proxyList) > 0 {
		if fromSystem {
			egress = []any{"egress", redactedProxy(globalProxy), "proxy_source", "系统代理"}
		} else {
			redacted := make([]string, 0, len(proxyList))
			for _, proxy := range proxyList {
				redacted = append(redacted, redactedProxy(proxy))
			}
			egress = []any{"egress", strings.Join(redacted, ",")}
		}
	}
	cfg.Proxy = activeProxy
	var sharedGlobalProxy atomic.Pointer[string]
	sharedGlobalProxy.Store(&globalProxy)
	currentProxy := func() string {
		if proxy := sharedGlobalProxy.Load(); proxy != nil {
			return *proxy
		}
		return ""
	}
	camoufoxPath, login := prepareWAABackend(cfg, requests, accounts, currentProxy)
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 3, Steps: 3}, "创建协议客户端", egress...)
	pool := aistudio.NewAccountPool(accounts, cfg.PerAccountConcurrency)
	pool.SetRoutingStrategy(cfg.RoutingStrategy)
	pool.SetAccountOrder(accountOrder(cfg.AccountOrder))
	pool.SetUpstreamChannels(upstreamChannels(cfg.UpstreamChannels))
	pool.SetModelChannels(modelChannels(cfg.ModelChannels))
	pool.SetModelAccounts(modelAccounts(cfg.ModelAccounts))
	proxies := aistudio.NewProxyPool(pool, proxyList)
	if _, err := proxies.Assign(); err != nil {
		return nil, nil, nil, err
	}
	camoufoxHeaded, camoufoxSharedBrowser, _ := effectiveCamoufoxOptions(cfg, camoufoxHasDisplay())
	workers := newAccountWorkerManager(
		pool, accounts, requests, camoufoxPath, globalProxy, cfg.InitTimeout,
		cfg.WarmWorkerLimit, cfg.MaxActiveWorkers, cfg.WarmStartupConcurrency,
	)
	workers.SetCamoufoxOptions(camoufoxHeaded, camoufoxSharedBrowser)
	transport, err := aistudio.NewMakerSuiteHTTPTransport(aistudio.HTTPTransportOptions{
		Pool: pool, Signer: aistudio.NewSigner(), Headers: workers, GlobalProxy: globalProxy,
	})
	if err != nil {
		return nil, nil, nil, errors.Join(err, workers.Close())
	}
	pool.SetSessionCheck(func(ctx context.Context, account *aistudio.Account) error {
		return aistudio.CheckSession(ctx, workers.workerConfig(account))
	})
	protected := aistudio.NewWorkerProtectedTransport(aistudio.WorkerProtectedTransportOptions{
		Transport: transport, Workers: workers, SetupTimeout: cfg.InitTimeout,
	})
	refresher := newAuthRuntimeRefresher(workers, requests, globalProxy)
	refresher.store = store
	refresher.SetCamoufoxHeaded(camoufoxHeaded)
	workers.refresher = refresher
	client := aistudio.NewClient(aistudio.ClientOptions{
		Transport:       &authRetryTransport{transport: transport, refresher: refresher},
		Protected:       &authRetryProtectedTransport{transport: protected, refresher: refresher},
		ContextProvider: aistudio.NewPoolRequestContextProvider(pool),
		Pages:           workers,
		Static:          transport,
	})
	pooled := aistudio.NewPooledService(pool, client)
	service := newTrackedService(lifecycle, pooled, pool, requests, workers, cfg.RequestTimeout)
	service.pooled = pooled
	service.store = store
	service.transport = transport
	service.protected = protected
	service.refresher = refresher
	service.sharedGlobalProxy = &sharedGlobalProxy
	service.ApplyHotConfig(cfg)
	service.discoverHiddenModels.Store(cfg.DiscoverHiddenModels)
	if camoufoxPath != "" {
		service.camoufoxWait = make(chan struct{})
	}
	admin := newRuntimeAdmin(lifecycle, pool, store, service, requests, login, workers, cfg)
	service.publishStatus = func() { admin.publishStatus(lifecycle) }
	admin.proxies = proxies
	admin.setProxyState(globalProxy, activeProxy, followSystem)
	service.proxies, service.rebindAccounts, service.refreshSystemProxy = proxies, admin.rebindAccounts, admin.refreshSystemProxy
	workers.proxyFailed = service.reportProxyFailure
	admin.syncProxyProbe(len(proxyList), false)
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", State: "completed"}, "协议运行时就绪", "accounts", len(accounts), "duration", time.Since(startedAt))
	unwatchNetwork := aistudio.WatchNetwork()
	closeRuntime := func() error {
		unwatchNetwork()
		admin.stopProxyProbe()
		err := workers.Close()
		camoufoxnative.WaitRetired()
		transport.CloseIdleConnections()
		return err
	}
	return service, admin, closeRuntime, nil
}

// firstEventPolicy 是单次请求开始时快照的首字超时与备用请求策略
type firstEventPolicy struct {
	hedgeAuto         bool
	hedgeAfter        time.Duration
	hedgeModels       []string
	firstEventTimeout time.Duration
}

// trackedService 封装单代生成服务的生命周期、模型目录同步、请求调度与跨账户重试
// 锁归属与加锁顺序（严格满足 modelSyncMu -> modelChangeMu -> lifecycleMu）：
//   - modelSyncMu：串行化模型目录快照刷新与启动收敛
//   - modelChangeMu：保护 modelRevision 与 modelApplied 单调版本对
//   - lifecycleMu：保护 state 跃迁、dataContext/dataCancel、transition*、modelRefreshDone 及启动期 step 写入
//   - 叶子锁：modelsMu（models）、modelRetriesMu（modelRetries）
//   - 叶子锁：catalogRoundMu（目录轮次与缺失探测）、shortQuotaRefreshMu（短 429 节流）
type trackedService struct {
	// continuationStep 是自动续写每轮的输出 token 数，保存设置后立即替换
	continuationStep atomic.Int64
	// buildNativeNonstream 表示非流式请求优先使用 Build 原生单次调用，保存设置后立即替换
	buildNativeNonstream atomic.Bool
	pooled               *aistudio.PooledService
	transport            *aistudio.MakerSuiteHTTPTransport
	protected            *aistudio.WorkerProtectedTransport
	refresher            *authRuntimeRefresher
	sharedGlobalProxy    *atomic.Pointer[string]
	proxies              *aistudio.ProxyPool
	rebindAccounts       func([]string)
	refreshSystemProxy   func() bool
	lifecycle            context.Context
	service              aistudio.Service
	catalog              modelCatalogService
	pool                 *aistudio.AccountPool
	store                *aistudio.AccountStore
	requests             *requestRegistry
	workers              *accountWorkerManager
	state                atomic.Int32
	lifecycleMu          sync.Mutex
	transitionDone       chan struct{}
	transitionErr        error
	transitionTimedOut   bool
	dataContext          context.Context
	dataCancel           context.CancelFunc
	modelsMu             sync.RWMutex
	models               []aistudio.Model
	modelSyncMu          sync.Mutex
	modelRetriesMu       sync.Mutex
	modelRetries         map[string]struct{}
	modelRefreshDone     <-chan struct{}
	modelChangeMu        sync.Mutex
	modelRevision        uint64
	modelApplied         uint64
	// catalogRoundMu 保护 catalogRoundAt、catalogRoundDone、missingModelProbes 与 lastMissingModelProbe
	catalogRoundMu sync.Mutex
	// catalogRoundAt 是上一轮启用账户目录读取的开始时间，巡检循环未运行时为零
	catalogRoundAt time.Time
	// catalogRoundDone 在进行中的一轮目录读取（启动时的目录同步或巡检）结束时关闭，没有这样的一轮时为 nil
	catalogRoundDone chan struct{}
	// catalogRoundWake 让巡检循环立即开始请求缺少模型时排定的一轮，值为刚读过目录、这一轮不再读的账户
	catalogRoundWake chan string
	// missingModelProbes 是各模型名因目录缺少它而重新读取一个账户目录的记录，由 catalogRoundMu 保护
	missingModelProbes map[string]missingModelProbe
	// lastMissingModelProbe 是最近一次读取，missingModelProbeReuse 内供其他模型名共用，由 catalogRoundMu 保护
	lastMissingModelProbe missingModelProbe
	// firstEventPolicy 是保存设置后立即替换的首字超时与备用请求策略快照
	firstEventPolicy atomic.Pointer[firstEventPolicy]
	// hedges 是正在进行的备用请求数
	hedges atomic.Int32
	// maxAccountSwitches 是一个请求因非额度失败换号的次数上限，保存设置后立即替换
	maxAccountSwitches atomic.Int64
	// accountSwitchInterval 是同一请求内换号前的最短等待间隔（纳秒），0 表示关闭
	accountSwitchInterval atomic.Int64
	// quotaSwitchLimit 编码额度失败换号上限：0 表示不限制，k > 0 表示最多换 k-1 次号（零值即默认不限）
	quotaSwitchLimit atomic.Int64
	// highDemandSwitchLimit 编码上游 503 后的换号上限：0 表示与其他失败共用 maxAccountSwitches，k > 0 表示单独计数、最多换 k-1 次号
	highDemandSwitchLimit atomic.Int64
	// modelGroups 是 MODEL_GROUPS 解析出的模型组，保存设置后立即替换
	modelGroups atomic.Pointer[[]config.ModelGroup]
	// modelMapping 是 MODEL_MAPPING 解析出的模型别名，保存设置后立即替换
	modelMapping atomic.Pointer[[]config.ModelAlias]
	// disconnects 记录各模型与通道最近的请求终态，判断成片断连
	disconnects disconnectTracker
	// discoverHiddenModels 表示同步账户目录时探测官网隐藏模型，保存设置后立即替换
	discoverHiddenModels atomic.Bool
	// visibility 是 BUILD_CHAT_MODELS 与 HIDE_MODELS 决定的公开模型范围，保存设置后立即替换
	visibility atomic.Pointer[modelVisibility]
	// camoufoxWait 在 Camoufox 后端的启动开始等待 Camoufox 下载时关闭，SpiderMonkey 后端为 nil
	camoufoxWait chan struct{}
	// step 是生成服务正在进行的启动或停止步骤，没有时为 nil，取值见 api.AdminStatus.Transition
	// 约束：启动步骤在持有 lifecycleMu 且服务仍在启动时写入，停止步骤由停止流程写入
	step atomic.Pointer[serviceStep]
	// publishStatus 向管理页推送生成服务状态快照
	publishStatus func()
	// timeout 是上游连续没有数据时结束请求的时长，保存设置后立即替换
	// 单位：纳秒
	timeout atomic.Int64
	// shortQuotaRefreshMu 保护 shortQuotaRefreshAt
	shortQuotaRefreshMu sync.Mutex
	// shortQuotaRefreshAt 记录各账户最近一次因不带详情 429 触发订阅状态刷新的时刻
	shortQuotaRefreshAt map[string]time.Time
	// shortQuotaRefreshInterval 是同一账户因不带详情 429 触发订阅状态刷新的最短间隔
	shortQuotaRefreshInterval time.Duration
	// shortQuotaRefreshes 跟踪由不带详情 429 触发的在途后台订阅状态刷新，停机时随 dataContext 取消并等待退出
	shortQuotaRefreshes sync.WaitGroup
	// mediaWaits 累计各内联附件文件在没有响应头时被取消的等待
	mediaWaits mediaWaits
}

// defaultShortQuotaRefreshInterval 是同一账户因不带详情 429 触发订阅状态刷新的最短间隔
const defaultShortQuotaRefreshInterval = time.Minute

// serviceStep 是生成服务的一个启动或停止步骤与进入该步骤的时刻
type serviceStep struct {
	name  string
	since time.Time
}

type modelCatalogService interface {
	RefreshAccountModels(context.Context, string, bool) ([]aistudio.Model, error)
	RefreshAccountState(context.Context, string, bool) (aistudio.AccountRefresh, error)
	ReclaimExpiredResources(context.Context) error
	CachedModels() []aistudio.Model
}

// newTrackedService 装配带生命周期与超时控制的协议服务，并注册短 429 订阅刷新观察器；service 须实现 modelCatalogService
func newTrackedService(
	lifecycle context.Context,
	service aistudio.Service,
	pool *aistudio.AccountPool,
	requests *requestRegistry,
	workers *accountWorkerManager,
	timeout time.Duration,
) *trackedService {
	catalog := service.(modelCatalogService)
	tracked := &trackedService{
		lifecycle: lifecycle, service: service, catalog: catalog, pool: pool, requests: requests, workers: workers,
		modelRetries: make(map[string]struct{}), catalogRoundWake: make(chan string, 1), missingModelProbes: make(map[string]missingModelProbe),
		publishStatus: func() {}, refreshSystemProxy: func() bool { return false }, shortQuotaRefreshAt: make(map[string]time.Time),
		shortQuotaRefreshInterval: defaultShortQuotaRefreshInterval,
	}
	tracked.timeout.Store(int64(timeout))
	tracked.SetRequestPolicy(nil, config.DefaultMaxAccountSwitches)
	if pool != nil {
		pool.SetShortQuotaObserver(tracked.refreshAccountStateAfterShortQuota)
	}
	return tracked
}

// Step 返回生成服务正在进行的启动或停止步骤与进入该步骤的时刻，没有步骤时 name 为空
func (service *trackedService) Step() (name string, since time.Time) {
	if step := service.step.Load(); step != nil {
		return step.name, step.since
	}
	return "", time.Time{}
}

func (service *trackedService) storeStep(name string) {
	if name == "" {
		service.step.Store(nil)
		return
	}
	service.step.Store(&serviceStep{name: name, since: time.Now()})
}

// enterStopStep 进入停止步骤 name、推送状态并写一行日志 message，staged 为 true 时日志属于停止阶段
func (service *trackedService) enterStopStep(staged bool, name, message string, attrs ...any) {
	service.storeStep(name)
	service.publishStatus()
	if staged {
		service.requests.logStage("service", "INFO", api.LogStage{Name: stopStage}, message, attrs...)
		return
	}
	service.requests.log("service", "INFO", message, attrs...)
}

func unfinished(done <-chan struct{}) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// enterLaunchStep 在生成服务仍在启动时进入启动步骤 name 并推送状态，停止开始后不再改动步骤
func (service *trackedService) enterLaunchStep(name string) {
	service.lifecycleMu.Lock()
	launching := service.state.Load() == serviceLaunching
	if launching {
		service.storeStep(name)
	}
	service.lifecycleMu.Unlock()
	if launching {
		service.publishStatus()
	}
}

// SetRequestPolicy 替换之后的请求使用的模型别名与换号次数上限
func (service *trackedService) SetRequestPolicy(mapping []config.ModelAlias, maxAccountSwitches int) {
	service.modelMapping.Store(&mapping)
	service.maxAccountSwitches.Store(int64(maxAccountSwitches))
}

// SetModelGroups 替换之后的请求使用的模型组
func (service *trackedService) SetModelGroups(groups []config.ModelGroup) {
	service.modelGroups.Store(&groups)
}

func (service *trackedService) groups() []config.ModelGroup {
	if groups := service.modelGroups.Load(); groups != nil {
		return *groups
	}
	return nil
}

// resolveModelAlias 解析 MODEL_MAPPING（去除 models/、末尾 [1m] 与思考后缀），命中时返回映射目标与 true
// 别名带思考后缀时该后缀替换目标自带的后缀
func (service *trackedService) resolveModelAlias(name string) (string, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(name), "models/")
	for _, alias := range service.aliases() {
		if alias.Alias == trimmed {
			return alias.Model, true
		}
	}
	if base, marked := aistudio.CutOneMillionContext(trimmed); marked {
		return service.resolveModelAlias(base)
	}
	open := strings.LastIndex(trimmed, "(")
	if open > 0 && strings.HasSuffix(trimmed, ")") {
		base := strings.TrimSpace(trimmed[:open])
		for _, alias := range service.aliases() {
			if alias.Alias == base {
				target, _, _ := aistudio.ApplyModelSuffix(alias.Model, aistudio.GenerationConfig{})
				return target + trimmed[open:], true
			}
		}
	}
	return "", false
}

// modelGroupModels 返回模型组对应的组名、有序模型列表与思考后缀；非模型组或与 MODEL_MAPPING 重名时返回 ok=false
// 优先级与目录一致：MODEL_MAPPING 优先于 MODEL_GROUPS
func (service *trackedService) modelGroupModels(name string) (groupName string, models []string, suffix string, ok bool) {
	if _, aliased := service.resolveModelAlias(name); aliased {
		return "", nil, "", false
	}
	name = strings.TrimSpace(name)
	trimmed := strings.TrimPrefix(name, "models/")
	for _, group := range service.groups() {
		if group.Name == trimmed {
			return group.Name, slices.Clone(group.Models), "", true
		}
	}
	if base, marked := aistudio.CutOneMillionContext(trimmed); marked {
		return service.modelGroupModels(base)
	}
	open := strings.LastIndex(trimmed, "(")
	if open > 0 && strings.HasSuffix(trimmed, ")") {
		base := strings.TrimSpace(trimmed[:open])
		for _, group := range service.groups() {
			if group.Name == base {
				return group.Name, slices.Clone(group.Models), trimmed[open:], true
			}
		}
	}
	return "", nil, "", false
}

// SetSwitchPolicy 替换之后的请求使用的最短换号间隔与额度失败换号上限
func (service *trackedService) SetSwitchPolicy(interval time.Duration, maxQuotaSwitches int, quotaLimited bool) {
	service.accountSwitchInterval.Store(int64(max(interval, 0)))
	if !quotaLimited {
		service.quotaSwitchLimit.Store(0)
		return
	}
	service.quotaSwitchLimit.Store(int64(max(maxQuotaSwitches, 0)) + 1)
}

// SetHighDemandSwitchLimit 替换之后的请求在上游返回 503 后的换号上限，separate 为 false 时与其他失败共用 MAX_ACCOUNT_SWITCHES
func (service *trackedService) SetHighDemandSwitchLimit(limit int, separate bool) {
	if !separate {
		service.highDemandSwitchLimit.Store(0)
		return
	}
	service.highDemandSwitchLimit.Store(int64(max(limit, 0)) + 1)
}

// ApplyHotConfig 热应用生成服务设置使其作用于后续请求，不影响进行中的请求
func (service *trackedService) ApplyHotConfig(cfg config.Config) {
	if service.pooled != nil {
		service.pooled.SetRequestOptions(aistudio.RequestOptions{
			BuildNativeNonstream:   cfg.BuildNativeNonstream,
			BuildChatProtocol:      cfg.BuildChatProtocol,
			YouTubeLinks:           cfg.YouTubeLinks,
			YouTubeLinksAgentic:    cfg.YouTubeLinksProcessing == config.YouTubeLinksProcessingAgentic,
			DiscoverHiddenModels:   cfg.DiscoverHiddenModels,
			StripThoughtSignatures: cfg.StripThoughtSignatures,
			ContinuationRewrite:    cfg.ContinuationRewrite,
			ContinuationPrompt:     cfg.ContinuationPrompt,
			ContinuationStep:       int64(cfg.OutputContinuationStep),
			FileSharing:            cfg.FileSharing,
			FileSharingUploads:     cfg.FileSharingUploads,
			FileSharingVideos:      cfg.FileSharingVideos,
		})
	}
	service.buildNativeNonstream.Store(cfg.BuildNativeNonstream)
	service.continuationStep.Store(int64(cfg.OutputContinuationStep))
	if groups, err := config.ParseModelGroups(cfg.ModelGroups); err == nil {
		service.SetModelGroups(groups)
	}
	if cfg.RequestTimeout > 0 {
		service.timeout.Store(int64(cfg.RequestTimeout))
	}
	service.visibility.Store(modelVisibilityOf(cfg))
	service.pool.SetGenerateContentAccounts(config.AccountList(cfg.GenerateContentAccounts))
	if cfg.BuildChatModels {
		service.pool.SetBuildChatAccounts(config.AccountList(cfg.BuildChatAccounts))
	} else {
		service.pool.SetBuildChatAccounts(nil)
	}
	if cfg.InitTimeout > 0 {
		if service.workers != nil {
			service.workers.SetInitTimeout(cfg.InitTimeout)
		}
		if service.protected != nil {
			service.protected.SetSetupTimeout(cfg.InitTimeout)
		}
	}
	if service.workers != nil && service.workers.camoufox != "" {
		hotCfg := cfg
		hotCfg.WAABackend = config.WAABackendCamoufox
		headed, sharedBrowser, noDisplayFallback := effectiveCamoufoxOptions(hotCfg, camoufoxHasDisplay())
		changed := service.workers.SetCamoufoxOptions(headed, sharedBrowser)
		if service.refresher != nil {
			service.refresher.SetCamoufoxHeaded(headed)
		}
		if changed && noDisplayFallback {
			service.requests.log("service", "WARN", "当前环境没有图形界面，Camoufox 有头模式不可用，改按无头模式运行")
		}
	}
	hedgeAuto, hedgeAfter, _ := config.ParseFirstEventHedge(cfg.FirstEventHedge)
	firstEventTimeout, _ := config.ParseFirstEventTimeout(cfg.FirstEventTimeout)
	service.firstEventPolicy.Store(&firstEventPolicy{
		hedgeAuto:         hedgeAuto,
		hedgeAfter:        hedgeAfter,
		hedgeModels:       config.ModelList(cfg.FirstEventHedgeModels),
		firstEventTimeout: firstEventTimeout,
	})
	mapping, _ := config.ParseModelMapping(cfg.ModelMapping)
	service.SetRequestPolicy(mapping, cfg.MaxAccountSwitches)
	switchInterval, _ := config.ParseAccountSwitchInterval(cfg.AccountSwitchInterval)
	quotaLimit, quotaLimited, _ := config.ParseMaxQuotaSwitches(cfg.MaxQuotaSwitches)
	service.SetSwitchPolicy(switchInterval, quotaLimit, quotaLimited)
	highDemandLimit, highDemandSeparate, _ := config.ParseMaxHighDemandSwitches(cfg.MaxHighDemandSwitches)
	service.SetHighDemandSwitchLimit(highDemandLimit, highDemandSeparate)
}

func (service *trackedService) currentFirstEventPolicy() firstEventPolicy {
	if policy := service.firstEventPolicy.Load(); policy != nil {
		return *policy
	}
	return firstEventPolicy{}
}

func (service *trackedService) requestTimeout() time.Duration {
	return time.Duration(service.timeout.Load())
}

func (service *trackedService) switchInterval() time.Duration {
	return time.Duration(service.accountSwitchInterval.Load())
}

func (service *trackedService) currentCamoufoxProxy() string {
	if service.sharedGlobalProxy != nil {
		if proxy := service.sharedGlobalProxy.Load(); proxy != nil {
			return *proxy
		}
	}
	return ""
}

// setSharedGlobalProxy 同步更新生成服务内部各传输、续签器与 Worker 管理器持有的默认出口代理
func (service *trackedService) setSharedGlobalProxy(proxy string) error {
	if service.transport != nil {
		if err := service.transport.SetGlobalProxy(proxy); err != nil {
			return err
		}
	}
	if service.sharedGlobalProxy != nil {
		copyProxy := proxy
		service.sharedGlobalProxy.Store(&copyProxy)
	}
	if service.workers != nil {
		service.workers.SetGlobalProxy(proxy)
	}
	if service.refresher != nil {
		service.refresher.SetGlobalProxy(proxy)
	}
	return nil
}

// applyUpstreamChannels 热替换上游通道，必要时在后台为缺失 Build 目录的账户补拉 Build 目录
func (service *trackedService) applyUpstreamChannels(channels []string) {
	if service.pool == nil {
		return
	}
	wasBuild := service.pool.BuildEnabled()
	service.pool.SetUpstreamChannels(upstreamChannels(channels))
	if service.catalog != nil {
		service.modelSyncMu.Lock()
		service.applyCachedModelCatalog()
		service.modelSyncMu.Unlock()
	}
	if wasBuild || !service.pool.BuildEnabled() || service.pooled == nil {
		return
	}
	missing := service.pool.AccountsMissingBuildCatalog()
	if len(missing) == 0 {
		return
	}
	service.lifecycleMu.Lock()
	dataCtx := service.dataContext
	running := service.state.Load() == serviceRunning && dataCtx != nil && dataCtx.Err() == nil
	service.lifecycleMu.Unlock()
	if !running {
		return
	}
	go func() {
		updated := false
		for _, accountID := range missing {
			if dataCtx.Err() != nil {
				return
			}
			reqCtx, cancel := service.lifecycleRequestContext(dataCtx)
			ok, err := service.pooled.RefreshBuildCatalog(reqCtx, accountID)
			cancel()
			if err != nil {
				if dataCtx.Err() == nil {
					service.requests.log(accountID, "WARN", "Build 模型目录同步失败", "error", err)
				}
				continue
			}
			if ok {
				updated = true
			}
		}
		if updated && dataCtx.Err() == nil {
			service.modelSyncMu.Lock()
			service.applyCachedModelCatalog()
			service.modelSyncMu.Unlock()
			service.publishModelAccess()
		}
	}()
}

func (service *trackedService) isDiscoverHiddenModels() bool {
	return service.discoverHiddenModels.Load()
}

// applyDiscoverHiddenModels 热切换官网隐藏模型探测：关闭时立即从目录剥离并持久化，开启时在运行中后台增量探测
func (service *trackedService) applyDiscoverHiddenModels(enabled bool) {
	if service.discoverHiddenModels.Swap(enabled) == enabled {
		return
	}
	if !enabled {
		if service.pooled != nil && service.pooled.ClearHiddenModels() > 0 {
			service.modelSyncMu.Lock()
			service.applyCachedModelCatalog()
			service.modelSyncMu.Unlock()
		}
		service.publishModelAccess()
		return
	}
	service.lifecycleMu.Lock()
	dataCtx := service.dataContext
	running := service.state.Load() == serviceRunning && dataCtx != nil && dataCtx.Err() == nil
	service.lifecycleMu.Unlock()
	if !running || service.catalog == nil {
		return
	}
	accounts := service.modelCatalogAccountIDs()
	if len(accounts) == 0 {
		return
	}
	go func() {
		for result := range service.refreshAccountModelCatalogs(dataCtx, accounts, false) {
			if dataCtx.Err() != nil {
				return
			}
			if !result.skipped && result.err == nil && len(result.models) > 0 {
				service.modelSyncMu.Lock()
				service.applyCachedModelCatalog()
				service.modelSyncMu.Unlock()
				service.publishModelAccess()
			}
		}
	}()
}

func (service *trackedService) ApplyChannelsAndHidden(cfg config.Config) {
	service.applyUpstreamChannels(cfg.UpstreamChannels)
	service.applyDiscoverHiddenModels(cfg.DiscoverHiddenModels)
}

// waitSwitchInterval 等满从 lastFailureAt 算起的最短换号间隔，等待期间 ctx 取消则立即返回
func (service *trackedService) waitSwitchInterval(ctx context.Context, requestID string, lastFailureAt time.Time) error {
	interval := service.switchInterval()
	if interval <= 0 || lastFailureAt.IsZero() {
		return nil
	}
	remaining := interval - time.Since(lastFailureAt)
	if remaining <= 0 {
		return nil
	}
	if requestID != "" && service.requests != nil {
		service.requests.logRequestProgress(requestID, "request", "INFO", "等待换号间隔", "wait", remaining.Round(time.Millisecond))
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (service *trackedService) aliases() []config.ModelAlias {
	if mapping := service.modelMapping.Load(); mapping != nil {
		return *mapping
	}
	return nil
}
