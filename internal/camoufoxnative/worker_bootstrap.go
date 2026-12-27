package camoufoxnative

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func cookieInteractionOrigins(cookies []storageCookie) []string {
	origins := make([]string, 0, len(cookies)+1)
	seen := make(map[string]struct{}, len(cookies)+1)
	addHost := func(raw string) {
		host := strings.Trim(strings.ToLower(strings.TrimSpace(raw)), ".")
		if host == "" || strings.ContainsAny(host, " \t\r\n/:@") {
			return
		}
		if net.ParseIP(strings.Trim(host, "[]")) != nil {
			return
		}
		origin := "https://" + host
		if _, ok := seen[origin]; ok {
			return
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	seen[aiStudioOrigin] = struct{}{}
	origins = append(origins, aiStudioOrigin)
	for _, cookie := range cookies {
		addHost(cookie.Domain)
		if cookie.PartitionKey != "" {
			if strings.HasPrefix(cookie.PartitionKey, "(") && strings.HasSuffix(cookie.PartitionKey, ")") {
				parts := strings.Split(cookie.PartitionKey[1:len(cookie.PartitionKey)-1], ",")
				if len(parts) >= 2 && (parts[0] == "http" || parts[0] == "https") {
					addHost(parts[1])
				}
			} else if parsed, err := url.Parse(cookie.PartitionKey); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") {
				addHost(parsed.Hostname())
			}
		}
	}
	return origins
}

func (worker *Worker) recordInteractionOrigins(origins []string) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	seen := make(map[string]struct{}, len(worker.interactionOrigins)+len(origins))
	for _, existing := range worker.interactionOrigins {
		seen[existing] = struct{}{}
	}
	for _, origin := range origins {
		if origin == "" {
			continue
		}
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		worker.interactionOrigins = append(worker.interactionOrigins, origin)
	}
}

// currentInteractionOrigins 返回 Worker 已记录的交互权限 origin 副本，至少包含官网 origin
func (worker *Worker) currentInteractionOrigins() []string {
	worker.mu.Lock()
	origins := append([]string(nil), worker.interactionOrigins...)
	worker.mu.Unlock()
	if len(origins) == 0 {
		return []string{aiStudioOrigin}
	}
	return origins
}

// grantInteractionPermissionsBodyJS 为主窗口脚本片段，给指定来源与当前容器全部 Cookie 站点写入 storageAccessAPI 交互权限
// 由 grantInteractionPermissions 与 installCookiesChrome 共用
const grantInteractionPermissionsBodyJS = `
  const ucid = %d;
  const oa = ucid ? { userContextId: ucid } : {};
  const expire = Date.now() + Services.prefs.getIntPref("privacy.userInteraction.expiration", 3888000) * 1000;
  const seen = new Set();
  const grant = origin => {
    if (!origin) return;
    let principal;
    try {
      principal = ucid
        ? Services.scriptSecurityManager.createContentPrincipal(Services.io.newURI(origin), oa)
        : Services.scriptSecurityManager.createContentPrincipalFromOrigin(origin);
    } catch {
      return;
    }
    let base;
    try {
      base = principal.baseDomain;
    } catch {
      base = principal.asciiHost;
    }
    if (!base || seen.has(base)) return;
    seen.add(base);
    Services.perms.addFromPrincipal(principal, "storageAccessAPI", Ci.nsIPermissionManager.ALLOW_ACTION, Ci.nsIPermissionManager.EXPIRE_TIME, expire);
  };
  for (const origin of %s) grant(origin);
  try {
    for (const c of Services.cookies.cookies) {
      if ((c.originAttributes?.userContextId || 0) !== ucid) continue;
      if (c.rawHost) grant("https://" + c.rawHost);
      const pk = c.originAttributes?.partitionKey || "";
      if (pk.startsWith("(") && pk.endsWith(")")) {
        const parts = pk.slice(1, -1).split(",");
        if (parts.length >= 2 && (parts[0] === "http" || parts[0] === "https") && parts[1]) {
          grant(parts[0] + "://" + parts[1]);
        }
      }
    }
  } catch {}`

// grantInteractionPermissions 按 baseDomain 为已恢复及当前持有的全部 Cookie 站点写入 storageAccessAPI 权限
// 有效期沿用 Firefox 首选项 privacy.userInteraction.expiration
func (worker *Worker) grantInteractionPermissions(ctx context.Context, origins []string) error {
	if len(origins) == 0 {
		origins = []string{aiStudioOrigin}
	}
	encoded, err := json.Marshal(origins)
	if err != nil {
		return err
	}
	expression := "(() => {" + fmt.Sprintf(grantInteractionPermissionsBodyJS, worker.userContextID, encoded) + "\n})()"
	if _, err := worker.chromeEvaluate(ctx, expression); err != nil {
		return fmt.Errorf("写入 Firefox 站点交互权限: %w", err)
	}
	return nil
}

// chromeCookiePayload 是经主窗口 Services.cookies.add 批量写入的单条 Cookie
type chromeCookiePayload struct {
	Name         string `json:"name"`
	Value        string `json:"value"`
	Domain       string `json:"domain"`
	Path         string `json:"path"`
	Expiry       *int64 `json:"expiry"`
	HTTPOnly     bool   `json:"httpOnly"`
	Secure       bool   `json:"secure"`
	SameSite     string `json:"sameSite"`
	SourceOrigin string `json:"sourceOrigin"`
}

// installCookiesChrome 在浏览器主窗口一次 XPCOM 调用中按顺序批量写入 Cookie 与对应站点的 storageAccessAPI 权限
// 直接调用 Services.cookies.add，避免加载 WebDriver BiDi storage/network 模块
func (worker *Worker) installCookiesChrome(ctx context.Context, cookies []storageCookie, origins []string, focusBrowser bool) error {
	if len(origins) == 0 {
		origins = []string{aiStudioOrigin}
	}
	items := make([]chromeCookiePayload, 0, len(cookies))
	for _, item := range cookies {
		var expiry *int64
		if item.Expires > 0 {
			v := int64(math.Floor(item.Expires))
			expiry = &v
		}
		sameSite := strings.ToLower(item.SameSite)
		if sameSite != "strict" && sameSite != "lax" && !(sameSite == "none" && item.Secure) {
			sameSite = ""
		}
		sourceOrigin := item.PartitionKey
		if sourceOrigin != "" && !(strings.HasPrefix(sourceOrigin, "(") && strings.HasSuffix(sourceOrigin, ")")) {
			if parsed, err := url.Parse(sourceOrigin); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
				sourceOrigin = parsed.Scheme + "://" + parsed.Host
			}
		}
		pathVal := item.Path
		if pathVal == "" {
			pathVal = "/"
		}
		items = append(items, chromeCookiePayload{
			Name:         item.Name,
			Value:        item.Value,
			Domain:       item.Domain,
			Path:         pathVal,
			Expiry:       expiry,
			HTTPOnly:     item.HTTPOnly,
			Secure:       item.Secure,
			SameSite:     sameSite,
			SourceOrigin: sourceOrigin,
		})
	}
	encodedCookies, err := json.Marshal(items)
	if err != nil {
		return err
	}
	encodedOrigins, err := json.Marshal(origins)
	if err != nil {
		return err
	}
	focusExpr := ""
	if focusBrowser && worker.options.Headless && !worker.options.liveView && worker.host == nil {
		focusExpr = "\n  try { Services.focus.activeWindow = window; gBrowser?.selectedBrowser?.focus(); } catch {}"
	}
	expression := fmt.Sprintf(`(() => {
  const cookies = %s;
  const cookieUcid = %d;
  const skipped = [];
  const sameSiteValue = s => {
    if (s === "lax") return Ci.nsICookie.SAMESITE_LAX;
    if (s === "strict") return Ci.nsICookie.SAMESITE_STRICT;
    if (s === "none") return Ci.nsICookie.SAMESITE_NONE;
    return Ci.nsICookie.SAMESITE_UNSET;
  };
  for (const c of cookies) {
    const isSession = c.expiry === null;
    const expiryMs = isSession ? Number.MAX_SAFE_INTEGER : Services.cookies.maybeCapExpiry(c.expiry * 1000);
    const originAttributes = cookieUcid ? { userContextId: cookieUcid } : {};
    const hasPartition = Boolean(c.sourceOrigin);
    try {
      if (hasPartition) {
        if (c.sourceOrigin.startsWith("(") && c.sourceOrigin.endsWith(")")) {
          originAttributes.partitionKey = c.sourceOrigin;
        } else {
          originAttributes.partitionKey = ChromeUtils.getPartitionKeyFromURL(c.sourceOrigin, "", false);
        }
      }
      const isPartitioned = (originAttributes.partitionKey?.length || 0) > 0 && !!c.secure;
      const schemeType = c.secure ? Ci.nsICookie.SCHEME_HTTPS : Ci.nsICookie.SCHEME_HTTP;
      const cv = Services.cookies.add(
        c.domain,
        c.path || "/",
        c.name,
        c.value,
        !!c.secure,
        !!c.httpOnly,
        isSession,
        expiryMs,
        originAttributes,
        sameSiteValue(c.sameSite),
        schemeType,
        isPartitioned
      );
      if (cv.result !== Ci.nsICookieValidation.eOK) {
        throw new Error("写入 Cookie " + c.name + ": " + cv.errorString);
      }
    } catch (err) {
      if (hasPartition) {
        skipped.push({ name: c.name, domain: c.domain, partitionKey: c.sourceOrigin, error: String(err) });
        continue;
      }
      throw err;
    }
  }`+grantInteractionPermissionsBodyJS+focusExpr+`
  return JSON.stringify(skipped);
})()`, encodedCookies, worker.userContextID, worker.userContextID, encodedOrigins)
	res, err := worker.chromeEvaluate(ctx, expression)
	if err != nil {
		return fmt.Errorf("写入 Cookie 与站点交互权限: %w", err)
	}
	if raw, ok := res["value"].(string); ok && raw != "" && raw != "[]" {
		var skipped []struct {
			Name         string `json:"name"`
			Domain       string `json:"domain"`
			PartitionKey string `json:"partitionKey"`
			Error        string `json:"error"`
		}
		if json.Unmarshal([]byte(raw), &skipped) == nil {
			for _, s := range skipped {
				slog.Warn("跳过无法恢复的分区 Cookie", "name", s.Name, "domain", s.Domain, "partition_key", s.PartitionKey, "error", s.Error)
			}
		}
	}
	return nil
}

// applyCookies 按顺序写入 Cookie 并记录与写入对应站点的 Firefox 交互权限，供启动恢复与运行期 SetCookies 共用
func (worker *Worker) applyCookies(ctx context.Context, cookies []storageCookie, focusBrowser bool) error {
	origins := cookieInteractionOrigins(cookies)
	worker.recordInteractionOrigins(origins)
	return worker.installCookiesChrome(ctx, cookies, origins, focusBrowser)
}

func (worker *Worker) restoreCookies(ctx context.Context, cookies []storageCookie) error {
	worker.cookieOrder = make(map[cookieKey]int, len(cookies))
	for index, cookie := range cookies {
		worker.cookieOrder[cookie.key()] = index
	}
	return worker.applyCookies(ctx, cookies, true)
}

// openSharedAccountContext 在共享宿主中为当前账户打开独立顶层窗口；首个账户复用启动自带窗口并关闭空白页
func (worker *Worker) openSharedAccountContext(ctx context.Context) (string, error) {
	if blankID := worker.host.claimInitialBlankTab(); blankID != "" {
		created, err := worker.client.command(ctx, "browsingContext.create", map[string]any{
			"type": "tab", "referenceContext": blankID, "userContext": worker.userContext,
		})
		if err != nil {
			return "", err
		}
		createdID, _ := created["context"].(string)
		if createdID == "" {
			return "", errors.New("浏览器打开新窗口失败")
		}
		worker.trackTab(createdID)
		worker.setSelected(createdID)
		if err := worker.bindOwnChromeContext(ctx, createdID); err != nil {
			return "", errors.Join(err, worker.closeTab(createdID))
		}
		worker.sizeHeadedSharedWindow(ctx)
		closeCtx, cancelClose := context.WithTimeout(ctx, 5*time.Second)
		_, _ = worker.client.command(closeCtx, "browsingContext.close", map[string]any{"context": blankID})
		cancelClose()
		return createdID, nil
	}
	createdID, err := worker.createWindow(ctx)
	if err != nil {
		return "", err
	}
	worker.setSelected(createdID)
	if err := worker.bindOwnChromeContext(ctx, createdID); err != nil {
		return "", errors.Join(err, worker.closeTab(createdID))
	}
	worker.sizeHeadedSharedWindow(ctx)
	return createdID, nil
}

// sizeHeadedSharedWindow 在共享有头模式下将当前账户的顶层窗口尺寸设为账户指纹外框
func (worker *Worker) sizeHeadedSharedWindow(ctx context.Context) {
	if worker.options.Headless || worker.windowOuterW <= 0 || worker.windowOuterH <= 0 {
		return
	}
	expr := fmt.Sprintf(`(() => {
  try {
    const w = Math.min(%d, window.screen?.availWidth || %d);
    const h = Math.min(%d, window.screen?.availHeight || %d);
    if (w > 0 && h > 0) window.resizeTo(w, h);
  } catch {}
})()`, worker.windowOuterW, worker.windowOuterW, worker.windowOuterH, worker.windowOuterH)
	_, _ = worker.chromeEvaluate(ctx, expr)
}

func (worker *Worker) bootstrap(ctx context.Context, options Options, storage storageState) error {
	client := worker.client
	var contextID string
	if worker.userContext != "" {
		unboost, err := worker.boostFrames(ctx)
		if err != nil {
			return err
		}
		defer unboost()
		createdID, err := worker.openSharedAccountContext(ctx)
		if err != nil {
			return err
		}
		contextID = createdID
	} else {
		tree, err := client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0})
		if err != nil {
			return err
		}
		contexts, _ := tree["contexts"].([]any)
		if len(contexts) == 0 {
			return errors.New("Camoufox BiDi 未返回初始 tab")
		}
		root, _ := contexts[0].(map[string]any)
		for _, item := range contexts {
			candidate, _ := item.(map[string]any)
			if uc, _ := candidate["userContext"].(string); uc == "" || uc == "default" {
				root = candidate
				break
			}
		}
		contextID, _ = root["context"].(string)
		if contextID == "" {
			return errors.New("Camoufox BiDi 初始 tab 无效")
		}
		worker.trackTab(contextID)
		worker.setSelected(contextID)
	}
	worker.contextID = contextID
	if err := worker.prepareHeadedWindow(ctx); err != nil {
		return err
	}
	if err := parallel(
		func() error { return client.installLocalStorage(ctx, contextID, storage.Origins) },
		func() error { return worker.restoreCookies(ctx, storage.Cookies) },
	); err != nil {
		return err
	}
	loaded, err := worker.openPage(ctx, options, contextID, true)
	if err != nil {
		return err
	}
	worker.page, worker.state, worker.pageCatalog = loaded.page, loaded.state, loaded.catalog
	worker.driveToken, worker.driveTokenAt, worker.driveDenied = loaded.driveToken, loaded.driveTokenAt, loaded.driveDenied
	worker.chats = []*chatTab{{contextID: contextID, page: loaded.page, model: loaded.model}}
	worker.selected = contextID
	worker.syncReadyPages()
	return nil
}

// syncReadyPages 按可接收请求的界面对话标签页数更新 readyPages：正在新开对话的不算，后台空闲准备随时可被请求打断，照算；调用方持有 mu
func (worker *Worker) syncReadyPages() {
	if worker.closed {
		worker.readyPages.Store(0)
		return
	}
	ready := 0
	for _, tab := range worker.chats {
		if !tab.resetting || tab.idlePrepCancel != nil {
			ready++
		}
	}
	worker.readyPages.Store(int32(ready))
}

// OpeningPage 无锁判断是否正在后台新开界面对话标签页
func (worker *Worker) OpeningPage() bool {
	return worker.chatOpening.Load()
}

// ReadyPages 返回当前可立即接收请求的界面对话标签页数
func (worker *Worker) ReadyPages() int {
	return int(worker.readyPages.Load())
}

// loadedPage 是一次官网页面载入取得的 WAA 页面对象、页面状态与目录 RPC 响应
type loadedPage struct {
	page         pageHandle
	model        string
	state        State
	catalog      PageCatalog
	driveToken   string
	driveTokenAt time.Time
	driveDenied  bool
}

// pageSelectedModelExpression 读取官网页面当前选中的模型 ID：优先模型选择卡片的模型名，否则回退 localStorage 中的用户偏好
const pageSelectedModelExpression = `(() => {
  const name = document.querySelector('.model-selector-card [data-test-id="model-name"]')?.textContent?.trim();
  if (name) return name;
  try {
    const pref = JSON.parse(localStorage.getItem('aiStudioUserPreference') || '{}');
    if (typeof pref.promptModel === 'string' && pref.promptModel) return pref.promptModel;
  } catch {}
  return '';
})()`

// openPage 在 contextID 标签页按官网冷启动流程载入新对话页并返回页面对象、目录与公共头
//   - 安装 preload 在官网 WAA service 首次调用 getMetadata 时交出实例
//   - 载入期间采集目录 RPC、GenerateAccessToken、首个带 x-aistudio-visit-id 的公共头与 WAA 图片请求
//   - holdsInput 为真表示调用方已持有 inputMu 且目标标签页处于选中状态，否则关闭启动弹层时自行加锁切页
func (worker *Worker) openPage(ctx context.Context, options Options, contextID string, holdsInput bool) (loadedPage, error) {
	client := worker.client
	serviceChannel := rand.Text()
	services, err := client.openChannel(serviceChannel)
	if err != nil {
		return loadedPage{}, err
	}
	defer client.closeChannel(serviceChannel)
	client.startLoad(contextID)
	defer client.endLoad(contextID)
	var preloadScript string
	var bridgeLoadActive, released bool
	// release 移除载入期间登记的主窗口桥监听与 preload，原请求超时或取消后仍以独立期限执行
	release := func() error {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pageReleaseTimeout)
		defer cancel()
		var removals []func() error
		if bridgeLoadActive {
			removals = append(removals, func() error {
				_, err := worker.chromeCallFunction(releaseCtx, chromeBridgeEndLoadFunction, contextID)
				return err
			})
		}
		if preloadScript != "" {
			removals = append(removals, func() error {
				if _, err := client.command(releaseCtx, "script.removePreloadScript", map[string]any{"script": preloadScript}); err != nil {
					return fmt.Errorf("移除官网 WAA service preload: %w", err)
				}
				return nil
			})
		}
		released = true
		return parallel(removals...)
	}
	defer func() {
		if !released {
			_ = release()
		}
	}()
	for _, preURL := range accountHistoryPreNavURLs(worker.profile) {
		if _, err := client.command(ctx, "browsingContext.navigate", map[string]any{
			"context": contextID,
			"url":     preURL,
			"wait":    "complete",
		}); err != nil {
			return loadedPage{}, fmt.Errorf("初始化标签页历史深度: %w", err)
		}
	}
	setupTasks := []func() error{
		func() error {
			if _, err := client.command(ctx, "session.subscribe", map[string]any{
				"events":   []string{"browsingContext.navigationStarted", "script.message"},
				"contexts": []string{contextID},
			}); err != nil {
				return err
			}
			return nil
		},
		func() error {
			preload, err := client.command(ctx, "script.addPreloadScript", map[string]any{
				"functionDeclaration": servicePreloadFunction,
				"arguments": []map[string]any{{"type": "channel", "value": map[string]any{
					"channel": serviceChannel, "ownership": "root", "serializationOptions": map[string]any{"maxObjectDepth": 0},
				}}},
				"contexts": []string{contextID},
			})
			if err != nil {
				return fmt.Errorf("安装官网 WAA service preload: %w", err)
			}
			preloadScript, _ = preload["script"].(string)
			return nil
		},
		func() error {
			if err := worker.ensureChromeStreamBridge(ctx); err != nil {
				return err
			}
			if _, err := worker.chromeCallFunction(ctx, chromeBridgeStartLoadFunction, contextID); err != nil {
				return fmt.Errorf("开启页面载入桥监听: %w", err)
			}
			bridgeLoadActive = true
			return nil
		},
	}
	if err := parallel(setupTasks...); err != nil {
		return loadedPage{}, err
	}
	var releaseNav func()
	if release, navErr := AcquirePrewarmNavigate(ctx); navErr != nil {
		return loadedPage{}, navErr
	} else if release != nil {
		releaseNav = release
		defer func() {
			if releaseNav != nil {
				releaseNav()
			}
		}()
	}
	options.reportStartup(StartupLoadingAIStudio)
	pagePath := "/prompts/new_chat"
	if options.AuthUser > 0 {
		pagePath = fmt.Sprintf("/u/%d/prompts/new_chat", options.AuthUser)
	}
	target := aiStudioOrigin + pagePath + "?temporary=true"
	if short := shortModelName(options.Model); short != "" {
		target += "&model=" + url.QueryEscape(short)
	}
	pageCtx, stopWatch := watchProxy(ctx, options.Proxy)
	defer stopWatch()
	if _, err := client.command(pageCtx, "browsingContext.navigate", map[string]any{
		"context": contextID,
		"url":     target,
		"wait":    "interactive",
	}); err != nil && !commandErrorContains(err, "NS_ERROR_ABORT") {
		if cause := context.Cause(pageCtx); errors.Is(cause, ErrProxyUnreachable) {
			return loadedPage{}, cause
		}
		if commandErrorContains(err, "NS_ERROR_PROXY_") {
			return loadedPage{}, fmt.Errorf("%w: 导航 AI Studio: %v", ErrProxyUnreachable, err)
		}
		return loadedPage{}, fmt.Errorf("导航 AI Studio: %w", err)
	}
	if err := client.waitFor(pageCtx, contextID, workerPageReadyExpression, 120*time.Second); err != nil {
		if cause := context.Cause(pageCtx); errors.Is(cause, ErrProxyUnreachable) {
			return loadedPage{}, cause
		}
		var denial *AccessDenial
		if errors.As(err, &denial) {
			return loadedPage{}, err
		}
		pageURL, _ := client.evaluateString(ctx, contextID, "location.href")
		return loadedPage{}, fmt.Errorf("AI Studio 输入框未就绪 url=%s: %w", pageURL, err)
	}
	stopWatch()
	pageURL, err := client.evaluateString(ctx, contextID, "location.href")
	if err != nil {
		return loadedPage{}, err
	}
	if location, parseErr := url.Parse(pageURL); parseErr == nil && location.Hostname() == "accounts.google.com" {
		if denial := PageDenial(location); denial != nil {
			return loadedPage{}, denial
		}
		return loadedPage{}, fmt.Errorf("%w url=%s", ErrAuthenticationRequired, pageURL)
	}
	if err := client.waitFor(ctx, contextID, loggingContextReadyExpression, 30*time.Second); err != nil {
		return loadedPage{}, fmt.Errorf("等待官网 GetLoggingContext 响应: %w", err)
	}
	catalog, err := client.pageCatalog(ctx, contextID, 30*time.Second)
	if releaseNav != nil {
		releaseNav()
		releaseNav = nil
	}
	if err != nil {
		return loadedPage{}, err
	}
	if tsdtv, evalErr := client.evaluateString(ctx, contextID, pageTSDtVExpression); evalErr == nil {
		catalog.BuildAgency = BuildAgencyFromTSDtV(tsdtv)
		catalog.InteractionModels, catalog.InteractionBackground = InteractionModelsFromTSDtV(tsdtv)
		catalog.DefaultModel = DefaultPromptModelFromTSDtV(tsdtv)
	}
	options.reportStartup(StartupLocatingWAA)
	serviceCtx, cancelService := context.WithTimeout(ctx, 30*time.Second)
	service, err := services.next(serviceCtx)
	cancelService()
	if err != nil {
		return loadedPage{}, fmt.Errorf("等待官网 WAA service: %w", err)
	}
	if err := client.waitLoad(ctx, contextID, 30*time.Second, "发出带 x-aistudio-visit-id 的 MakerSuite 请求", func(load *pageLoad) bool { return load.headers != nil }); err != nil {
		return loadedPage{}, err
	}
	options.reportStartup(StartupBootstrappingWAA)
	if err := client.waitLoad(ctx, contextID, pageImageTimeout, "完成官方 WAA 程序的图片请求", func(load *pageLoad) bool { return load.image }); err != nil {
		if ctx.Err() != nil {
			return loadedPage{}, err
		}
		slog.Warn("官方 WAA 程序的图片请求没有结束，继续载入页面", "error", err)
	}
	client.mu.Lock()
	observed := client.loads[contextID].headers
	client.mu.Unlock()
	driveToken, driveTokenAt, driveDenied := client.pageAccessToken(contextID)
	if err := release(); err != nil {
		return loadedPage{}, err
	}
	if selectors, err := findKnownOverlays(ctx, client, contextID); err != nil {
		return loadedPage{}, err
	} else if len(selectors) > 0 {
		if !holdsInput {
			worker.lockInput()
			err = worker.selectTab(ctx, contextID)
			if err == nil {
				_, err = dismissKnownOverlays(ctx, client, contextID)
			}
			worker.unlockInput()
			if err != nil {
				return loadedPage{}, err
			}
		} else if _, err := dismissKnownOverlays(ctx, client, contextID); err != nil {
			return loadedPage{}, err
		}
	}
	page, err := client.callFunctionHandle(ctx, contextID, pageObjectFunction, pageHandle(service))
	if err != nil {
		return loadedPage{}, fmt.Errorf("构造官网 WAA 页面对象: %w", err)
	}
	if page == "" {
		return loadedPage{}, errors.New("官网高层 snapshot 函数不存在")
	}
	snapshotKey, err := client.callFunctionString(ctx, contextID, `page => page.key`, page)
	if err != nil {
		return loadedPage{}, fmt.Errorf("读取官网 snapshot 函数名: %w", err)
	}
	headers := make(http.Header, len(publicHeaderNames))
	for _, name := range publicHeaderNames {
		if value := observed[name]; value != "" {
			headers.Set(name, value)
		}
	}
	for _, name := range []string{"user-agent", "x-goog-api-key", "x-goog-authuser", "x-user-agent"} {
		if headers.Get(name) == "" {
			return loadedPage{}, fmt.Errorf("官网 MakerSuite 请求缺少必要公共头 %s", name)
		}
	}
	pageModel := ""
	if rawModel, evalErr := client.evaluateString(ctx, contextID, pageSelectedModelExpression); evalErr == nil {
		pageModel = fullModelName(rawModel)
	}
	if pageModel == "" {
		pageModel = fullModelName(catalog.DefaultModel)
	}
	if pageModel == "" {
		pageModel = fullModelName(options.Model)
	}
	return loadedPage{page: page, model: pageModel, catalog: catalog, driveToken: driveToken, driveTokenAt: driveTokenAt, driveDenied: driveDenied, state: State{
		PID:         worker.process.command.Process.Pid,
		PageURL:     pageURL,
		PageModel:   shortModelName(pageModel),
		UserAgent:   headers.Get("user-agent"),
		SnapshotKey: snapshotKey,
		Headers:     headers,
	}}, nil
}

func loadStorageState(path string) (storageState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return storageState{}, fmt.Errorf("读取 storage state: %w", err)
	}
	var state storageState
	if err := json.Unmarshal(data, &state); err != nil {
		return storageState{}, fmt.Errorf("解析 storage state: %w", err)
	}
	if len(state.Cookies) == 0 {
		return storageState{}, errors.New("storage state 没有 Cookie")
	}
	return state, nil
}
