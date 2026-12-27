package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/waa"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	waaCreateURL      = "https://waa-pa.clients6.google.com/$rpc/google.internal.waa.v1.Waa/Create"
	waaRequestKey     = "lmnUSbltwc5ULv48iKLX"
	waaAPIKey         = "AIzaSyBGb5fGAyC-pRcRU6MUHb__b_vKha71HRE"
	waaLifetime       = 12 * time.Hour
	makerSuiteRPCURL  = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/"
	loggingContextURL = makerSuiteRPCURL + "GetLoggingContext"
)

// workerRuntime 是 Camoufox 页面与 SpiderMonkey VM 两种 WAA 后端共同提供的 Worker 能力
type workerRuntime interface {
	Proof(context.Context, string, string) (string, error)
	ProtocolHeaders(context.Context) (http.Header, error)
	PageCatalog() camoufoxnative.PageCatalog
	SendProtected(context.Context, string, http.Header, protectedBody) (*camoufoxnative.ProtectedResponse, error)
	StorageCookies(context.Context) ([]byte, error)
	// MergeSetCookieHeaders 把账户在页面之外取得的响应 Cookie 写入页面
	MergeSetCookieHeaders(context.Context, []string, string) error
	// Reload 按官网冷启动重新载入页面，返回新页面就绪后使用的 runtime
	Reload(context.Context) (workerRuntime, error)
	Close() error
}

// waaInterpreterHashes 记录本进程已执行过的解释器版本
var waaInterpreterHashes sync.Map

// goWAARuntime 以 SpiderMonkey BotGuard VM 与账户固定出口 HTTP 承担官网页面的 WAA 职责
// 锁归属：vmMu 保护 vm、vmExpires、refreshing、interpreter/Hash、closed、定时器、running 与 chat
// streamzMu 保护 vmStreamz；elementsMu 保护 elementsSent；promoMu 保护 promoModels
// bgMu 保护 bgCtx、bgCancel、bgClosed 及后台任务 WaitGroup 登记
// 锁序：vmMu -> elements.mu / vitals.mu / analytics.mu / surveys.mu
// 上述各锁之下为叶锁：streamzMu、elementsMu、promoMu、session.mu、storage.mu、pageCache.mu、bgMu
type goWAARuntime struct {
	options        camoufoxnative.Options
	client         *http.Client
	profile        waa.Profile
	userAgent      string
	acceptLanguage string
	pageURL        string
	pageLoaded     time.Time
	pageFlags      pageFlags
	headers        http.Header
	// pageCatalog 是页面载入时目录 RPC 的响应正文
	pageCatalog    camoufoxnative.PageCatalog
	cacheDirectory string
	// session 是账户 Cookie 状态，重新载入后的页面与原页面共用
	session *sessionCookies
	// pageCache 是账户页面子资源的 HTTP 缓存元数据，重新载入后的页面与原页面共用
	pageCache *pageCache

	vmMu            sync.Mutex
	vm              *waa.Runtime
	vmExpires       time.Time
	refreshing      *vmRefresh
	interpreterHash string
	interpreter     string
	closed          bool
	refreshTimer    *time.Timer
	incidentsTimer  *time.Timer
	// pointer 是本页面上可信指针与焦点所在的位置，本页面新建的 VM 共用
	pointer *waa.Pointer
	// rhythm 是账户点击与粘贴的事件节奏
	rhythm rhythm.Rhythm
	// settings 是页面运行设置中上次写入的系统指令与函数声明，以及 Grounding with Google Search 与 Function calling 开关的状态
	settings pageSettings
	// previous 是重新载入前的页面，新页面的文档响应到达时它像官网页面卸载一样发出并停止上报
	previous *goWAARuntime
	// running 是最近一次点击 Run 或 Rerun 取 proof 的 VM，随后的 GenerateContent 响应开始与结束时在其中派发指针下元素被替换的事件
	running *waa.Runtime
	// chat 是本页上一个 GenerateContent 的对话轮次（无对话、点过 New chat 或非 200 时为 nil）
	// 与 running 同由 vmMu 保护
	chat []json.RawMessage

	// uiLocale 是官网前端主程序地址声明的界面语言
	uiLocale string
	// serviceStreamz 是页面 WAA 服务 logger 的 1828 上报通道，记录 Waa/Create 耗时与 challenge 解码耗时
	serviceStreamz *streamzReporter
	streamzMu      sync.Mutex
	// vmStreamz 是各 VM 包装层 logger 的 1828 上报通道
	vmStreamz map[*waa.Runtime]*streamzReporter
	// telemetry 是页面 WIZ 数据中 clearcut 上报用到的值
	telemetry pageTelemetry
	// scriptReport 是页面载入 BotGuard 解释器脚本时的 CSP 违规报告，文档没有 report-only CSP 时 policy 为空
	scriptReport cspReport
	// vitals 是页面载入的 1957 与 2584 上报
	vitals *pageVitals
	// elements 是页面载入的 2712 界面元素日志
	elements *pageElements
	// elementsSent 在本页上一批 2712 上报的请求结束时关闭
	elementsMu   sync.Mutex
	elementsSent chan struct{}
	// analytics 是页面载入的 GTM 与 GA4 上报
	analytics *pageAnalytics
	// windowID 是页面 sessionStorage 中的浏览器窗口 ID，重新载入后的页面沿用
	windowID string
	// peopleKey 是页面 WIZ 数据中经 gapi 读取账户资料的 API key
	peopleKey string
	// clientDetails 是页面 gapi 请求的 X-ClientDetails，取账户指纹的 appVersion、platform 与 User-Agent
	clientDetails string
	// cookieBarLanguage 是 Cookie 提示条按文档 lang 选出的文案语言
	cookieBarLanguage string
	// pageLang 是页面文档 <html lang> 属性，用于 HaTS 问卷触发语言
	pageLang string
	// storage 是页面写入、随账户保存的 localStorage 项
	storage *pageStorage
	// pageModel 是本页按官网顺序选出的初始页面模型全名（models/<ID>）
	pageModel string
	// promoMu 保护 promoModels（本页 ListPromos 返回的未过期推广模型短名集合）
	promoMu     sync.Mutex
	promoModels map[string]bool
	// galleryOnce 保证本页至多发出一次 GetAppletGalleryConfig；mainShown 在主体渲染发出字体请求后关闭，确保跟进 RPC 排在主体字体之后
	galleryOnce   sync.Once
	mainShownOnce sync.Once
	mainShown     chan struct{}
	// settled 在页面就绪后关闭，前端模块补载与统计脚本等它关闭后再请求
	settled chan struct{}
	// loggingExtension 保存 GetLoggingContext 返回后立即发布的 X-Goog-Ext-519733851-Bin
	// loggingExtensionAt 记录发布时刻（UnixNano），供画廊按传播延迟（100 ms）判定是否携带
	loggingExtension   atomic.Pointer[string]
	loggingExtensionAt atomic.Int64
	// startupDone 在启动请求全部返回后关闭；preferencesReady 在 GetUserPreferences 写入 preferences 后关闭
	// tokenReady 在 GenerateAccessToken 写入 accessToken、tokenStatus 与 tokenAt 后关闭；cookieBarDone 在 2a.json 结束后关闭
	startupDone      chan struct{}
	preferencesReady chan struct{}
	tokenReady       chan struct{}
	cookieBarOnce    sync.Once
	cookieBarDone    chan struct{}
	preferences      []byte
	accessToken      string
	// tokenStatus 是 GenerateAccessToken 的 HTTP 状态码，请求没有得到响应时为 0
	tokenStatus int
	tokenAt     time.Time
	// mediaAcknowledged 表示已确认首次上传素材提示；appFolderCalled 表示本页已按 shareReplay(1) 发过 GetAppFolder
	// skippedInserts 累计因空闲不足跳过的插入附件步数，在下一次 RunProof 时计入跳过步数
	mediaAcknowledged atomic.Bool
	appFolderCalled   atomic.Bool
	skippedInserts    atomic.Int64
	// attachedFiles 是页面上传后显示在输入框中、尚未随 GenerateContent 发出的附件，键为 Drive 文件 ID，值为读取它的 pageDrive
	attachedFiles sync.Map
	// surveys 是页面在回答结束后请求 HaTS 问卷的状态
	surveys pageSurveys
	// bgMu 保护页面后台任务的取消上下文、关闭状态与登记计数，Close 时取消并等待所有后台页面活动结束
	bgMu           sync.Mutex
	bgCtx          context.Context
	bgCancel       context.CancelFunc
	bgClosed       bool
	bgGroup        sync.WaitGroup
	telemetryGroup sync.WaitGroup
	unloading      atomic.Bool
	// clientHandedOff 表示 HTTP 客户端归另一个页面：多开的页面共用主页面的客户端，重新载入后归新页面；Close 时不关闭其空闲连接
	clientHandedOff atomic.Bool
}

// backgroundKey 在上下文中标记页面后台任务，其请求正文排在其他请求之后发送
type backgroundKey struct{}

// startBackground 在页面生命周期内启动后台任务，继承 parent 中的值但不随 parent 取消，页面已关闭时不启动并返回 false，Close 时取消并等待结束
func (runtime *goWAARuntime) startBackground(parent context.Context, run func(context.Context)) bool {
	runtime.bgMu.Lock()
	if runtime.bgClosed {
		runtime.bgMu.Unlock()
		return false
	}
	if runtime.bgCtx == nil {
		runtime.bgCtx, runtime.bgCancel = context.WithCancel(context.Background())
	}
	pageCtx := runtime.bgCtx
	runtime.bgGroup.Add(1)
	runtime.bgMu.Unlock()
	go func() {
		defer runtime.bgGroup.Done()
		ctx := pageCtx
		if parent != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(context.WithoutCancel(parent))
			stop := context.AfterFunc(pageCtx, cancel)
			defer func() {
				stop()
				cancel()
			}()
		}
		run(context.WithValue(ctx, backgroundKey{}, true))
	}()
	return true
}

// afterBackground 在页面生命周期内延迟 delay 后执行后台任务，页面关闭时立即取消并不执行
func (runtime *goWAARuntime) afterBackground(parent context.Context, delay time.Duration, run func(context.Context)) {
	runtime.startBackground(parent, func(bg context.Context) {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-bg.Done():
			return
		case <-timer.C:
			run(bg)
		}
	})
}

// startTelemetrySend 异步发送一次遥测请求，由 telemetryGroup 追踪并在 Close 前等待退出
// 普通阶段受 bgCtx 取消且超时 1 min，卸载阶段给予独立 5 s 收尾窗口；后台已关闭时返回 false
func (runtime *goWAARuntime) startTelemetrySend(unloading bool, run func(context.Context)) bool {
	runtime.bgMu.Lock()
	if runtime.bgClosed {
		runtime.bgMu.Unlock()
		return false
	}
	if unloading {
		runtime.telemetryGroup.Add(1)
		runtime.bgMu.Unlock()
		go func() {
			defer runtime.telemetryGroup.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			run(ctx)
		}()
		return true
	}
	if runtime.bgCtx == nil {
		runtime.bgCtx, runtime.bgCancel = context.WithCancel(context.Background())
	}
	pageCtx := runtime.bgCtx
	runtime.telemetryGroup.Add(1)
	runtime.bgMu.Unlock()
	go func() {
		defer runtime.telemetryGroup.Done()
		ctx, cancel := context.WithTimeout(pageCtx, time.Minute)
		defer cancel()
		run(ctx)
	}()
	return true
}

// closeBackground 标记页面后台已关闭、取消后台上下文并等待已启动的后台任务与遥测收尾结束
func (runtime *goWAARuntime) closeBackground() {
	runtime.bgMu.Lock()
	runtime.bgClosed = true
	cancel := runtime.bgCancel
	runtime.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	runtime.bgGroup.Wait()
	runtime.telemetryGroup.Wait()
}

// vmRefreshTimeout 是后台重建 VM 的期限
const vmRefreshTimeout = 2 * time.Minute

// vmRefresh 是一次后台 VM 重建，done 关闭后 err 为重建结果
type vmRefresh struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
}

// pageRPC 是官网页面自身发出的 MakerSuite 请求方法与正文
type pageRPC struct {
	method string
	body   string
}

// pageCatalogStartupRPCs 是官网页面启动请求中的权益与模型目录请求，Worker 就绪前需要它们的正文
var pageCatalogStartupRPCs = []pageRPC{
	{"GetAiStudioBenefitTier", "[]"},
	{"ListModels", "[]"},
}

// pageStartupRPCs 是页面启动时与 GetLoggingContext、Waa/Create、目录请求并发的其余启动 RPC
// 按发出顺序分三组：GetUserPreferences、GenerateAccessToken（每页 1 次）、ListIncidentsHistory 与 ListPromos
var pageStartupRPCs = [][]pageRPC{
	{{"GetUserPreferences", "[]"}},
	{{"GenerateAccessToken", `["users/me"]`}},
	{incidentsRPC, {"ListPromos", "[]"}},
}

// pageStartupTimes 是官网页面载入中各组启动请求在 GetLoggingContext 之后的发出时刻
// 单位为毫秒；每行是一次预检已缓存的官网载入，共四次
// 各列依次为 GetUserPreferences、Waa/Create、GenerateAccessToken、
// ListIncidentsHistory 与 ListPromos、GetAiStudioBenefitTier 与 ListModels
var pageStartupTimes = [][5]int{{49, 119, 124, 125, 150}, {25, 36, 40, 61, 85}, {40, 53, 71, 95, 120}, {26, 38, 53, 74, 95}}

// pageStartupOffsets 返回这次载入各组启动请求在 GetLoggingContext 之后的发出时刻：随机取官网的一次载入，整体按 0.9–1.1 倍缩放
func pageStartupOffsets() [5]time.Duration {
	sample := pageStartupTimes[rand.IntN(len(pageStartupTimes))]
	scale := 0.9 + 0.2*rand.Float64()
	var offsets [5]time.Duration
	for index, milliseconds := range sample {
		offsets[index] = time.Duration(float64(milliseconds) * scale * float64(time.Millisecond))
	}
	return offsets
}

// pageFollowupRPCs 是官网页面在启动请求完成后接着发出的请求
var pageFollowupRPCs = []pageRPC{
	{"ListRecentApplets", "[]"},
	{"ListPrompts", "[100]"},
}

// gdpProfileRPC 是官网导航栏在账户有订阅权益时读取 Google Developer Program 权益的请求
var gdpProfileRPC = pageRPC{"GetGdpProfileAndBenefits", "[]"}

// incidentsRPC 是官网页面打开期间按 incidentsPollInterval 轮询的服务事件请求
var incidentsRPC = pageRPC{"ListIncidentsHistory", "[]"}

// incidentsPollInterval 是官网页面从启动时的第一次 ListIncidentsHistory 算起的固定轮询周期
const incidentsPollInterval = 10 * time.Minute

// pageFlags 是官网页面内联数据中决定页面自身请求的构建开关
type pageFlags struct {
	// gdpProfile 为开关 45806340：导航栏读取 Google Developer Program 权益
	gdpProfile bool
	// plusBenefit 为开关 45777963：Plus 权益计为订阅权益
	plusBenefit bool
	// gdpClaim 为开关 45854328：导航栏为未加入 Google Developer Program、可领取额度的账户显示领取入口
	gdpClaim bool
	// billingTargeting 为开关 45822819：读取结算账号后以 EvaluateTargeting 查询各账号
	billingTargeting bool
	// loggingContextMaxAge 为页面数据 NHyHAe：localStorage 中上一次 GetLoggingContext 结果的有效毫秒数，0 时不使用
	loggingContextMaxAge int64
	// buildAgency 为 TSDtV 中标志 45831005 的取值（nil 表示缺失或非布尔），按官方结构解析
	buildAgency *bool
	// interactionModels 为 TSDtV 中标志 45898955 的模型名单，interactionBackground 为标志 45898956 的取值
	interactionModels     []string
	interactionBackground bool
	// defaultModel 为 TSDtV 中标志 45863024 的官网新对话页默认模型名（models/<ID>）
	defaultModel string
	// startupModules 为页面数据 wLLAl：模块载入器启动时载入的前端模块
	startupModules []string
	// deferred 为 deferredModules 中各开关的取值
	deferred map[string]bool
	// promos 为侧栏推广位按顺序选取的模型推广，开关 45934547 关闭时为空
	promos []promoCard
}

// parsePageFlags 读取官网页面内联数据中的构建开关
func parsePageFlags(body []byte) pageFlags {
	enabled := func(id string) bool { return bytes.Contains(body, []byte("["+id+",null,true,")) }
	flags := pageFlags{
		gdpProfile:       enabled("45806340"),
		plusBenefit:      enabled("45777963"),
		gdpClaim:         enabled("45854328"),
		billingTargeting: enabled("45822819"),
		buildAgency:      camoufoxnative.BuildAgencyFromHTML(body),
		defaultModel:     camoufoxnative.DefaultPromptModelFromHTML(body),
	}
	if match := startupModulesPattern.FindSubmatch(body); match != nil {
		_ = json.Unmarshal(match[1], &flags.startupModules)
	}
	if enabled("45934547") {
		flags.promos = parsePromoCards(body)
	}
	flags.deferred = map[string]bool{}
	for _, module := range deferredModules {
		if module.flag != "" {
			flags.deferred[module.flag] = enabled(module.flag)
		}
	}
	flags.interactionModels, flags.interactionBackground = camoufoxnative.InteractionModelsFromHTML(body)
	if match := loggingContextMaxAgePattern.FindSubmatch(body); match != nil {
		flags.loggingContextMaxAge, _ = strconv.ParseInt(string(match[1]), 10, 64)
	}
	return flags
}

// startupModulesPattern 匹配页面数据中的 wLLAl
var startupModulesPattern = regexp.MustCompile(`"wLLAl":(\[[^\]]*\])`)

// loggingContextMaxAgePattern 匹配页面数据中的 NHyHAe
var loggingContextMaxAgePattern = regexp.MustCompile(`"NHyHAe":(\d+)`)

// loggingContextStorageKey 是官网页面记录上一次 GetLoggingContext 结果的 localStorage 项
const loggingContextStorageKey = "ais_glcr"

// loggingContextRequest 返回 GetLoggingContext 请求正文
// ais_glcr 记录在 maxAge 毫秒内时带上结果（[1]/[0]），否则为空消息 []
func loggingContextRequest(storage map[string]string, maxAge int64, now time.Time) []byte {
	var record struct {
		Timestamp json.Number `json:"timestamp"`
		Result    string      `json:"result"`
	}
	if maxAge <= 0 || json.Unmarshal([]byte(storage[loggingContextStorageKey]), &record) != nil || record.Timestamp == "" || record.Result == "" {
		return []byte("[]")
	}
	stamp, err := record.Timestamp.Int64()
	if err != nil || now.UnixMilli()-stamp > maxAge {
		return []byte("[]")
	}
	if record.Result == "true" {
		return []byte("[1]")
	}
	return []byte("[0]")
}

// loggingContextRecord 返回官网页面在 GetLoggingContext 响应后写入 ais_glcr 的值：响应第 2 项为 B 时结果为 true
func loggingContextRecord(body []byte, now time.Time) string {
	var response []json.RawMessage
	result := false
	if json.Unmarshal(body, &response) == nil && len(response) > 1 {
		var value string
		result = json.Unmarshal(response[1], &value) == nil && value == "B"
	}
	return fmt.Sprintf(`{"timestamp":%d,"result":"%t"}`, now.UnixMilli(), result)
}

// requestsGDPProfile 按官网导航栏条件判断是否读取 Google Developer Program 权益
// 需 gdpProfile 开启且 GetAiStudioBenefitTier 返回订阅权益（Plus 另需 plusBenefit）
func (flags pageFlags) requestsGDPProfile(benefitTier []byte) bool {
	if !flags.gdpProfile {
		return false
	}
	tier, err := decodeBenefitTier(benefitTier)
	if err != nil || tier == BenefitTierPlus && !flags.plusBenefit {
		return false
	}
	return tier != BenefitTierFree
}

// pageTogglesPattern 匹配官网页面内联脚本写入的构建开关数组
var pageTogglesPattern = regexp.MustCompile(`window\["_F_toggles_default_MakerSuite"\] = \[([^\]]*)\]`)

// pageStringGlobalPattern 匹配官网页面内联脚本以 var 声明的构建字符串
var pageStringGlobalPattern = regexp.MustCompile(`var (_F_cssRowKey|_F_combinedSignature) = '([^']*)'`)

// pageGlobals 返回官网页面内联脚本声明的当前构建全局值
func pageGlobals(body []byte) map[string]any {
	globals := map[string]any{}
	if match := pageTogglesPattern.FindSubmatch(body); match != nil {
		toggles := []any{}
		for _, item := range strings.Split(string(match[1]), ",") {
			if value, err := strconv.ParseInt(strings.TrimSpace(item), 0, 64); err == nil {
				toggles = append(toggles, float64(value))
			}
		}
		globals["_F_toggles_default_MakerSuite"] = toggles
	}
	for _, match := range pageStringGlobalPattern.FindAllSubmatch(body, -1) {
		globals[string(match[1])] = string(match[2])
	}
	return globals
}

// newGoWAAHTTPClient 创建由 runtime 手动处理重定向的固定出口客户端
func newGoWAAHTTPClient(proxyURL string) (*http.Client, error) {
	client, err := NewProxyHTTPClient(proxyURL)
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client, nil
}

// NewSpiderMonkeyWorker 启动单个账户的 SpiderMonkey WAA runtime
// 进入 StartupBootstrappingWAA 时页面已载入而 WAA 尚未就绪，此时登记页面注册表并调用 options.PageReady
// 该阶段页面 RPC 与 Drive 上传已可用，取 proof 需等 WAA 就绪
