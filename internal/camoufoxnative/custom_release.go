package camoufoxnative

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

func camoufoxVersionInstallRoot(version string) (string, error) {
	if version == "" {
		return camoufoxInstallRoot()
	}
	root, err := filepath.Abs(filepath.Join("runtime", camoufoxVersionsDirName, version))
	if err != nil {
		return "", fmt.Errorf("定位 Camoufox 版本目录: %w", err)
	}
	return root, nil
}

func installedExecutableForVersion(ctx context.Context, name string, version string) (string, bool) {
	if version == "" {
		return installedExecutable(ctx, name)
	}
	candidates := []string{filepath.Join("runtime", camoufoxVersionsDirName, version, name)}
	if executable, executableErr := os.Executable(); executableErr == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(executable), "runtime", camoufoxVersionsDirName, version, name))
	}
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return "", false
		}
		build, err := inspectBuild(candidate, runtime.GOOS)
		if err == nil && build.Version == version {
			abs, absErr := filepath.Abs(candidate)
			if absErr == nil {
				return abs, true
			}
			return candidate, true
		}
	}
	return "", false
}

// installedVersionSet 收集本产品 runtime/camoufox 与 runtime/camoufox-versions 下已安装的版本号
func installedVersionSet() map[string]bool {
	found := make(map[string]bool)
	name, err := camoufoxExecutablePath()
	if err != nil {
		return found
	}
	var baseDirs []string
	if abs, err := filepath.Abs("runtime"); err == nil {
		baseDirs = append(baseDirs, abs)
	}
	if executable, err := os.Executable(); err == nil {
		if abs, absErr := filepath.Abs(filepath.Join(filepath.Dir(executable), "runtime")); absErr == nil && !slices.Contains(baseDirs, abs) {
			baseDirs = append(baseDirs, abs)
		}
	}
	recordDir := func(dir string) {
		exe, err := requireRegularExecutable(filepath.Join(dir, name))
		if err != nil {
			return
		}
		if ver, _, err := camoufoxVersionAndBuildID(exe); err == nil && ver != "" {
			if bare, _ := NormalizeReleaseVersion(ver); bare != "" {
				found[bare] = true
			}
		}
	}
	for _, runtimeDir := range baseDirs {
		recordDir(filepath.Join(runtimeDir, "camoufox"))
		versionsDir := filepath.Join(runtimeDir, camoufoxVersionsDirName)
		entries, err := os.ReadDir(versionsDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			recordDir(filepath.Join(versionsDir, entry.Name()))
		}
	}
	return found
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubRelease struct {
	TagName     string               `json:"tag_name"`
	Draft       bool                 `json:"draft"`
	PublishedAt string               `json:"published_at"`
	Assets      []githubReleaseAsset `json:"assets"`
}

func isBrowserRelease(release githubRelease) bool {
	if release.Draft {
		return false
	}
	if _, ok := ParseFirefoxMajor(release.TagName); !ok {
		return false
	}
	for _, asset := range release.Assets {
		lower := strings.ToLower(asset.Name)
		if strings.HasPrefix(lower, "camoufox-") && (strings.HasSuffix(lower, ".tar.zst") || strings.HasSuffix(lower, ".zip")) {
			return true
		}
	}
	return false
}

func findReleaseAsset(release githubRelease, version string, target string) (githubReleaseAsset, bool) {
	want := []string{
		fmt.Sprintf("camoufox-%s-%s.tar.zst", version, target),
		fmt.Sprintf("camoufox-%s-%s.zip", version, target),
	}
	for _, name := range want {
		for _, asset := range release.Assets {
			if asset.Name == name {
				return asset, true
			}
		}
	}
	// 兜底匹配同平台后缀（如部分历史版本文件名前缀略异）
	suffixes := []string{"-" + target + ".tar.zst", "-" + target + ".zip"}
	for _, suffix := range suffixes {
		for _, asset := range release.Assets {
			if strings.HasPrefix(asset.Name, "camoufox-") && strings.HasSuffix(asset.Name, suffix) {
				return asset, true
			}
		}
	}
	return githubReleaseAsset{}, false
}

func findChecksumAsset(release githubRelease, assetName string) (githubReleaseAsset, bool) {
	candidates := []string{
		assetName + ".sha256",
		assetName + ".sha256sum",
		"SHA256SUMS",
		"SHA256SUMS.txt",
		"sha256sums.txt",
		"checksums.txt",
	}
	for _, want := range candidates {
		for _, asset := range release.Assets {
			if asset.Name == want {
				return asset, true
			}
		}
	}
	return githubReleaseAsset{}, false
}

func newDownloadHTTPClient(proxy string, timeout time.Duration) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxy != "" {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			return nil, fmt.Errorf("解析 Camoufox 下载代理: %w", err)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{Transport: transport, Timeout: timeout}, nil
}

func fetchGitHubReleases(ctx context.Context, proxy string) ([]githubRelease, error) {
	client, err := newDownloadHTTPClient(proxy, 20*time.Second)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, camoufoxReleasesAPIURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "AIStudio2API")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取 Camoufox 版本列表失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取 Camoufox 版本列表失败: HTTP %d", resp.StatusCode)
	}
	var releases []githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&releases); err != nil {
		return nil, fmt.Errorf("解析 Camoufox 版本列表失败: %w", err)
	}
	return releases, nil
}

func fetchReleaseChecksum(ctx context.Context, checksumURL string, assetName string, proxy string) (string, error) {
	client, err := newDownloadHTTPClient(proxy, 20*time.Second)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "AIStudio2API")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载 Camoufox 校验文件: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 Camoufox 校验文件: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("读取 Camoufox 校验文件: %w", err)
	}
	return parseSHA256ForAsset(string(data), assetName)
}

func parseSHA256ForAsset(text string, assetName string) (string, error) {
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 1 && len(fields[0]) == 64 {
			return strings.ToLower(fields[0]), nil
		}
		if len(fields) >= 2 && len(fields[0]) == 64 {
			name := strings.TrimPrefix(fields[len(fields)-1], "*")
			if filepath.Base(name) == assetName || name == assetName {
				return strings.ToLower(fields[0]), nil
			}
		}
	}
	return "", fmt.Errorf("校验文件中未找到 %s 的 SHA-256", assetName)
}

// ListAvailableVersions 经 proxy 访问 Mag1cFall/camoufox Releases，返回全部非草稿浏览器版本（含不同主版本并标记 same_major）
func ListAvailableVersions(ctx context.Context, proxy string) (ReleaseCatalog, error) {
	releases, err := fetchGitHubReleases(ctx, proxy)
	if err != nil {
		return ReleaseCatalog{}, err
	}
	target, targetErr := camoufoxTarget()
	installed := installedVersionSet()
	catalog := ReleaseCatalog{
		BuiltinVersion: camoufoxRelease,
		FirefoxMajor:   camoufoxFirefoxMajor,
		Versions:       make([]ReleaseVersion, 0, len(releases)),
	}
	for _, release := range releases {
		if !isBrowserRelease(release) {
			continue
		}
		bare, _ := NormalizeReleaseVersion(release.TagName)
		major, _ := ParseFirefoxMajor(bare)
		item := ReleaseVersion{
			Tag:          release.TagName,
			Version:      bare,
			Builtin:      bare == camoufoxRelease,
			SameMajor:    major == camoufoxFirefoxMajor,
			FirefoxMajor: major,
			PublishedAt:  release.PublishedAt,
			Installed:    installed[bare],
		}
		if targetErr == nil {
			if asset, ok := findReleaseAsset(release, bare, target); ok {
				item.HasAsset = true
				item.Asset = asset.Name
				item.Size = asset.Size
			}
		}
		catalog.Versions = append(catalog.Versions, item)
	}
	return catalog, nil
}

// installCamoufoxVersion 下载并安装指定版本的 Camoufox 到 runtime/camoufox-versions/<version>/
func installCamoufoxVersion(ctx context.Context, executableName string, proxy string, rawVersion string) (string, error) {
	version, err := ValidateReleaseVersion(rawVersion)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	target, err := camoufoxTarget()
	if err != nil {
		return "", err
	}
	releases, err := fetchGitHubReleases(ctx, proxy)
	if err != nil {
		return "", err
	}
	var availableTags []string
	var matched *githubRelease
	for i := range releases {
		release := &releases[i]
		if !isBrowserRelease(*release) {
			continue
		}
		availableTags = append(availableTags, release.TagName)
		bare, _ := NormalizeReleaseVersion(release.TagName)
		if bare == version {
			matched = release
		}
	}
	if matched == nil {
		if len(availableTags) > 0 {
			return "", fmt.Errorf("未找到 Camoufox 版本标签 %s；可用标签：%s", "v"+version, strings.Join(availableTags, "、"))
		}
		return "", fmt.Errorf("未找到 Camoufox 版本标签 %s", "v"+version)
	}
	asset, ok := findReleaseAsset(*matched, version, target)
	if !ok {
		if len(availableTags) > 0 {
			return "", fmt.Errorf("Camoufox 版本 %s 没有 %s 平台安装包；可用标签：%s", matched.TagName, target, strings.Join(availableTags, "、"))
		}
		return "", fmt.Errorf("Camoufox 版本 %s 没有 %s 平台安装包", matched.TagName, target)
	}
	root, err := camoufoxVersionInstallRoot(version)
	if err != nil {
		return "", err
	}
	address := asset.BrowserDownloadURL
	if address == "" {
		address = fmt.Sprintf("%s/%s/%s", camoufoxDownloadBaseURL, matched.TagName, asset.Name)
	}
	spec := installSpec{
		version:         version,
		executableName:  executableName,
		root:            root,
		assetName:       asset.Name,
		address:         address,
		proxy:           proxy,
		isZip:           strings.HasSuffix(strings.ToLower(asset.Name), ".zip"),
		allowUnverified: allowUnverifiedCustomDownloads,
	}
	// 内置版本优先使用代码内置校验值；其他版本使用 Release 自带校验文件，缺失时默认 fail closed
	if version == camoufoxRelease && camoufoxAssetChecksums[target] != "" {
		spec.checksum = camoufoxAssetChecksums[target]
		spec.requireChecksum = true
	} else if checksumAsset, hasChecksum := findChecksumAsset(*matched, asset.Name); hasChecksum {
		spec.checksumURL = checksumAsset.BrowserDownloadURL
		if spec.checksumURL == "" {
			spec.checksumURL = fmt.Sprintf("%s/%s/%s", camoufoxDownloadBaseURL, matched.TagName, checksumAsset.Name)
		}
	}
	return installCamoufoxSpec(ctx, spec)
}

// extractCamoufoxZip 解压历史版本的 .zip Camoufox 发行包，保持与 tar.zst 相同的路径越界检查
func extractCamoufoxZip(ctx context.Context, archivePath string, destination string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer zr.Close()
	buffer := make([]byte, 256*1024)
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		target, isRoot, err := safeArchiveTarget(destination, entry.Name)
		if err != nil {
			return err
		}
		mode := entry.Mode().Perm()
		if entry.FileInfo().IsDir() {
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(target, mode|0o700); err != nil {
				return err
			}
			continue
		}
		if isRoot {
			return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", entry.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if entry.Mode()&os.ModeSymlink != 0 {
			rc, err := entry.Open()
			if err != nil {
				return fmt.Errorf("解压 Camoufox %s: %w", entry.Name, err)
			}
			linkBytes, readErr := io.ReadAll(io.LimitReader(rc, 4096))
			_ = rc.Close()
			if readErr != nil || !safeSymlinkTarget(destination, target, string(linkBytes)) {
				return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", entry.Name)
			}
			_ = os.Remove(target)
			if err := os.Symlink(string(linkBytes), target); err != nil {
				return fmt.Errorf("解压 Camoufox %s: %w", entry.Name, err)
			}
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			return fmt.Errorf("解压 Camoufox %s: %w", entry.Name, err)
		}
		if mode == 0 {
			mode = 0o644
		}
		extractErr := extractCamoufoxFile(ctx, rc, entry.Name, target, mode, buffer)
		_ = rc.Close()
		if extractErr != nil {
			return extractErr
		}
	}
	return nil
}

// DetectLocalInstallations 自动识别本机已存在的 Camoufox（托管目录、camoufox 默认缓存、Playwright 缓存与 PATH）
