package camoufoxnative

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const camoufoxRelease = "159.0-beta.44-stealth.2"

// camoufoxDownloadBaseURL 是自建 Camoufox 发行包与字体分包的下载基地址
var camoufoxDownloadBaseURL = "https://github.com/Mag1cFall/camoufox/releases/download"

// camoufoxAssetChecksums 是各平台发行包 .tar.zst 的 SHA-256 校验值
var camoufoxAssetChecksums = map[string]string{
	"win.x86_64": "10340f1b199ff719248d5e288bde9fae95c14dc36039e7696d4d5465b3b7320b",
	"lin.x86_64": "5b24efae1f7cfbbc5140b2bed1d8a797d68bed83b0e336eb1f194a033784b63e",
	"lin.arm64":  "e3f6e445f672ad82615c6113d1ee3bd860fdb09635e93c0363cfcd81b3326899",
	"mac.x86_64": "63ec12ab00c8047ec03ccbf5a58fa13f797457908d1868950b6f47f47eb3c27d",
	"mac.arm64":  "d477acdd03f79498d21a9ddc92395191daf2ab080a547ed28735eb7ee6caf7ed",
}

// camoufoxWinFontsRelease 与 camoufoxWinFontsAsset 是 Linux 与 macOS 跨版本复用的 Windows 指纹字体分包
const (
	camoufoxWinFontsRelease = "fonts-win-v1"
	camoufoxWinFontsAsset   = "camoufox-win-fonts-v1.tar.zst"
)

// camoufoxWinFontsSHA256 是 Windows 指纹字体分包的 SHA-256 校验值
var camoufoxWinFontsSHA256 = "b567a72274a91c42ca3f4ea9385797a83a41b529cc56913d2f01a12edcd2a43f"

const downloadStallTimeout = 30 * time.Second

const downloadAttempts = 5

type downloadStatusError int

func (status downloadStatusError) Error() string {
	return fmt.Sprintf("下载 Camoufox: HTTP %d", int(status))
}

var errDownloadStalled = fmt.Errorf("连续 %d 秒没有收到数据", int(downloadStallTimeout/time.Second))

// Download 是正在进行的 Camoufox 下载的已收与总字节，总字节未知时为 0
type Download struct {
	Received int64 `json:"received"`
	Total    int64 `json:"total"`
}

// downloadState 是正在进行的下载：已收与总字节、本次开始时已有的字节与开始时刻；写入时累计已收字节并推迟停滞判定
type downloadState struct {
	received atomic.Int64
	total    int64
	resumed  int64
	started  time.Time
	stall    *time.Timer
}

func (state *downloadState) Write(data []byte) (int, error) {
	state.received.Add(int64(len(data)))
	state.stall.Reset(downloadStallTimeout)
	return len(data), nil
}

// remaining 按本次下载的平均速度估计剩余时间，无法估计时返回 0
func (state *downloadState) remaining() time.Duration {
	received := state.received.Load()
	elapsed := time.Since(state.started)
	if state.total <= 0 || received <= state.resumed || elapsed <= 0 {
		return 0
	}
	return time.Duration(float64(state.total-received) / float64(received-state.resumed) * float64(elapsed))
}

var activeDownload atomic.Pointer[downloadState]

// DownloadProgress 返回正在进行的 Camoufox 下载，没有下载时 ok 为 false
func DownloadProgress() (Download, bool) {
	state := activeDownload.Load()
	if state == nil {
		return Download{}, false
	}
	return Download{Received: state.received.Load(), Total: state.total}, true
}

// Preparation 是 Camoufox 的准备状态：是否就绪、是否正在下载或解压、正在进行的下载、最近一次准备失败的原因、版本与差异提醒
type Preparation struct {
	Ready               bool      `json:"ready"`
	Preparing           bool      `json:"preparing"`
	Download            *Download `json:"download,omitempty"`
	Error               string    `json:"error,omitempty"`
	BuiltinVersion      string    `json:"builtin_version,omitempty"`
	Version             string    `json:"version,omitempty"`
	Warning             string    `json:"warning,omitempty"`
	UnavailableFeatures []string  `json:"unavailable_features,omitempty"`
}

// PreparingError 表示 Camoufox 正在准备，Download 为正在进行的下载，连接与解压期间为 nil；Remaining 为估计的剩余下载时间，无法估计时为 0
type PreparingError struct {
	Download  *Download
	Remaining time.Duration
}

func (err *PreparingError) Error() string {
	if err.Download == nil || err.Download.Total <= 0 {
		return "正在准备 Camoufox"
	}
	return fmt.Sprintf("正在下载 Camoufox %d/%d MB", err.Download.Received/1e6, err.Download.Total/1e6)
}

// preparationRound 是一轮后台准备，gen 为该轮绑定的来源世代，done 关闭后 path 与 err 为结果
type preparationRound struct {
	gen  uint64
	done chan struct{}
	path string
	err  error
}

// preparation 是进程内共用的 Camoufox 准备：已就绪的路径、按来源世代保存的进行中轮次与最近一轮失败的原因
var preparation struct {
	mu      sync.Mutex
	path    string
	rounds  map[uint64]*preparationRound
	failure error
}

// PrepareInBackground 在 Camoufox 未就绪且没有进行中的准备时开始一轮后台准备
func PrepareInBackground(proxy string) {
	startPreparation(proxy)
}

// startPreparation 返回当前来源进行中的准备轮次，没有时开始一轮，已就绪时返回 nil
func startPreparation(proxy string) *preparationRound {
	configuredPath, configuredVersion, gen := currentSource()
	preparation.mu.Lock()
	defer preparation.mu.Unlock()
	if preparation.path != "" {
		return nil
	}
	if round := preparation.rounds[gen]; round != nil {
		return round
	}
	if preparation.rounds == nil {
		preparation.rounds = make(map[uint64]*preparationRound)
	}
	round := &preparationRound{gen: gen, done: make(chan struct{})}
	preparation.rounds[gen] = round
	preparation.failure = nil
	go func() {
		round.path, round.err = findExecutableForSource(context.Background(), proxy, runtime.GOOS, configuredPath, configuredVersion)
		if round.err != nil {
			slog.Error("Camoufox 准备失败", "error", round.err)
		}
		preparation.mu.Lock()
		if preparation.rounds[gen] == round {
			delete(preparation.rounds, gen)
		}
		if gen == currentSourceGen() {
			if round.err == nil {
				preparation.path = round.path
				preparation.failure = nil
			} else {
				preparation.failure = round.err
			}
		}
		preparation.mu.Unlock()
		close(round.done)
	}()
	return round
}

// Prepare 返回 Camoufox 路径，未就绪时开始或加入当前来源的后台准备并等到完成；ctx 结束只停止等待，不中止准备
func Prepare(ctx context.Context, proxy string) (string, error) {
	round := startPreparation(proxy)
	if round == nil {
		preparation.mu.Lock()
		path := preparation.path
		preparation.mu.Unlock()
		return path, nil
	}
	select {
	case <-round.done:
		return round.path, round.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ReadyPath 返回已就绪的 Camoufox 路径，正在准备时返回 *PreparingError，最近一轮准备失败时返回失败原因
func ReadyPath() (string, error) {
	gen := currentSourceGen()
	preparation.mu.Lock()
	defer preparation.mu.Unlock()
	if preparation.path != "" {
		return preparation.path, nil
	}
	if preparation.rounds[gen] == nil && preparation.failure != nil {
		return "", preparation.failure
	}
	err := &PreparingError{}
	if state := activeDownload.Load(); state != nil {
		err.Download = &Download{Received: state.received.Load(), Total: state.total}
		err.Remaining = state.remaining()
	}
	return "", err
}

// PreparationState 返回 Camoufox 的准备状态
func PreparationState() Preparation {
	gen := currentSourceGen()
	preparation.mu.Lock()
	state := Preparation{
		Ready:          preparation.path != "",
		Preparing:      preparation.rounds[gen] != nil,
		BuiltinVersion: camoufoxRelease,
	}
	if preparation.failure != nil && !state.Ready {
		state.Error = preparation.failure.Error()
	}
	preparation.mu.Unlock()
	if !state.Ready && !state.Preparing {
		state.Ready = Installed()
	}
	if build, ok := ResolveBuildNotice(); ok {
		state.Version = build.Version
		state.Warning = build.Warning
		state.UnavailableFeatures = build.UnavailableFeatures
	}
	if download, ok := DownloadProgress(); ok {
		state.Download = &download
	}
	return state
}

// installSpec 描述一次 Camoufox 发行包的下载、校验、解压与发布参数
