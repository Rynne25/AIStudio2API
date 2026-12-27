package aistudio

import (
	"context"
	"fmt"
	fhttp "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/http2"
	"golang.org/x/sync/singleflight"
	"net"
	"slices"
	"sync"
	"time"
)

type firefoxConnPool struct {
	transport *http2.Transport
	dial      func(ctx context.Context, address string, anonymous bool, timing *connectionTiming) (net.Conn, error)
	mu        sync.Mutex
	conns     map[string][]*http2.ClientConn
	// experienced 记录握手完成后又分派过请求的连接，即 Firefox 的 IsExperienced
	experienced map[*http2.ClientConn]bool
	// dialing 记录各连接池键正在建立的连接数
	dialing map[string]int
	// silent 是各连接的通道，连接不应答 PING 时关闭，连接关闭后移除
	silent map[*http2.ClientConn]chan struct{}
	// checks 合并同一连接上同时进行的 PING 检查
	checks singleflight.Group
	// usage 是各连接的使用情况，连接关闭后移除
	usage map[*http2.ClientConn]*connUsage
	// network 是所用的网络状态，epoch 是现有连接所属的网络变化次数，disconnected 是上次读到的是否断网
	network      *networkMonitor
	epoch        uint64
	disconnected bool
	// received 是全部连接收到数据的时刻
	received receivedTimes
	// added 在池中加入或移出连接、一次拨号结束时关闭并换新，等待的请求据此改用可用的连接或补上拨号
	added chan struct{}
}

// requestClass 标记请求在连接池中的类别：匿名请求（CORS 预检）与携带凭据的请求按类别建连，优先复用本类连接
type requestClass struct {
	anonymous bool
}

type requestClassKey struct{}

func withRequestClass(ctx context.Context, class requestClass) context.Context {
	return context.WithValue(ctx, requestClassKey{}, class)
}

func requestClassOf(ctx context.Context) requestClass {
	class, _ := ctx.Value(requestClassKey{}).(requestClass)
	return class
}

func poolKey(address string, class requestClass) string {
	if class.anonymous {
		address += "|anonymous"
	}
	return address
}

func (pool *firefoxConnPool) GetClientConn(request *fhttp.Request, address string) (*http2.ClientConn, error) {
	conn, err := pool.get(request.Context(), address)
	if use, ok := request.Context().Value(connUseKey{}).(*connUse); ok && err == nil {
		use.hold(conn)
	}
	if bound, ok := request.Context().Value(boundConnKey{}).(chan *http2.ClientConn); ok && err == nil {
		select {
		case bound <- conn:
		default:
		}
	}
	return conn, err
}

// get 返回本类可用连接，无则复用另一类已复用连接，仍无则自行拨号（gapiHosts 在途建连时合并等待）
// 单类连接与拨号总数达到 firefoxMaxPersistentConns 时使用被写入堵住的连接，没有时等待池变化或 ctx 取消
func (pool *firefoxConnPool) get(ctx context.Context, address string) (*http2.ClientConn, error) {
	pool.followNetwork()
	class := requestClassOf(ctx)
	key := poolKey(address, class)
	inverted := poolKey(address, requestClass{anonymous: !class.anonymous})
	host, _, _ := net.SplitHostPort(address)
	reuseInflight := gapiHosts[host]
	replacing := ctx.Value(replacingKey{}) != nil
	for {
		pool.mu.Lock()
		added := pool.added
		var reusable []*http2.ClientConn
		if !replacing {
			reusable = append(slices.Clone(pool.conns[key]), pool.experiencedLocked(inverted)...)
		}
		pool.mu.Unlock()
		conn, blocked := pool.pick(reusable)
		if conn != nil {
			return conn, nil
		}
		pool.mu.Lock()
		own, dialing := len(pool.conns[key]), pool.dialing[key]
		full := own+dialing >= firefoxMaxPersistentConns
		if replacing || !full && !(reuseInflight && own == 0 && dialing > 0) {
			pool.dialing[key]++
			pool.mu.Unlock()
			break
		}
		pool.mu.Unlock()
		if full && blocked != nil {
			return blocked, nil
		}
		select {
		case <-added:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	timing, _ := ctx.Value(connectionTimingKey{}).(*connectionTiming)
	if timing != nil {
		timing.dialed = true
	}
	return pool.connect(ctx, address, class, timing)
}

// connect 拨出一条 class 类别的连接并放入池中，调用方已为它计入 dialing，拨号随 ctx 取消而中止
func (pool *firefoxConnPool) connect(ctx context.Context, address string, class requestClass, timing *connectionTiming) (*http2.ClientConn, error) {
	var conn *http2.ClientConn
	var wire *wireConn
	raw, err := pool.dial(ctx, address, class.anonymous, timing)
	if err == nil {
		if ctx.Err() != nil {
			_ = raw.Close()
			err = ctx.Err()
		} else {
			wire = &wireConn{Conn: raw, received: &pool.received}
			wire.heard.Store(uptime())
			conn, err = pool.transport.NewClientConn(wire)
			if err != nil {
				_ = raw.Close()
			}
		}
	}
	key := poolKey(address, class)
	pool.mu.Lock()
	pool.dialing[key]--
	if err == nil {
		pool.conns[key] = append(pool.conns[key], conn)
		pool.silent[conn] = make(chan struct{})
		usage := &connUsage{wire: wire, busy: wire.heard.Load()}
		usage.touch()
		usage.ticker = time.AfterFunc(firefoxPingThreshold, func() { pool.tick(conn) })
		pool.usage[conn] = usage
	}
	pool.notifyLocked()
	pool.mu.Unlock()
	return conn, err
}

// speculate 与 Firefox 为需要预检的跨域请求预先连接实际请求所属的连接类别一样，本类没有连接或拨号且另一类没有可复用的已复用连接时在后台拨出一条
func (pool *firefoxConnPool) speculate(address string, class requestClass) {
	key := poolKey(address, class)
	pool.mu.Lock()
	reusable := pool.experiencedLocked(poolKey(address, requestClass{anonymous: !class.anonymous}))
	pool.mu.Unlock()
	if conn, _ := pool.pick(reusable); conn != nil {
		return
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if len(pool.conns[key])+pool.dialing[key] > 0 {
		return
	}
	pool.dialing[key]++
	go func() { _, _ = pool.connect(context.Background(), address, class, nil) }()
}

// experiencedLocked 返回 key 的已复用连接；调用方持有 mu
func (pool *firefoxConnPool) experiencedLocked(key string) []*http2.ClientConn {
	var found []*http2.ClientConn
	for _, conn := range pool.conns[key] {
		if pool.experienced[conn] {
			found = append(found, conn)
		}
	}
	return found
}

// pick 返回 conns 中第一条可用连接并记为已复用，跳过断网恢复后没有应答与写入堵住的连接，blocked 是写入堵住的第一条
func (pool *firefoxConnPool) pick(conns []*http2.ClientConn) (picked, blocked *http2.ClientConn) {
	for _, conn := range conns {
		usage := pool.usageOf(conn)
		switch {
		case usage == nil:
		case usage.unverified.Load() && !pool.check(conn):
		case !usage.wire.free():
			if blocked == nil {
				blocked = conn
			}
		case conn.CanTakeNewRequest():
			pool.mu.Lock()
			defer pool.mu.Unlock()
			if pool.usage[conn] != nil {
				pool.experienced[conn] = true
			}
			return conn, blocked
		}
	}
	return nil, blocked
}

// usageOf 返回连接的使用情况，连接已关闭时返回 nil
func (pool *firefoxConnPool) usageOf(conn *http2.ClientConn) *connUsage {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.usage[conn]
}

// silence 返回连接不应答 PING 时关闭的通道，连接已关闭时返回 nil
func (pool *firefoxConnPool) silence(conn *http2.ClientConn) <-chan struct{} {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.silent[conn]
}

// check 向连接发送 PING 并返回 replyCheckTimeout 内是否收到数据，没有时把它移出池并关闭它的 silence 通道，其上的请求继续等
// 超过 firefoxPingTimeout 仍没有收到数据时关闭连接，其上的请求以连接没有回应失败；连接上还有正文没有传完时等到传完再判断
// 网络中断过时，等上游重传的数据送达再判断；断网时不检查，返回 true
func (pool *firefoxConnPool) check(conn *http2.ClientConn) bool {
	_, err, _ := pool.checks.Do(fmt.Sprintf("%p", conn), func() (any, error) {
		usage := pool.usageOf(conn)
		if usage == nil {
			return nil, errConnSilent
		}
		if pool.offline() {
			return nil, nil
		}
		sent := uptime()
		replied := make(chan error, 1)
		go func() { replied <- ping(conn) }()
		var alive int64
		var expire func()
		expire = func() {
			if usage.wire.heard.Load() >= sent || pool.usageOf(conn) == nil || pool.offline() {
				return
			}
			if left := max(pool.uploadLeft(usage), pool.recoveryLeft(usage, sent, &alive)); left > 0 {
				time.AfterFunc(left, expire)
				return
			}
			usage.wire.fail(errConnSilent)
		}
		time.AfterFunc(firefoxPingTimeout, expire)
		select {
		case err := <-replied:
			if err == nil {
				usage.unverified.Store(false)
				return nil, nil
			}
		case <-time.After(replyCheckTimeout):
			if usage.wire.heard.Load() >= sent {
				usage.unverified.Store(false)
				return nil, nil
			}
		}
		if pool.offline() {
			return nil, nil
		}
		pool.mu.Lock()
		defer pool.mu.Unlock()
		if silent := pool.silent[conn]; silent != nil {
			select {
			case <-silent:
			default:
				pool.removeLocked(conn)
				close(silent)
			}
		}
		return nil, errConnSilent
	})
	return err == nil
}

// offline 返回本机是否断网，断网时记下，恢复后由 followNetwork 检查全部连接
func (pool *firefoxConnPool) offline() bool {
	_, offline := pool.network.current()
	if offline {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		pool.disconnected = true
	}
	return offline
}

// recoveryLeft 返回还要等多久才能确定在 sent 发送 PING 后没有应答的连接已经断开，零或负数表示现在就能确定
// 换了网络或其上的请求都能重发时不等；其他连接也没有收到数据时说明网络不通，继续等
// 网络中断过时，重传的间隔随中断时长倍增，恢复后再等与有数据没送达的时长相同的时间；alive 记下恢复的时刻，为 uptime
func (pool *firefoxConnPool) recoveryLeft(usage *connUsage, sent int64, alive *int64) time.Duration {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if usage.retired || usage.plain == 0 {
		return 0
	}
	if pool.received.last.Load() < sent {
		return networkCheckInterval
	}
	if *alive == 0 {
		*alive = pool.received.since.Load()
	}
	return time.Duration(2**alive - max(usage.wire.heard.Load(), usage.busy) - uptime())
}

// ping 发送 PING 并等待应答，最多等 firefoxPingTimeout
func ping(conn *http2.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), firefoxPingTimeout)
	defer cancel()
	return conn.Ping(ctx)
}

// tick 在连接 firefoxPingThreshold 没有收到数据时发送 PING，再过 firefoxPingTimeout 仍没有收到数据时关闭连接，与 Firefox 的 Http2Session::ReadTimeoutTick 相同；断网时等到恢复再判断
// 约束：由连接的 ticker 依次调用
func (pool *firefoxConnPool) tick(conn *http2.ClientConn) {
	usage := pool.usageOf(conn)
	if usage == nil {
		return
	}
	switch quiet := time.Duration(uptime() - usage.wire.heard.Load()); {
	case quiet < firefoxPingThreshold:
		usage.pinged = false
		usage.ticker.Reset(firefoxPingThreshold - quiet)
	case pool.offline():
		usage.pinged = false
		usage.ticker.Reset(networkCheckInterval)
	case usage.pinged:
		usage.wire.fail(errConnSilent)
	default:
		usage.pinged = true
		go func() { _ = ping(conn) }()
		usage.ticker.Reset(firefoxPingTimeout)
	}
}

// checkAll 在后台检查池中的全部连接
func (pool *firefoxConnPool) checkAll() {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, conns := range pool.conns {
		for _, conn := range conns {
			go pool.check(conn)
		}
	}
}

func (pool *firefoxConnPool) MarkDead(dead *http2.ClientConn) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.removeLocked(dead)
	delete(pool.silent, dead)
	if usage := pool.usage[dead]; usage != nil {
		usage.ticker.Stop()
		delete(pool.usage, dead)
	}
}

// removeLocked 把连接移出池并唤醒等待连接的请求；调用方持有 mu
func (pool *firefoxConnPool) removeLocked(dead *http2.ClientConn) {
	for address, conns := range pool.conns {
		pool.conns[address] = slices.DeleteFunc(conns, func(conn *http2.ClientConn) bool { return conn == dead })
	}
	delete(pool.experienced, dead)
	pool.notifyLocked()
}

// notifyLocked 唤醒等待连接的请求；调用方持有 mu
func (pool *firefoxConnPool) notifyLocked() {
	close(pool.added)
	pool.added = make(chan struct{})
}

// followNetwork 在换了网络或电脑睡眠醒来后让全部连接不再接新请求；断网后以原来的网络恢复时检查全部连接，有应答的继续使用
func (pool *firefoxConnPool) followNetwork() {
	epoch, offline := pool.network.current()
	pool.mu.Lock()
	defer pool.mu.Unlock()
	restored := pool.disconnected && !offline
	pool.disconnected = offline
	switch {
	case epoch > pool.epoch:
		pool.epoch = epoch
		pool.retireLocked()
	case restored:
		for conn, usage := range pool.usage {
			if !usage.retired {
				usage.unverified.Store(true)
				go pool.check(conn)
			}
		}
	}
}

// retireLocked 让全部连接不再接新请求：没有请求的立即关闭，有请求的等最后一个做完关闭，空闲满 networkIdleThreshold 的先发送 PING
// 发出的帧与 Firefox 的 nsHttpConnection::CheckForTraffic 与 DontReuse 相同
func (pool *firefoxConnPool) retireLocked() {
	for conn, usage := range pool.usage {
		retired, idle := usage.retired, usage.idle() >= networkIdleThreshold
		usage.retired = true
		switch {
		case usage.uses > 0 && idle:
			go pool.check(conn)
		case usage.uses == 0 && !retired:
			go func() {
				if idle {
					sent, cancel := context.WithCancel(context.Background())
					cancel()
					_ = conn.Ping(sent)
				}
				_ = conn.Shutdown(context.Background())
			}()
		}
	}
	pool.conns = map[string][]*http2.ClientConn{}
	pool.experienced = map[*http2.ClientConn]bool{}
	pool.notifyLocked()
}

// writeBuffers 是 wireConn 写入队列重用的缓冲，元素为 *[]byte
