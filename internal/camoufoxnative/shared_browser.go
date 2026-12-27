package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
	"github.com/gofrs/flock"
	"github.com/gorilla/websocket"
)

// sharedHostKey 标识可复用同一共享 Camoufox 进程的启动参数组合、无头模式与账户根目录
type sharedHostKey struct {
	executablePath string
	accountsRoot   string
	headless       bool
}

// browserHost 管理可由多个账户 Worker 共用的单个 Camoufox 进程与 BiDi 连接
// key、cacheDir、process、connection、client 与 idleDivisor 启动发布后只读
// 锁归属：
//   - createCtxMu：串行化 account-ucids.json 读写与 ContextualIdentityService 容器分配
//   - mu：保护 cacheLock、refCount、closed、chromeCtxID、initialBlankCtxID 与 defaultProxy*
//   - frameMu：保护 frameBoosts、globalFrameSeq、containerFrameSeqs、frameClosed、unboostTimers、idle、settle、minimizePending
//     以及本宿主各账户的 Worker.workerBoosts
//
// 锁顺序：sharedHosts.mu（仅查建槽）；slot.launchMu → host.mu；host.createCtxMu → host.mu；
// Worker.inputMu → host.frameMu → Worker.mu / host.mu；host.mu 为叶锁
type browserHost struct {
	key        sharedHostKey
	cacheDir   string
	cacheLock  *flock.Flock
	process    *browserProcess
	connection *websocket.Conn
	client     *bidiClient

	createCtxMu sync.Mutex

	mu                 sync.Mutex
	refCount           int
	closed             bool
	chromeCtxID        string
	initialBlankCtxID  string
	defaultProxyPinned bool
	defaultProxyRelay  *proxydial.Relay

	frameMu            sync.Mutex
	frameBoosts        int
	globalFrameSeq     uint64
	containerFrameSeqs map[uint32]uint64
	frameClosed        bool
	unboostTimers      map[*time.Timer]pendingUnboost
	idle               *time.Timer
	settle             *time.Timer
	minimizePending    bool
	idleDivisor        int
}

// pendingUnboost 是共享宿主中尚未到期的一次延迟降帧及其所属 Worker
type pendingUnboost struct {
	worker  *Worker
	unboost func()
}

type sharedHostSlot struct {
	launchMu sync.Mutex
	host     *browserHost
}

var sharedHosts struct {
	mu    sync.Mutex
	slots map[sharedHostKey]*sharedHostSlot
}

func getSharedHostSlot(key sharedHostKey) *sharedHostSlot {
	sharedHosts.mu.Lock()
	defer sharedHosts.mu.Unlock()
	if sharedHosts.slots == nil {
		sharedHosts.slots = make(map[sharedHostKey]*sharedHostSlot)
	}
	slot := sharedHosts.slots[key]
	if slot == nil {
		slot = &sharedHostSlot{}
		sharedHosts.slots[key] = slot
	}
	return slot
}

// canShareBrowser 判断 options 是否允许加入多账户共享 Camoufox 进程（支持无头与有头模式）
func canShareBrowser(options Options) bool {
	return options.SharedBrowser && !options.liveView && options.StorageStatePath != ""
}

func sharedAccountsRoot(storageStatePath string) string {
	if storageStatePath == "" {
		return ""
	}
	return filepath.Clean(filepath.Dir(filepath.Dir(storageStatePath)))
}

func (host *browserHost) alive() bool {
	if host == nil || host.process == nil || host.client == nil {
		return false
	}
	host.mu.Lock()
	closed := host.closed
	host.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-host.process.done:
		return false
	case <-host.client.done:
		return false
	default:
		return true
	}
}

const (
	sharedCacheDirName       = ".camoufox-shared-cache"
	sharedHeadedCacheDirName = ".camoufox-shared-cache-headed"
	sharedAccountUCIDsFile   = "account-ucids.json"
	sharedAccountUCIDsLock   = ".account-ucids.lock"
	firstStableUserContext   = uint32(10)
)

type persistedAccountUCIDs struct {
	Next     uint32            `json:"next"`
	Accounts map[string]uint32 `json:"accounts"`
}

// acquireSharedHostCacheLock 为共享浏览器宿主对应的 HTTP 磁盘缓存目录获取排他锁，无头与有头使用独立目录
func acquireSharedHostCacheLock(ctx context.Context, accountsRoot string, headless bool) (string, *flock.Flock, error) {
	if accountsRoot == "" {
		return "", nil, nil
	}
	dirName := sharedCacheDirName
	if !headless {
		dirName = sharedHeadedCacheDirName
	}
	dir := filepath.Join(accountsRoot, dirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, fmt.Errorf("创建浏览器缓存目录失败: %w", err)
	}
	lock := flock.New(filepath.Join(dir, ".lock"))
	if _, err := lock.TryLockContext(ctx, cacheLockPoll); err != nil {
		return "", nil, fmt.Errorf("上一次的浏览器还在退出，稍后自动重试: %w", err)
	}
	return dir, lock, nil
}

// releaseHostCacheLock 原子取出并释放宿主占用的共享缓存目录锁，可安全重复调用
func (host *browserHost) releaseHostCacheLock() error {
	if host == nil {
		return nil
	}
	host.mu.Lock()
	lock := host.cacheLock
	host.cacheLock = nil
	host.mu.Unlock()
	return releaseAccountCache(lock)
}

// closeDefaultProxyRelay 关闭并清空宿主为 ucid=0 固定出口持有的本地代理中转
func (host *browserHost) closeDefaultProxyRelay() {
	if host == nil {
		return
	}
	host.mu.Lock()
	relay := host.defaultProxyRelay
	host.defaultProxyRelay = nil
	host.mu.Unlock()
	if relay != nil {
		_ = relay.Close()
	}
}

// cleanupDeadHost 立即回收已失效宿主的残余进程树并释放共享缓存锁，避免新启动宿主与旧 Worker 释放路径互相等待
func (host *browserHost) cleanupDeadHost() {
	if host == nil {
		return
	}
	host.mu.Lock()
	host.closed = true
	conn := host.connection
	proc := host.process
	host.mu.Unlock()
	host.closeDefaultProxyRelay()
	host.stopFrameTimers()
	if conn != nil {
		_ = conn.Close()
	}
	if proc != nil {
		_ = proc.Close()
		if proc.terminated() {
			_ = host.releaseHostCacheLock()
		}
		return
	}
	_ = host.releaseHostCacheLock()
}

// allocateStableUserContextID 为账户分配或复用持久化的唯一 userContextId（>= 10）
// 无头与有头共享宿主共用同一份 account-ucids.json，返回容器编号与当前已登记的账户总数，调用方须持有 host.createCtxMu
func (host *browserHost) allocateStableUserContextID(accountCacheDir string) (uint32, int, error) {
	if host.cacheDir == "" || accountCacheDir == "" {
		return 0, 0, errors.New("准备账户浏览器环境失败，请重试")
	}
	ucidsDir := host.cacheDir
	if host.key.accountsRoot != "" {
		ucidsDir = filepath.Join(host.key.accountsRoot, sharedCacheDirName)
		if err := os.MkdirAll(ucidsDir, 0o700); err != nil {
			return 0, 0, err
		}
	}
	ucidsLock := flock.New(filepath.Join(ucidsDir, sharedAccountUCIDsLock))
	if err := ucidsLock.Lock(); err != nil {
		return 0, 0, err
	}
	defer func() { _ = ucidsLock.Unlock() }()
	tablePath := filepath.Join(ucidsDir, sharedAccountUCIDsFile)
	table := persistedAccountUCIDs{Next: firstStableUserContext, Accounts: make(map[string]uint32)}
	if raw, err := os.ReadFile(tablePath); err == nil && len(raw) > 0 {
		if json.Unmarshal(raw, &table) == nil {
			if table.Accounts == nil {
				table.Accounts = make(map[string]uint32)
			}
			if table.Next < firstStableUserContext {
				table.Next = firstStableUserContext
			}
		}
	}
	key := filepath.Clean(accountCacheDir)
	if existing := table.Accounts[key]; existing >= firstStableUserContext {
		return existing, len(table.Accounts), nil
	}
	used := make(map[uint32]struct{}, len(table.Accounts))
	for _, id := range table.Accounts {
		used[id] = struct{}{}
	}
	id := table.Next
	for {
		if _, taken := used[id]; !taken && id >= firstStableUserContext {
			break
		}
		id++
	}
	table.Accounts[key] = id
	table.Next = id + 1
	encoded, err := json.MarshalIndent(table, "", "  ")
	if err != nil {
		return 0, 0, err
	}
	tmp, err := os.CreateTemp(ucidsDir, ".account-ucids-*.tmp")
	if err != nil {
		return 0, 0, err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return 0, 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return 0, 0, err
	}
	if err := os.Rename(tmpPath, tablePath); err != nil {
		_ = os.Remove(tmpPath)
		return 0, 0, err
	}
	return id, len(table.Accounts), nil
}

// acquireSharedBrowser 复用同配置同模式的存活共享浏览器宿主或启动新宿主
// 返回宿主、是否为本次新建宿主与错误；宿主所有账户（含首个账户）均各自进入独立持久化容器与窗口
func acquireSharedBrowser(ctx context.Context, worker *Worker, options Options, fingerprint map[string]any) (*browserHost, bool, error) {
	if err := checkSharedBrowserSupported(options.ExecutablePath); err != nil {
		return nil, false, err
	}
	key := sharedHostKey{
		executablePath: options.ExecutablePath,
		accountsRoot:   sharedAccountsRoot(options.StorageStatePath),
		headless:       options.Headless,
	}
	slot := getSharedHostSlot(key)
	slot.launchMu.Lock()
	var deadHost *browserHost
	if slot.host != nil && slot.host.alive() {
		host := slot.host
		host.mu.Lock()
		if !host.closed && host.refCount > 0 {
			host.refCount++
			host.mu.Unlock()
			slot.launchMu.Unlock()
			return host, false, nil
		}
		host.mu.Unlock()
		deadHost = slot.host
		slot.host = nil
	} else if slot.host != nil {
		deadHost = slot.host
		slot.host = nil
	}
	defer slot.launchMu.Unlock()
	if deadHost != nil {
		deadHost.cleanupDeadHost()
	}

	hostCacheDir, hostCacheLock, err := acquireSharedHostCacheLock(ctx, key.accountsRoot, key.headless)
	if err != nil {
		return nil, false, err
	}
	hostOpts := options
	hostOpts.CacheDirectory = hostCacheDir
	hostOpts.Proxy = ""
	hostOpts.ProxyBypass = ""

	var host *browserHost
	const (
		maxSharedBrowserLaunchAttempts = 3
		sharedBrowserRetryBackoff      = 250 * time.Millisecond
	)
	for attempt := range maxSharedBrowserLaunchAttempts {
		var launchErr error
		host, launchErr = launchBrowserHost(ctx, key, hostOpts, hostCacheDir, hostCacheLock, fingerprint, worker.rhythm, worker.profile)
		if launchErr == nil {
			break
		}
		if !errors.Is(launchErr, errBrowserStartupStalled) || attempt == maxSharedBrowserLaunchAttempts-1 {
			_ = releaseAccountCache(hostCacheLock)
			return nil, false, launchErr
		}
		timer := time.NewTimer(sharedBrowserRetryBackoff * time.Duration(attempt+1))
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = releaseAccountCache(hostCacheLock)
			return nil, false, ctx.Err()
		case <-timer.C:
		}
	}
	host.refCount = 1
	host.idleDivisor = max(interactiveFrameRate, worker.profile.FrameRate)
	host.client.mu.Lock()
	host.client.multiContext = true
	host.client.mu.Unlock()
	slot.host = host
	return host, true, nil
}

func launchBrowserHost(ctx context.Context, key sharedHostKey, options Options, cacheDir string, cacheLock *flock.Flock, fingerprint map[string]any, account rhythm.Rhythm, profile AccountProfile) (*browserHost, error) {
	options.reportStartup(StartupLaunchingBrowser)
	process, endpoint, err := launchBrowser(ctx, options, fingerprint)
	if err != nil {
		return nil, err
	}
	process.startupCacheOnly = true
	options.reportStartup(StartupConnectingBiDi)
	connection, client, err := openBrowserSession(ctx, endpoint, process, account, profile)
	if err != nil {
		_ = process.Close()
		return nil, err
	}
	host := &browserHost{
		key:        key,
		cacheDir:   cacheDir,
		cacheLock:  cacheLock,
		process:    process,
		connection: connection,
		client:     client,
	}
	if runtime.GOOS != "windows" && options.Headless {
		if err := placeWindow(ctx, host.client); err != nil {
			_ = connection.Close()
			_ = process.Close()
			return nil, err
		}
	}
	// 启动时自带的空白标签页由首个账户在同一窗口中替换，不另开窗口
	tree, err := client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0})
	if err != nil {
		_ = connection.Close()
		_ = process.Close()
		return nil, fmt.Errorf("启动 Camoufox: %w", err)
	}
	if contexts, _ := tree["contexts"].([]any); len(contexts) > 0 {
		first, _ := contexts[0].(map[string]any)
		host.initialBlankCtxID, _ = first["context"].(string)
	}
	return host, nil
}

// claimInitialBlankTab 取出并清空宿主启动时自带的默认空白标签页 ID，供首个账户复用初始浏览器窗口
func (host *browserHost) claimInitialBlankTab() string {
	if host == nil {
		return ""
	}
	host.mu.Lock()
	blankID := host.initialBlankCtxID
	host.initialBlankCtxID = ""
	host.mu.Unlock()
	return blankID
}

func (host *browserHost) chromeContext(ctx context.Context) (string, error) {
	host.mu.Lock()
	cached := host.chromeCtxID
	host.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	tree, err := host.client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0, "moz:scope": "chrome"})
	if err != nil {
		return "", err
	}
	contexts, _ := tree["contexts"].([]any)
	for _, item := range contexts {
		window, _ := item.(map[string]any)
		if window["url"] == browserWindowURL {
			id, _ := window["context"].(string)
			if id != "" {
				host.mu.Lock()
				host.chromeCtxID = id
				host.mu.Unlock()
				return id, nil
			}
		}
	}
	return "", errors.New("Camoufox BiDi 没有浏览器主窗口")
}

func (host *browserHost) chromeEvaluate(ctx context.Context, expression string) (map[string]any, error) {
	contextID, err := host.chromeContext(ctx)
	if err != nil {
		return nil, err
	}
	res, err := host.client.evaluate(ctx, contextID, expression)
	if err == nil {
		return res, nil
	}
	var cmdErr *bidiCommandError
	if !errors.As(err, &cmdErr) {
		return nil, err
	}
	host.mu.Lock()
	if host.chromeCtxID == contextID {
		host.chromeCtxID = ""
	}
	host.mu.Unlock()
	nextID, nextErr := host.chromeContext(ctx)
	if nextErr != nil || nextID == contextID {
		return nil, err
	}
	return host.client.evaluate(ctx, nextID, expression)
}

func (host *browserHost) stopFrameTimers() {
	host.frameMu.Lock()
	host.frameClosed = true
	if host.idle != nil {
		host.idle.Stop()
	}
	if host.settle != nil {
		host.settle.Stop()
	}
	for timer := range host.unboostTimers {
		timer.Stop()
		delete(host.unboostTimers, timer)
	}
	host.frameMu.Unlock()
}

func (host *browserHost) minimizeMemory() {
	host.frameMu.Lock()
	if host.frameClosed {
		host.frameMu.Unlock()
		return
	}
	if host.frameBoosts > 0 {
		host.minimizePending = true
		host.frameMu.Unlock()
		return
	}
	host.minimizePending = false
	host.frameMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := host.chromeEvaluate(ctx, "Services.obs.notifyObservers(null, 'memory-pressure', 'heap-minimize')"); err != nil {
		slog.Warn("Camoufox 空闲回收内存失败", "error", err)
	}
}

// nextContainerFrameSeqLocked 分配并返回容器 ucid 在本宿主上的下一个单调帧切换序号，调用方须持有 host.frameMu
func (host *browserHost) nextContainerFrameSeqLocked(ucid uint32) uint64 {
	if host.containerFrameSeqs == nil {
		host.containerFrameSeqs = make(map[uint32]uint64)
	}
	seq := host.containerFrameSeqs[ucid] + 1
	host.containerFrameSeqs[ucid] = seq
	return seq
}

// ensureSharedHostTimersLocked 启动共享宿主的空闲与就绪内存回收定时器，调用方须持有 host.frameMu
func (host *browserHost) ensureSharedHostTimersLocked() {
	if host.frameClosed {
		return
	}
	if host.idle == nil {
		host.idle = time.AfterFunc(idleMinimizeDelay, host.minimizeMemory)
	} else if host.frameBoosts == 0 {
		host.idle.Reset(idleMinimizeDelay)
	}
	if host.settle == nil {
		host.settle = time.AfterFunc(readyMinimizeDelay, host.minimizeMemory)
	} else if host.frameBoosts == 0 {
		host.settle.Reset(readyMinimizeDelay)
	}
}
