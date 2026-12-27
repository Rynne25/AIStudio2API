package aistudio

import (
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	fhttp "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/http2"
	fhttptrace "github.com/Mag1cFall/fhttp/httptrace"
	tls "github.com/bogdanfinn/utls"
	"github.com/bogdanfinn/utls/dicttls"
	"io"
	"log/slog"
	"net"
	stdhttp "net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const firefoxSessionsPerPeer = 10

// firefoxSessionPeer 是 Firefox 区分 TLS 会话票据的 peer：主机与连接是否匿名
type firefoxSessionPeer struct {
	host      string
	anonymous bool
}

// compactSession 以扁平字节保存 TLS 会话票据与序列化状态，证书链段经 internSessionCerts 进程内共享
type compactSession struct {
	ticket []byte
	prefix []byte
	certs  string
	suffix []byte
}

// splitSessionCerts 按 utls SessionState.Bytes 格式切分前缀、证书与已验证链段、尾部，解析失败时返回 ok=false
func splitSessionCerts(raw []byte) (prefix []byte, certs string, suffix []byte, ok bool) {
	// 头部定长：version(2) + typ(1) + cipherSuite(2) + createdAt(8) = 13 字节
	if len(raw) < 13+1 {
		return nil, "", nil, false
	}
	pos := 13
	secretLen := int(raw[pos])
	pos += 1 + secretLen
	if pos+3 > len(raw) {
		return nil, "", nil, false
	}
	extraLen := int(raw[pos])<<16 | int(raw[pos+1])<<8 | int(raw[pos+2])
	pos += 3 + extraLen
	// extMasterSecret(1 字节) + earlyData(1 字节)
	if pos+2 > len(raw) {
		return nil, "", nil, false
	}
	pos += 2
	certStart := pos
	// certList（3 字节大端长度前缀）
	if pos+3 > len(raw) {
		return nil, "", nil, false
	}
	certListLen := int(raw[pos])<<16 | int(raw[pos+1])<<8 | int(raw[pos+2])
	pos += 3 + certListLen
	// verifiedChains（3 字节大端长度前缀）
	if pos+3 > len(raw) {
		return nil, "", nil, false
	}
	chainListLen := int(raw[pos])<<16 | int(raw[pos+1])<<8 | int(raw[pos+2])
	pos += 3 + chainListLen
	if pos > len(raw) || pos <= certStart {
		return nil, "", nil, false
	}
	tailStart := pos
	prefix = make([]byte, certStart)
	copy(prefix, raw[:certStart])
	suffix = make([]byte, len(raw)-tailStart)
	copy(suffix, raw[tailStart:])
	return prefix, internSessionCerts(raw[certStart:tailStart]), suffix, true
}

// bytes 把去重保存的 compactSession 还原为与 utls SessionState.Bytes 逐字节一致的编码
func (entry compactSession) bytes() []byte {
	if len(entry.certs) == 0 && len(entry.suffix) == 0 {
		return entry.prefix
	}
	out := make([]byte, len(entry.prefix)+len(entry.certs)+len(entry.suffix))
	n := copy(out, entry.prefix)
	n += copy(out[n:], entry.certs)
	copy(out[n:], entry.suffix)
	return out
}

// pskLength 直接按序列化字节判断票据是否仍可用于 TLS 1.3 恢复并返回 pre_shared_key 扩展字节长度
// 读取 prefix[0:2] 版本、prefix[3:5] 密码套件及尾部倒数 12..4 字节的过期秒数，不可用时返回 0
func (entry compactSession) pskLength() int {
	if len(entry.prefix) < 5 {
		return 0
	}
	tail := entry.suffix
	if len(tail) < 12 {
		if len(entry.certs) == 0 && len(entry.prefix) >= 12 {
			tail = entry.prefix
		} else {
			return 0
		}
	}
	if binary.BigEndian.Uint16(entry.prefix) != tls.VersionTLS13 || time.Now().After(time.Unix(int64(binary.BigEndian.Uint64(tail[len(tail)-12:])), 0)) {
		return 0
	}
	binder := 32
	if binary.BigEndian.Uint16(entry.prefix[3:]) == tls.TLS_AES_256_GCM_SHA384 {
		binder = 48
	}
	return 2 + 2 + len(entry.ticket) + 4 + 2 + 1 + binder
}

// firefoxSessionCache 按 peer 保存服务器下发的 TLS 会话票据（FIFO、单次使用），mu 保护 compact
type firefoxSessionCache struct {
	mu      sync.Mutex
	compact map[firefoxSessionPeer][]compactSession
	// tunnel 表示连接经 HTTP 代理的 CONNECT 隧道建立，Firefox 此时建 socket 时取出的票据在隧道建立后的握手重置中丢弃，再取下一张
	tunnel  bool
	rootCAs *x509.CertPool
}

// take 取出 peer 最早收到且仍能用于 TLS 1.3 恢复的票据与恢复时 pre_shared_key 扩展的长度，途经的不可用票据一并丢弃
func (cache *firefoxSessionCache) take(peer firefoxSessionPeer) (*tls.ClientSessionState, int) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for len(cache.compact[peer]) > 0 {
		entry := cache.compact[peer][0]
		cache.compact[peer] = cache.compact[peer][1:]
		psk := entry.pskLength()
		if psk <= 0 {
			continue
		}
		state, err := tls.ParseSessionState(entry.bytes())
		if err != nil {
			continue
		}
		session, err := tls.NewResumptionState(entry.ticket, state)
		if err != nil {
			continue
		}
		return session, psk
	}
	return nil, 0
}

// nssGREASEECHPayload 按内层基础长度 inner 与 psk 长度计算 GREASE ECH 密文长度（不含 AEAD 标签，单位字节）
// 按 RFC 9849 向上补齐到 32 字节整数倍
func nssGREASEECHPayload(inner int, psk int) uint16 {
	if psk > 0 {
		inner += 4 + psk
	}
	return uint16(inner + 31 - (inner-1)%32)
}

// put 把服务器下发的票据以去重扁平字节存到 peer 名下，已满时丢弃最早收到的一张
func (cache *firefoxSessionCache) put(peer firefoxSessionPeer, session *tls.ClientSessionState) {
	ticket, state, err := session.ResumptionState()
	if err != nil || state == nil {
		return
	}
	encoded, err := state.Bytes()
	if err != nil || len(encoded) == 0 {
		return
	}
	var entry compactSession
	if prefix, certs, suffix, ok := splitSessionCerts(encoded); ok {
		entry = compactSession{ticket: ticket, prefix: prefix, certs: certs, suffix: suffix}
	} else {
		entry = compactSession{ticket: ticket, prefix: encoded}
	}
	cache.mu.Lock()
	if cache.compact == nil {
		cache.compact = map[firefoxSessionPeer][]compactSession{}
	}
	list := append(cache.compact[peer], entry)
	if len(list) > firefoxSessionsPerPeer {
		list = list[1:]
	}
	cache.compact[peer] = list
	cache.mu.Unlock()
}

// handshakeSessions 是一次握手所用的会话缓存：Get 返回为这次握手取出的票据，服务器下发的新票据存到这条连接的 peer 名下
type handshakeSessions struct {
	cache   *firefoxSessionCache
	peer    firefoxSessionPeer
	session *tls.ClientSessionState
}

func (sessions handshakeSessions) Get(string) (*tls.ClientSessionState, bool) {
	return sessions.session, sessions.session != nil
}

func (sessions handshakeSessions) Put(_ string, session *tls.ClientSessionState) {
	if session != nil {
		sessions.cache.put(sessions.peer, session)
	}
}

// dialBrowserTLS 以 Firefox 159 ClientHello 建立 TLS 连接并要求协商 HTTP/2，握手另设 30 s 超时
// 按 Firefox 时机在建 socket 时取票据；经 HTTP CONNECT 隧道时重置后再取下一张
func dialBrowserTLS(ctx context.Context, dialer proxydial.ContextDialer, sessions *firefoxSessionCache, address string, anonymous bool) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(address)
	peer := firefoxSessionPeer{host: host, anonymous: anonymous}
	session, psk := sessions.take(peer)
	raw, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if sessions.tunnel {
		session, psk = sessions.take(peer)
	}
	connection := tls.UClient(raw, &tls.Config{ServerName: host, RootCAs: sessions.rootCAs, OmitEmptyPsk: true, ClientSessionCache: handshakeSessions{sessions, peer, session}}, firefox159ClientHello(psk), false, false, false)
	handshakeCtx, cancel := context.WithTimeout(ctx, firefoxTLSHandshakeTimeout)
	defer cancel()
	if err := connection.HandshakeContext(handshakeCtx); err != nil {
		_ = connection.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if protocol := connection.ConnectionState().NegotiatedProtocol; protocol != http2.NextProtoTLS {
		_ = connection.Close()
		return nil, fmt.Errorf("%s 未协商 HTTP/2，实际协议为 %q", address, protocol)
	}
	// 握手完成后清空 UConn 的握手态与扩展列表（Conn.handshakeFn 仍间接引用 UConn），释放 ClientHello、扩展与 ML-KEM 私钥等握手态对象
	connection.HandshakeState = tls.PubClientHandshakeState{}
	connection.Extensions = nil
	return connection.Conn, nil
}

type requestWroteHeadersKey struct{}
type requestSentKey struct{}
type beforeActualRequestKey struct{}

// withRequestWroteHeaders 在主请求（不含 CORS 预检）的 HTTP/2 请求头写入连接后回调 onWrote
func withRequestWroteHeaders(ctx context.Context, onWrote func()) context.Context {
	if onWrote == nil {
		return ctx
	}
	return context.WithValue(ctx, requestWroteHeadersKey{}, onWrote)
}

// withRequestSent 在主请求（不含 CORS 预检）的正文写完后回调 onSent
func withRequestSent(ctx context.Context, onSent func()) context.Context {
	return context.WithValue(ctx, requestSentKey{}, onSent)
}

// withBeforeActualRequest 在主请求的 CORS 预检完成之后、发出主请求之前调用 wait
func withBeforeActualRequest(ctx context.Context, wait func(context.Context)) context.Context {
	if wait == nil {
		return ctx
	}
	return context.WithValue(ctx, beforeActualRequestKey{}, wait)
}

// RoundTrip 按缓存先发 CORS 预检再发送主请求，匿名类别经不带凭据的连接发送
// 收到响应头前失败时清除预检缓存（gapiHosts 在 ctx 取消时保留缓存）
func (transport *browserRoundTripper) RoundTrip(request *stdhttp.Request) (*stdhttp.Response, error) {
	err := transport.ensurePreflight(request)
	if err == nil {
		if wait, ok := request.Context().Value(beforeActualRequestKey{}).(func(context.Context)); ok {
			wait(request.Context())
			err = request.Context().Err()
		}
	}
	var upstream *fhttp.Request
	if err == nil {
		upstreamCtx := request.Context()
		if onWrote, ok := upstreamCtx.Value(requestWroteHeadersKey{}).(func()); ok {
			upstreamCtx = fhttptrace.WithClientTrace(upstreamCtx, &fhttptrace.ClientTrace{WroteHeaders: onWrote})
		}
		if onSent, ok := upstreamCtx.Value(requestSentKey{}).(func()); ok {
			upstreamCtx = fhttptrace.WithClientTrace(upstreamCtx, &fhttptrace.ClientTrace{WroteRequest: func(fhttptrace.WroteRequestInfo) { onSent() }})
		}
		upstream, err = fhttp.NewRequestWithContext(upstreamCtx, request.Method, request.URL.String(), request.Body)
	}
	if err != nil {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, err
	}
	upstream.Host = request.Host
	upstream.ContentLength = request.ContentLength
	upstream.GetBody = request.GetBody
	if request.Body == stdhttp.NoBody {
		upstream.Body = fhttp.NoBody
		upstream.GetBody = func() (io.ReadCloser, error) { return fhttp.NoBody, nil }
	}
	upstream.Header = make(fhttp.Header, len(request.Header)+2)
	for name, values := range request.Header {
		upstream.Header[name] = append([]string(nil), values...)
	}
	upstream.Header.Set("Te", "trailers")
	upstream.Header[fhttp.HeaderOrderKey] = orderedHeaderNames(upstream.Header, request.URL.Host)
	response, err := transport.roundTrip(upstream, requestClassOf(request.Context()).anonymous)
	if err != nil {
		if !gapiHosts[request.URL.Hostname()] || request.Context().Err() == nil {
			transport.mu.Lock()
			delete(transport.preflights, preflightKey(request))
			transport.mu.Unlock()
		}
		return nil, err
	}
	responseTrailer := standardHeader(response.Trailer)
	responseRequest := new(stdhttp.Request)
	*responseRequest = *request
	responseRequest.Body = nil
	return &stdhttp.Response{
		Status:           response.Status,
		StatusCode:       response.StatusCode,
		Proto:            response.Proto,
		ProtoMajor:       response.ProtoMajor,
		ProtoMinor:       response.ProtoMinor,
		Header:           standardHeader(response.Header),
		Body:             &browserResponseBody{body: response.Body, source: response, trailer: responseTrailer},
		ContentLength:    response.ContentLength,
		TransferEncoding: append([]string(nil), response.TransferEncoding...),
		Close:            response.Close,
		Uncompressed:     response.Uncompressed,
		Trailer:          responseTrailer,
		Request:          responseRequest,
	}, nil
}

// resendKey 是请求 context 中连接出错或没有回应时还可以重发的次数，取值为 1 或 0；0 时只检查连接，不重发
type resendKey struct{}

// withResend 让请求在连接出错或没有回应时换一条连接重发一次，用于 CORS 预检与启动、重建 VM 时等到响应才能继续的请求
func withResend(ctx context.Context) context.Context {
	return context.WithValue(ctx, resendKey{}, 1)
}

// boundConnKey 是请求 context 中接收该请求所用连接的 chan *http2.ClientConn，容量为 1
type boundConnKey struct{}

// replacingKey 标记请求的重发，它总是建立新连接，不受每个主机的连接数上限限制
type replacingKey struct{}

// roundTripAttempt 是请求的一次发送，response 与 err 在它送入结果通道后可读
type roundTripAttempt struct {
	bound  chan *http2.ClientConn
	cancel context.CancelFunc
	// conn 是所用连接，建连完成前为 nil；silent 在它不应答 PING 时关闭
	conn     *http2.ClientConn
	silent   <-chan struct{}
	response *fhttp.Response
	err      error
	// quiet 表示所用连接在 replyCheckTimeout 内没有应答 PING
	quiet bool
	// dropped 表示已出错或不再需要，结果不采用
	dropped bool
}

// attempt 在后台发送一次请求，结束后把自己送入 results
func (transport *browserRoundTripper) attempt(request *fhttp.Request, results chan<- *roundTripAttempt) *roundTripAttempt {
	attempt := &roundTripAttempt{bound: make(chan *http2.ClientConn, 1)}
	ctx, cancel := context.WithCancel(context.WithValue(request.Context(), boundConnKey{}, attempt.bound))
	attempt.cancel = cancel
	request = request.WithContext(ctx)
	go func() {
		attempt.response, attempt.err = transport.send(request)
		results <- attempt
	}()
	return attempt
}

// roundTripResend 发送 withResend 的请求，在 limit 次以内重发，返回先收到的响应
// 连接没有回应或出错、建连超过 replyCheckDelay 与 replyCheckTimeout 之和时换连接重发，并检查池中其余连接；没有出错的那次继续等
// 连不上代理或目标主机时不重发，立即返回错误
func (transport *browserRoundTripper) roundTripResend(request *fhttp.Request, limit int) (*fhttp.Response, error) {
	ctx := request.Context()
	results := make(chan *roundTripAttempt, 2)
	attempts := []*roundTripAttempt{transport.attempt(request, results)}
	running := 1
	defer func() {
		for _, attempt := range attempts {
			if attempt.dropped {
				attempt.cancel()
			}
		}
		if running > 0 {
			go func(running int) {
				for ; running > 0; running-- {
					if late := <-results; late.response != nil {
						_ = late.response.Body.Close()
					}
				}
			}(running)
		}
	}()
	timer := time.NewTimer(replyCheckDelay)
	defer timer.Stop()
	slow := false
	for {
		latest := attempts[len(attempts)-1]
		var failure error
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case conn := <-latest.bound:
			latest.conn, latest.silent = conn, transport.pool.silence(conn)
			timer.Reset(replyCheckDelay)
			continue
		case attempt := <-results:
			running--
			switch {
			case attempt.err == nil && !attempt.dropped:
				for _, other := range attempts {
					other.dropped = other != attempt
				}
				select {
				case attempt.conn = <-attempt.bound:
				default:
				}
				attempt.response.Body = &checkedBody{ReadCloser: attempt.response.Body, attempt: attempt, pool: transport.pool, host: request.URL.Host, resend: len(attempts) <= limit}
				return attempt.response, nil
			case attempt.err == nil:
				_ = attempt.response.Body.Close()
				continue
			case attempt.dropped:
				continue
			case ctx.Err() != nil:
				return nil, ctx.Err()
			}
			attempt.dropped = true
			failure = attempt.err
			if attempt.quiet {
				failure = silentError(request.URL.Host)
			}
			var operation *net.OpError
			if len(attempts) == 1 && errors.As(failure, &operation) && operation.Op == "dial" {
				return nil, failure
			}
		case <-latest.silent:
			latest.silent, latest.quiet = nil, true
			if len(attempts) > limit {
				continue
			}
			failure = silentError(request.URL.Host)
		case <-timer.C:
			switch {
			case latest.conn != nil:
				go transport.pool.check(latest.conn)
				timer.Reset(replyCheckDelay)
				continue
			case !slow:
				slow = true
				timer.Reset(replyCheckTimeout)
				continue
			case len(attempts) > limit:
				continue
			}
			failure = fmt.Errorf("建立到 %s 的连接超过 %s", request.URL.Host, replyCheckDelay+replyCheckTimeout)
		}
		if len(attempts) > limit {
			if slices.ContainsFunc(attempts, func(attempt *roundTripAttempt) bool { return !attempt.dropped }) {
				continue
			}
			return nil, failure
		}
		slog.Warn("与上游的连接不通，换一条连接重发", "error", failure)
		transport.pool.checkAll()
		again := request.WithContext(context.WithValue(ctx, replacingKey{}, true))
		if request.GetBody != nil {
			body, err := request.GetBody()
			if err != nil {
				return nil, err
			}
			again.Body = body
		}
		slow = false
		timer.Reset(replyCheckDelay)
		attempts = append(attempts, transport.attempt(again, results))
		running++
	}
}

// errConnSilent 表示连接不应答 PING
var errConnSilent = errors.New("与上游的连接没有回应")

// silentError 是请求所用连接不应答 PING 的错误
func silentError(host string) error {
	return fmt.Errorf("%w: %s", errConnSilent, host)
}

// interruptedError 是 withResend 请求的正文没有读完就中断的错误，resend 表示请求还可以重发
type interruptedError struct {
	error
	resend bool
}

func (err interruptedError) Unwrap() error { return err.error }

// checkedBody 是 withResend 请求的响应体，读不到数据时每隔 replyCheckDelay 检查连接，正文中断时读取返回 interruptedError
// 还可以重发时连接在 replyCheckTimeout 内没有应答即中断并检查池中其余连接，否则等到连接关闭
type checkedBody struct {
	io.ReadCloser
	attempt *roundTripAttempt
	pool    *firefoxConnPool
	host    string
	resend  bool
}

func (body *checkedBody) Read(buffer []byte) (int, error) {
	var silent atomic.Bool
	done := make(chan struct{})
	defer close(done)
	timer := time.AfterFunc(replyCheckDelay, func() {
		for {
			quiet := !body.pool.check(body.attempt.conn)
			silent.Store(quiet)
			if quiet && body.resend {
				body.attempt.cancel()
				return
			}
			select {
			case <-done:
				return
			case <-time.After(replyCheckDelay):
			}
		}
	})
	defer timer.Stop()
	read, err := body.ReadCloser.Read(buffer)
	if err == nil || err == io.EOF {
		return read, err
	}
	if silent.Load() {
		err = silentError(body.host)
	}
	if body.resend {
		body.pool.checkAll()
	}
	return read, interruptedError{err, body.resend}
}

// roundTrip 经 HTTP/2 按 Firefox HEADERS 帧优先级执行请求，anonymous 标记无凭据连接（如预检与 CSP 报告）
// ctx 结束时立即返回取消并在后台关闭迟到的响应体
func (transport *browserRoundTripper) roundTrip(request *fhttp.Request, anonymous bool) (*fhttp.Response, error) {
	ctx := withRequestClass(request.Context(), requestClass{anonymous: anonymous})
	request = request.WithContext(http2.WithHeaderPriority(ctx, firefoxStreamPriority(request.Header)))
	if limit, ok := ctx.Value(resendKey{}).(int); ok && (request.Body == nil || request.GetBody != nil) {
		return transport.roundTripResend(request, limit)
	}
	type result struct {
		response *fhttp.Response
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := transport.send(request)
		done <- result{response, err}
	}()
	ticker := time.NewTicker(networkCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case value := <-done:
			if value.err != nil && request.Context().Err() != nil {
				return nil, request.Context().Err()
			}
			return value.response, value.err
		case <-ticker.C:
			transport.pool.followNetwork()
		case <-request.Context().Done():
			go func() {
				if value := <-done; value.response != nil {
					_ = value.response.Body.Close()
				}
			}()
			return nil, request.Context().Err()
		}
	}
}

func (body *browserResponseBody) Read(buffer []byte) (int, error) {
	read, err := body.body.Read(buffer)
	if err == io.EOF {
		body.syncTrailer()
	}
	return read, err
}

func (body *browserResponseBody) Close() error {
	err := body.body.Close()
	body.syncTrailer()
	return err
}

func (body *browserResponseBody) syncTrailer() {
	clear(body.trailer)
	for name, values := range body.source.Trailer {
		body.trailer[name] = append([]string(nil), values...)
	}
}

func (transport *browserRoundTripper) CloseIdleConnections() {
	transport.pool.shutdown()
}

func standardHeader(source fhttp.Header) stdhttp.Header {
	result := make(stdhttp.Header, len(source))
	for name, values := range source {
		result[name] = append([]string(nil), values...)
	}
	return result
}

// preflightKey 返回请求的 CORS 预检缓存键：与 Firefox nsPreflightCache 一样按 URL 与是否携带凭据区分
func preflightKey(request *stdhttp.Request) string {
	if requestClassOf(request.Context()).anonymous {
		return "anonymous " + request.URL.String()
	}
	return request.URL.String()
}

// ensurePreflight 为带 Origin 的跨域 cors 请求按 Firefox 流程检查并发送 CORS 预检
// 携带凭据请求在发匿名预检的同时后台预拨带凭据连接；no-cors 及仅含安全头的 GET/HEAD/POST 不预检
// 预检结果按 Access-Control-Max-Age（默认 5 s，上限 24 h）缓存；gapiHosts 并发预检经 gapiPreflights 合并（30 s 超时）
func (transport *browserRoundTripper) ensurePreflight(request *stdhttp.Request) error {
	origin, err := url.Parse(request.Header.Get("Origin"))
	if request.Method == stdhttp.MethodOptions || request.Header.Get("Sec-Fetch-Mode") == "no-cors" || err != nil || origin.Host == "" || origin.Host == request.URL.Host {
		return nil
	}
	unsafe := corsRequestHeaders(request.Header)
	if len(unsafe) == 0 && (request.Method == stdhttp.MethodGet || request.Method == stdhttp.MethodHead || request.Method == stdhttp.MethodPost) {
		return nil
	}
	class := requestClassOf(request.Context())
	key := preflightKey(request)
	transport.mu.Lock()
	cached := transport.preflights[key].allows(request.Method, unsafe, time.Now())
	transport.mu.Unlock()
	if cached {
		return nil
	}
	if !gapiHosts[request.URL.Hostname()] {
		return transport.sendPreflight(request.Context(), request, key, class, unsafe)
	}
	flightKey := key + "|" + request.Method + "|" + strings.Join(unsafe, ",")
	ch := transport.gapiPreflights.DoChan(flightKey, func() (any, error) {
		transport.mu.Lock()
		hit := transport.preflights[key].allows(request.Method, unsafe, time.Now())
		transport.mu.Unlock()
		if hit {
			return nil, nil
		}
		pfCtx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), 30*time.Second)
		defer cancel()
		return nil, transport.sendPreflight(pfCtx, request, key, class, unsafe)
	})
	select {
	case result := <-ch:
		return result.Err
	case <-request.Context().Done():
		return fmt.Errorf("CORS 预检: %w", request.Context().Err())
	}
}

// sendPreflight 发出单次 CORS 预检请求（连接中断时换连接重发一次）并将允许的方法与请求头写入预检缓存
func (transport *browserRoundTripper) sendPreflight(ctx context.Context, request *stdhttp.Request, key string, class requestClass, unsafe []string) error {
	target := request.URL.String()
	if !class.anonymous {
		port := request.URL.Port()
		if port == "" {
			port = "443"
		}
		transport.pool.speculate(net.JoinHostPort(request.URL.Hostname(), port), class)
	}
	if ctx.Value(resendKey{}) == nil {
		ctx = withResend(ctx)
	}
	preflight, err := fhttp.NewRequestWithContext(ctx, stdhttp.MethodOptions, target, nil)
	if err != nil {
		return err
	}
	preflight.Header = make(fhttp.Header, 14)
	for _, name := range []string{"User-Agent", "Accept-Language", "Accept-Encoding", "Referer", "Origin", "Sec-Fetch-Storage-Access", "Sec-Fetch-Dest", "Sec-Fetch-Mode", "Sec-Fetch-Site"} {
		if value := request.Header.Get(name); value != "" {
			preflight.Header.Set(name, value)
		}
	}
	preflight.Header.Set("Accept", "*/*")
	preflight.Header.Set("Access-Control-Request-Method", request.Method)
	preflight.Header.Set("Access-Control-Request-Headers", strings.Join(unsafe, ","))
	preflight.Header.Set("Priority", "u=4")
	preflight.Header.Set("Te", "trailers")
	preflight.Header[fhttp.HeaderOrderKey] = orderedHeaderNames(preflight.Header, request.URL.Host)
	response, err := transport.roundTrip(preflight, true)
	if err != nil {
		return fmt.Errorf("CORS 预检: %w", err)
	}
	_, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("CORS 预检返回 HTTP %d", response.StatusCode)
	}
	maxAge := 5 * time.Second
	if seconds, err := strconv.Atoi(response.Header.Get("Access-Control-Max-Age")); err == nil {
		maxAge = min(time.Duration(seconds)*time.Second, 24*time.Hour)
	}
	expiry := time.Now().Add(maxAge)
	transport.mu.Lock()
	grant := transport.preflights[key]
	if grant.headers == nil {
		grant = preflightGrant{methods: map[string]time.Time{}, headers: map[string]time.Time{}}
		transport.preflights[key] = grant
	}
	for _, method := range strings.Split(response.Header.Get("Access-Control-Allow-Methods"), ",") {
		grant.methods[strings.TrimSpace(method)] = expiry
	}
	for _, name := range strings.Split(response.Header.Get("Access-Control-Allow-Headers"), ",") {
		grant.headers[strings.ToLower(strings.TrimSpace(name))] = expiry
	}
	transport.mu.Unlock()
	return nil
}

// corsRequestHeaders 返回需写入预检 access-control-request-headers 的小写非安全请求头名（按字母排序）
// text/plain、multipart/form-data、application/x-www-form-urlencoded 的 content-type 视为安全头
func corsRequestHeaders(headers stdhttp.Header) []string {
	names := make([]string, 0, len(headers))
	for name, values := range headers {
		name = strings.ToLower(name)
		if _, managed := browserManagedHeaders[name]; managed {
			continue
		}
		if name == "content-type" {
			essence, _, _ := strings.Cut(values[0], ";")
			switch strings.ToLower(strings.TrimSpace(essence)) {
			case "text/plain", "multipart/form-data", "application/x-www-form-urlencoded":
				continue
			}
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// requestHeaderOrder 返回目标主机的请求头顺序，waaHost 与 clearcutHost 将 authorization 置于 x-goog-authuser 之前
func requestHeaderOrder(host string) []string {
	if gapiHosts[host] {
		return gapiRequestHeaderOrder
	}
	if host == feedbackHost {
		return feedbackRequestHeaderOrder
	}
	if host != waaHost && host != clearcutHost {
		return firefoxRequestHeaderOrder
	}
	order := slices.Clone(firefoxRequestHeaderOrder)
	authUser, authorization := slices.Index(order, "x-goog-authuser"), slices.Index(order, "authorization")
	order[authUser], order[authorization] = order[authorization], order[authUser]
	return order
}

// orderedHeaderNames 返回按 Firefox 159 顺序排列的全部请求头名，顺序表外按字母序排在末尾
// 上传 start/finalize 与带 Pragma 的请求使用对应专用顺序表；跨源字体将 origin 排在 referer 之前
func orderedHeaderNames(headers fhttp.Header, host string) []string {
	order := requestHeaderOrder(host)
	switch headers.Get("X-Goog-Upload-Command") {
	case "start":
		order = uploadStartHeaderOrder
	case "upload, finalize":
		order = uploadFinalizeHeaderOrder
	}
	if headers.Get("Pragma") != "" {
		if host == "accounts.google.com" {
			order = rotateCookiesHeaderOrder
		} else {
			order = noStoreFetchHeaderOrder
			if headers.Get("Content-Type") == "" {
				order = slices.DeleteFunc(slices.Clone(order), func(name string) bool { return name == "content-length" })
				order = slices.Insert(order, slices.Index(order, "te"), "content-length")
			}
		}
	}
	if headers.Get("Sec-Fetch-Dest") == "font" && !strings.HasPrefix(headers.Get("Referer"), headers.Get("Origin")+"/") {
		order = slices.DeleteFunc(slices.Clone(order), func(name string) bool { return name == "origin" })
		order = slices.Insert(order, slices.Index(order, "referer"), "origin")
	}
	seen := make(map[string]struct{}, len(order))
	for _, name := range order {
		seen[name] = struct{}{}
	}
	remaining := make([]string, 0, len(headers))
	for name := range headers {
		name = strings.ToLower(name)
		if _, ok := seen[name]; ok || name == strings.ToLower(fhttp.HeaderOrderKey) {
			continue
		}
		remaining = append(remaining, name)
	}
	sort.Strings(remaining)
	return append(slices.Clone(order), remaining...)
}

// firefox159ClientHello 返回 Firefox 159 的 TLS ClientHello
// psk 为 pre_shared_key 扩展字节长度，非 0 时省略 session_ticket 并在末尾附加 pre_shared_key
func firefox159ClientHello(psk int) tls.ClientHelloID {
	return tls.ClientHelloID{
		Client:  "Firefox",
		Version: "159",
		SpecFactory: func() (tls.ClientHelloSpec, error) {
			extensions := []tls.TLSExtension{
				&tls.SNIExtension{},
				&tls.ExtendedMasterSecretExtension{},
				&tls.RenegotiationInfoExtension{Renegotiation: tls.RenegotiateOnceAsClient},
				&tls.SupportedCurvesExtension{Curves: []tls.CurveID{
					tls.X25519MLKEM768,
					tls.X25519,
					tls.CurveP256,
					tls.CurveP384,
					tls.CurveP521,
				}},
				&tls.SupportedPointsExtension{SupportedPoints: []byte{tls.PointFormatUncompressed}},
			}
			if psk == 0 {
				extensions = append(extensions, &tls.SessionTicketExtension{})
			}
			extensions = append(extensions,
				&tls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
				&tls.StatusRequestExtension{},
				&tls.DelegatedCredentialsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
					tls.ECDSAWithP256AndSHA256,
					tls.ECDSAWithP384AndSHA384,
					tls.ECDSAWithP521AndSHA512,
					tls.ECDSAWithSHA1,
				}},
				&tls.SCTExtension{},
				&tls.KeyShareExtension{KeyShares: []tls.KeyShare{
					{Group: tls.X25519MLKEM768},
					{Group: tls.X25519},
					{Group: tls.CurveP256},
				}},
				&tls.SupportedVersionsExtension{Versions: []uint16{tls.VersionTLS13, tls.VersionTLS12}},
				&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
					tls.ECDSAWithP256AndSHA256,
					tls.ECDSAWithP384AndSHA384,
					tls.ECDSAWithP521AndSHA512,
					tls.PSSWithSHA256,
					tls.PSSWithSHA384,
					tls.PSSWithSHA512,
					tls.PKCS1WithSHA256,
					tls.PKCS1WithSHA384,
					tls.PKCS1WithSHA512,
					tls.ECDSAWithSHA1,
					tls.PKCS1WithSHA1,
				}},
				&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
				&tls.FakeRecordSizeLimitExtension{Limit: 0x4001},
				&tls.UtlsCompressCertExtension{Algorithms: []tls.CertCompressionAlgo{
					tls.CertCompressionZlib,
					tls.CertCompressionBrotli,
					tls.CertCompressionZstd,
				}},
				&tls.GREASEEncryptedClientHelloExtension{
					CandidateCipherSuites: []tls.HPKESymmetricCipherSuite{
						{KdfId: dicttls.HKDF_SHA256, AeadId: dicttls.AEAD_AES_128_GCM},
						{KdfId: dicttls.HKDF_SHA256, AeadId: dicttls.AEAD_CHACHA20_POLY1305},
					},
					CandidatePayloadLens: []uint16{nssGREASEECHPayload(nssTLSGREASEECHInner, psk)},
				},
			)
			if psk > 0 {
				extensions = append(extensions, &tls.UtlsPreSharedKeyExtension{})
			}
			return tls.ClientHelloSpec{
				CipherSuites: []uint16{
					tls.TLS_AES_128_GCM_SHA256,
					tls.TLS_CHACHA20_POLY1305_SHA256,
					tls.TLS_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
					tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
					tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
					tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_RSA_WITH_AES_128_CBC_SHA,
					tls.TLS_RSA_WITH_AES_256_CBC_SHA,
				},
				CompressionMethods: []byte{tls.CompressionNone},
				Extensions:         extensions,
			}, nil
		},
	}
}
