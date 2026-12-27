package camoufoxnative

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// inspectBuild 读取可执行文件旁的版本与自建改动能力信息
func inspectBuild(executable string, hostOS string) (CamoufoxBuildInfo, error) {
	absolute, err := requireRegularExecutable(executable)
	if err != nil {
		return CamoufoxBuildInfo{}, fmt.Errorf("不是有效的 Camoufox（%w）", err)
	}
	version, buildID, err := camoufoxVersionAndBuildID(absolute)
	if err != nil {
		return CamoufoxBuildInfo{}, fmt.Errorf("不是有效的 Camoufox（%w）", err)
	}
	bare, _ := NormalizeReleaseVersion(version)
	major, _ := ParseFirefoxMajor(bare)
	caps := detectCapabilities(absolute, bare, hostOS)
	build := CamoufoxBuildInfo{
		Path:                absolute,
		Version:             bare,
		BuildID:             buildID,
		FirefoxMajor:        major,
		Builtin:             bare == camoufoxRelease,
		SameMajor:           major == camoufoxFirefoxMajor,
		Warning:             camoufoxVersionWarning(bare),
		Capabilities:        caps,
		UnavailableFeatures: unavailableFeaturesFor(caps),
	}
	return build, nil
}

func unavailableFeaturesFor(caps CamoufoxCapabilities) []string {
	var missing []string
	if !caps.SharedBrowser {
		missing = append(missing, fmt.Sprintf("共用浏览器方式（需 %s 及以上）", camoufoxMinSharedBrowserLabel))
	}
	if !caps.SkipPaint {
		missing = append(missing, fmt.Sprintf("无头空闲降帧与跳过绘制（需 %s 及以上）", camoufoxMinSkipPaintLabel))
	}
	if !caps.BiDiStealth {
		missing = append(missing, fmt.Sprintf("BiDi 调试器隐身（需 %s 及以上）", camoufoxMinBiDiStealthLabel))
	}
	if !caps.LocaleTimezoneFixes {
		missing = append(missing, fmt.Sprintf("document.lastModified 时区与语言修复（需 %s 及以上）", camoufoxMinLocaleFixesLabel))
	}
	return missing
}

var capabilityScanCache struct {
	mu    sync.Mutex
	items map[string]cachedScanResult
}

type cachedScanResult struct {
	size    int64
	modTime int64
	found   []bool
}

// scanReaderNeedles 从 reader 流式查找全部目标字节串，仅在完整读到末尾或全部命中时返回 ok=true
func scanReaderNeedles(reader io.Reader, needles [][]byte) ([]bool, bool) {
	found := make([]bool, len(needles))
	remaining := len(needles)
	buf := make([]byte, camoufoxNoticeScanBufferBytes+camoufoxNoticeScanOverlapBytes)
	overlap := 0
	for remaining > 0 {
		n, readErr := reader.Read(buf[overlap:])
		if n > 0 {
			window := buf[:overlap+n]
			for i, needle := range needles {
				if !found[i] && bytes.Contains(window, needle) {
					found[i] = true
					remaining--
				}
			}
			if remaining > 0 {
				keep := min(camoufoxNoticeScanOverlapBytes, len(window))
				copy(buf[:keep], window[len(window)-keep:])
				overlap = keep
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return found, true
			}
			return nil, false
		}
	}
	return found, true
}

func scanFileNeedles(path string, needles [][]byte) ([]bool, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil, false
	}
	key := path + "\x00" + strconv.Itoa(len(needles))
	mod := info.ModTime().UnixNano()
	capabilityScanCache.mu.Lock()
	if cached, ok := capabilityScanCache.items[key]; ok && cached.size == info.Size() && cached.modTime == mod {
		out := slices.Clone(cached.found)
		capabilityScanCache.mu.Unlock()
		return out, true
	}
	capabilityScanCache.mu.Unlock()

	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()

	found, ok := scanReaderNeedles(file, needles)
	if !ok {
		return nil, false
	}

	capabilityScanCache.mu.Lock()
	if capabilityScanCache.items == nil {
		capabilityScanCache.items = make(map[string]cachedScanResult)
	}
	capabilityScanCache.items[key] = cachedScanResult{size: info.Size(), modTime: mod, found: slices.Clone(found)}
	capabilityScanCache.mu.Unlock()
	return found, true
}

func xulLibraryPath(executable string, hostOS string) string {
	dir := filepath.Dir(executable)
	switch hostOS {
	case "windows":
		return filepath.Join(dir, "xul.dll")
	case "linux":
		return filepath.Join(dir, "libxul.so")
	case "darwin":
		return filepath.Join(dir, "XUL")
	default:
		return filepath.Join(dir, "xul.dll")
	}
}

func omniJarPath(executable string, hostOS string) string {
	dir := filepath.Dir(executable)
	if hostOS == "darwin" {
		return filepath.Join(filepath.Dir(dir), "Resources", "omni.ja")
	}
	return filepath.Join(dir, "omni.ja")
}

var omniStealthCache struct {
	mu    sync.Mutex
	items map[string]cachedOmniResult
}

type cachedOmniResult struct {
	size    int64
	modTime int64
	stealth bool
}

func hasBiDiStealthInOmni(omniPath string) (bool, bool) {
	info, err := os.Stat(omniPath)
	if err != nil || info.IsDir() {
		return false, false
	}
	mod := info.ModTime().UnixNano()
	omniStealthCache.mu.Lock()
	if cached, ok := omniStealthCache.items[omniPath]; ok && cached.size == info.Size() && cached.modTime == mod {
		omniStealthCache.mu.Unlock()
		return cached.stealth, true
	}
	omniStealthCache.mu.Unlock()

	zr, err := zip.OpenReader(omniPath)
	if err != nil {
		return false, false
	}
	defer zr.Close()
	stealth := false
	for _, entry := range zr.File {
		if entry.Name != "chrome/remote/content/shared/Realm.sys.mjs" {
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			return false, false
		}
		data, err := io.ReadAll(io.LimitReader(rc, 2<<20))
		_ = rc.Close()
		if err != nil {
			return false, false
		}
		stealth = bytes.Contains(data, []byte("invisibleToContent"))
		break
	}
	omniStealthCache.mu.Lock()
	if omniStealthCache.items == nil {
		omniStealthCache.items = make(map[string]cachedOmniResult)
	}
	omniStealthCache.items[omniPath] = cachedOmniResult{size: info.Size(), modTime: mod, stealth: stealth}
	omniStealthCache.mu.Unlock()
	return stealth, true
}

// isAtLeastStealthBuild 按 <major>.0-beta.<beta>-stealth.<stealth> 格式判断构建是否不低于目标版本
func isAtLeastStealthBuild(version string, minMajor int, minBeta int, minStealth int) bool {
	major, ok := ParseFirefoxMajor(version)
	if !ok {
		return false
	}
	if major > minMajor {
		return true
	}
	if major < minMajor {
		return false
	}
	_, rest, hasBeta := strings.Cut(version, "-beta.")
	if !hasBeta {
		return false
	}
	betaStr, stealthPart, hasStealth := strings.Cut(rest, "-stealth.")
	if !hasStealth {
		return false
	}
	beta, err1 := strconv.Atoi(leadingDigits(betaStr))
	stealth, err2 := strconv.Atoi(leadingDigits(stealthPart))
	if err1 != nil || err2 != nil {
		return false
	}
	if beta != minBeta {
		return beta > minBeta
	}
	return stealth >= minStealth
}

func leadingDigits(s string) string {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return s[:end]
}

// detectCapabilities 优先从可执行文件旁的 xul 库与 omni.ja 探测自建改动标记，文件缺失（测试桩）时按版本推断
func detectCapabilities(executable string, version string, hostOS string) CamoufoxCapabilities {
	caps := CamoufoxCapabilities{
		LocaleTimezoneFixes: version == camoufoxRelease || isAtLeastStealthBuild(version, 159, 44, 1),
	}
	needles := [][]byte{
		[]byte("fission.camoufox.share_user_context_process"),
		[]byte("security.hsts.isolate_by_user_context"),
		[]byte("layout.camoufox.skip_paint"),
		[]byte("raf_div_"),
	}
	if found, ok := scanFileNeedles(xulLibraryPath(executable, hostOS), needles); ok {
		caps.SharedBrowser = found[0] && found[1]
		caps.SkipPaint = found[2] && found[3]
	} else {
		hasLatest := version == camoufoxRelease || isAtLeastStealthBuild(version, 159, 44, 2)
		caps.SharedBrowser = hasLatest
		caps.SkipPaint = hasLatest
	}
	if stealth, ok := hasBiDiStealthInOmni(omniJarPath(executable, hostOS)); ok {
		caps.BiDiStealth = stealth
	} else {
		caps.BiDiStealth = version == camoufoxRelease || isAtLeastStealthBuild(version, 159, 43, 1)
	}
	return caps
}

// customSourceConfigured 报告是否填了 CAMOUFOX_PATH 或 CAMOUFOX_VERSION；两项留空时使用的一定是内置版本
func customSourceConfigured() bool {
	path, version, _ := currentSource()
	return path != "" || version != ""
}

// checkSharedBrowserSupported 在进入共用浏览器方式前校验自定义的 Camoufox 是否具备按容器隔离改动
func checkSharedBrowserSupported(executable string) error {
	if !customSourceConfigured() {
		return nil
	}
	build, err := inspectBuild(executable, runtime.GOOS)
	if err != nil {
		return err
	}
	if !build.Capabilities.SharedBrowser {
		return fmt.Errorf("共用浏览器方式需要 %s 及以上的自建 Camoufox（当前为 %s，缺少按容器隔离改动）；请改用独立浏览器方式或切换到支持的版本", camoufoxMinSharedBrowserLabel, build.Version)
	}
	return nil
}

var buildNoticeLogged sync.Map

func logBuildNotice(build CamoufoxBuildInfo) {
	if build.Warning == "" && len(build.UnavailableFeatures) == 0 {
		return
	}
	key := build.Path + "\x00" + build.Version
	if _, loaded := buildNoticeLogged.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	if build.Warning != "" {
		slog.Warn(build.Warning, "version", build.Version, "builtin_version", camoufoxRelease, "path", build.Path)
	}
	if len(build.UnavailableFeatures) > 0 {
		slog.Warn("当前 Camoufox 缺少部分自建改动，对应功能不可用", "version", build.Version, "unavailable_features", strings.Join(build.UnavailableFeatures, "、"))
	}
}

func camoufoxVersionAndBuildID(executable string) (string, string, error) {
	directory := filepath.Dir(executable)
	for _, candidate := range []string{
		filepath.Join(directory, "application.ini"),
		filepath.Join(filepath.Dir(directory), "Resources", "application.ini"),
	} {
		data, err := os.ReadFile(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("读取 Camoufox 版本: %w", err)
		}
		var section, version, buildID string
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = line
				continue
			}
			if section != "" && section != "[App]" {
				continue
			}
			if key, val, ok := strings.Cut(line, "="); ok {
				switch strings.TrimSpace(key) {
				case "Version":
					version = strings.TrimSpace(val)
				case "BuildID":
					buildID = strings.TrimSpace(val)
				}
			}
		}
		if version != "" {
			return version, buildID, nil
		}
	}
	return "", "", fmt.Errorf("Camoufox 缺少 application.ini 版本")
}

// buildNoticeCache 保存最近一次读出的浏览器版本信息，key 为读出时的来源版本号、路径、大小与修改时间
var buildNoticeCache struct {
	mu    sync.Mutex
	key   buildNoticeKey
	build CamoufoxBuildInfo
}

type buildNoticeKey struct {
	gen            uint64
	path           string
	size, modified int64
}

// cachedBuild 返回 path 处浏览器的版本信息，来源与文件都未变时沿用上次读出的结果
func cachedBuild(path string, gen uint64) (CamoufoxBuildInfo, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return CamoufoxBuildInfo{}, false
	}
	key := buildNoticeKey{gen, path, info.Size(), info.ModTime().UnixNano()}
	buildNoticeCache.mu.Lock()
	defer buildNoticeCache.mu.Unlock()
	if buildNoticeCache.key == key {
		return buildNoticeCache.build, true
	}
	build, err := inspectBuild(path, runtime.GOOS)
	if err != nil {
		return CamoufoxBuildInfo{}, false
	}
	buildNoticeCache.key, buildNoticeCache.build = key, build
	return build, true
}

// ResolveBuildNotice 返回当前已就绪或已配置的 Camoufox 版本、不一致提醒与不可用功能列表，两项留空时为内置版本
func ResolveBuildNotice() (CamoufoxBuildInfo, bool) {
	if !customSourceConfigured() {
		return CamoufoxBuildInfo{
			Version: camoufoxRelease, FirefoxMajor: camoufoxFirefoxMajor, Builtin: true, SameMajor: true,
			Capabilities: CamoufoxCapabilities{SharedBrowser: true, SkipPaint: true, BiDiStealth: true, LocaleTimezoneFixes: true},
		}, true
	}
	configuredPath, configuredVersion, gen := currentSource()
	preparation.mu.Lock()
	active := preparation.path
	preparation.mu.Unlock()
	if active != "" {
		if build, ok := cachedBuild(active, gen); ok {
			return build, true
		}
	}
	if configuredPath != "" {
		_, build, err := validateExecutablePathForOS(configuredPath, runtime.GOOS)
		return build, err == nil
	}
	name, err := camoufoxExecutablePath()
	if err != nil {
		return CamoufoxBuildInfo{}, false
	}
	var path string
	var ok bool
	if configuredVersion != "" {
		bare, _ := NormalizeReleaseVersion(configuredVersion)
		path, ok = installedExecutableForVersion(context.Background(), name, bare)
	} else {
		path, ok = installedExecutable(context.Background(), name)
	}
	if !ok {
		return CamoufoxBuildInfo{}, false
	}
	return cachedBuild(path, gen)
}
