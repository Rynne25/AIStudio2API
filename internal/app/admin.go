package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/egress"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// runtimeAdmin 实现单代生成服务的管理端操作、状态快照推送与账户生命周期协调
// 锁归属（除 applyProxyMu 先于 proxyMu 外互不嵌套）：
//   - publishMu：串行化管理页 SSE 状态快照的生成与推送，保证先生成的快照先到达
//   - applyProxyMu：串行化更换出口
//   - proxyMu：保护 globalProxy、activeProxy、followSystem 与 config.Proxy 的读写
//   - probeMu：保护代理池后台探测协程取消函数 probeCancel，释锁后再调用 cancel
//   - transitionMu：保护各账户进行中的后台收尾表 transitions，释锁后再取消或等待完成
//   - verifyMu：保护各出口下次后台验证核对时刻表 verifyNext
type runtimeAdmin struct {
	publishMu   sync.Mutex
	lifecycle   context.Context
	pool        *aistudio.AccountPool
	store       *aistudio.AccountStore
	service     *trackedService
	requests    *requestRegistry
	login       aistudio.IsolatedLoginDriver
	workers     *accountWorkerManager
	configPath  string
	config      config.Config
	proxies     *aistudio.ProxyPool
	proxyMu     sync.RWMutex
	globalProxy string
	activeProxy string
	probeMu     sync.Mutex
	probeCancel context.CancelFunc

	applyProxyMu sync.Mutex
	// directCheck 在后台确认直连期间持有，同一时刻只确认一次
	directCheck sync.Mutex
	// followSystem 表示 PROXY 留空，出口随系统代理
	followSystem bool

	transitionMu sync.Mutex
	// transitions 是各账户进行中的后台收尾：启停收尾与添加、导入、登录后的目录同步
	transitions map[string]*accountTransition
	verifyMu    sync.Mutex
	// verifyNext 记录各出口下一次导入后后台验证核对的最早开始时刻
	verifyNext map[string]time.Time
	// verifyStagger 是同一出口上相邻两次导入后后台验证核对的最短间隔，单位为时间，默认 defaultVerifyStaggerInterval
	verifyStagger time.Duration
	// checkAccess 在导入前探测 AI Studio 页面访问，由 newRuntimeAdmin 设为 chromeauth.CheckAccess
	checkAccess func(context.Context, *aistudio.StorageState, string, int) (string, error)
	// accountCommit 返回提交账户变更所用的当前管理接口与结束函数，结束前生成服务不换代
	// 约束：持有期间不执行浏览器交互或后台目录同步，提交完成后立即释放
	accountCommit  func() (*runtimeAdmin, func())
	onAccountSaved func(accountID string)
}

// accountTransition 是一次进行中的账户后台收尾
type accountTransition struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type adminOperationError struct {
	status  int
	code    string
	message string
}

func (err *adminOperationError) Error() string {
	return err.message
}

func (err *adminOperationError) HTTPStatus() int {
	return err.status
}

func (err *adminOperationError) ErrorCode() string {
	return err.code
}

// invalidConfigError 将配置校验失败标记为客户端输入错误
func invalidConfigError(err error) error {
	return &adminOperationError{status: http.StatusBadRequest, code: "invalid_config", message: err.Error()}
}

func newRuntimeAdmin(
	lifecycle context.Context,
	pool *aistudio.AccountPool,
	store *aistudio.AccountStore,
	service *trackedService,
	registry *requestRegistry,
	login aistudio.IsolatedLoginDriver,
	workers *accountWorkerManager,
	cfg config.Config,
) *runtimeAdmin {
	admin := &runtimeAdmin{
		lifecycle: lifecycle, pool: pool, store: store, service: service, requests: registry, login: login,
		workers:       workers,
		configPath:    ".env",
		config:        cfg,
		verifyStagger: defaultVerifyStaggerInterval,
		checkAccess:   chromeauth.CheckAccess,
	}
	admin.accountCommit = func() (*runtimeAdmin, func()) { return admin, func() {} }
	return admin
}

func (admin *runtimeAdmin) Status(context.Context) (api.AdminStatus, error) {
	counts := api.AdminAccountCounts{}
	for _, account := range admin.pool.Status() {
		counts.Total++
		switch account.State {
		case aistudio.AccountReady:
			counts.Ready++
		case aistudio.AccountBusy:
			counts.Busy++
		case aistudio.AccountCooldown:
			counts.Cooldown++
		case aistudio.AccountAuthRequired:
			counts.AuthRequired++
		}
	}
	state := admin.service.State()
	running := state == "RUNNING"
	status := api.AdminStatus{
		State:          state,
		Running:        running,
		Ready:          running && counts.Ready+counts.Busy > 0,
		Version:        buildVersion(),
		Time:           time.Now(),
		ActiveRequests: admin.requests.count(),
		Accounts:       counts,
		Camoufox:       camoufoxnative.PreparationState(),
		ChromeImport:   chromeauth.Supported,
	}
	if step, since := admin.service.Step(); step != "" {
		status.Transition, status.TransitionSince = step, &since
	}
	return status, nil
}

// adminAccountsSnapshot 返回账户池脱敏状态与 store 中无法载入的账户目录
func adminAccountsSnapshot(pool *aistudio.AccountPool, store *aistudio.AccountStore) []api.AdminAccount {
	statuses := pool.AdminStatus()
	accounts := make([]api.AdminAccount, 0, len(statuses))
	for _, status := range statuses {
		accounts = append(accounts, adminAccountDTO(status))
	}
	if store != nil {
		for _, failure := range store.Failures() {
			accounts = append(accounts, api.AdminAccount{ID: failure.ID, Label: failure.ID, State: string(aistudio.AccountUnavailable), Models: []string{}, CallableModels: []string{}, Message: failure.Err.Error()})
		}
	}
	return accounts
}

// Accounts 返回各账户的状态，无法载入的账户目录列为不可用，原因写明出错的文件
func (admin *runtimeAdmin) Accounts(context.Context) ([]api.AdminAccount, error) {
	return adminAccountsSnapshot(admin.pool, admin.store), nil
}

// AccountExits 并发查询各账户出口代理的公网 IP 与地理位置，每个代理一行，查询失败的代理带原因
func (admin *runtimeAdmin) AccountExits(ctx context.Context) ([]api.AccountExit, error) {
	var proxies []string
	for _, status := range admin.pool.Status() {
		if !slices.Contains(proxies, status.Egress) {
			proxies = append(proxies, status.Egress)
		}
	}
	exits := make([]api.AccountExit, len(proxies))
	var wait sync.WaitGroup
	for index, proxy := range proxies {
		wait.Go(func() {
			exits[index] = api.AccountExit{Proxy: proxy}
			exit, err := egress.Lookup(ctx, proxy)
			if err != nil {
				exits[index].Error = err.Error()
				return
			}
			exits[index].IP, exits[index].Country, exits[index].Timezone, exits[index].Locale = exit.IP, exit.Country, exit.Timezone, exit.Locale
		})
	}
	wait.Wait()
	return exits, nil
}

// accountEnvironment 异步确定新账户的语言与时区并返回单次调用的等待函数
// locale 或 timezone 为空时按 proxy 出口地理位置填充，查询失败回退本机设置并记 WARN 日志
func (admin *runtimeAdmin) accountEnvironment(ctx context.Context, proxy string, locale string, timezone string) func() egress.Exit {
	type lookup struct {
		exit egress.Exit
		err  error
	}
	result := make(chan lookup, 1)
	go func() {
		exit, err := egress.Environment(ctx, proxy, strings.TrimSpace(locale), timezone)
		result <- lookup{exit, err}
	}()
	return func() egress.Exit {
		found := <-result
		exit := found.exit
		if found.err != nil {
			admin.requests.log("auth", "WARN", "查询出口位置失败，账户语言与时区使用本机设置", "locale", exit.Locale, "timezone", exit.Timezone, "error", found.err)
		} else if exit.IP != "" {
			admin.requests.log("auth", "INFO", "账户语言与时区按出口位置填写", "egress", exit.IP, "country", exit.Country, "locale", exit.Locale, "timezone", exit.Timezone)
		}
		return exit
	}
}

// StartService 使用管理器提供的启动生命周期启动生成服务
func (admin *runtimeAdmin) StartService(ctx context.Context) (api.AdminStatus, error) {
	startedAt := time.Now()
	models, started, err := admin.service.Start(ctx, func() {
		admin.publishRuntimeSnapshot(ctx)
	})
	if errors.Is(err, errServiceTransitioning) {
		return admin.Status(ctx)
	}
	if err != nil {
		admin.publishRuntimeSnapshot(ctx)
		if errors.Is(err, context.Canceled) && admin.service.State() == "STOPPED" {
			admin.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", State: "cancelled"}, "生成服务启动已取消", "duration", time.Since(startedAt))
			return admin.Status(ctx)
		}
		admin.requests.logStage("service", "ERROR", api.LogStage{Name: "生成服务启动", State: "failed"}, "生成服务启动失败", "duration", time.Since(startedAt), "error", err)
		if errors.Is(err, aistudio.ErrNoEligibleAccount) {
			return api.AdminStatus{}, &adminOperationError{
				status: http.StatusBadRequest, code: "account_required", message: "请先启用一个可用账户",
			}
		}
		return api.AdminStatus{}, err
	}
	if len(models) == 0 {
		admin.requests.logStage("service", "ERROR", api.LogStage{Name: "生成服务启动", State: "failed"}, "生成服务启动失败", "duration", time.Since(startedAt), "error", "没有可用账户")
		return api.AdminStatus{}, &adminOperationError{
			status: http.StatusBadRequest, code: "account_required", message: "请先添加一个可用账户",
		}
	}
	if started {
		admin.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", State: "completed"}, "生成服务就绪",
			"models", len(models), "workers", fmt.Sprintf("%d/%d", len(admin.workers.WarmAccountIDs()), admin.workers.PrewarmTarget()),
			"duration", time.Since(startedAt))
	} else {
		admin.requests.log("service", "INFO", "生成服务运行中",
			"models", len(models), "workers", fmt.Sprintf("%d/%d", len(admin.workers.WarmAccountIDs()), admin.workers.PrewarmTarget()))
	}
	return admin.publishRuntimeSnapshot(ctx), nil
}

// stopStage 是停止生成服务各行日志所属的阶段名
const stopStage = "生成服务停止"

// StopService 停止生成服务并把经过写成一个日志阶段，服务本来就停着时不写日志
func (admin *runtimeAdmin) StopService(ctx context.Context) (api.AdminStatus, error) {
	startedAt := time.Now()
	stage := func(level, state, message string, attrs ...any) {
		admin.requests.logStage("service", level, api.LogStage{Name: stopStage, State: state}, message, attrs...)
	}
	active := admin.service.State() != "STOPPED"
	if active {
		stage("INFO", "", "生成服务停止", "workers", len(admin.workers.WarmAccountIDs()))
	}
	stopped, err := admin.service.Stop()
	if err != nil {
		stage("ERROR", "failed", "生成服务停止失败", "duration", time.Since(startedAt), "error", err)
		return api.AdminStatus{}, err
	}
	if stopped || active {
		stage("INFO", "completed", "生成服务已停止", "duration", time.Since(startedAt))
	}
	return admin.publishRuntimeSnapshot(ctx), nil
}

// syncModelCache 在账户写入后刷新权威快照
func (admin *runtimeAdmin) syncModelCache() {
	ctx := admin.lifecycle
	_ = admin.service.SyncModels(ctx)
	admin.publishRuntimeSnapshot(ctx)
}

func (admin *runtimeAdmin) syncAccountModelCatalog(ctx context.Context, account *aistudio.Account) {
	ctx = aistudio.ContextWithRefreshSteps(ctx, func(step aistudio.AccountStep, _, _ int) {
		if step != aistudio.AccountStepWaiting {
			step = ""
		} else {
			admin.requests.log("auth", "INFO", refreshStepMessages[step], "account", account.ID)
		}
		admin.pool.SetTransition(account.ID, aistudio.AccountSyncing, step)
	})
	models, err := admin.service.syncAccountModels(ctx, account.ID)
	if err != nil {
		admin.service.publishModelAccess()
		return
	}
	if len(models) > 0 {
		admin.requests.log(account.Config.Label, "INFO", "账户模型目录同步完成", "models", len(models))
	}
	admin.service.publishModelAccess()
}

// publishStatus 生成并推送生成服务状态快照
// 约束：快照在 publishMu 内生成并推送，后生成的快照后到达管理页
func (admin *runtimeAdmin) publishStatus(ctx context.Context) {
	admin.publishMu.Lock()
	defer admin.publishMu.Unlock()
	status, _ := admin.Status(ctx)
	admin.requests.publish(api.AdminEvent{Type: "status", Data: status})
}

// publishRuntimeSnapshot 推送管理页权威运行状态并返回其中的服务状态
func (admin *runtimeAdmin) publishRuntimeSnapshot(ctx context.Context) api.AdminStatus {
	admin.publishMu.Lock()
	defer admin.publishMu.Unlock()
	status, _ := admin.Status(ctx)
	models, _ := admin.CatalogModels(ctx)
	admin.requests.publish(api.AdminEvent{Type: "status", Data: status})
	admin.requests.publish(api.AdminEvent{Type: "models", Data: map[string]any{"models": models}})
	admin.requests.publishAccounts(admin.pool, admin.store)
	return status
}

func (admin *runtimeAdmin) account(accountID string) (api.AdminAccount, error) {
	if status, ok := admin.pool.AdminAccountStatus(accountID); ok {
		return adminAccountDTO(status), nil
	}
	return api.AdminAccount{}, accountOperationError(fmt.Errorf("%w: %s", aistudio.ErrAccountNotFound, accountID))
}

func (admin *runtimeAdmin) proxyPoolStatus() []api.AdminProxy {
	statuses := admin.proxies.Status()
	pool := make([]api.AdminProxy, 0, len(statuses))
	for _, status := range statuses {
		pool = append(pool, api.AdminProxy{
			Proxy: status.Proxy, Available: status.Available, Accounts: status.Accounts, CheckedAt: status.CheckedAt, Error: status.Error,
		})
	}
	return pool
}

// setProxyState 记下正在使用的出口，followSystem 表示 PROXY 留空、使用系统代理或直连
func (admin *runtimeAdmin) setProxyState(globalProxy, activeProxy string, followSystem bool) {
	admin.proxyMu.Lock()
	admin.followSystem = followSystem
	admin.globalProxy = strings.TrimSpace(globalProxy)
	admin.activeProxy = strings.TrimSpace(activeProxy)
	admin.config.Proxy = admin.activeProxy
	admin.proxyMu.Unlock()
}

func (admin *runtimeAdmin) currentGlobalProxy() string {
	admin.proxyMu.RLock()
	defer admin.proxyMu.RUnlock()
	return admin.globalProxy
}

func (admin *runtimeAdmin) currentActiveProxy() string {
	admin.proxyMu.RLock()
	active := admin.activeProxy
	fallback := admin.config.Proxy
	admin.proxyMu.RUnlock()
	if active != "" {
		return active
	}
	return fallback
}

// ProxyState 返回当前生效的代理展示串与代理池健康状态
func (admin *runtimeAdmin) ProxyState() (string, []api.AdminProxy) {
	return admin.currentActiveProxy(), admin.proxyPoolStatus()
}

// ApplyProxy 热更新全局默认代理与代理池：更新传输、续签与 Worker 配置，并通过后台排空换绑重建受影响账户的 Worker，不中断进行中的请求
func (admin *runtimeAdmin) ApplyProxy(rawProxy string) error {
	admin.applyProxyMu.Lock()
	defer admin.applyProxyMu.Unlock()
	return admin.applyProxyLocked(rawProxy)
}

// refreshSystemProxy 在 PROXY 留空时重新读取系统代理，与正在使用的出口不同时换用
// 系统代理被清空时先在后台确认直连能连上才换：代理软件退出后直连多半不通，留在原代理上请求立即报错，代理重新打开即可用
// 返回是否已换用出现或更换后的系统代理
func (admin *runtimeAdmin) refreshSystemProxy() bool {
	switch system, changed := admin.systemProxyChange(); {
	case !changed:
	case system != "":
		admin.followSystemProxy()
		return true
	case admin.directCheck.TryLock():
		go func() {
			defer admin.directCheck.Unlock()
			if checkProxy(admin.lifecycle, "") == nil {
				admin.followSystemProxy()
			}
		}()
	}
	return false
}

// systemProxyChange 返回当前的系统代理，以及 PROXY 留空且它与正在使用的出口不同
func (admin *runtimeAdmin) systemProxyChange() (string, bool) {
	system := systemProxy()
	admin.proxyMu.RLock()
	defer admin.proxyMu.RUnlock()
	return system, admin.followSystem && system != admin.activeProxy
}

// followSystemProxy 把出口换成当前的系统代理
func (admin *runtimeAdmin) followSystemProxy() {
	admin.applyProxyMu.Lock()
	defer admin.applyProxyMu.Unlock()
	system, changed := admin.systemProxyChange()
	if !changed {
		return
	}
	egress := "直连"
	if system != "" {
		egress = redactedProxy(system)
	}
	admin.requests.log("service", "INFO", "系统代理已变化，换用新的出口", "egress", egress)
	if err := admin.applyProxyLocked(""); err != nil {
		admin.requests.log("service", "WARN", "代理改绑失败", "error", err)
	}
}

// applyProxyLocked 解析 rawProxy 并换用新的出口，调用方持有 applyProxyMu
func (admin *runtimeAdmin) applyProxyLocked(rawProxy string) error {
	if admin.proxies == nil || admin.service == nil {
		return nil
	}
	proxyList, globalProxy, activeProxy, fromSystem := resolveProxyConfig(rawProxy)
	followSystem := fromSystem || len(proxyList) == 0
	prevGlobal := admin.currentGlobalProxy()
	prevActive := admin.currentActiveProxy()
	if activeProxy == prevActive && globalProxy == prevGlobal {
		admin.setProxyState(globalProxy, activeProxy, followSystem)
		return nil
	}
	if err := admin.service.setSharedGlobalProxy(globalProxy); err != nil {
		return err
	}
	admin.setProxyState(globalProxy, activeProxy, followSystem)
	changed, err := admin.proxies.SetProxies(prevGlobal, proxyList)
	admin.syncProxyProbe(len(proxyList), true)
	if len(changed) > 0 {
		admin.rebindAccounts(changed)
	} else {
		admin.publishRuntimeSnapshot(admin.lifecycle)
	}
	return err
}

func (admin *runtimeAdmin) effectiveProxy(accountProxy string) string {
	if proxy := strings.TrimSpace(accountProxy); proxy != "" {
		return proxy
	}
	if proxy := admin.proxies.Next(); proxy != "" {
		return proxy
	}
	return admin.currentGlobalProxy()
}

func (admin *runtimeAdmin) loginRequest(account *aistudio.Account, directory string) aistudio.IsolatedLoginRequest {
	return aistudio.IsolatedLoginRequest{
		Directory: directory, Proxy: account.EffectiveProxy(admin.currentGlobalProxy()),
		Locale: account.Config.Locale, Timezone: account.Config.Timezone,
	}
}

func adminAccountDTO(status aistudio.AccountStatus) api.AdminAccount {
	renewedAt, hasRenewal := pairingRenewalState(status.Directory)
	account := api.AdminAccount{
		ID: status.ID, Label: status.Label, Note: status.Note, Enabled: status.Enabled, State: string(status.State),
		Proxy: status.Proxy, Egress: status.Egress, Locale: status.Locale, Timezone: status.Timezone,
		Models: append([]string{}, status.Models...), BenefitTier: status.BenefitTier, Message: status.Message,
		AddedAt:          status.AddedAt,
		PairingRenewedAt: renewedAt,
		Transition:       string(status.Transition), ActiveRequests: status.ActiveRequests, CatalogError: status.CatalogError,
		TransitionStep: string(status.TransitionStep), TransitionIndex: status.TransitionIndex, TransitionTotal: status.TransitionTotal,
		VerificationRequired: status.VerificationRequired,
		DeviceBoundSession:   status.DeviceBoundSession && !hasRenewal,
		LoginExpiring:        status.LoginExpiring,
		MigratedModels:       status.MigratedModels,
		CallableModels:       append([]string{}, status.CallableModels...),
	}
	if status.Transition != "" {
		account.TransitionSince = &status.TransitionSince
	}
	return account
}

// accountTimezone 返回去掉不可见字符后的账户时区，为空时返回空串，无法加载时返回带原值的错误
func accountTimezone(value string) (string, error) {
	timezone := aistudio.NormalizeTimezone(value)
	if timezone == "" {
		return "", nil
	}
	if _, err := time.LoadLocation(timezone); err != nil {
		return "", fmt.Errorf("账户 timezone 无效: %q", value)
	}
	return timezone, nil
}

func invalidAccount(err error) error {
	return &adminOperationError{
		status: http.StatusBadRequest, code: "invalid_account", message: err.Error(),
	}
}

func accountOperationError(err error) error {
	switch {
	case errors.Is(err, aistudio.ErrAccountNotFound):
		return &adminOperationError{
			status: http.StatusNotFound, code: "account_not_found", message: err.Error(),
		}
	case errors.Is(err, aistudio.ErrAccountLeased):
		return &adminOperationError{
			status: http.StatusConflict, code: "account_busy", message: err.Error(),
		}
	default:
		return err
	}
}
