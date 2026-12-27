package aistudio

import (
	"context"
	fhttp "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/http2"
	"io"
	"math"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var writeBuffers = sync.Pool{New: func() any { return new([]byte) }}

// wireConn 是池中一条连接的底层连接，写入放进队列后立即返回，由后台 goroutine 依次发出
// HTTP/2 连接在持锁时写入，网络写不出去时锁因此不会被占住
type wireConn struct {
	net.Conn
	// heard 是最近一次收到数据的时刻，为 uptime，received 是所在连接池的
	heard    atomic.Int64
	received *receivedTimes
	// mu 保护以下字段，持有期间不读写网络
	mu sync.Mutex
	// queue 是还没有开始写入的数据，取自 writeBuffers，size 是它与正在写入的一段的总字节数
	queue []*[]byte
	size  int
	// writing 表示后台 goroutine 正在运行，since 是当前这一段开始写入的时刻，为 uptime
	writing bool
	since   int64
	// moved 在当前这一段写完或连接失败时关闭，没有等待方时为 nil
	moved chan struct{}
	// uploads 是正在发送的请求正文，按 order 排列，相同时先开始的在前
	uploads []*uploadBody
	// closing 表示队列发完后关闭连接，err 是连接失败的原因
	closing bool
	err     error
}

// receivedTimes 是收到数据的时刻，为 uptime：last 是最近一次，since 是间隔超过 replyCheckTimeout 之后的第一次
type receivedTimes struct {
	last, since atomic.Int64
}

func (times *receivedTimes) mark(now int64) {
	if now-times.last.Swap(now) > int64(replyCheckTimeout) {
		times.since.Store(now)
	}
}

// uptime 返回进程启动后的时长
func uptime() int64 {
	return int64(time.Since(startedAt))
}

func (conn *wireConn) Read(buffer []byte) (int, error) {
	read, err := conn.Conn.Read(buffer)
	if read > 0 {
		now := uptime()
		conn.heard.Store(now)
		conn.received.mark(now)
	}
	if err != nil {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		if conn.err != nil {
			err = conn.err
		}
	}
	return read, err
}

func (conn *wireConn) Write(data []byte) (int, error) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	switch {
	case conn.err != nil:
		return 0, conn.err
	case conn.closing:
		return 0, net.ErrClosed
	}
	buffer := writeBuffers.Get().(*[]byte)
	*buffer = append((*buffer)[:0], data...)
	conn.queue = append(conn.queue, buffer)
	conn.size += len(data)
	conn.flushLocked()
	return len(data), nil
}

// flushLocked 启动发出队列的 goroutine；调用方持有 mu
func (conn *wireConn) flushLocked() {
	if !conn.writing {
		conn.writing, conn.since = true, uptime()
		go conn.flush()
	}
}

// flush 依次写入队列中的数据，写完后在需要时关闭连接
func (conn *wireConn) flush() {
	conn.mu.Lock()
	for len(conn.queue) > 0 && conn.err == nil {
		part := conn.queue[0]
		conn.queue[0] = nil
		conn.queue = conn.queue[1:]
		conn.since = uptime()
		conn.mu.Unlock()
		_, err := conn.Conn.Write(*part)
		conn.mu.Lock()
		conn.size -= len(*part)
		writeBuffers.Put(part)
		if conn.err == nil {
			conn.err = err
		}
		conn.moveLocked()
	}
	conn.queue, conn.writing = nil, false
	done := conn.closing || conn.err != nil
	conn.mu.Unlock()
	if done {
		_ = conn.Conn.Close()
	}
}

// moveLocked 唤醒等待当前这一段写完的一方；调用方持有 mu
func (conn *wireConn) moveLocked() {
	if conn.moved != nil {
		close(conn.moved)
		conn.moved = nil
	}
}

// movedLocked 返回当前这一段写完或连接失败时关闭的通道；调用方持有 mu
func (conn *wireConn) movedLocked() <-chan struct{} {
	if conn.moved == nil {
		conn.moved = make(chan struct{})
	}
	return conn.moved
}

// Close 发完队列后关闭连接，写入堵住时 writeBlockLimit 后直接关闭；不等待关闭完成
func (conn *wireConn) Close() error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.closing || conn.err != nil {
		return nil
	}
	conn.closing = true
	if conn.writing {
		time.AfterFunc(writeBlockLimit, func() { conn.fail(net.ErrClosed) })
	}
	conn.flushLocked()
	return nil
}

// fail 立即关闭连接，进行中与之后的读写以 cause 失败
func (conn *wireConn) fail(cause error) {
	conn.mu.Lock()
	if conn.err == nil {
		conn.err = cause
	}
	conn.moveLocked()
	conn.mu.Unlock()
	_ = conn.Conn.Close()
}

// free 返回连接是否能及时写入，正在写入时等当前这一段写完，它超过 writeBlockLimit 时返回 false
func (conn *wireConn) free() bool {
	conn.mu.Lock()
	if !conn.writing {
		conn.mu.Unlock()
		return true
	}
	left, moved := writeBlockLimit-time.Duration(uptime()-conn.since), conn.movedLocked()
	conn.mu.Unlock()
	if left <= 0 {
		return false
	}
	select {
	case <-moved:
		return true
	case <-time.After(left):
		return false
	}
}

// drain 等到轮到 body 写入队列，连接失败或请求结束时返回错误
// 排在最前的正文在队列少于 uploadQueueLimit 时写入；它在等对方的流量窗口、超过 uploadTurn 没有写入时，其余的用空出的上行
func (conn *wireConn) drain(body *uploadBody) error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if !slices.Contains(conn.uploads, body) {
		after := slices.IndexFunc(conn.uploads, func(other *uploadBody) bool { return other.order > body.order })
		if after < 0 {
			after = len(conn.uploads)
		}
		conn.uploads = slices.Insert(conn.uploads, after, body)
	}
	body.waiting = true
	defer func() { body.waiting = false }()
	for conn.err == nil {
		wait := conn.turnLocked(body)
		if wait <= 0 {
			break
		}
		moved := conn.movedLocked()
		conn.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-moved:
		case <-timer.C:
		case <-body.ctx.Done():
		}
		timer.Stop()
		conn.mu.Lock()
		if err := body.ctx.Err(); err != nil {
			return err
		}
	}
	body.started, body.wrote = true, uptime()
	if len(conn.uploads) > 1 {
		// 让其余正文从现在起计时
		conn.moveLocked()
	}
	return conn.err
}

// turnLocked 返回最多再等多久轮到 body 写入，零或负数表示现在就轮到；调用方持有 mu
func (conn *wireConn) turnLocked(body *uploadBody) time.Duration {
	if conn.size >= uploadQueueLimit {
		return math.MaxInt64
	}
	var wait time.Duration
	for _, ahead := range conn.uploads {
		if ahead == body {
			if body.order == 2 && !body.started {
				wait = max(wait, uploadTurn-time.Duration(uptime()-body.wrote))
			}
			break
		}
		if ahead.waiting {
			return math.MaxInt64
		}
		wait = max(wait, uploadTurn-time.Duration(uptime()-ahead.wrote))
	}
	return wait
}

// uploaded 移出已经发完或不再发送的 body，并让后面的正文继续
func (conn *wireConn) uploaded(body *uploadBody) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if index := slices.Index(conn.uploads, body); index >= 0 {
		conn.uploads = slices.Delete(conn.uploads, index, index+1)
		conn.moveLocked()
	}
}

// uploadBody 是请求正文，每次读取前等轮到它写入所用连接的队列
type uploadBody struct {
	io.ReadCloser
	ctx  context.Context
	wire *atomic.Pointer[wireConn]
	// order 是同一连接上的先后：0 为不超过 uploadQueueLimit 的正文，1 为其余请求的，2 为页面后台请求的
	order int
	// waiting 表示正在等轮到它写入，started 表示已经轮到过，wrote 是最近一次轮到或创建的时刻，为 uptime；由 wireConn.mu 保护
	waiting, started bool
	wrote            int64
}

// newUploadBody 返回 size 字节的请求正文，size 为负时表示未知
func newUploadBody(ctx context.Context, body io.ReadCloser, size int64, wire *atomic.Pointer[wireConn]) *uploadBody {
	order := 1
	if size >= 0 && size <= uploadQueueLimit {
		order = 0
	} else if ctx.Value(backgroundKey{}) != nil {
		order = 2
	}
	return &uploadBody{ReadCloser: body, ctx: ctx, wire: wire, order: order, wrote: uptime()}
}

func (body *uploadBody) Read(buffer []byte) (int, error) {
	wire := body.wire.Load()
	if wire != nil {
		if err := wire.drain(body); err != nil {
			return 0, err
		}
	}
	read, err := body.ReadCloser.Read(buffer)
	if err != nil && wire != nil {
		wire.uploaded(body)
	}
	return read, err
}

func (body *uploadBody) Close() error {
	if wire := body.wire.Load(); wire != nil {
		wire.uploaded(body)
	}
	return body.ReadCloser.Close()
}

// connUsage 是一条连接的使用情况，uses、busy、retired、uploads 与 uploaded 由 firefoxConnPool.mu 保护
type connUsage struct {
	wire *wireConn
	// ticker 定时调用 tick，pinged 表示 tick 已发送 PING 而还没有收到数据
	ticker *time.Timer
	pinged bool
	// uses 是正在使用连接的请求数，busy 是闲置并收到过数据之后第一个请求开始使用它的时刻，为 uptime，retired 表示不再接新请求
	uses    int
	busy    int64
	retired bool
	// plain 是其中不能重发的请求数，由 firefoxConnPool.mu 保护；unverified 表示断网恢复后还没有收到应答
	plain      int
	unverified atomic.Bool
	// uploads 是带正文而还没有收到响应头的请求数，uploaded 是按 slowestUpload 估计的正文全部传完的时刻，为 uptime
	uploads  int
	uploaded int64
	// received 是最近一次收到响应头或正文的时刻，为 startedAt 之后的时长
	received atomic.Int64
}

func (usage *connUsage) touch() {
	usage.received.Store(uptime())
}

// idle 返回距最近一次收到响应头或正文的时长
func (usage *connUsage) idle() time.Duration {
	return time.Duration(uptime() - usage.received.Load())
}

// uploadLeft 返回估计连接上的正文还要多久传完，没有正文在传时为零或负数
func (pool *firefoxConnPool) uploadLeft(usage *connUsage) time.Duration {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if usage.uploads == 0 {
		return 0
	}
	return time.Duration(usage.uploaded - uptime())
}

// connUseKey 在上下文中携带 *connUse
type connUseKey struct{}

// connUse 是一个请求正在使用的连接，除 wire 外只在发出请求与读取响应的 goroutine 中访问
type connUse struct {
	pool  *firefoxConnPool
	conn  *http2.ClientConn
	usage *connUsage
	// body 是请求正文的字节数，uploading 表示已计入 usage.uploads，plain 表示请求不能重发
	body      int64
	uploading bool
	plain     bool
	// wire 是请求正文写往的连接
	wire atomic.Pointer[wireConn]
}

// hold 归还原来的连接并改用 conn
func (use *connUse) hold(conn *http2.ClientConn) {
	use.release()
	use.pool.mu.Lock()
	defer use.pool.mu.Unlock()
	if usage := use.pool.usage[conn]; usage != nil {
		if usage.uses == 0 && usage.wire.heard.Load() >= usage.busy {
			usage.busy = uptime()
		}
		usage.uses++
		if use.plain {
			usage.plain++
		}
		use.conn, use.usage = conn, usage
		use.wire.Store(usage.wire)
		if use.body > 0 {
			from := uptime()
			if usage.uploads > 0 {
				from = max(from, usage.uploaded)
			}
			use.uploading = true
			usage.uploads++
			usage.uploaded = from + use.body*int64(time.Second)/slowestUpload
		}
	}
}

// deliveredLocked 记下请求的正文已经传完；调用方持有 pool.mu
func (use *connUse) deliveredLocked() {
	if !use.uploading {
		return
	}
	use.uploading = false
	use.usage.uploads--
}

// release 归还所用连接，它不再接新请求且没有其他请求时关闭
func (use *connUse) release() {
	if use.usage == nil {
		return
	}
	use.pool.mu.Lock()
	defer use.pool.mu.Unlock()
	use.deliveredLocked()
	if use.plain {
		use.usage.plain--
	}
	if use.usage.uses--; use.usage.uses == 0 && use.usage.retired {
		conn := use.conn
		go func() { _ = conn.Shutdown(context.Background()) }()
	}
	use.usage = nil
}

// usedBody 是占用连接的响应体，读完、出错或关闭时归还连接
type usedBody struct {
	io.ReadCloser
	use *connUse
	mu  sync.Mutex
}

func (body *usedBody) Read(buffer []byte) (int, error) {
	read, err := body.ReadCloser.Read(buffer)
	body.mu.Lock()
	defer body.mu.Unlock()
	if read > 0 && body.use.usage != nil {
		body.use.usage.touch()
	}
	if err != nil {
		body.use.release()
	}
	return read, err
}

func (body *usedBody) Close() error {
	err := body.ReadCloser.Close()
	body.mu.Lock()
	defer body.mu.Unlock()
	body.use.release()
	return err
}

// send 发送请求并在响应结束前占用所用的连接
func (transport *browserRoundTripper) send(request *fhttp.Request) (*fhttp.Response, error) {
	_, resend := request.Context().Value(resendKey{}).(int)
	use := &connUse{pool: transport.pool, body: request.ContentLength, plain: !resend}
	request = request.WithContext(context.WithValue(request.Context(), connUseKey{}, use))
	if request.Body != nil && request.Body != fhttp.NoBody {
		wrap := func(body io.ReadCloser) io.ReadCloser {
			return newUploadBody(request.Context(), body, request.ContentLength, &use.wire)
		}
		request.Body = wrap(request.Body)
		if again := request.GetBody; again != nil {
			request.GetBody = func() (io.ReadCloser, error) {
				body, err := again()
				if err != nil {
					return nil, err
				}
				return wrap(body), nil
			}
		}
	}
	response, err := transport.transport.RoundTrip(request)
	if err != nil {
		use.release()
		return nil, err
	}
	if use.usage != nil {
		use.usage.touch()
		transport.pool.mu.Lock()
		use.deliveredLocked()
		transport.pool.mu.Unlock()
	}
	response.Body = &usedBody{ReadCloser: response.Body, use: use}
	return response, nil
}

// shutdown 让池中全部连接在已有请求结束后关闭，之后的请求重新拨号
func (pool *firefoxConnPool) shutdown() {
	pool.mu.Lock()
	conns := pool.conns
	pool.conns = map[string][]*http2.ClientConn{}
	pool.experienced = map[*http2.ClientConn]bool{}
	pool.notifyLocked()
	pool.mu.Unlock()
	for _, list := range conns {
		for _, conn := range list {
			go func() { _ = conn.Shutdown(context.Background()) }()
		}
	}
}

// firefoxSessionsPerPeer 对应 network.ssl_tokens_cache_records_per_entry，每 peer 最多保存票据张数
