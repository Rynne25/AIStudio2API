package camoufoxnative

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type installSpec struct {
	version         string
	executableName  string
	root            string
	assetName       string
	address         string
	checksum        string
	checksumURL     string
	requireChecksum bool
	allowUnverified bool
	proxy           string
	isZip           bool
	builtinExact    bool
}

// installCamoufox 下载并校验 camoufoxRelease，解压时将 omni.ja 重压为 DEFLATE，Linux/macOS 同时链接 Windows 字体分包
func installCamoufox(ctx context.Context, executableName string, proxy string) (string, error) {
	target, err := camoufoxTarget()
	if err != nil {
		return "", err
	}
	root, err := camoufoxInstallRoot()
	if err != nil {
		return "", err
	}
	return installCamoufoxSpec(ctx, installSpec{
		version:         camoufoxRelease,
		executableName:  executableName,
		root:            root,
		assetName:       fmt.Sprintf("camoufox-%s-%s.tar.zst", camoufoxRelease, target),
		address:         camoufoxBrowserDownloadURL(target),
		checksum:        camoufoxAssetChecksums[target],
		requireChecksum: true,
		proxy:           proxy,
		builtinExact:    true,
	})
}

// installCamoufoxSpec 执行统一的 Camoufox 下载、校验、解压、字体补齐、可执行文件校验与原子发布流程
func installCamoufoxSpec(ctx context.Context, spec installSpec) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	parentDir := filepath.Dir(spec.root)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", fmt.Errorf("创建 Camoufox 目录: %w", err)
	}
	archivePath := filepath.Join(parentDir, spec.assetName+".part")
	if err := downloadCamoufoxArchiveVersion(ctx, spec.address, archivePath, spec.proxy, spec.version); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", manualDownloadHint(err, spec.address, spec.root, runtime.GOOS)
	}
	expected := spec.checksum
	if expected == "" && spec.checksumURL != "" {
		var err error
		expected, err = fetchReleaseChecksum(ctx, spec.checksumURL, spec.assetName, spec.proxy)
		if err != nil {
			if ctx.Err() == nil {
				os.Remove(archivePath)
			}
			return "", err
		}
	}
	switch {
	case expected != "":
		if err := verifyCamoufoxArchive(ctx, archivePath, expected); err != nil {
			if ctx.Err() == nil {
				os.Remove(archivePath)
			}
			return "", err
		}
	case spec.requireChecksum:
		target, _ := camoufoxTarget()
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", fmt.Errorf("校验 Camoufox 压缩包: 缺少 %s 校验值", target)
	case spec.allowUnverified:
		slog.Warn("该 Camoufox Release 未提供校验文件，已显式允许跳过 SHA-256 校验", "version", spec.version, "asset", spec.assetName)
	default:
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", fmt.Errorf("校验 Camoufox 压缩包: 缺少 %s 校验文件或校验值，拒绝未校验下载", spec.assetName)
	}
	staging, err := os.MkdirTemp(parentDir, ".camoufox-stage-*")
	if err != nil {
		return "", fmt.Errorf("创建 Camoufox 临时目录: %w", err)
	}
	defer os.RemoveAll(staging)
	if spec.isZip {
		err = extractCamoufoxZip(ctx, archivePath, staging)
	} else {
		err = extractCamoufoxArchiveWithOmniDeflate(ctx, archivePath, staging, true)
	}
	if err != nil {
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", err
	}
	stagedExecutable := filepath.Join(staging, spec.executableName)
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if spec.builtinExact {
			fontsRoot, fontErr := ensureWindowsFonts(ctx, parentDir, spec.proxy)
			if fontErr != nil {
				return "", fontErr
			}
			if fontErr := linkWindowsFonts(fontsRoot, staging, runtime.GOOS); fontErr != nil {
				return "", fontErr
			}
		} else if fontErr := ensureExecutableWindowsFonts(ctx, stagedExecutable, spec.proxy, runtime.GOOS); fontErr != nil {
			return "", fontErr
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(stagedExecutable, 0o755); err != nil {
			return "", fmt.Errorf("设置 Camoufox 执行权限: %w", err)
		}
	}
	var build CamoufoxBuildInfo
	if spec.builtinExact {
		if _, err := validateCamoufoxExecutable(stagedExecutable); err != nil {
			return "", fmt.Errorf("校验 Camoufox 临时目录: %w", err)
		}
	} else {
		build, err = inspectBuild(stagedExecutable, runtime.GOOS)
		if err != nil {
			return "", fmt.Errorf("校验 Camoufox 临时目录: %w", err)
		}
		if build.Version != spec.version {
			return "", fmt.Errorf("校验 Camoufox 临时目录: 实际版本 %s 与指定的 %s 不一致", build.Version, spec.version)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.RemoveAll(spec.root); err != nil {
		return "", fmt.Errorf("清理旧 Camoufox 目录: %w", err)
	}
	if err := os.Rename(staging, spec.root); err != nil {
		return "", fmt.Errorf("发布 Camoufox 目录: %w", err)
	}
	os.Remove(archivePath)
	executable := filepath.Join(spec.root, spec.executableName)
	if !spec.builtinExact {
		build.Path = executable
		logBuildNotice(build)
		slog.Info("Camoufox 已就绪", "path", executable, "version", build.Version)
	} else {
		slog.Info("Camoufox 已就绪", "path", executable)
	}
	return executable, nil
}

// downloadCamoufoxArchive 经 proxy 将发行包下载并续传至 archivePath
// 遇连接中断、停滞或 5xx 时以 1s 起指数退避重试，最多 downloadAttempts 次
func downloadCamoufoxArchive(ctx context.Context, address string, archivePath string, proxy string) error {
	return downloadCamoufoxArchiveVersion(ctx, address, archivePath, proxy, camoufoxRelease)
}

func downloadCamoufoxArchiveVersion(ctx context.Context, address string, archivePath string, proxy string, version string) error {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	egress := "直连"
	if proxy != "" {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			return fmt.Errorf("解析 Camoufox 下载代理: %w", err)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
		egress = proxyURL.Redacted()
	}
	slog.Info("正在下载 Camoufox", "asset", strings.TrimSuffix(filepath.Base(archivePath), ".part"), "version", version, "platform", runtime.GOOS+"/"+runtime.GOARCH, "egress", egress)
	client := &http.Client{Transport: transport}
	for attempt := 1; ; attempt++ {
		err := fetchCamoufoxArchive(ctx, client, address, archivePath)
		var status downloadStatusError
		if err == nil || ctx.Err() != nil || errors.As(err, &status) && status < 500 || attempt == downloadAttempts {
			return err
		}
		slog.Warn("Camoufox 下载中断，稍后续传", "attempt", attempt, "error", err)
		select {
		case <-time.After(time.Second << (attempt - 1)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// fetchCamoufoxArchive 以一次请求把发行包从 archivePath 已有内容的末尾续写到结束
func fetchCamoufoxArchive(ctx context.Context, client *http.Client, address string, archivePath string) error {
	var offset int64
	if info, err := os.Stat(archivePath); err == nil {
		offset = info.Size()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(downloadStallTimeout, func() { cancel(errDownloadStalled) })
	defer stall.Stop()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "AIStudio2API")
	if offset > 0 {
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("下载 Camoufox: %w", stallCause(ctx, err))
	}
	defer response.Body.Close()
	flags := os.O_CREATE | os.O_WRONLY
	switch response.StatusCode {
	case http.StatusOK:
		offset = 0
		flags |= os.O_TRUNC
	case http.StatusPartialContent:
		flags |= os.O_APPEND
	case http.StatusRequestedRangeNotSatisfiable:
		return nil
	default:
		return downloadStatusError(response.StatusCode)
	}
	state := &downloadState{resumed: offset, started: time.Now(), stall: stall}
	state.received.Store(offset)
	if response.ContentLength > 0 {
		state.total = offset + response.ContentLength
		slog.Info("Camoufox 下载已开始", "size_mib", state.total/(1024*1024), "resume_mib", offset/(1024*1024))
	}
	archive, err := os.OpenFile(archivePath, flags, 0o644)
	if err != nil {
		return fmt.Errorf("创建 Camoufox 下载文件: %w", err)
	}
	activeDownload.Store(state)
	defer activeDownload.Store(nil)
	_, copyErr := io.Copy(io.MultiWriter(archive, state), contextReader{ctx: ctx, reader: response.Body})
	if closeErr := archive.Close(); copyErr != nil || closeErr != nil {
		return fmt.Errorf("保存 Camoufox: %w", firstError(stallCause(ctx, copyErr), closeErr))
	}
	return nil
}

func stallCause(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errDownloadStalled) {
		return errDownloadStalled
	}
	return err
}

func camoufoxInstallRoot() (string, error) {
	root, err := filepath.Abs(filepath.Join("runtime", "camoufox"))
	if err != nil {
		return "", fmt.Errorf("定位 Camoufox 目录: %w", err)
	}
	return root, nil
}

func camoufoxTarget() (string, error) {
	platform := map[string]string{"windows": "win", "linux": "lin", "darwin": "mac"}[runtime.GOOS]
	architecture := map[string]string{"amd64": "x86_64", "386": "i686", "arm64": "arm64"}[runtime.GOARCH]
	if platform == "" || architecture == "" || runtime.GOOS == "darwin" && runtime.GOARCH == "386" {
		return "", fmt.Errorf("Camoufox 没有 %s/%s 发行包", runtime.GOOS, runtime.GOARCH)
	}
	return platform + "." + architecture, nil
}

func verifyCamoufoxArchive(ctx context.Context, archivePath string, expected string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("校验 Camoufox 压缩包: %w", err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, contextReader{ctx: ctx, reader: file}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("校验 Camoufox 压缩包: %w", err)
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	want := strings.ToLower(strings.TrimSpace(expected))
	if actual != want {
		return fmt.Errorf("校验 Camoufox 压缩包: 期望 %s，实际 %s", want, actual)
	}
	return nil
}

// omniDeflateLevel 是本地重压 omni.ja 的 klauspost/compress/flate 压缩级别，兼顾落盘体积与解压/启动速度
