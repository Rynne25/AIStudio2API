package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	appconfig "github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/waa"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func NewSpiderMonkeyWorker(ctx context.Context, accountID string, options camoufoxnative.Options) (*NativeWorker, error) {
	if accountID == "" {
		return nil, fmt.Errorf("缺少账户 ID")
	}
	var worker *NativeWorker
	progress := options.StartupProgress
	options.StartupProgress = func(stage camoufoxnative.StartupStage) {
		if stage == camoufoxnative.StartupBootstrappingWAA {
			pageWorkers.Store(accountID, worker)
			if options.PageReady != nil {
				options.PageReady()
			}
		}
		if progress != nil {
			progress(stage)
		}
	}
	reportGoStartup(options, camoufoxnative.StartupPreparingBrowser)
	runtime, fingerprint, err := newGoPageRuntime(options)
	if err != nil {
		return nil, err
	}
	worker = &NativeWorker{
		accountID: accountID,
		runtime:   runtime,
		state: WorkerState{
			AccountID: accountID,
			Phase:     WorkerBusy,
			PID:       os.Getpid(),
			RuntimeID: "spidermonkey-waa",
		},
	}
	if err := runtime.open(ctx, fingerprint); err != nil {
		pageWorkers.CompareAndDelete(accountID, worker)
		_ = runtime.Close()
		return nil, err
	}
	worker.stateMu.Lock()
	worker.state.PageURL = runtime.pageURL
	worker.stateMu.Unlock()
	worker.setPhase(WorkerReady)
	return worker, nil
}

// Reload 以同一 HTTP 客户端与账户 Cookie 按官网冷启动重新载入页面，返回新页面的 runtime
func (runtime *goWAARuntime) Reload(ctx context.Context) (workerRuntime, error) {
	options := runtime.options
	options.StartupProgress = nil
	options.Model = ""
	next, fingerprint, err := pageRuntime(options, runtime.client, runtime.session, runtime.pageCache)
	if err != nil {
		return nil, err
	}
	next.windowID = runtime.windowID
	next.storage = runtime.storage
	next.previous = runtime
	if err := next.open(ctx, fingerprint); err != nil {
		next.clientHandedOff.Store(true)
		return nil, err
	}
	runtime.clientHandedOff.Store(true)
	return next, nil
}

// open 按官网冷启动载入页面：请求文档与子资源、预热认证并发出页面启动 RPC，再初始化 WAA VM
func (runtime *goWAARuntime) open(ctx context.Context, fingerprint map[string]any) (err error) {
	defer func() {
		if err != nil {
			runtime.closeTelemetry()
			runtime.closeBackground()
		}
	}()
	ctx = withResend(ctx)
	options := runtime.options
	requestedModel := strings.TrimPrefix(strings.TrimSpace(options.Model), "models/")
	if requestedModel != "" {
		runtime.pageURL += "?temporary=true&model=" + url.QueryEscape(requestedModel)
	} else {
		runtime.pageURL += "?temporary=true"
	}
	runtime.profile.PageURL = runtime.pageURL
	runtime.profile.HasFocus = true
	runtime.profile.Locale, _ = fingerprint["navigator.language"].(string)
	runtime.profile.TimeZone, _ = fingerprint["timezone"].(string)
	originStorage := map[string]string{}
	for _, origin := range runtime.cookies().Origins {
		if origin.Origin != aiStudioOrigin {
			continue
		}
		for _, item := range origin.LocalStorage {
			originStorage[item.Name] = item.Value
		}
	}
	if runtime.storage == nil {
		if runtime.storage, err = loadPageStorage(options.StorageStatePath); err != nil {
			return err
		}
	}
	runtime.profile.LocalStorage = maps.Clone(originStorage)
	maps.Copy(runtime.profile.LocalStorage, runtime.storage.snapshot())
	appVersion, _ := fingerprint["navigator.appVersion"].(string)
	platform, _ := fingerprint["navigator.platform"].(string)
	runtime.clientDetails = clientDetails(appVersion, platform, runtime.userAgent)
	runtime.cacheDirectory = filepath.Join(filepath.Dir(filepath.Dir(options.StorageStatePath)), appconfig.WAAInterpreterCacheName)
	var releaseNav func()
	if release, navErr := camoufoxnative.AcquirePrewarmNavigate(ctx); navErr != nil {
		return navErr
	} else if release != nil {
		releaseNav = release
		defer func() {
			if releaseNav != nil {
				releaseNav()
			}
		}()
	}
	reportGoStartup(options, camoufoxnative.StartupLoadingAIStudio)
	apiKey, document, err := runtime.loadPage(ctx)
	if err != nil {
		return err
	}
	if runtime.previous != nil {
		runtime.previous.closeTelemetry()
		runtime.previous = nil
	}
	runtime.uiLocale = uiLocale(document.frontendBundle())
	runtime.cookieBarLanguage = cookieBarLanguage(document.lang)
	runtime.pageLang = strings.TrimSpace(document.lang)
	runtime.serviceStreamz = runtime.newStreamz(nil)
	page, err := url.Parse(runtime.pageURL)
	if err != nil {
		return err
	}
	_, warmCache := runtime.pageCache.lookup(document.frontendBundle(), time.Now())
	if err := runtime.loadDocumentResources(ctx, document); err != nil {
		return err
	}
	if releaseNav != nil {
		releaseNav()
		releaseNav = nil
	}
	documentTiming(runtime.profile.Navigation, time.Since(runtime.profile.NavigationStart), warmCache)
	_, cookieDecided := runtime.profile.LocalStorage[cookieBarStorageKey]
	consentOptional := runtime.pageCache.notes(cookieBarConfigURL(runtime.cookieBarLanguage)).ConsentOptional
	if runtime.telemetry.label != "" {
		runtime.vitals = newPageVitalsState(runtime.sendClearcut, runtime.telemetry, runtime.uiLocale, runtime.location(), runtime.profile.NavigationStart, runtime.profile.Navigation, page.Path, pageVitalsState{
			cookieBar: !cookieDecided && !consentOptional,
			warmCache: warmCache,
		})
	}
	if runtime.windowID == "" {
		runtime.windowID = pageWindowID()
	}
	runtime.profile.SessionStorage = map[string]string{windowIDStorageKey: runtime.windowID}
	var prefModel string
	latestStorage := runtime.storage.updateAsync(func(items map[string]string) bool {
		changed := false
		for name, value := range originStorage {
			if _, exists := items[name]; !exists {
				items[name] = value
				changed = true
			}
		}
		prefJSON, picked := syncUserPreference(items[userPreferenceStorageKey], runtime.pageFlags.defaultModel)
		prefModel = picked
		if items[userPreferenceStorageKey] != prefJSON {
			items[userPreferenceStorageKey] = prefJSON
			changed = true
		}
		tour, tourExpire := syncXapTourStorage(items, time.Now())
		if items[xapTourStorageKey] != tour || items[xapTourExpireStorageKey] != tourExpire {
			items[xapTourStorageKey] = tour
			items[xapTourExpireStorageKey] = tourExpire
			changed = true
		}
		return changed
	})
	runtime.profile.LocalStorage = latestStorage
	runtime.settled = make(chan struct{})
	runtime.startBackground(ctx, runtime.loadPageScripts)
	initialModel := fullModelName(requestedModel)
	if initialModel == "" {
		initialModel = prefModel
	}
	if initialModel == "" {
		initialModel = fullModelName(runtime.pageFlags.defaultModel)
	}
	runtime.pageModel = initialModel
	visitID, err := newVisitID()
	if err != nil {
		return err
	}
	runtime.elements = newPageElements(runtime.sendClearcut, runtime.uiLocale, runtime.location(), runtime.telemetry.experiments, runtime.windowID, runtime.profile.Locale, initialModel)
	runtime.elements.viewport, _ = numberValue(runtime.profile.Window["innerHeight"])
	runtime.elements.width, _ = numberValue(runtime.profile.Window["innerWidth"])
	runtime.elements.theme, runtime.elements.dark = runtime.pageTheme()
	runtime.elements.render = func(part pageRenderPart, images []string) {
		runtime.loadRenderedResources(ctx, document, part, images)
	}
	runtime.elements.needGallery = func() {
		runtime.loadGallery(ctx, apiKey, visitID)
	}
	runtime.elements.onMainShown = runtime.markMainShown
	runtime.elements.promos = runtime.pageFlags.promos
	runtime.elements.load(runtime.profile.NavigationStart.Add(time.Duration(navigationInt(runtime.profile.Navigation, "domInteractive")) * time.Millisecond))
	if modules, err := newPageModules(document, runtime.pageFlags.startupModules); err != nil {
		slog.Warn("AI Studio 页面缺少入门卡片模块，跳过预载", "error", err)
	} else {
		dependency, module := modules.next(starterDependency), modules.next(starterModule)
		runtime.startBackground(ctx, func(bg context.Context) {
			if runtime.loadStarters(bg, dependency, module) && closedBefore(bg, runtime.settled) {
				runtime.loadDeferred(bg, modules, append(runtime.pageCache.notes(dependency).Modules, runtime.pageCache.notes(module).Modules...))
			}
		})
	}
	if runtime.scriptReport.policy != "" {
		if runtime.scriptReport.loader, err = runtime.pageCache.loader(runtime.scriptReport.bundle); err != nil {
			slog.Warn("AI Studio 前端主程序缺少脚本加载调用位置，跳过 CSP 报告", "error", err)
			runtime.scriptReport.policy = ""
		}
	}
	runtime.loadPageIcons(ctx, document)
	runtime.startBackground(ctx, runtime.authWarmup)
	reportGoStartup(options, camoufoxnative.StartupLocatingWAA)
	type loggingContext struct {
		extension string
		body      []byte
		err       error
	}
	loggingDone := make(chan loggingContext, 1)
	go func() {
		extension, body, err := runtime.loggingContextHeader(ctx, apiKey, visitID)
		loggingDone <- loggingContext{extension, body, err}
	}()
	type catalogResult struct {
		tier          []byte
		models        []byte
		resolvedModel string
	}
	catalogDone := make(chan catalogResult, 1)
	pageStarted := time.Now()
	offsets := pageStartupOffsets()
	go func() {
		pauseContext(ctx, time.Until(pageStarted.Add(offsets[4])))
		tierDone := make(chan []byte, 1)
		go func() {
			tier := runtime.sendPageRPCs(ctx, apiKey, visitID, runtime.currentLoggingExtension(), pageCatalogStartupRPCs[:1])[0]
			runtime.startBackground(ctx, func(bg context.Context) {
				runtime.requestGDPProfile(bg, apiKey, visitID, tier, runtime.currentLoggingExtension)
			})
			tierDone <- tier
		}()
		models := runtime.sendPageRPCs(ctx, apiKey, visitID, runtime.currentLoggingExtension(), pageCatalogStartupRPCs[1:])[0]
		catalogModels := parseCatalogModels(models)
		var resolvedModel string
		if requestedFull := fullModelName(requestedModel); requestedFull != "" && slices.ContainsFunc(catalogModels, func(item catalogModel) bool { return item.name == requestedFull && item.chat }) {
			resolvedModel = requestedFull
		} else {
			resolvedModel = resolveInitialPageModel(catalogModels, prefModel, runtime.pageFlags.defaultModel)
		}
		if resolvedModel != "" {
			runtime.elements.setInitialModel(resolvedModel)
		}
		tierBody := <-tierDone
		tier, _ := decodeBenefitTier(tierBody)
		runtime.elements.catalog(time.Now(), tier.HeaderValue(), benefitEvent(tierBody), catalogModels)
		catalogDone <- catalogResult{tier: tierBody, models: models, resolvedModel: resolvedModel}
	}()
	runtime.requestStartup(ctx, apiKey, visitID, pageStarted, offsets)
	runtime.startBackground(ctx, func(bg context.Context) {
		if !closedBefore(bg, runtime.tokenReady) {
			return
		}
		if runtime.mainShown != nil && !closedBefore(bg, runtime.mainShown) {
			return
		}
		runtime.sendFollowupRPCs(bg, apiKey, visitID, runtime.currentLoggingExtension())
	})
	type startedVM struct {
		vm  *waa.Runtime
		err error
	}
	vmDone := make(chan startedVM, 1)
	pauseContext(ctx, time.Until(pageStarted.Add(offsets[1])))
	challenge, err := runtime.createChallenge(ctx, nil)
	if err == nil {
		go func() {
			vm, err := runtime.startVM(ctx, challenge)
			vmDone <- startedVM{vm, err}
		}()
	}
	logging := <-loggingDone
	catalog := <-catalogDone
	if err != nil {
		return err
	}
	if logging.err != nil {
		if started := <-vmDone; started.vm != nil {
			runtime.closeVM(started.vm)
		}
		return logging.err
	}
	extension := logging.extension
	runtime.pageCatalog = camoufoxnative.PageCatalog{
		Logging:      logging.body,
		Tier:         catalog.tier,
		Models:       catalog.models,
		Bundle:       document.frontendBundle(),
		BuildAgency:  runtime.pageFlags.buildAgency,
		DefaultModel: runtime.pageFlags.defaultModel,
	}
	runtime.pageCatalog.InteractionModels, runtime.pageCatalog.InteractionBackground = runtime.pageFlags.interactionModels, runtime.pageFlags.interactionBackground
	var correctedPref string
	if catalog.resolvedModel != "" {
		runtime.pageModel = catalog.resolvedModel
		if requestedModel == "" && prefModel == "" {
			runtime.storage.updateAsync(func(items map[string]string) bool {
				var current struct {
					PromptModel string `json:"promptModel"`
				}
				if json.Unmarshal([]byte(items[userPreferenceStorageKey]), &current) == nil && strings.TrimSpace(current.PromptModel) != "" {
					return false
				}
				updated := withPromptModel(items[userPreferenceStorageKey], catalog.resolvedModel)
				if items[userPreferenceStorageKey] == updated {
					return false
				}
				items[userPreferenceStorageKey] = updated
				correctedPref = updated
				return true
			})
		}
	}
	runtime.headers = http.Header{}
	runtime.headers.Set("user-agent", runtime.userAgent)
	runtime.headers.Set("x-goog-api-key", apiKey)
	runtime.headers.Set("x-goog-authuser", strconv.Itoa(options.AuthUser))
	runtime.headers.Set("x-user-agent", "grpc-web-javascript/0.1")
	runtime.headers.Set("x-aistudio-visit-id", visitID)
	if extension != "" {
		runtime.headers.Set("x-goog-ext-519733851-bin", extension)
	}
	reportGoStartup(options, camoufoxnative.StartupBootstrappingWAA)
	started := <-vmDone
	if started.err != nil {
		return started.err
	}
	vm := started.vm
	if err := settle(ctx, vm.Settle); err != nil {
		runtime.closeVM(vm)
		return err
	}
	runtime.vm = vm
	close(runtime.settled)
	if correctedPref != "" {
		prefValue := correctedPref
		runtime.startBackground(ctx, func(bg context.Context) {
			runtime.syncLocalStorageToVM(bg, map[string]string{userPreferenceStorageKey: prefValue})
		})
	}
	runtime.startBackground(ctx, runtime.dismissOverlays)
	runtime.scheduleRefresh()
	runtime.scheduleIncidents(pageStarted.Add(incidentsPollInterval), apiKey, visitID, extension)
	return nil
}

// scheduleIncidents 在 at 发出 ListIncidentsHistory 并按 incidentsPollInterval 循环调度；发布后调用方持有 vmMu
func (runtime *goWAARuntime) scheduleIncidents(at time.Time, apiKey string, visitID string, extension string) {
	runtime.incidentsTimer = time.AfterFunc(time.Until(at), func() {
		runtime.vmMu.Lock()
		if runtime.closed {
			runtime.vmMu.Unlock()
			return
		}
		runtime.scheduleIncidents(at.Add(incidentsPollInterval), apiKey, visitID, extension)
		runtime.vmMu.Unlock()
		runtime.startBackground(nil, func(bg context.Context) {
			runtime.sendPageRPCs(bg, apiKey, visitID, extension, []pageRPC{incidentsRPC})
		})
	})
}

// scheduleRefresh 在 waaLifetime 到期时于后台重建 VM；发布后调用方持有 vmMu
func (runtime *goWAARuntime) scheduleRefresh() {
	runtime.vmExpires = time.Now().Add(waaLifetime)
	if runtime.refreshTimer != nil {
		runtime.refreshTimer.Stop()
	}
	runtime.refreshTimer = time.AfterFunc(waaLifetime, func() {
		runtime.vmMu.Lock()
		defer runtime.vmMu.Unlock()
		if !runtime.closed && !time.Now().Before(runtime.vmExpires) {
			runtime.refreshVM()
		}
	})
}

func reportGoStartup(options camoufoxnative.Options, stage camoufoxnative.StartupStage) {
	if options.StartupProgress != nil {
		options.StartupProgress(stage)
	}
}

// profileFromFingerprint 将账户指纹映射为宿主现场值
func profileFromFingerprint(config map[string]any) (waa.Profile, string, string) {
	profile := waa.Profile{Window: map[string]any{}, Navigator: map[string]any{}, Screen: map[string]any{}, Document: map[string]any{}}
	for key, value := range config {
		scope, name, found := strings.Cut(key, ".")
		if !found {
			continue
		}
		switch scope {
		case "navigator":
			profile.Navigator[name] = value
		case "screen":
			profile.Screen[name] = value
		case "window":
			profile.Window[name] = value
		}
	}
	for _, name := range []string{"availLeft", "availTop"} {
		if _, ok := profile.Screen[name]; !ok {
			profile.Screen[name] = 0
		}
	}
	for _, device := range []struct{ count, kind string }{{"mediaDevices:micros", "audioinput"}, {"mediaDevices:webcams", "videoinput"}} {
		if count, _ := numberValue(config[device.count]); count > 0 {
			profile.MediaInputs = append(profile.MediaInputs, device.kind)
		}
	}
	profile.Navigator["doNotTrack"] = "unspecified"
	profile.Navigator["globalPrivacyControl"] = false
	if _, ok := profile.Navigator["languages"]; !ok {
		if language, _ := config["navigator.language"].(string); language != "" {
			profile.Navigator["languages"] = camoufoxnative.LocaleLanguages(language)
		}
	}
	// 由窗口位置与内外窗差值推导内容区原点 mozInnerScreenX/Y，保证浮动窗与带书签栏窗口的几何及 PointerEvent 屏幕坐标自洽
	if _, ok := profile.Window["mozInnerScreenX"]; !ok {
		if sx, okSX := numberValue(profile.Window["screenX"]); okSX {
			ow, okOW := numberValue(profile.Window["outerWidth"])
			iw, okIW := numberValue(profile.Window["innerWidth"])
			sideBorder := 0.0
			if okOW && okIW && ow > iw {
				sideBorder = (ow - iw) / 2
			}
			profile.Window["mozInnerScreenX"] = sx + sideBorder
		}
	}
	if _, ok := profile.Window["mozInnerScreenY"]; !ok {
		if sy, okSY := numberValue(profile.Window["screenY"]); okSY {
			oh, okOH := numberValue(profile.Window["outerHeight"])
			ih, okIH := numberValue(profile.Window["innerHeight"])
			if okOH && okIH && oh >= ih {
				ow, okOW := numberValue(profile.Window["outerWidth"])
				iw, okIW := numberValue(profile.Window["innerWidth"])
				sideBorder := 0.0
				if okOW && okIW && ow > iw {
					sideBorder = (ow - iw) / 2
				}
				profile.Window["mozInnerScreenY"] = sy + (oh - ih) - sideBorder
			}
		}
	}
	userAgent, _ := config["navigator.userAgent"].(string)
	if userAgent == "" {
		userAgent = publicDiscoveryUserAgent
	}
	acceptLanguage, _ := config["headers.Accept-Language"].(string)
	if acceptLanguage == "" {
		language, _ := config["navigator.language"].(string)
		acceptLanguage = camoufoxnative.AcceptLanguageHeader(language)
	}
	return profile, userAgent, acceptLanguage
}

func numberValue(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case int:
		return float64(number), true
	case json.Number:
		parsed, err := number.Float64()
		return parsed, err == nil
	}
	return 0, false
}

// gaSessionState 是已授予分析同意（gcs=G111）时单个 GA4 目标在同账户多标签页与重载间复用的会话状态
type gaSessionState struct {
	sid  int64
	sct  int
	last time.Time
}

// sessionCookies 是 SpiderMonkey runtime 跨页共享的账户 Cookie、RotateCookies 令牌与 GA4 会话状态，由 mu 保护
type sessionCookies struct {
	mu    sync.Mutex
	state StorageState
	// received 是页面响应下发、尚未由 takeReceived 取走的 Cookie，按到达顺序排列
	received   []CookieBatch
	rotateBody string
	gaCID      string
	gaSessions map[string]gaSessionState
}

// analyticsIdentity 返回账户在分析存储已授权（gcs=G111）时某个 GA4 目标的 cid、是否首次访问、sid、sct 与是否新会话
func (session *sessionCookies) analyticsIdentity(tagID string, now time.Time) (string, bool, int64, int, bool) {
	session.mu.Lock()
	defer session.mu.Unlock()
	firstVisit := session.gaCID == ""
	if firstVisit {
		session.gaCID = strconv.FormatUint(uint64(rand.Uint32()>>1), 10) + "." + strconv.FormatInt(now.Unix(), 10)
	}
	if session.gaSessions == nil {
		session.gaSessions = map[string]gaSessionState{}
	}
	current, ok := session.gaSessions[tagID]
	if ok && now.Sub(current.last) < analyticsSessionTimeout {
		current.last = now
		session.gaSessions[tagID] = current
		return session.gaCID, firstVisit, current.sid, current.sct, false
	}
	next := gaSessionState{sid: now.Unix(), sct: current.sct + 1, last: now}
	session.gaSessions[tagID] = next
	return session.gaCID, firstVisit, next.sid, next.sct, true
}

// touchAnalyticsSession 刷新该 GA4 目标的最近活跃时刻
func (session *sessionCookies) touchAnalyticsSession(tagID string, now time.Time) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if current, ok := session.gaSessions[tagID]; ok {
		current.last = now
		session.gaSessions[tagID] = current
	}
}

// cookies 返回当前账户 Cookie 状态副本
func (runtime *goWAARuntime) cookies() StorageState {
	runtime.session.mu.Lock()
	defer runtime.session.mu.Unlock()
	state := runtime.session.state
	state.Cookies = append([]StateCookie(nil), runtime.session.state.Cookies...)
	return state
}

// takeReceived 取走页面响应下发的 Cookie，由调用方写回账户
func (session *sessionCookies) takeReceived() []CookieBatch {
	session.mu.Lock()
	defer session.mu.Unlock()
	received := session.received
	session.received = nil
	return received
}

// mergeResponseCookies 把响应 Set-Cookie 合并到页面的 Cookie 状态并记入 received
func (runtime *goWAARuntime) mergeResponseCookies(response *http.Response, requestURL string) {
	headers := response.Header.Values("Set-Cookie")
	if len(headers) == 0 {
		return
	}
	runtime.session.mu.Lock()
	defer runtime.session.mu.Unlock()
	if err := runtime.session.state.MergeSetCookieHeaders(headers, requestURL, time.Now()); err != nil {
		slog.Warn("WAA SpiderMonkey Cookie 写回失败", "url", requestURL, "error", err)
		return
	}
	runtime.session.received = append(runtime.session.received, CookieBatch{RequestURL: requestURL, Headers: headers})
}

// do 以 Firefox 请求头形状发送请求并写回响应 Cookie，context 标为匿名类别的请求不带 Cookie 也不写回
func (runtime *goWAARuntime) do(ctx context.Context, method string, target string, body []byte, headers http.Header) (*http.Response, error) {
	if body == nil {
		return runtime.send(ctx, method, target, nil, headers)
	}
	return runtime.send(ctx, method, target, &protectedBody{data: body}, headers)
}

// fetch 与 do 相同，并以 read 读完响应正文后关闭；withResend 的请求正文没有读完就中断时换连接重发，连同 do 中的重发最多一次
func (runtime *goWAARuntime) fetch(ctx context.Context, method string, target string, body []byte, headers http.Header, read func(*http.Response) error) (*http.Response, error) {
	response, err := runtime.do(ctx, method, target, body, headers)
	if err != nil {
		return nil, err
	}
	err = read(response)
	_ = response.Body.Close()
	var interrupted interruptedError
	if !errors.As(err, &interrupted) || !interrupted.resend || ctx.Err() != nil {
		return response, err
	}
	slog.Warn("与上游的连接不通，换一条连接重发", "error", err)
	ctx = context.WithValue(context.WithValue(ctx, resendKey{}, 0), replacingKey{}, true)
	if response, err = runtime.do(ctx, method, target, body, headers); err != nil {
		return nil, err
	}
	err = read(response)
	_ = response.Body.Close()
	return response, err
}

// fetchBody 与 fetch 相同，返回完整的响应正文
func (runtime *goWAARuntime) fetchBody(ctx context.Context, method string, target string, body []byte, headers http.Header) (*http.Response, []byte, error) {
	var data []byte
	response, err := runtime.fetch(ctx, method, target, body, headers, func(response *http.Response) (err error) {
		data, err = io.ReadAll(response.Body)
		return err
	})
	return response, data, err
}

// send 与 do 相同，正文为 body，为 nil 时不带正文；写入 proof 的正文分段读出，不复制
func (runtime *goWAARuntime) send(ctx context.Context, method string, target string, body *protectedBody, headers http.Header) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = body.Reader()
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	if body != nil && (body.proof != nil || len(body.parts) > 0) {
		request.ContentLength = int64(body.Len())
		request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body.Reader()), nil }
	}
	request.Header = headers.Clone()
	if request.Header.Get("User-Agent") == "" {
		request.Header.Set("User-Agent", runtime.userAgent)
	}
	if request.Header.Get("Accept-Language") == "" {
		request.Header.Set("Accept-Language", runtime.acceptLanguage)
	}
	if request.Header.Get("Accept-Encoding") == "" {
		request.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}
	anonymous := requestClassOf(ctx).anonymous
	if !anonymous {
		if cookieHeader, err := runtime.cookies().CookieHeader(target, time.Now()); err == nil && cookieHeader != "" {
			request.Header.Set("Cookie", cookieHeader)
		}
	}
	response, err := sendHTTP(runtime.client, request)
	if err != nil {
		return nil, err
	}
	if !anonymous {
		runtime.mergeResponseCookies(response, target)
	}
	return response, nil
}

// newGoPageRuntime 以账户的指纹、固定出口与保存的 Cookie 准备打开官网新对话页面
func newGoPageRuntime(options camoufoxnative.Options) (*goWAARuntime, map[string]any, error) {
	storage, err := LoadStorageState(options.StorageStatePath)
	if err != nil {
		return nil, nil, err
	}
	client, err := newGoWAAHTTPClient(options.Proxy)
	if err != nil {
		return nil, nil, err
	}
	cache, err := loadPageCache(options.StorageStatePath)
	if err != nil {
		return nil, nil, err
	}
	return pageRuntime(options, client, &sessionCookies{state: storage}, cache)
}

// pageRuntime 以账户的指纹、HTTP 客户端、Cookie 状态与页面缓存准备打开官网新对话页面
func pageRuntime(options camoufoxnative.Options, client *http.Client, session *sessionCookies, cache *pageCache) (*goWAARuntime, map[string]any, error) {
	fingerprint, err := camoufoxnative.AccountFingerprint(options)
	if err != nil {
		return nil, nil, err
	}
	account, err := camoufoxnative.AccountRhythm(options)
	if err != nil {
		return nil, nil, err
	}
	runtime := &goWAARuntime{
		options:   options,
		client:    client,
		session:   session,
		pageCache: cache,
		pointer:   waa.NewPointer(),
		rhythm:    account,
		mainShown: make(chan struct{}),
	}
	runtime.profile, runtime.userAgent, runtime.acceptLanguage = profileFromFingerprint(fingerprint)
	if options.StorageStatePath != "" {
		if accountProfile, err := camoufoxnative.AccountProfileConfig(options); err == nil {
			runtime.profile.ColorScheme = accountProfile.ColorScheme
			runtime.profile.FrameRate = accountProfile.FrameRate
			runtime.profile.HistoryLength = accountProfile.HistoryLength
		}
	}
	pagePath := "/prompts/new_chat"
	if options.AuthUser > 0 {
		pagePath = fmt.Sprintf("/u/%d/prompts/new_chat", options.AuthUser)
	}
	runtime.pageURL = aiStudioOrigin + pagePath
	return runtime, fingerprint, nil
}

// CheckSession 打开账户的 AI Studio 新对话页校验登录态
// 跳登录页返回 ErrAuthenticationRequired，跳拒绝页返回对应 AccessDenial
