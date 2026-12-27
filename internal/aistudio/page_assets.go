package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// googleFontsHost 是官网文档引用的字体样式表主机
	googleFontsHost = "fonts.googleapis.com"
	// cookieBarScript 是官网文档引用的 Cookie 提示条脚本
	cookieBarScript = "https://www.gstatic.com/glue/cookienotificationbar/cookienotificationbar.min.js"
	// cookieBarConfig 是 Cookie 提示条脚本读取的文案配置
	cookieBarConfig = "https://www.gstatic.com/glue/cookienotificationbar/config/2a.json"
	// cookieBarSite 是官网页面交给 Cookie 提示条的站点名
	cookieBarSite = "Google AI Studio"
	// cookieBarStorageKey 是 Cookie 提示条记录用户选择的 localStorage 项
	cookieBarStorageKey = "glue.CookieNotificationBar"
	// auditRecordURL 是 Cookie 提示条记录用户选择的 CreateAuditRecord 地址
	auditRecordURL = "https://auditrecording-pa.googleapis.com/$rpc/google.internal.api.auditrecording.v1.AuditRecordingMobileService/CreateAuditRecord"
	// gapiLoaderScript 是官网文档预取、页面随后载入的 gapi 加载脚本
	gapiLoaderScript = "https://apis.google.com/js/api.js"
	// feedbackScript 是官网页面载入的反馈服务脚本
	feedbackScript = "https://www.gstatic.com/feedback/js/help/prod/service/lazy.min.js"
	// peopleBatchURL 是页面经 gapi 读取账户头像的批量请求地址，后接 boundary
	peopleBatchURL = "https://people-pa.clients6.google.com/batch?%24ct=multipart%2Fmixed%3B%20boundary%3D"
	// lockupImage 与 lockupDarkImage 是页面框架左上角的浅色与深色产品标志（官网按账户主题与 prefers-color-scheme 选择）
	lockupImage     = "https://www.gstatic.com/aistudio/icons/ai_studio_lockup.svg"
	lockupDarkImage = "https://www.gstatic.com/aistudio/icons/ai_studio_lockup_dark.svg"
	// googleLogoImage 是新对话页主体中的 Google 标志
	googleLogoImage = "https://www.gstatic.com/images/branding/productlogos/googleg/v6/24px.svg"
	// imageAccept 是 Firefox 159 图片请求的 Accept
	imageAccept = "image/avif,image/jxl,image/webp,image/png,image/svg+xml,image/*;q=0.8,*/*;q=0.5"
	// fontAccept 是 Firefox 159 字体请求的 Accept
	fontAccept = "application/font-woff2;q=1.0,application/font-woff;q=0.9,*/*;q=0.8"
	// pageStorageFile 是账户目录下保存 SpiderMonkey 页面写入的 localStorage 项的文件
	pageStorageFile = "spidermonkey-storage.json"
	// userPreferenceStorageKey 是官网页面保存用户偏好（含上次所选对话模型）的 localStorage 项
	userPreferenceStorageKey = "aiStudioUserPreference"
	// xapTourStorageKey 与 xapTourExpireStorageKey 是官网页面引导组件每次载入写入的 localStorage 项
	xapTourStorageKey       = "xap-tour"
	xapTourExpireStorageKey = "xap-tour-expire"
	// xapTourLifetimeMs 是官网 xap-tour 过期时长（180 天，对应官网 PXb 中的 15552E6）
	xapTourLifetimeMs = int64(15552_000_000)
	// windowIDStorageKey 是官网页面写入 sessionStorage 的浏览器窗口 ID 键
	windowIDStorageKey = "maker_suite_browser_window_id"
	// tryModelPromoPrefix 是官网对推广模型写入的已关闭推广提示 localStorage 键前缀
	tryModelPromoPrefix = "dismissed_try_model_promo_"
)

var (
	// cookieBarKeyPattern 匹配 Cookie 提示条脚本中 CreateAuditRecord 的 API key
	cookieBarKeyPattern = regexp.MustCompile(`"X-Goog-Api-Key":"(AIza[0-9A-Za-z_-]+)"`)
	// gapiBasePattern 匹配 api.js 配置中 gapi 模块的路径与 rs 参数
	gapiBasePattern = regexp.MustCompile(`h:"m;(/_/scs/abc-static/_/js/k=[^/"]+)/d=1/rs=([^/"]+)/m=__features__"`)
	// gapiExtensionsPattern 匹配 api.js 配置中的 le 列表
	gapiExtensionsPattern = regexp.MustCompile(`\ble:\[([^\]]*)\]`)
	// gapiPushedExtensionPattern 匹配 api.js 末尾追加到 le 的扩展
	gapiPushedExtensionPattern = regexp.MustCompile(`"le",\[\]\)\.push\("([^"]+)"\)`)
	// fontFacePattern 匹配样式表中的一个 @font-face 块
	fontFacePattern = regexp.MustCompile(`@font-face\s*\{([^}]*)\}`)
	// fontFamilyPattern 匹配 @font-face 中的字体族名
	fontFamilyPattern = regexp.MustCompile(`font-family:\s*'([^']+)'`)
	// fontSourcePattern 匹配 @font-face 中的字体地址
	fontSourcePattern = regexp.MustCompile(`src:\s*url\(([^)]+)\)`)
	// peoplePhotoPattern 匹配 people-pa 响应中账户头像的地址
	peoplePhotoPattern = regexp.MustCompile(`"url":\s*"(https://lh3\.googleusercontent\.com/[^"]+)"`)
)

// latinFontFaces 返回 Google Fonts 样式表中拉丁字符子集（unicode-range 以 U+0000-00FF 开头）的字体地址，按字体族名索引
func latinFontFaces(css []byte) map[string]string {
	faces := map[string]string{}
	for _, block := range fontFacePattern.FindAllSubmatch(css, -1) {
		family, source := fontFamilyPattern.FindSubmatch(block[1]), fontSourcePattern.FindSubmatch(block[1])
		if family == nil || source == nil || !bytes.Contains(block[1], []byte("unicode-range: U+0000-00FF")) {
			continue
		}
		if _, ok := faces[string(family[1])]; !ok {
			faces[string(family[1])] = string(source[1])
		}
	}
	return faces
}

// gapiClientURL 按 api.js 中的配置推出 gapi.load("client") 载入的模块地址
func gapiClientURL(script []byte) (string, error) {
	base := gapiBasePattern.FindSubmatch(script)
	names, ok := gapiExtensions(script)
	if base == nil || !ok {
		return "", errors.New("api.js 缺少 gapi 模块配置")
	}
	for _, match := range gapiPushedExtensionPattern.FindAllSubmatch(script, -1) {
		names = append(names, string(match[1]))
	}
	return "https://apis.google.com" + string(base[1]) + "/m=client/rt=j/sv=1/d=1/ed=1/rs=" + string(base[2]) + "/cb=gapi.loaded_0?le=" + strings.Join(names, ","), nil
}

// gapiExtensions 返回 gapi 加载脚本配置中声明的 le 列表，配置中没有 le 时返回 false
func gapiExtensions(script []byte) ([]string, bool) {
	extensions := gapiExtensionsPattern.FindSubmatch(script)
	if extensions == nil {
		return nil, false
	}
	var names []string
	for _, item := range strings.Split(string(extensions[1]), ",") {
		if name := strings.Trim(strings.TrimSpace(item), `"`); name != "" {
			names = append(names, name)
		}
	}
	return names, true
}

// cookieBarLanguages 是 Cookie 提示条有文案的语言
var cookieBarLanguages = strings.Fields("ar bg ca cs da de el en en-GB es es-419 et eu fi fr fr-CA gl hr hu is it iw ja ko lt lv mt nl no pl pt-BR pt-PT ro ru sk sl sr sv tr uk")

// cookieBarLanguage 按 Cookie 提示条脚本的规则从文档 lang 选出文案语言：先取“语言-地区”，再取语言，都没有文案时为空
func cookieBarLanguage(lang string) string {
	parts := strings.FieldsFunc(lang, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) == 0 {
		return ""
	}
	region := parts[0]
	if len(parts) > 1 {
		region = parts[1]
	}
	if tag := parts[0] + "-" + strings.ToUpper(region); slices.Contains(cookieBarLanguages, tag) {
		return tag
	}
	if slices.Contains(cookieBarLanguages, parts[0]) {
		return parts[0]
	}
	return ""
}

// cookieBarConfigURL 返回 Cookie 提示条按文案语言读取的配置地址
func cookieBarConfigURL(language string) string {
	if language == "" {
		return cookieBarConfig
	}
	return cookieBarConfig + "?hl=" + language
}

// cookieBarReady 返回本次页面启动的 2a.json 请求结束时关闭的通道
func (runtime *goWAARuntime) cookieBarReady() chan struct{} {
	runtime.cookieBarOnce.Do(func() { runtime.cookieBarDone = make(chan struct{}) })
	return runtime.cookieBarDone
}

// loadPageScripts 在文档子资源载入后按官网时序请求后续脚本与配置
// 依次预取 api.js、载入反馈脚本与 Cookie 提示条 2a.json（回调载入 GTM）、载入 gapi client 并拉取账户资料与头像
func (runtime *goWAARuntime) loadPageScripts(ctx context.Context) {
	ready := runtime.cookieBarReady()
	configStarted := false
	var group sync.WaitGroup
	defer group.Wait()
	defer func() {
		if !configStarted {
			close(ready)
		}
	}()
	start := time.Now()
	wait := func(offset time.Duration) bool {
		timer := time.NewTimer(time.Until(start.Add(offset + time.Duration(rand.IntN(40))*time.Millisecond)))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}
	// 同账户的第二个标签页从缓存载入 gapi 的加载脚本与 client 模块，页面应用开始请求后 180–720 ms 读取账户资料
	client := runtime.pageCache.notes(gapiLoaderScript).Gapi
	loaderEntry, loaderCached := runtime.pageCache.lookup(gapiLoaderScript, start)
	_, clientCached := runtime.pageCache.lookup(client, start)
	cached := client != "" && loaderCached && clientCached
	if cached {
		group.Go(func() {
			if wait(time.Duration(180+rand.IntN(500)) * time.Millisecond) {
				runtime.loadAvatar(ctx)
			}
		})
	}
	if !wait(770 * time.Millisecond) {
		return
	}
	var loaderHeaders http.Header
	if loaderEntry.Received.IsZero() {
		loaderHeaders = http.Header{}
		loaderHeaders.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		loaderHeaders.Set("Referer", aiStudioOrigin+"/")
		loaderHeaders.Set("Sec-Purpose", "prefetch")
		loaderHeaders.Set("Sec-Fetch-Dest", "empty")
		loaderHeaders.Set("Sec-Fetch-Mode", "no-cors")
		loaderHeaders.Set("Sec-Fetch-Site", fetchSite(gapiLoaderScript))
		loaderHeaders.Set("Priority", "u=6")
	} else {
		// 缓存过期需要条件重验时按普通脚本请求，不带 Sec-Purpose: prefetch
		loaderHeaders = subresourceHeaders(gapiLoaderScript, "*/*", "script", "")
	}
	loaded := make(chan error, 1)
	group.Go(func() { loaded <- runtime.fetchCached(ctx, gapiLoaderScript, loaderHeaders) })
	group.Go(func() {
		_ = runtime.fetchCached(ctx, feedbackScript, subresourceHeaders(feedbackScript, "*/*", "script", ""))
	})
	configStarted = true
	group.Go(func() {
		target := cookieBarConfigURL(runtime.cookieBarLanguage)
		err := runtime.fetchCached(ctx, target, corsHeaders(target))
		if err == nil && runtime.pageCache.notes(target).ConsentOptional {
			runtime.vitals.setCookieBar(false)
		}
		close(ready)
		if err == nil && closedBefore(ctx, runtime.settled) {
			runtime.analytics.load(ctx)
		}
	})
	if <-loaded != nil || cached || !wait(1410*time.Millisecond) {
		return
	}
	client = runtime.pageCache.notes(gapiLoaderScript).Gapi
	if client == "" || runtime.fetchCached(ctx, client, subresourceHeaders(client, "*/*", "script", "")) != nil || !wait(2320*time.Millisecond) {
		return
	}
	runtime.loadAvatar(ctx)
}

// loadAvatar 经 gapi 读取账户资料并载入页面右上角头像，忽略失败
func (runtime *goWAARuntime) loadAvatar(ctx context.Context) {
	photo, err := runtime.loadProfile(ctx)
	if err != nil || photo == "" {
		return
	}
	_ = runtime.fetchCached(ctx, photo, subresourceHeaders(photo, imageAccept, "image", "u=5, i"))
}

// corsHeaders 返回 Firefox 从官网页面以 fetch 跨域读取资源的请求头
func corsHeaders(target string) http.Header {
	headers := http.Header{}
	headers.Set("Accept", "*/*")
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("Origin", aiStudioOrigin)
	headers.Set("Sec-Fetch-Dest", "empty")
	headers.Set("Sec-Fetch-Mode", "cors")
	headers.Set("Sec-Fetch-Site", fetchSite(target))
	headers.Set("Priority", "u=4")
	return headers
}

// peopleAPIKey 返回官网页面 WIZ 数据中经 gapi 读取账户资料的 API key（PeqOqb）
func peopleAPIKey(body []byte) string {
	for _, match := range wizDataPattern.FindAllSubmatch(body, -1) {
		var data struct {
			Key string `json:"PeqOqb"`
		}
		if json.Unmarshal(match[1], &data) == nil && data.Key != "" {
			return data.Key
		}
	}
	return ""
}

// loadProfile 像页面经 gapi client 一样以 multipart 批量请求读取账户的姓名、邮箱与头像，返回页面右上角头像的 64 像素地址
func (runtime *goWAARuntime) loadProfile(ctx context.Context) (string, error) {
	if runtime.peopleKey == "" {
		return "", errors.New("页面缺少 PeqOqb")
	}
	authorization, err := NewSigner().AuthorizationAt(runtime.cookies(), time.Now())
	if err != nil {
		return "", err
	}
	boundary := "batch" + strconv.FormatUint(rand.Uint64()>>1, 10)
	lines := []string{
		"--" + boundary,
		"Content-Type: application/http",
		"Content-Transfer-Encoding: binary",
		"Content-ID: <" + boundary + "+gapiRequest@googleapis.com>",
		"",
		"GET /v2/people?personId=me&requestMask.includeContainer=ACCOUNT&requestMask.includeContainer=PROFILE&requestMask.includeContainer=DOMAIN_PROFILE&requestMask.includeField=person.name%2Cperson.email%2Cperson.photo&key=" + runtime.peopleKey,
		"X-JavaScript-User-Agent: google-api-javascript-client/1.1.0",
		"X-Requested-With: XMLHttpRequest",
		"X-Goog-Encode-Response-If-Executable: base64",
		"X-Goog-AuthUser: " + strconv.Itoa(runtime.options.AuthUser),
		"Authorization: " + authorization,
		"X-ClientDetails: " + runtime.clientDetails,
		"",
		"--" + boundary + "--",
		"",
	}
	headers := corsHeaders(peopleBatchURL)
	headers.Set("Content-Type", "text/plain; charset=UTF-8")
	headers.Del("Priority")
	response, err := runtime.do(ctx, http.MethodPost, peopleBatchURL+boundary, []byte(strings.Join(lines, "\r\n")), headers)
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return "", err
	}
	match := peoplePhotoPattern.FindSubmatch(body)
	if match == nil {
		return "", nil
	}
	photo := string(match[1])
	base, options, found := strings.Cut(photo, "=")
	if !found {
		return photo + "=s64-cc", nil
	}
	return base + "=s64-cc-" + options, nil
}

// loadRenderedResources 在页面各部分渲染时在后台请求对应图片与字体
// 框架请求产品标志、Inter 与 Google Symbols；主体请求 Inter Tight 与 Google 标志；入门卡片错峰请求示例预览图；代码编辑框请求 Google Sans Mono
func (runtime *goWAARuntime) loadRenderedResources(ctx context.Context, document pageDocument, part pageRenderPart, images []string) {
	var fonts [][2]string
	switch part {
	case pageRenderShell:
		images = append(images, runtime.lockupImageURL())
		fonts = append(fonts, [2]string{runtime.fontURL(document, "Inter"), "https://" + googleFontsHost + "/"}, [2]string{document.symbolsFont, aiStudioOrigin + "/"})
	case pageRenderMain:
		images = append(images, googleLogoImage)
		fonts = append(fonts, [2]string{runtime.fontURL(document, "Inter Tight"), "https://" + googleFontsHost + "/"})
	case pageRenderCode:
		fonts = append(fonts, [2]string{document.monoFont, aiStudioOrigin + "/"})
	}
	priority := "u=4, i"
	if part == pageRenderCards {
		priority = "u=5, i"
	}
	if part == pageRenderCards && len(images) > 1 {
		ordered := slices.Clone(images)
		runtime.startBackground(ctx, func(bg context.Context) {
			for index, target := range ordered {
				if index > 0 {
					pauseContext(bg, time.Duration(3+rand.IntN(3))*time.Millisecond)
					if bg.Err() != nil {
						return
					}
				}
				imageURL := target
				runtime.startBackground(bg, func(fetchCtx context.Context) {
					_ = runtime.fetchCached(fetchCtx, imageURL, subresourceHeaders(imageURL, imageAccept, "image", priority))
				})
			}
		})
	} else {
		for _, image := range images {
			target := image
			runtime.startBackground(ctx, func(bg context.Context) {
				_ = runtime.fetchCached(bg, target, subresourceHeaders(target, imageAccept, "image", priority))
			})
		}
	}
	for _, font := range fonts {
		if font[0] == "" {
			continue
		}
		target := font[0]
		headers := http.Header{}
		headers.Set("Accept", fontAccept)
		headers.Set("Accept-Encoding", "identity")
		headers.Set("Origin", aiStudioOrigin)
		headers.Set("Referer", font[1])
		headers.Set("Sec-Fetch-Dest", "font")
		headers.Set("Sec-Fetch-Mode", "cors")
		headers.Set("Sec-Fetch-Site", fetchSite(target))
		runtime.startBackground(ctx, func(bg context.Context) {
			_ = runtime.fetchCached(bg, target, headers)
		})
	}
}

// fontURL 返回文档引用的 Google Fonts 样式表中该字体族拉丁字符子集的地址
func (runtime *goWAARuntime) fontURL(document pageDocument, family string) string {
	for _, resource := range document.resources {
		if strings.HasPrefix(resource.url, "https://"+googleFontsHost+"/") {
			if address := runtime.pageCache.notes(resource.url).Fonts[family]; address != "" {
				return address
			}
		}
	}
	return ""
}

// pageTheme 返回官网页面的主题偏好（1 为浅色、2 为深色、3 为跟随系统）与页面是否显示深色，跟随系统时取账户的 prefers-color-scheme
func (runtime *goWAARuntime) pageTheme() (int, bool) {
	theme := ""
	if runtime.storage != nil {
		var pref struct {
			Theme string `json:"theme"`
		}
		if json.Unmarshal([]byte(runtime.storage.snapshot()[userPreferenceStorageKey]), &pref) == nil {
			theme = strings.ToLower(strings.TrimSpace(pref.Theme))
		}
	}
	switch theme {
	case "light":
		return 1, false
	case "dark":
		return 2, true
	default:
		return 3, strings.EqualFold(strings.TrimSpace(runtime.profile.ColorScheme), "dark")
	}
}

// lockupImageURL 按页面主题返回左上角产品标志地址
func (runtime *goWAARuntime) lockupImageURL() string {
	if _, dark := runtime.pageTheme(); dark {
		return lockupDarkImage
	}
	return lockupImage
}
