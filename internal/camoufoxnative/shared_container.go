package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/url"
	"runtime"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
)

type containerProxyFilterEntry struct {
	Mode string `json:"mode"` // direct | manual
	Type string `json:"type,omitempty"`
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
}

func buildContainerProxyFilterEntry(proxyValue string) (containerProxyFilterEntry, error) {
	proxyValue = strings.TrimSpace(proxyValue)
	if proxyValue == "" {
		return containerProxyFilterEntry{Mode: "direct"}, nil
	}
	parsed, err := url.Parse(proxyValue)
	if err != nil || parsed.Hostname() == "" || parsed.Port() == "" {
		return containerProxyFilterEntry{}, fmt.Errorf("Camoufox 代理 URL 无效")
	}
	portNum, err := strconv.Atoi(parsed.Port())
	if err != nil || portNum <= 0 {
		return containerProxyFilterEntry{}, fmt.Errorf("Camoufox 代理缺少有效端口")
	}
	var ptype string
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		ptype = "http"
	case "socks4":
		ptype = "socks4"
	case "socks5":
		ptype = "socks"
	default:
		return containerProxyFilterEntry{}, fmt.Errorf("Camoufox 代理协议必须是 http、https、socks4 或 socks5")
	}
	return containerProxyFilterEntry{
		Mode: "manual",
		Type: ptype,
		Host: parsed.Hostname(),
		Port: portNum,
	}, nil
}

const containerProxyFilterInstallJS = `
  const sharedProxyGlobal = Cu.getGlobalForObject(Services);
  if (!sharedProxyGlobal.__camoufoxContainerProxies) {
    sharedProxyGlobal.__camoufoxContainerProxies = new Map();
    const pps = Cc["@mozilla.org/network/protocol-proxy-service;1"].getService(Ci.nsIProtocolProxyService);
    const isLoopbackURI = uri => {
      if (!uri) return false;
      let host = "";
      try { host = (uri.host || "").toLowerCase(); } catch { return false; }
      if (host.startsWith("[") && host.endsWith("]")) host = host.slice(1, -1);
      if (host === "localhost" || host.endsWith(".localhost") || host === "::1") return true;
      return /^127\.(?:25[0-5]|2[0-4]\d|1?\d?\d)\.(?:25[0-5]|2[0-4]\d|1?\d?\d)\.(?:25[0-5]|2[0-4]\d|1?\d?\d)$/.test(host);
    };
    sharedProxyGlobal.__camoufoxProxyFilter = {
      QueryInterface: ChromeUtils.generateQI([Ci.nsIProtocolProxyChannelFilter]),
      applyFilter(channel, defaultProxyInfo, proxyFilter) {
        try {
          const ucid = channel.loadInfo?.originAttributes?.userContextId || 0;
          const entry = sharedProxyGlobal.__camoufoxContainerProxies.get(ucid);
          if (!entry) {
            proxyFilter.onProxyFilterResult(defaultProxyInfo);
            return;
          }
          if (entry.mode === "direct") {
            proxyFilter.onProxyFilterResult(null);
            return;
          }
          if (!Services.prefs.getBoolPref("network.proxy.allow_hijacking_localhost", false) && isLoopbackURI(channel.originalURI)) {
            proxyFilter.onProxyFilterResult(null);
            return;
          }
          const pi = pps.newProxyInfo(
            entry.type, entry.host, entry.port, "", "",
            Ci.nsIProxyInfo.TRANSPARENT_PROXY_RESOLVES_HOST, 0xffffffff, null
          );
          proxyFilter.onProxyFilterResult(pi);
          return;
        } catch {}
        proxyFilter.onProxyFilterResult(defaultProxyInfo);
      },
    };
    pps.registerChannelFilter(sharedProxyGlobal.__camoufoxProxyFilter, 1);
  }
`

// setContainerProxyFilter 为容器注册独立代理；宿主首个带代理的账户固定 ucid=0 出口并在宿主整个生命周期内保持不变
func (host *browserHost) setContainerProxyFilter(ctx context.Context, ucid uint32, rawProxy, proxyValue string) error {
	entry, err := buildContainerProxyFilterEntry(proxyValue)
	if err != nil {
		return err
	}
	var pinDefault bool
	var defaultEntry containerProxyFilterEntry
	host.mu.Lock()
	needDefaultPin := !host.defaultProxyPinned && entry.Mode == "manual"
	host.mu.Unlock()

	if needDefaultPin {
		var defaultRelay *proxydial.Relay
		candidateEntry := entry
		if rawProxy != "" && rawProxy != proxyValue {
			relay, relayedURL, relayErr := browserProxy(rawProxy)
			if relayErr != nil {
				return relayErr
			}
			relayedEntry, entryErr := buildContainerProxyFilterEntry(relayedURL)
			if entryErr != nil {
				if relay != nil {
					_ = relay.Close()
				}
				return entryErr
			}
			defaultRelay = relay
			candidateEntry = relayedEntry
		}
		host.mu.Lock()
		if !host.defaultProxyPinned {
			host.defaultProxyPinned = true
			host.defaultProxyRelay = defaultRelay
			pinDefault = true
			defaultEntry = candidateEntry
			defaultRelay = nil
		}
		host.mu.Unlock()
		if defaultRelay != nil {
			_ = defaultRelay.Close()
		}
	}

	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	var setDefaultJS string
	if pinDefault {
		encodedDefault, err := json.Marshal(defaultEntry)
		if err != nil {
			return err
		}
		setDefaultJS = fmt.Sprintf("\n  sharedProxyGlobal.__camoufoxContainerProxies.set(0, %s);", string(encodedDefault))
	}
	expr := "(() => {\n" + containerProxyFilterInstallJS + fmt.Sprintf("\n  sharedProxyGlobal.__camoufoxContainerProxies.set(%d, %s);%s\n  return \"ok\";\n})()", ucid, string(encoded), setDefaultJS)
	_, err = host.chromeEvaluate(ctx, expr)
	if err != nil && pinDefault {
		host.mu.Lock()
		host.defaultProxyPinned = false
		host.mu.Unlock()
		host.closeDefaultProxyRelay()
	}
	return err
}

func (host *browserHost) deleteContainerProxyFilter(ctx context.Context, ucid uint32) {
	if host == nil || !host.alive() || ucid == 0 {
		return
	}
	expr := fmt.Sprintf(`(() => { try { const g = Cu.getGlobalForObject(Services); g.__camoufoxContainerProxies?.delete(%d); } catch {} return "ok"; })()`, ucid)
	_, _ = host.chromeEvaluate(ctx, expr)
}

// setupContainer 在共享浏览器宿主中为当前 Worker 分配永久容器编号、注册独立代理、写入全部 C++ 按容器指纹偏好、恢复持久化状态与 BiDi 仿真覆盖
func (worker *Worker) setupContainer(ctx context.Context, options Options, fingerprint map[string]any) error {
	host := worker.host
	config := maps.Clone(fingerprint)
	applyLaunchConfig(config, runtime.GOOS)
	prepareAccountLaunchConfig(config, options.Headless)
	applyAccountProfileLaunchConfig(config, worker.profile)

	rawProxy := strings.TrimSpace(options.Proxy)
	relay, proxyValue, err := browserProxy(rawProxy)
	if err != nil {
		return err
	}
	worker.proxyRelay = relay

	host.createCtxMu.Lock()
	stableUcid, totalAccounts, err := host.allocateStableUserContextID(options.CacheDirectory)
	if err != nil {
		host.createCtxMu.Unlock()
		return err
	}
	var userContext string
	var ucid uint32
	var reusedContainer bool
	var prevLast int64 = -1
	var prepOK bool
	prepRes, prepErr := host.chromeEvaluate(ctx, fmt.Sprintf(`(() => {
  try {
    const target = %d;
    const { ContextualIdentityService } = ChromeUtils.importESModule("moz-src:///toolkit/components/contextualidentity/ContextualIdentityService.sys.mjs");
    const { UserContextManager } = ChromeUtils.importESModule("chrome://remote/content/shared/UserContextManager.sys.mjs");
    ContextualIdentityService.ensureDataReady();
    const existing = UserContextManager.getIdByInternalId(target);
    if (existing) return JSON.stringify({ reused: true, uc: existing });
    const prev = ContextualIdentityService._lastUserContextId;
    ContextualIdentityService._lastUserContextId = target - 1;
    return JSON.stringify({ reused: false, prev });
  } catch {
    return "";
  }
})()`, stableUcid))
	if prepErr == nil {
		if raw, ok := prepRes["value"].(string); ok && strings.HasPrefix(raw, "{") {
			var prep struct {
				Reused bool   `json:"reused"`
				UC     string `json:"uc"`
				Prev   int64  `json:"prev"`
			}
			if json.Unmarshal([]byte(raw), &prep) == nil {
				prepOK = true
				if prep.Reused && prep.UC != "" {
					userContext = prep.UC
					ucid = stableUcid
					reusedContainer = true
				} else {
					prevLast = prep.Prev
				}
			}
		}
	}
	if !prepOK {
		host.createCtxMu.Unlock()
		if prepErr != nil {
			return fmt.Errorf("准备账户浏览器环境失败，请重试: %w", prepErr)
		}
		return errors.New("准备账户浏览器环境失败，请重试")
	}
	if userContext == "" {
		created, createErr := host.client.command(ctx, "browser.createUserContext", map[string]any{})
		if prevLast >= 0 {
			_, _ = host.chromeEvaluate(ctx, fmt.Sprintf(`(() => {
  try {
    const { ContextualIdentityService } = ChromeUtils.importESModule("moz-src:///toolkit/components/contextualidentity/ContextualIdentityService.sys.mjs");
    ContextualIdentityService._lastUserContextId = Math.max(%d, %d);
  } catch {}
  return "ok";
})()`, prevLast, stableUcid))
		}
		if createErr != nil {
			host.createCtxMu.Unlock()
			return fmt.Errorf("启动 Camoufox: %w", createErr)
		}
		userContext, _ = created["userContext"].(string)
		if userContext == "" {
			host.createCtxMu.Unlock()
			return fmt.Errorf("启动 Camoufox: %w", errors.New("empty userContext"))
		}
		idRes, idErr := host.chromeEvaluate(ctx, fmt.Sprintf(
			`String(ChromeUtils.importESModule("chrome://remote/content/shared/UserContextManager.sys.mjs").UserContextManager.getInternalIdById(%q))`,
			userContext,
		))
		if idErr != nil {
			_, _ = host.client.command(ctx, "browser.removeUserContext", map[string]any{"userContext": userContext})
			host.createCtxMu.Unlock()
			return fmt.Errorf("启动 Camoufox: %w", idErr)
		}
		idText, _ := idRes["value"].(string)
		ucid64, parseErr := strconv.ParseUint(strings.TrimSpace(idText), 10, 32)
		if parseErr != nil || uint32(ucid64) != stableUcid {
			_, _ = host.client.command(ctx, "browser.removeUserContext", map[string]any{"userContext": userContext})
			host.createCtxMu.Unlock()
			return errors.New("准备账户浏览器环境失败，请重试")
		}
		ucid = uint32(ucid64)
	}
	host.createCtxMu.Unlock()
	worker.userContext = userContext
	worker.userContextID = ucid

	if err := host.setContainerProxyFilter(ctx, ucid, rawProxy, proxyValue); err != nil {
		return fmt.Errorf("设置浏览器代理失败: %w", err)
	}

	kv, outerW, outerH, innerW, innerH, dpr, lang, tz, ua, err := buildContainerFingerprintPrefs(ucid, config, worker.profile)
	if err != nil {
		return err
	}
	worker.windowOuterW = outerW
	worker.windowOuterH = outerH
	worker.containerPrefKeys = make([]string, 0, len(kv))
	for k := range kv {
		worker.containerPrefKeys = append(worker.containerPrefKeys, k)
	}

	encodedKV, err := json.Marshal(kv)
	if err != nil {
		return err
	}
	cacheCapacityKB := max(1, totalAccounts) * accountCacheCapacityKB
	setExpr := fmt.Sprintf(`(() => {
  const def = Services.prefs.getDefaultBranch("roverfox.s.");
  const kv = %s;
  for (const [k, v] of Object.entries(kv)) {
    if (v !== undefined && v !== null && v !== "") def.setStringPref(k, String(v));
  }
  try { Services.prefs.setIntPref("browser.cache.disk.capacity", %d); } catch {}
  return "ok";
})()`, encodedKV, cacheCapacityKB)
	if _, err := host.chromeEvaluate(ctx, setExpr); err != nil {
		return fmt.Errorf("启动 Camoufox: %w", err)
	}

	if options.CacheDirectory != "" && host.process != nil {
		if reusedContainer {
			worker.clearContainerRuntimeState(ctx, ucid)
		}
		if err := restoreContainerStorageDefault(options.CacheDirectory, host.process.profile, ucid); err != nil {
			slog.Warn("恢复浏览器站点数据失败", "error", err)
		}
		if err := worker.restoreContainerPersistedState(ctx); err != nil {
			slog.Warn("恢复浏览器站点数据失败", "error", err)
		}
	}

	overrideTasks := []func() error{
		func() error {
			_, err := host.client.command(ctx, "emulation.setLocaleOverride", map[string]any{
				"locale": lang, "userContexts": []string{userContext},
			})
			return err
		},
		func() error {
			_, err := host.client.command(ctx, "emulation.setTimezoneOverride", map[string]any{
				"timezone": tz, "userContexts": []string{userContext},
			})
			return err
		},
		func() error {
			if ua == "" {
				return nil
			}
			_, err := host.client.command(ctx, "emulation.setUserAgentOverride", map[string]any{
				"userAgent": ua, "userContexts": []string{userContext},
			})
			return err
		},
	}
	if worker.profile.ColorScheme == "dark" || worker.profile.ColorScheme == "light" {
		scheme := worker.profile.ColorScheme
		overrideTasks = append(overrideTasks, func() error {
			_, err := host.client.command(ctx, "emulation.setMediaFeaturesOverride", map[string]any{
				"features": map[string]any{"prefers-color-scheme": scheme}, "userContexts": []string{userContext},
			})
			return err
		})
	}
	if options.Headless && innerW > 0 && innerH > 0 {
		vpParams := map[string]any{
			"userContexts": []string{userContext},
			"viewport":     map[string]any{"width": innerW, "height": innerH},
		}
		if dpr > 0 {
			vpParams["devicePixelRatio"] = dpr
		}
		overrideTasks = append(overrideTasks, func() error {
			_, err := host.client.command(ctx, "browsingContext.setViewport", vpParams)
			return err
		})
	} else if !options.Headless && dpr > 0 {
		overrideTasks = append(overrideTasks, func() error {
			_, err := host.client.command(ctx, "browsingContext.setViewport", map[string]any{
				"userContexts":     []string{userContext},
				"devicePixelRatio": dpr,
			})
			return err
		})
	}
	if err := parallel(overrideTasks...); err != nil {
		return fmt.Errorf("启动 Camoufox: %w", err)
	}
	return nil
}

// buildContainerFingerprintPrefs 将账户 Camoufox 配置与行为特征编码为 roverfox.s.*_<ucid> 偏好字典与窗口/视口尺寸
func buildContainerFingerprintPrefs(ucid uint32, config map[string]any, profile AccountProfile) (map[string]string, int, int, int, int, float64, string, string, string, error) {
	id := strconv.FormatUint(uint64(ucid), 10)
	lang, _ := config["navigator.language"].(string)
	if lang == "" {
		lang = requestedLocale(config)
	}
	lang = normalizeLocale(lang)
	langs := LocaleLanguages(lang)
	tz, _ := config["timezone"].(string)
	if tz == "" {
		tz = "UTC"
	}
	ua, _ := config["navigator.userAgent"].(string)
	plat, _ := config["navigator.platform"].(string)
	if plat == "" {
		plat = "Win32"
	}
	oscpu, _ := config["navigator.oscpu"].(string)
	if oscpu == "" {
		oscpu = "Windows NT 10.0; Win64; x64"
	}
	appver, _ := config["navigator.appVersion"].(string)
	if appver == "" {
		appver = "5.0 (Windows)"
	}
	hwc, ok := integer(config, "navigator.hardwareConcurrency")
	if !ok || hwc <= 0 {
		hwc = 8
	}
	mtp, _ := integer(config, "navigator.maxTouchPoints")
	if mtp < 0 {
		mtp = 0
	}
	sw, ok := integer(config, "screen.width")
	if !ok || sw <= 0 {
		sw = 1920
	}
	sh, ok := integer(config, "screen.height")
	if !ok || sh <= 0 {
		sh = 1080
	}
	sdepth, ok := integer(config, "screen.colorDepth")
	if !ok || sdepth <= 0 {
		sdepth = 24
	}
	sal, _ := integer(config, "screen.availLeft")
	sat, _ := integer(config, "screen.availTop")
	saw, ok := integer(config, "screen.availWidth")
	if !ok || saw <= 0 {
		saw = sw
	}
	sah, ok := integer(config, "screen.availHeight")
	if !ok || sah <= 0 {
		sah = sh
	}
	ow, ok := integer(config, "window.outerWidth")
	if !ok || ow <= 0 {
		ow = 1280
	}
	oh, ok := integer(config, "window.outerHeight")
	if !ok || oh <= 0 {
		oh = 800
	}
	sx, _ := integer(config, "window.screenX")
	sy, _ := integer(config, "window.screenY")
	chromeH := windowsChromeHeight
	if profile.BookmarksToolbar {
		chromeH = windowsBookmarksChromeHeight
	}
	innerW := ow
	innerH := max(200, oh-chromeH)
	if iw, ok := integer(config, "window.innerWidth"); ok && iw > 0 {
		innerW = iw
	}
	if ih, ok := integer(config, "window.innerHeight"); ok && ih > 0 {
		innerH = ih
	}
	dpr, ok := number(config["window.devicePixelRatio"])
	if !ok || dpr <= 0 {
		dpr = 1
	}
	// 对齐 Gecko AppUnitsPerDevPixel 在设备像素整数域相加后再换算为 CSS 像素的 mozInnerScreenX/Y
	innerScreenX := float64(sx)
	innerScreenY := float64(sy) + float64(chromeH)
	if dpr != 1 {
		devX := math.Round(float64(sx) * dpr)
		devY := math.Round(float64(sy) * dpr)
		devChromeH := math.Floor(float64(chromeH) * dpr)
		innerScreenX = float64(float32(devX / dpr))
		innerScreenY = float64(float32((devY + devChromeH) / dpr))
	}
	fps := max(interactiveFrameRate, profile.FrameRate)

	webglObj := map[string]any{}
	if v, ok := config["webGl:parameters"]; ok {
		webglObj["params"] = v
	}
	if v, ok := config["webGl2:parameters"]; ok {
		webglObj["params2"] = v
	}
	if v, ok := config["webGl:supportedExtensions"]; ok {
		webglObj["exts"] = v
	}
	if v, ok := config["webGl2:supportedExtensions"]; ok {
		webglObj["exts2"] = v
	}
	if v, ok := config["webGl:shaderPrecisionFormats"]; ok {
		webglObj["shader"] = v
	}
	if v, ok := config["webGl2:shaderPrecisionFormats"]; ok {
		webglObj["shader2"] = v
	}
	webglBytes, err := json.Marshal(webglObj)
	if err != nil {
		return nil, 0, 0, 0, 0, 0, "", "", "", err
	}

	mdevObj := map[string]any{}
	for _, pair := range [][2]string{
		{"mediaDevices:micros", "micros"},
		{"mediaDevices:webcams", "webcams"},
		{"mediaDevices:speakers", "speakers"},
		{"mediaDevices:microphoneLabels", "microphoneLabels"},
		{"mediaDevices:microphoneGroups", "microphoneGroups"},
		{"mediaDevices:webcamLabels", "webcamLabels"},
		{"mediaDevices:webcamGroups", "webcamGroups"},
		{"mediaDevices:speakerLabels", "speakerLabels"},
		{"mediaDevices:speakerGroups", "speakerGroups"},
	} {
		if v, ok := config[pair[0]]; ok {
			mdevObj[pair[1]] = v
		}
	}
	mdevBytes, err := json.Marshal(mdevObj)
	if err != nil {
		return nil, 0, 0, 0, 0, 0, "", "", "", err
	}

	voicesBytes, err := json.Marshal(config["voices"])
	if err != nil {
		return nil, 0, 0, 0, 0, 0, "", "", "", err
	}
	if string(voicesBytes) == "null" {
		voicesBytes = []byte("[]")
	}

	kv := map[string]string{
		"nav_plat_" + id:         plat,
		"nav_oscpu_" + id:        oscpu,
		"nav_hwc_" + id:          strconv.Itoa(hwc),
		"nav_mtp_" + id:          strconv.Itoa(mtp),
		"nav_ua_" + id:           ua,
		"nav_appver_" + id:       appver,
		"nav_langs_" + id:        strings.Join(langs, ","),
		"nav_al_" + id:           AcceptLanguageHeader(lang),
		"nav_loc_" + id:          lang,
		"scr_w_" + id:            strconv.Itoa(sw),
		"scr_h_" + id:            strconv.Itoa(sh),
		"scr_depth_" + id:        strconv.Itoa(sdepth),
		"scr_al_" + id:           strconv.Itoa(sal),
		"scr_at_" + id:           strconv.Itoa(sat),
		"scr_aw_" + id:           strconv.Itoa(saw),
		"scr_ah_" + id:           strconv.Itoa(sah),
		"win_ow_" + id:           strconv.Itoa(ow),
		"win_oh_" + id:           strconv.Itoa(oh),
		"win_sx_" + id:           strconv.Itoa(sx),
		"win_sy_" + id:           strconv.Itoa(sy),
		"win_isx_" + id:          strconv.FormatFloat(innerScreenX, 'g', 17, 64),
		"win_isy_" + id:          strconv.FormatFloat(innerScreenY, 'g', 17, 64),
		"win_dpr_" + id:          strconv.FormatFloat(dpr, 'f', -1, 64),
		"timezone_" + id:         tz,
		"webgl_cfg_" + id:        string(webglBytes),
		"fontlist_" + id:         strings.Join(fontList(config["fonts"]), ","),
		"spvoices_json_" + id:    string(voicesBytes),
		"mdev_cfg_" + id:         string(mdevBytes),
		"raf_hz_" + id:           strconv.Itoa(fps),
		"raf_div_" + id:          "1",
		"idle_throttle_ms_" + id: "0",
	}
	if vendor, _ := config["webGl:vendor"].(string); vendor != "" {
		kv["webgl_vendor_"+id] = vendor
	}
	if renderer, _ := config["webGl:renderer"].(string); renderer != "" {
		kv["webgl_renderer_"+id] = renderer
	}
	if sr, ok := integer(config, "AudioContext:sampleRate"); ok && sr > 0 {
		kv["audio_sr_"+id] = strconv.Itoa(sr)
	}
	if ch, ok := integer(config, "AudioContext:maxChannelCount"); ok && ch > 0 {
		kv["audio_ch_"+id] = strconv.Itoa(ch)
	}
	return kv, ow, oh, innerW, innerH, dpr, lang, tz, ua, nil
}

// containerIdleThrottleMs 为账户容器完全空闲时的周期布局与动画节流间隔（毫秒）
const containerIdleThrottleMs = 500

// containerRenderStateExpr 构造单次 Chrome 表达式，设置本账户容器的刷新分频、空闲布局节流与本窗口图层绘制
// globalDivisor > 0 时同步设置宿主主进程 vsync 分频；workerSeq 与 globalSeq 大于 0 时在主进程按递增序号去重
func containerRenderStateExpr(ucid uint32, contextID string, active bool, containerIdleDivisor int, globalDivisor int, workerSeq uint64, globalSeq uint64) string {
	div := containerIdleDivisor
	throttle := containerIdleThrottleMs
	if active {
		div = 1
		throttle = 0
	}
	var b strings.Builder
	b.WriteString("(() => {\n  const def = Services.prefs.getDefaultBranch(\"roverfox.s.\");\n")
	if workerSeq > 0 || globalSeq > 0 {
		b.WriteString("  const g = Cu.getGlobalForObject(Services);\n  if (!g.__camoufoxFrameState) g.__camoufoxFrameState = { globalSeq: 0, workers: new Map() };\n  const st = g.__camoufoxFrameState;\n")
	}
	if workerSeq > 0 {
		fmt.Fprintf(&b, "  if (%d > (st.workers.get(%d) || 0)) {\n    st.workers.set(%d, %d);\n", workerSeq, ucid, ucid, workerSeq)
	}
	if ucid > 0 {
		fmt.Fprintf(&b, "    def.setStringPref(\"raf_div_%d\", \"%d\");\n", ucid, div)
	}
	fmt.Fprintf(&b, "    def.setStringPref(\"idle_throttle_ms_%d\", \"%d\");\n", ucid, throttle)
	if contextID != "" {
		layers := `      for (const tab of targetWin?.gBrowser?.tabs ?? []) {
        if (tab.linkedBrowser) tab.linkedBrowser.renderLayers = false;
      }
`
		if active {
			layers = `      if (targetWin?.gBrowser?.selectedBrowser) targetWin.gBrowser.selectedBrowser.renderLayers = true;
`
		}
		fmt.Fprintf(&b, `    try {
      const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
      let targetWin = null;
      if (typeof gBrowser !== "undefined" && gBrowser?.tabs.some(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q)) {
        targetWin = window;
      } else {
        for (const win of Services.wm.getEnumerator("navigator:browser")) {
          if (win.gBrowser?.tabs.some(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q)) {
            targetWin = win;
            break;
          }
        }
      }
`, contextID, contextID)
		b.WriteString(layers + "    } catch {}\n")
	}
	if workerSeq > 0 {
		b.WriteString("  }\n")
	}
	if globalDivisor > 0 {
		if globalSeq > 0 {
			fmt.Fprintf(&b, "  if (%d > st.globalSeq) {\n    st.globalSeq = %d;\n    Services.prefs.setIntPref(\"gfx.display.frame-rate-divisor\", %d);\n  }\n", globalSeq, globalSeq, globalDivisor)
		} else {
			fmt.Fprintf(&b, "  Services.prefs.setIntPref(\"gfx.display.frame-rate-divisor\", %d);\n", globalDivisor)
		}
	}
	b.WriteString("})()")
	return b.String()
}
