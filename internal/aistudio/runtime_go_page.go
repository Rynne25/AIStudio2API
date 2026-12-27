package aistudio

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/waa"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

func CheckSession(ctx context.Context, options camoufoxnative.Options) error {
	runtime, _, err := newGoPageRuntime(options)
	if err != nil {
		return err
	}
	_, _, err = runtime.loadPage(ctx)
	return err
}

// loadPage 以浏览器导航形状请求官网页面（最多跟随 5 次 3xx 跳转），返回页面 API Key 与解析后的文档结构
func (runtime *goWAARuntime) loadPage(ctx context.Context) (string, pageDocument, error) {
	headers := http.Header{}
	headers.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	headers.Set("Upgrade-Insecure-Requests", "1")
	headers.Set("Sec-Fetch-Dest", "document")
	headers.Set("Sec-Fetch-Mode", "navigate")
	headers.Set("Sec-Fetch-Site", "none")
	headers.Set("Sec-Fetch-User", "?1")
	headers.Set("Priority", "u=0, i")
	target := runtime.pageURL
	navigationStart := time.Now()
	for redirect := 0; redirect < 5; redirect++ {
		timing := &connectionTiming{}
		response, body, err := runtime.fetchBody(context.WithValue(ctx, connectionTimingKey{}, timing), http.MethodGet, target, nil, headers)
		if err != nil {
			return "", pageDocument{}, fmt.Errorf("载入 AI Studio 页面: %w", err)
		}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			location, err := response.Location()
			if err != nil {
				return "", pageDocument{}, fmt.Errorf("AI Studio 页面跳转无效: %w", err)
			}
			if denial := camoufoxnative.PageDenial(location); denial != nil {
				return "", pageDocument{}, denial
			}
			if location.Hostname() == "accounts.google.com" {
				return "", pageDocument{}, fmt.Errorf("%w url=%s", camoufoxnative.ErrAuthenticationRequired, location.String())
			}
			target = location.String()
			continue
		}
		if response.StatusCode != http.StatusOK {
			return "", pageDocument{}, fmt.Errorf("AI Studio 页面返回 HTTP %d", response.StatusCode)
		}
		match := makerSuiteAPIKeyPattern.FindSubmatch(body)
		if len(match) != 2 || len(match[1]) == 0 {
			return "", pageDocument{}, fmt.Errorf("AI Studio 页面缺少 WIu0Nc")
		}
		runtime.pageLoaded = time.Now()
		runtime.profile.Globals = pageGlobals(body)
		runtime.peopleKey = peopleAPIKey(body)
		runtime.analytics = newPageAnalytics(runtime, body, target)
		runtime.pageFlags = parsePageFlags(body)
		runtime.profile.NavigationStart = navigationStart
		runtime.profile.Navigation, runtime.profile.DOMLoading = navigationTiming(pageLoad{
			url: target, protocol: nextHopProtocol(response.Proto), started: navigationStart, connection: timing, end: runtime.pageLoaded.Sub(navigationStart), decoded: len(body),
		})
		runtime.profile.TrustedTypes = requiresTrustedScripts(response.Header.Values("Content-Security-Policy"))
		document := parsePageDocument(body, target)
		runtime.profile.BaseURI = document.baseURI
		if telemetry, err := parsePageTelemetry(body, document.frontendBundle()); err != nil {
			slog.Warn("AI Studio 页面遥测数据解析失败，降级继续启动", "error", err)
			runtime.telemetry = pageTelemetry{}
		} else {
			runtime.telemetry = telemetry
		}
		runtime.scriptReport = cspReport{policy: response.Header.Get("Content-Security-Policy-Report-Only"), document: target, bundle: document.frontendBundle()}
		if runtime.scriptReport.policy != "" {
			if _, _, err := runtime.scriptReport.body(""); err != nil {
				slog.Warn("AI Studio 页面 report-only CSP 解析失败，跳过 CSP 报告", "error", err)
				runtime.scriptReport.policy = ""
			}
		}
		return string(match[1]), document, nil
	}
	return "", pageDocument{}, errors.New("AI Studio 页面跳转次数过多")
}

// requiresTrustedScripts 判断页面 CSP 是否含 require-trusted-types-for 'script'
func requiresTrustedScripts(policies []string) bool {
	for _, policy := range policies {
		for _, directive := range strings.FieldsFunc(policy, func(character rune) bool { return character == ';' || character == ',' }) {
			fields := strings.Fields(directive)
			if len(fields) > 1 && strings.EqualFold(fields[0], "require-trusted-types-for") && slices.Contains(fields[1:], "'script'") {
				return true
			}
		}
	}
	return false
}

// rpcHeaders 返回官网页面 grpc-web 请求的公共头
func (runtime *goWAARuntime) rpcHeaders(apiKey string) (http.Header, error) {
	authorization, err := NewSigner().Authorization(runtime.cookies())
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	headers.Set("Accept", "*/*")
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("Content-Type", "application/json+protobuf")
	headers.Set("X-Goog-Api-Key", apiKey)
	headers.Set("X-Goog-AuthUser", strconv.Itoa(runtime.options.AuthUser))
	headers.Set("X-User-Agent", "grpc-web-javascript/0.1")
	headers.Set("Authorization", authorization)
	headers.Set("Origin", aiStudioOrigin)
	headers.Set("Sec-Fetch-Dest", "empty")
	headers.Set("Sec-Fetch-Mode", "cors")
	headers.Set("Sec-Fetch-Site", "same-site")
	return headers, nil
}

// currentLoggingExtension 返回本页 GetLoggingContext 响应后已发布的 X-Goog-Ext-519733851-Bin，尚未返回时为空
func (runtime *goWAARuntime) currentLoggingExtension() string {
	if value := runtime.loggingExtension.Load(); value != nil {
		return *value
	}
	return ""
}

// markMainShown 标记主体渲染已发出字体请求，放行依赖主体渲染的后台跟进 RPC
func (runtime *goWAARuntime) markMainShown() {
	if runtime.mainShown != nil {
		runtime.mainShownOnce.Do(func() { close(runtime.mainShown) })
	}
}

// loggingContextHeader 调用 GetLoggingContext、立即发布扩展头并写 ais_glcr
func (runtime *goWAARuntime) loggingContextHeader(ctx context.Context, apiKey string, visitID string) (string, []byte, error) {
	headers, err := runtime.rpcHeaders(apiKey)
	if err != nil {
		return "", nil, err
	}
	headers.Set("X-AIStudio-Visit-Id", visitID)
	response, body, err := runtime.fetchBody(ctx, http.MethodPost, loggingContextURL, loggingContextRequest(runtime.storage.snapshot(), runtime.pageFlags.loggingContextMaxAge, time.Now()), headers)
	if err != nil {
		return "", nil, fmt.Errorf("读取官网日志上下文: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return "", nil, DecodeRPCError("GetLoggingContext", response.StatusCode, body)
	}
	encoded, err := encodeJSPBFields(body)
	if err != nil {
		return "", nil, fmt.Errorf("编码官网日志上下文: %w", err)
	}
	extension := base64.StdEncoding.EncodeToString(encoded)
	runtime.loggingExtension.Store(&extension)
	runtime.loggingExtensionAt.Store(time.Now().UnixNano())
	record := loggingContextRecord(body, time.Now())
	runtime.storage.updateAsync(func(items map[string]string) bool {
		if items[loggingContextStorageKey] == record {
			return false
		}
		items[loggingContextStorageKey] = record
		return true
	})
	return extension, body, nil
}

// sendPageRPCs 以官网页面请求头并发发出 MakerSuite RPC，extension 非空时附带 X-Goog-Ext-519733851-Bin
// 按 rpcs 顺序返回各 HTTP 200 响应的正文（失败或非 200 位置为 nil）
func (runtime *goWAARuntime) sendPageRPCs(ctx context.Context, apiKey string, visitID string, extension string, rpcs []pageRPC) [][]byte {
	bodies := make([][]byte, len(rpcs))
	var group sync.WaitGroup
	for index, rpc := range rpcs {
		group.Go(func() {
			bodies[index], _ = runtime.sendPageRPC(ctx, apiKey, visitID, extension, rpc)
		})
	}
	group.Wait()
	return bodies
}

// sendPageRPC 发出一次页面 RPC，返回状态码为 200 时的响应正文与 HTTP 状态码，请求没有得到响应时状态码为 0
func (runtime *goWAARuntime) sendPageRPC(ctx context.Context, apiKey string, visitID string, extension string, rpc pageRPC) ([]byte, int) {
	headers, err := runtime.rpcHeaders(apiKey)
	if err != nil {
		return nil, 0
	}
	headers.Set("X-AIStudio-Visit-Id", visitID)
	if extension != "" {
		headers.Set("X-Goog-Ext-519733851-Bin", extension)
	}
	response, body, err := runtime.fetchBody(ctx, http.MethodPost, makerSuiteRPCURL+rpc.method, []byte(rpc.body), headers)
	if response == nil {
		return nil, 0
	}
	if err != nil || response.StatusCode != http.StatusOK {
		body = nil
	}
	if rpc.method == "ListModels" {
		body = internModelBytes(body)
	}
	return body, response.StatusCode
}

// sendFollowupRPCs 并发发出页面启动后的跟进请求（ListRecentApplets 与 ListPrompts）
// 仅在启动时的 GenerateAccessToken 取得 Drive access token 后发出，带已发布的 extension 头
func (runtime *goWAARuntime) sendFollowupRPCs(ctx context.Context, apiKey string, visitID string, extension string) {
	if runtime.accessToken == "" {
		return
	}
	var group sync.WaitGroup
	for _, rpc := range pageFollowupRPCs {
		group.Go(func() {
			headers, err := runtime.rpcHeaders(apiKey)
			if err != nil {
				return
			}
			headers.Set("X-AIStudio-Visit-Id", visitID)
			if extension != "" {
				headers.Set("X-Goog-Ext-519733851-Bin", extension)
			}
			runtime.drainDiscard(runtime.do(ctx, http.MethodPost, makerSuiteRPCURL+rpc.method, []byte(rpc.body), headers))
		})
	}
	group.Wait()
}

// drainDiscard 读完并丢弃响应正文后关闭 Body
func (runtime *goWAARuntime) drainDiscard(response *http.Response, err error) {
	if err != nil || response == nil {
		return
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
}

// drain 读完并关闭页面自身请求的响应，返回 HTTP 200 响应的正文
func (runtime *goWAARuntime) drain(response *http.Response, err error) []byte {
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		return nil
	}
	return body
}

// encodeJSPBFields 将 JSPB 数组按 1-based 字段号编码为 protobuf 二进制
// 跳过 null，字符串为 wire type 2，布尔与整数为 wire type 0 varint
func encodeJSPBFields(raw []byte) ([]byte, error) {
	var fields []json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var output []byte
	for index, field := range fields {
		number := uint64(index + 1)
		trimmed := bytes.TrimSpace(field)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		switch trimmed[0] {
		case '"':
			var text string
			if err := json.Unmarshal(trimmed, &text); err != nil {
				return nil, err
			}
			output = appendVarint(output, number<<3|2)
			output = appendVarint(output, uint64(len(text)))
			output = append(output, text...)
		case 't', 'f':
			output = appendVarint(output, number<<3)
			if trimmed[0] == 't' {
				output = appendVarint(output, 1)
			} else {
				output = appendVarint(output, 0)
			}
		default:
			var value int64
			if err := json.Unmarshal(trimmed, &value); err != nil {
				return nil, fmt.Errorf("字段 %d 不是整数: %s", number, trimmed)
			}
			output = appendVarint(output, number<<3)
			output = appendVarint(output, uint64(value))
		}
	}
	return output, nil
}

func appendVarint(output []byte, value uint64) []byte {
	return binary.AppendUvarint(output, value)
}

// createChallenge 调用 Waa/Create，刷新时附带解释器 hash 与上一 VM 的 snapshot
func (runtime *goWAARuntime) createChallenge(ctx context.Context, refresh []string) (waa.Challenge, error) {
	requestBody := []string{waaRequestKey}
	requestBody = append(requestBody, refresh...)
	body, _ := json.Marshal(requestBody)
	headers, err := runtime.rpcHeaders(waaAPIKey)
	if err != nil {
		return waa.Challenge{}, err
	}
	started := time.Now()
	sentSession := hasSessionCookie(runtime.cookies(), waaCreateURL, started)
	status := -1
	defer func() {
		runtime.serviceStreamz.record(streamzRecord{metric: "wrl", labels: []any{"c", 1, status, waaRequestKey, streamzMachineKey}, value: float64(time.Since(started).Milliseconds())})
	}()
	response, raw, err := runtime.fetchBody(ctx, http.MethodPost, waaCreateURL, body, headers)
	if err != nil {
		return waa.Challenge{}, fmt.Errorf("调用 Waa/Create: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return waa.Challenge{}, fmt.Errorf("Waa/Create 返回 HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(raw)))
	}
	if sentSession && !responseConfirmedSession(response.Header.Values("Set-Cookie")) {
		return waa.Challenge{}, fmt.Errorf("%w: Waa/Create 未确认账户会话", camoufoxnative.ErrAuthenticationRequired)
	}
	status = 0
	decoded := time.Now()
	challenge, err := waa.ParseChallenge(raw)
	if err == nil && challenge.Packed {
		runtime.serviceStreamz.record(streamzRecord{metric: "el", labels: []any{"U", streamzMachineKey}, value: float64(time.Since(decoded).Milliseconds())})
	}
	return challenge, err
}

// hasSessionCookie 判断状态中包含用于目标地址的 Google 登录会话 Cookie
func hasSessionCookie(state StorageState, targetURL string, now time.Time) bool {
	for _, name := range []string{"SID", "__Secure-1PSID", "__Secure-3PSID"} {
		if _, ok := state.CookieValue(name, targetURL, now); ok {
			return true
		}
	}
	return false
}

// responseConfirmedSession 判断响应通过 SIDCC 系列 Set-Cookie 确认了账户会话
func responseConfirmedSession(headers []string) bool {
	for _, header := range headers {
		for _, cookie := range (&http.Response{Header: http.Header{"Set-Cookie": []string{header}}}).Cookies() {
			if rotatingCookieNames[cookie.Name] && cookie.Value != "" && cookie.MaxAge >= 0 {
				return true
			}
		}
	}
	return false
}

// loadInterpreter 按 challenge.InterpreterHash 取得解释器并校验摘要
// 未带地址或页面缓存新鲜时沿用同 hash 本地副本，否则按脚本头请求（有本地副本时附带条件头）
func (runtime *goWAARuntime) loadInterpreter(ctx context.Context, challenge waa.Challenge) (string, error) {
	if challenge.InterpreterJavaScript != "" {
		if hash := waa.InterpreterHash([]byte(challenge.InterpreterJavaScript)); hash != challenge.InterpreterHash {
			return "", fmt.Errorf("WAA 解释器摘要不一致 expected=%s actual=%s", challenge.InterpreterHash, hash)
		}
		return challenge.InterpreterJavaScript, nil
	}
	if runtime.scriptReport.policy != "" {
		runtime.sendScriptReport(challenge.InterpreterURL)
	}
	path := filepath.Join(runtime.cacheDirectory, challenge.InterpreterHash+".js")
	cached := ""
	if runtime.interpreterHash == challenge.InterpreterHash && runtime.interpreter != "" {
		cached = runtime.interpreter
	} else if shared, ok := cachedInterpreter(challenge.InterpreterHash); ok {
		cached = shared
	} else if data, err := os.ReadFile(path); err == nil && waa.InterpreterHash(data) == challenge.InterpreterHash {
		cached = internInterpreter(challenge.InterpreterHash, string(data))
	}
	entry, fresh := runtime.pageCache.lookup(challenge.InterpreterURL, time.Now())
	if cached != "" && (fresh || challenge.InterpreterURL == "") {
		return cached, nil
	}
	headers := http.Header{}
	headers.Set("Accept", "*/*")
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("Sec-Fetch-Dest", "script")
	headers.Set("Sec-Fetch-Mode", "no-cors")
	headers.Set("Sec-Fetch-Site", fetchSite(challenge.InterpreterURL))
	if cached != "" && entry.LastModified != "" {
		headers.Set("If-Modified-Since", entry.LastModified)
	}
	if cached != "" && entry.ETag != "" {
		headers.Set("If-None-Match", entry.ETag)
	}
	response, data, err := runtime.fetchBody(ctx, http.MethodGet, challenge.InterpreterURL, nil, headers)
	if err != nil {
		return "", fmt.Errorf("下载 WAA 解释器: %w", err)
	}
	if response.StatusCode == http.StatusNotModified && cached != "" {
		if err := runtime.pageCache.store(challenge.InterpreterURL, response, time.Now(), pageCacheNotes{}); err != nil {
			return "", err
		}
		return cached, nil
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 WAA 解释器返回 HTTP %d", response.StatusCode)
	}
	if hash := waa.InterpreterHash(data); hash != challenge.InterpreterHash {
		return "", fmt.Errorf("WAA 解释器摘要不一致 expected=%s actual=%s", challenge.InterpreterHash, hash)
	}
	if err := runtime.pageCache.store(challenge.InterpreterURL, response, time.Now(), pageCacheNotes{}); err != nil {
		return "", err
	}
	if err := os.MkdirAll(runtime.cacheDirectory, 0o755); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
	return internInterpreter(challenge.InterpreterHash, string(data)), nil
}

// startVM 加载 challenge 指定的解释器并初始化新 VM，VM 从导航计时的 loadEventEnd 开始
func (runtime *goWAARuntime) startVM(ctx context.Context, challenge waa.Challenge) (*waa.Runtime, error) {
	interpreter, err := runtime.loadInterpreter(ctx, challenge)
	if err != nil {
		return nil, err
	}
	if _, seen := waaInterpreterHashes.LoadOrStore(challenge.InterpreterHash, true); !seen {
		slog.Info("WAA 解释器版本", "hash", challenge.InterpreterHash, "url", challenge.InterpreterURL)
	}
	if runtime.interpreterHash != "" && runtime.interpreterHash != challenge.InterpreterHash {
		slog.Warn("WAA 解释器版本变化", "previous", runtime.interpreterHash, "current", challenge.InterpreterHash)
	}
	runtime.interpreterHash, runtime.interpreter = challenge.InterpreterHash, interpreter
	cookie, _ := documentCookieAt(runtime.cookies(), runtime.pageURL, time.Now())
	profile := runtime.profile
	profile.LocalStorage = maps.Clone(runtime.profile.LocalStorage)
	if runtime.storage != nil {
		maps.Copy(profile.LocalStorage, runtime.storage.snapshot())
	}
	profile.Document = map[string]any{"cookie": cookie, "lastModified": runtime.pageLoaded.In(runtime.location()).Format("01/02/2006 15:04:05")}
	var loaded time.Time
	if loadEnd, ok := profile.Navigation["loadEventEnd"].(int); ok {
		loaded = profile.NavigationStart.Add(time.Duration(loadEnd) * time.Millisecond)
	}
	vm, err := waa.NewRuntime(ctx, waa.Options{Challenge: challenge, Interpreter: interpreter, Profile: profile, LoadImage: runtime.loadImage, LoadFrame: runtime.loadFrame, Pointer: runtime.pointer, Rhythm: runtime.rhythm, Start: loaded})
	if err != nil {
		return nil, err
	}
	reporter := runtime.newStreamz(vm.TakeMetrics)
	runtime.streamzMu.Lock()
	if runtime.vmStreamz == nil {
		runtime.vmStreamz = map[*waa.Runtime]*streamzReporter{}
	}
	runtime.vmStreamz[vm] = reporter
	runtime.streamzMu.Unlock()
	reporter.flush(ctx)
	runtime.serviceStreamz.flush(ctx)
	return vm, nil
}

// location 返回账户指纹的时区，本机时区数据中没有该时区时为本机时区
func (runtime *goWAARuntime) location() *time.Location {
	location, err := time.LoadLocation(runtime.profile.TimeZone)
	if err != nil {
		return time.Local
	}
	return location
}

// newStreamz 创建一个以账户时区与页面界面语言上报的 1828 通道
func (runtime *goWAARuntime) newStreamz(take func(context.Context) ([]waa.BotGuardMetric, error)) *streamzReporter {
	return newStreamzReporter(runtime.uiLocale, runtime.location(), func(body []byte) { runtime.sendClearcut(clearcutBeacon, body) }, take)
}

// flushVMStreamz 上报 VM 包装层 logger 积攒的记录
func (runtime *goWAARuntime) flushVMStreamz(ctx context.Context, vm *waa.Runtime) {
	runtime.streamzMu.Lock()
	reporter := runtime.vmStreamz[vm]
	runtime.streamzMu.Unlock()
	if reporter != nil {
		reporter.flush(ctx)
	}
}

// closeVM 停止 VM 的 1828 定时上报、发出最后一批记录并关闭 VM
func (runtime *goWAARuntime) closeVM(vm *waa.Runtime) {
	runtime.streamzMu.Lock()
	reporter := runtime.vmStreamz[vm]
	delete(runtime.vmStreamz, vm)
	runtime.streamzMu.Unlock()
	if reporter != nil {
		reporter.close()
	}
	vm.Close()
}

// closeTelemetry 像官网页面卸载一样发出尚未发出的界面元素事件、2584 计数、1828 计数与 GA4 事件，停止页面全部 1828 定时上报与尚未发出的 1957 上报
func (runtime *goWAARuntime) closeTelemetry() {
	runtime.unloading.Store(true)
	defer runtime.unloading.Store(false)
	if runtime.vitals != nil {
		runtime.vitals.close()
	}
	if runtime.elements != nil {
		runtime.elements.close()
	}
	runtime.analytics.close()
	runtime.streamzMu.Lock()
	service := runtime.serviceStreamz
	reporters := make([]*streamzReporter, 0, len(runtime.vmStreamz))
	for vm, reporter := range runtime.vmStreamz {
		reporters = append(reporters, reporter)
		delete(runtime.vmStreamz, vm)
	}
	runtime.streamzMu.Unlock()
	if service != nil {
		service.stop()
	}
	for _, reporter := range reporters {
		reporter.stop()
	}
}

// documentCookieAt 返回 pageURL 在 now 时刻对脚本可见的非 HttpOnly Cookie 串
// 过滤已过期、路径不匹配与第三方分区 Cookie，按路径长度降序排列，空值输出为 name=
func documentCookieAt(state StorageState, pageURL string, now time.Time) (string, error) {
	target, err := url.Parse(pageURL)
	if err != nil {
		return "", err
	}
	nowSeconds := float64(now.UnixNano()) / 1e9
	type candidate struct {
		cookie StateCookie
		index  int
	}
	candidates := make([]candidate, 0, len(state.Cookies))
	for index, cookie := range state.Cookies {
		if cookie.HTTPOnly || cookie.PartitionKey != "" {
			continue
		}
		if cookie.Expires >= 0 && cookie.Expires <= nowSeconds {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, target.Hostname()) || !cookiePathMatches(cookie.Path, target.EscapedPath()) {
			continue
		}
		candidates = append(candidates, candidate{cookie: cookie, index: index})
	}
	sort.SliceStable(candidates, func(left, right int) bool {
		if len(candidates[left].cookie.Path) == len(candidates[right].cookie.Path) {
			return candidates[left].index < candidates[right].index
		}
		return len(candidates[left].cookie.Path) > len(candidates[right].cookie.Path)
	})
	parts := make([]string, 0, len(candidates))
	for _, item := range candidates {
		parts = append(parts, item.cookie.Name+"="+item.cookie.Value)
	}
	return strings.Join(parts, "; "), nil
}

// settleTimeout 是等 WAA 程序的图片与 iframe 请求结束的上限，到期后页面照常就绪，请求在后台继续
const settleTimeout = 3 * time.Second

// settle 以 settleTimeout 为上限调用 wait，到期不算错误，ctx 结束时返回错误
func settle(ctx context.Context, wait func(context.Context) error) error {
	limited, cancel := context.WithTimeout(ctx, settleTimeout)
	defer cancel()
	if err := wait(limited); err != nil && (ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	return nil
}

// loadImage 以 30 s 超时和 Firefox 图片请求头拉取页面图片（上限 4 MiB），HTTP 200、image/* 且正文非空返回 true
func (runtime *goWAARuntime) loadImage(address string) bool {
	ctx, cancel := context.WithTimeout(withResend(context.Background()), 30*time.Second)
	defer cancel()
	headers := http.Header{}
	headers.Set("Accept", imageAccept)
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("Sec-Fetch-Dest", "image")
	headers.Set("Sec-Fetch-Mode", "no-cors")
	headers.Set("Sec-Fetch-Site", fetchSite(address))
	headers.Set("Priority", "u=5, i")
	response, err := runtime.do(ctx, http.MethodGet, address, nil, headers)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	return response.StatusCode == http.StatusOK && strings.HasPrefix(response.Header.Get("Content-Type"), "image/") && len(body) > 0
}

// refreshVM 在后台按官网刷新流程重建 VM 并返回这次重建，已有重建进行中时返回它；调用方持有 vmMu
