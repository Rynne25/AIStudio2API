package aistudio

import (
	"context"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	fhttp "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/http2"
	"golang.org/x/sync/singleflight"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// firefoxPingThreshold 是 Firefox network.http.http2.ping-threshold，连接持续没有收到数据达到该时长时发送 PING
	firefoxPingThreshold = 58 * time.Second
	// firefoxPingTimeout 是 Firefox network.http.http2.ping-timeout，发送 PING 后超过该时长没有收到任何数据时关闭连接
	firefoxPingTimeout = 8 * time.Second
	// replyCheckDelay 是 withResend 的请求每次等待连接、响应头或下一段正文的时长，到时仍未等到便检查所用连接
	replyCheckDelay = 3 * time.Second
	// replyCheckTimeout 是检查时等待 PING 应答的上限，也是建连超过 replyCheckDelay 后再等的时长
	replyCheckTimeout = 2 * time.Second
	// writeBlockLimit 是一次写入的时长上限，超过后新请求不再使用这条连接；关闭连接时也最多等这么久发完队列
	writeBlockLimit = time.Second
	// uploadQueueLimit 是连接的写入队列中的字节数上限，达到后请求正文等队列发出再继续
	uploadQueueLimit = 64 << 10
	// uploadTurn 是排在最前的请求正文多久没有写入后，同一连接上的其余正文可以写入，也是页面后台的大正文开始写入前等其他请求的时长
	uploadTurn = 100 * time.Millisecond
	// slowestUpload 是估计正文何时传完所用的上行速度，单位为字节每秒
	slowestUpload = 16 << 10
	// nssTLSGREASEECHInner 是 NSS 为 TCP ClientHello GREASE ECH 估算的内层 ClientHello 基础字节长度
	nssTLSGREASEECHInner = 217
	// firefoxConnectionTimeout 是 Firefox network.http.connection-timeout，直连 TCP 拨号在系统未先放弃时的上限
	firefoxConnectionTimeout = 90 * time.Second
	// firefoxTLSHandshakeTimeout 是 Firefox network.http.tls-handshake-timeout
	firefoxTLSHandshakeTimeout = 30 * time.Second
	// browserIdleConnTimeout 是 Firefox network.http.http2.timeout，空闲 HTTP/2 连接保留该时长后关闭
	browserIdleConnTimeout = 170 * time.Second
	// firefoxInitialStreamID 是 Firefox 在每条 HTTP/2 连接上首个请求流的 ID
	firefoxInitialStreamID = 3
	// firefoxConnectionWindowUpdate 是 Firefox 在 SETTINGS 后把连接接收窗口开到 12 MiB 的 WINDOW_UPDATE 增量
	firefoxConnectionWindowUpdate = 12517377
	// firefoxStreamWindowUpdate 是 Firefox 在每个请求流 HEADERS 后把流接收窗口开到 12 MiB 的 WINDOW_UPDATE 增量
	firefoxStreamWindowUpdate = 12451840
	// firefoxWindowUpdateThreshold 是 Firefox 累计未确认字节达到后才归还接收窗口的阈值
	firefoxWindowUpdateThreshold = 4 << 20
	// firefoxMaxPersistentConns 对应 network.http.max-persistent-connections-per-server
	// 限制单类请求对同一主机的已建立与建立中连接总数
	firefoxMaxPersistentConns = 6
)

// firefoxDirectDialer 是直连拨号器，按 Firefox network.http.connection-timeout 设置 90 秒上限
var firefoxDirectDialer = &net.Dialer{Timeout: firefoxConnectionTimeout}

// firefoxHTTP2Settings 是 Firefox 159 在每条 HTTP/2 连接开头发送的 SETTINGS
var firefoxHTTP2Settings = map[http2.SettingID]uint32{
	http2.SettingHeaderTableSize:   65536,
	http2.SettingEnablePush:        0,
	http2.SettingInitialWindowSize: 131072,
	http2.SettingMaxFrameSize:      16384,
}

// firefoxHTTP2SettingsOrder 是 firefoxHTTP2Settings 在 SETTINGS 帧中的顺序
var firefoxHTTP2SettingsOrder = []http2.SettingID{
	http2.SettingHeaderTableSize,
	http2.SettingEnablePush,
	http2.SettingInitialWindowSize,
	http2.SettingMaxFrameSize,
}

// firefoxPseudoHeaderOrder 是 Firefox 请求 HEADERS 帧的伪头顺序
var firefoxPseudoHeaderOrder = []string{":method", ":path", ":authority", ":scheme"}

// firefoxStreamPriority 返回 Firefox 按请求目的地与 Priority 头为 HEADERS 帧写入的优先级
// Weight 为帧中的权重字节，实际权重为它加 1
func firefoxStreamPriority(header fhttp.Header) http2.PriorityParam {
	priority, destination := header.Get("Priority"), header.Get("Sec-Fetch-Dest")
	switch {
	case destination == "document" || priority == "u=0" || priority == "u=1":
		return http2.PriorityParam{Weight: 41}
	case destination == "font":
		return http2.PriorityParam{Weight: 31}
	case destination == "image" && priority == "u=4, i":
		return http2.PriorityParam{Weight: 12}
	case destination == "image" && priority != "u=6":
		return http2.PriorityParam{Weight: 11}
	case destination != "image" && priority == "u=6":
		return http2.PriorityParam{Weight: 1}
	}
	return http2.PriorityParam{Weight: 21}
}

// firefoxRequestHeaderOrder 是 Firefox 159 发出官网页面请求的请求头顺序
var firefoxRequestHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"access-control-request-method",
	"access-control-request-headers",
	"referer",
	"sec-purpose",
	"x-aistudio-g1-tier",
	"x-aistudio-visit-id",
	"x-goog-ext-519733851-bin",
	"x-goog-api-key",
	"x-goog-authuser",
	"authorization",
	"content-encoding",
	"content-type",
	"x-user-agent",
	"content-length",
	"origin",
	"sec-fetch-storage-access",
	"cookie",
	"upgrade-insecure-requests",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"sec-fetch-user",
	"if-modified-since",
	"if-none-match",
	"priority",
	"te",
}

// waaHost 是官网 Waa/Create 的主机，其页面脚本先写 authorization 再写 x-goog-authuser
const waaHost = "waa-pa.clients6.google.com"

// clearcutHost 是官网 clearcut 上报的主机，2712 上报脚本同样先写 authorization 再写 x-goog-authuser
const clearcutHost = "play.google.com"

// gapiRequestHeaderOrder 是 Firefox 159 发出官网页面 gapi 请求（Drive discovery 与上传）的请求头顺序
var gapiRequestHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"access-control-request-method",
	"access-control-request-headers",
	"referer",
	"content-type",
	"x-javascript-user-agent",
	"x-requested-with",
	"x-goog-encode-response-if-executable",
	"x-goog-authuser",
	"authorization",
	"x-clientdetails",
	"content-length",
	"origin",
	"sec-fetch-storage-access",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"te",
}

// uploadStartHeaderOrder 是 Firefox 159 发出官网 /_/upload 可续传上传 start 请求的请求头顺序
var uploadStartHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"referer",
	"x-goog-authuser",
	"x-goog-hash",
	"x-goog-upload-header-content-length",
	"x-goog-upload-header-content-type",
	"x-goog-upload-protocol",
	"x-goog-upload-command",
	"content-type",
	"content-length",
	"origin",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"te",
}

// uploadFinalizeHeaderOrder 是 Firefox 159 发出官网 /_/upload 上传 finalize 请求的请求头顺序
var uploadFinalizeHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"referer",
	"x-goog-authuser",
	"content-type",
	"x-goog-hash",
	"x-goog-upload-command",
	"x-goog-upload-offset",
	"content-length",
	"origin",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"te",
}

// noStoreFetchHeaderOrder 是 Firefox 159 以 fetch cache:"no-store" 发出请求的头顺序（带 Pragma/Cache-Control）
// 无正文的 POST 在 orderedHeaderNames 中将 content-length 移到 te 之前
var noStoreFetchHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"content-type",
	"referer",
	"content-length",
	"origin",
	"sec-fetch-storage-access",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"pragma",
	"cache-control",
	"te",
}

// rotateCookiesHeaderOrder 是 Firefox 159 在 RotateCookiesPage iframe 发 POST /RotateCookies 的头顺序
// 带 Pragma 与 Cache-Control，且 referer 位于 content-type 之前
var rotateCookiesHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"referer",
	"content-type",
	"content-length",
	"origin",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"pragma",
	"cache-control",
	"te",
}

// gapiHosts 是官网页面 gapi 请求的主机
var gapiHosts = map[string]bool{"clients6.google.com": true, "content.googleapis.com": true}

// feedbackHost 是页面 HaTS 问卷代理 iframe 与问卷请求的主机
const feedbackHost = "feedback-pa.clients6.google.com"

// feedbackRequestHeaderOrder 是 Firefox 159 载入问卷代理 iframe 并从中发出问卷请求的请求头顺序
var feedbackRequestHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"x-clientdetails",
	"authorization",
	"x-goog-authuser",
	"x-requested-with",
	"x-javascript-user-agent",
	"x-goog-api-key",
	"content-type",
	"x-origin",
	"x-referer",
	"x-goog-encode-response-if-executable",
	"content-length",
	"origin",
	"referer",
	"cookie",
	"upgrade-insecure-requests",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"te",
}

// browserManagedHeaders 是浏览器自行附加、不进入 CORS 预检 access-control-request-headers 的请求头
var browserManagedHeaders = map[string]struct{}{
	"user-agent": {}, "accept": {}, "accept-language": {}, "accept-encoding": {}, "referer": {}, "origin": {}, "cookie": {},
	"content-length": {}, "host": {}, "upgrade-insecure-requests": {}, "sec-fetch-dest": {}, "sec-fetch-mode": {}, "sec-fetch-site": {},
	"sec-fetch-user": {}, "sec-fetch-storage-access": {}, "priority": {}, "te": {},
}

// browserRoundTripper 以 Firefox 159 网络形状执行 HTTP/2 请求并管理 CORS 预检缓存
// mu 保护 preflights，不跨网络 I/O 持有，与 pool.mu 无嵌套加锁关系
type browserRoundTripper struct {
	transport *http2.Transport
	pool      *firefoxConnPool
	mu        sync.Mutex
	// preflights 按 preflightKey 记录 CORS 预检缓存
	preflights map[string]preflightGrant
	// gapiPreflights 仅对 gapiHosts 合并并发的 CORS 预检，使用独立超时上下文防取消传播
	gapiPreflights singleflight.Group
}

// prewarmDual 同时在后台预拨目标主机的匿名连接（供 CORS OPTIONS）与凭据连接（供后续请求）
func (transport *browserRoundTripper) prewarmDual(address string) {
	transport.pool.speculate(address, requestClass{anonymous: true})
	transport.pool.speculate(address, requestClass{anonymous: false})
}

// preflightGrant 是一个 URL 的 CORS 预检缓存：预检响应允许的方法与请求头（小写）各自的到期时刻，与 Firefox nsPreflightCache 相同
type preflightGrant struct {
	methods map[string]time.Time
	headers map[string]time.Time
}

// allows 判断缓存是否覆盖请求：GET 与 POST 不查方法，其余方法与每个脚本设置的请求头都在有效期内
func (grant preflightGrant) allows(method string, headers []string, now time.Time) bool {
	if method != stdhttp.MethodGet && method != stdhttp.MethodPost && !now.Before(grant.methods[method]) {
		return false
	}
	for _, name := range headers {
		if !now.Before(grant.headers[name]) {
			return false
		}
	}
	return true
}

type browserResponseBody struct {
	body    io.ReadCloser
	source  *fhttp.Response
	trailer stdhttp.Header
}

// newBrowserRoundTripper 创建 Firefox 159 网络形状的 HTTP/2 传输
func newBrowserRoundTripper(proxyURL string) (stdhttp.RoundTripper, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	var proxyDialer proxydial.ContextDialer = firefoxDirectDialer
	sessions := &firefoxSessionCache{compact: map[firefoxSessionPeer][]compactSession{}}
	if proxyURL != "" {
		parsed, err := url.Parse(proxyURL)
		if err != nil || parsed.Hostname() == "" {
			return nil, fmt.Errorf("代理 URL 无效")
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https":
			sessions.tunnel = true
		case "socks5":
		default:
			return nil, fmt.Errorf("代理协议必须是 http、https 或 socks5")
		}
		proxyDialer, err = proxydial.Dialer(parsed)
		if err != nil {
			return nil, err
		}
	}
	pool := &firefoxConnPool{
		dial: func(ctx context.Context, address string, anonymous bool, timing *connectionTiming) (net.Conn, error) {
			proxyDialer := timing.dialer(proxyDialer, sessions.tunnel)
			return dialBrowserTLS(ctx, proxyDialer, sessions, address, anonymous)
		},
		conns:       map[string][]*http2.ClientConn{},
		experienced: map[*http2.ClientConn]bool{},
		dialing:     map[string]int{},
		silent:      map[*http2.ClientConn]chan struct{}{},
		usage:       map[*http2.ClientConn]*connUsage{},
		network:     localNetwork,
		added:       make(chan struct{}),
	}
	pool.transport = &http2.Transport{
		ConnPool:                   pool,
		ConnectionFlow:             firefoxConnectionWindowUpdate,
		IdleConnTimeout:            browserIdleConnTimeout,
		InitialStreamID:            firefoxInitialStreamID,
		PseudoHeaderOrder:          firefoxPseudoHeaderOrder,
		PushHandler:                &http2.DefaultPushHandler{},
		Settings:                   firefoxHTTP2Settings,
		SettingsOrder:              firefoxHTTP2SettingsOrder,
		StrictMaxConcurrentStreams: true,
		StreamWindowUpdate:         firefoxStreamWindowUpdate,
		WindowUpdateThreshold:      firefoxWindowUpdateThreshold,
	}
	return &browserRoundTripper{preflights: map[string]preflightGrant{}, transport: pool.transport, pool: pool}, nil
}

// connectionTimingKey 是请求 context 中记录该请求自己建立连接各阶段时刻的 *connectionTiming
type connectionTimingKey struct{}

// connectionTiming 记录单次请求自行建连各阶段时刻，复用连接时 dialed 为 false
// mu 保护由 httptrace 回调写入的时刻字段；dialed 在拨号前设置
type connectionTiming struct {
	mu     sync.Mutex
	dialed bool
	// dnsStart 与 dnsDone 是解析目标主机或代理主机的起止时刻，地址为 IP 时为零值
	dnsStart, dnsDone time.Time
	// connectStart 与 connectDone 是与目标主机或代理建立 TCP 连接的起止时刻
	connectStart, connectDone time.Time
	// tunneled 是 HTTP 代理返回 CONNECT 应答的时刻，直连与 SOCKS5 代理时为零值
	tunneled time.Time
}

// dialer 返回记录各阶段时刻的拨号器，tunnel 表示经 HTTP 代理的 CONNECT 隧道，timing 为 nil 时原样返回
func (timing *connectionTiming) dialer(dialer proxydial.ContextDialer, tunnel bool) proxydial.ContextDialer {
	if timing == nil {
		return dialer
	}
	return tracedDialer{ContextDialer: dialer, timing: timing, tunnel: tunnel}
}

func (timing *connectionTiming) mark(at *time.Time) {
	timing.mu.Lock()
	*at = time.Now()
	timing.mu.Unlock()
}

// tracedDialer 以 httptrace 记下拨号的 DNS 与 TCP 起止时刻，经 HTTP 代理时记下 CONNECT 应答时刻
type tracedDialer struct {
	proxydial.ContextDialer
	timing *connectionTiming
	tunnel bool
}

func (dialer tracedDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	timing := dialer.timing
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { timing.mark(&timing.dnsStart) },
		DNSDone:      func(httptrace.DNSDoneInfo) { timing.mark(&timing.dnsDone) },
		ConnectStart: func(string, string) { timing.mark(&timing.connectStart) },
		ConnectDone:  func(string, string, error) { timing.mark(&timing.connectDone) },
	})
	conn, err := dialer.ContextDialer.DialContext(ctx, network, address)
	if err == nil && dialer.tunnel {
		timing.mark(&timing.tunneled)
	}
	return conn, err
}

// firefoxConnPool 按 Firefox 规则选择与复用 HTTP/2 连接，匿名与携带凭据请求分池建连
// mu 保护 conns、experienced、dialing、silent、usage 与 added，持有期间不调用连接的方法，也不进行拨号等网络 I/O
