package camoufoxnative

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	camoufoxVersionsDirName        = "camoufox-versions"
	camoufoxMinSharedBrowserLabel  = "159.0-beta.44-stealth.2"
	camoufoxMinSkipPaintLabel      = "159.0-beta.44-stealth.2"
	camoufoxMinBiDiStealthLabel    = "159.0-beta.43-stealth.1"
	camoufoxMinLocaleFixesLabel    = "159.0-beta.44-stealth.1"
	camoufoxDefaultReleasesAPIURL  = "https://api.github.com/repos/Mag1cFall/camoufox/releases?per_page=100"
	camoufoxNoticeScanBufferBytes  = 256 * 1024
	camoufoxNoticeScanOverlapBytes = 128
)

// camoufoxReleasesAPIURL 是读取可用 Camoufox Release 列表的 GitHub API 地址，供测试替换
var camoufoxReleasesAPIURL = camoufoxDefaultReleasesAPIURL

// allowUnverifiedCustomDownloads 仅供测试显式放行无校验文件的自定义版本下载
var allowUnverifiedCustomDownloads bool

// CamoufoxCapabilities 描述一个 Camoufox 构建具备的本产品自建改动能力
type CamoufoxCapabilities struct {
	SharedBrowser       bool `json:"shared_browser"`
	SkipPaint           bool `json:"skip_paint"`
	BiDiStealth         bool `json:"bidi_stealth"`
	LocaleTimezoneFixes bool `json:"locale_timezone_fixes"`
}

// CamoufoxBuildInfo 是已定位 Camoufox 可执行文件的版本、不一致提醒与功能支持信息
type CamoufoxBuildInfo struct {
	Path                string               `json:"path"`
	Version             string               `json:"version"`
	BuildID             string               `json:"build_id,omitempty"`
	FirefoxMajor        int                  `json:"firefox_major"`
	Builtin             bool                 `json:"builtin"`
	SameMajor           bool                 `json:"same_major"`
	Warning             string               `json:"warning,omitempty"`
	Capabilities        CamoufoxCapabilities `json:"capabilities"`
	UnavailableFeatures []string             `json:"unavailable_features,omitempty"`
}

// ReleaseVersion 是 Mag1cFall/camoufox 上的一个浏览器发行版本条目
type ReleaseVersion struct {
	Tag          string `json:"tag"`
	Version      string `json:"version"`
	Builtin      bool   `json:"builtin"`
	SameMajor    bool   `json:"same_major"`
	FirefoxMajor int    `json:"firefox_major"`
	HasAsset     bool   `json:"has_asset"`
	Asset        string `json:"asset,omitempty"`
	Size         int64  `json:"size,omitempty"`
	PublishedAt  string `json:"published_at,omitempty"`
	Installed    bool   `json:"installed"`
}

// ReleaseCatalog 是管理端读取的可用 Camoufox 版本列表响应
type ReleaseCatalog struct {
	BuiltinVersion string           `json:"builtin_version"`
	FirefoxMajor   int              `json:"firefox_major"`
	Versions       []ReleaseVersion `json:"versions"`
}

// LocalInstallation 是自动识别到的本机 Camoufox 安装信息
type LocalInstallation struct {
	Path                string   `json:"path"`
	Dir                 string   `json:"dir"`
	Version             string   `json:"version"`
	Source              string   `json:"source"`
	Builtin             bool     `json:"builtin"`
	SameMajor           bool     `json:"same_major"`
	FirefoxMajor        int      `json:"firefox_major"`
	Warning             string   `json:"warning,omitempty"`
	UnavailableFeatures []string `json:"unavailable_features,omitempty"`
}

// LocalCatalog 是管理端读取的本机已安装 Camoufox 列表响应
type LocalCatalog struct {
	BuiltinVersion string              `json:"builtin_version"`
	FirefoxMajor   int                 `json:"firefox_major"`
	Installations  []LocalInstallation `json:"installations"`
}

// sourceState 保存当前进程生效的自定义 Camoufox 来源配置与变更世代
var sourceState struct {
	mu         sync.Mutex
	configured bool
	path       string
	version    string
	gen        uint64
}

// ConfigureSource 设置管理配置提供的 CAMOUFOX_PATH 与 CAMOUFOX_VERSION，来源变化时清理解析缓存
func ConfigureSource(path string, version string) {
	path = strings.TrimSpace(path)
	version = strings.TrimSpace(version)
	sourceState.mu.Lock()
	changed := !sourceState.configured || sourceState.path != path || sourceState.version != version
	sourceState.configured = true
	sourceState.path = path
	sourceState.version = version
	if changed {
		sourceState.gen++
	}
	sourceState.mu.Unlock()
	if changed {
		preparation.mu.Lock()
		preparation.path = ""
		preparation.failure = nil
		preparation.mu.Unlock()
	}
}

func currentSource() (string, string, uint64) {
	sourceState.mu.Lock()
	defer sourceState.mu.Unlock()
	if !sourceState.configured {
		return strings.TrimSpace(os.Getenv("CAMOUFOX_PATH")), strings.TrimSpace(os.Getenv("CAMOUFOX_VERSION")), sourceState.gen
	}
	return sourceState.path, sourceState.version, sourceState.gen
}

func currentSourceGen() uint64 {
	sourceState.mu.Lock()
	defer sourceState.mu.Unlock()
	return sourceState.gen
}

// BuiltinVersion 返回本产品内置对齐的 Camoufox 发行版本
func BuiltinVersion() string {
	return camoufoxRelease
}

// FirefoxMajor 返回本产品账户指纹固定使用的 Firefox 主版本
func FirefoxMajor() int {
	return camoufoxFirefoxMajor
}

// NormalizeReleaseVersion 去掉版本标签空白与前导 v，返回裸版本号与带 v 的 Release 标签
func NormalizeReleaseVersion(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	version := strings.TrimPrefix(strings.TrimPrefix(trimmed, "v"), "V")
	if version == "" {
		return "", ""
	}
	return version, "v" + version
}

// ParseFirefoxMajor 从 Camoufox 版本字符串开头解析 Firefox 主版本号
func ParseFirefoxMajor(version string) (int, bool) {
	bare, _ := NormalizeReleaseVersion(version)
	if bare == "" {
		return 0, false
	}
	end := 0
	for end < len(bare) && bare[end] >= '0' && bare[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	major, err := strconv.Atoi(bare[:end])
	if err != nil || major <= 0 {
		return 0, false
	}
	return major, true
}

// ValidateReleaseVersion 校验 CAMOUFOX_VERSION 格式合法性（不限制主版本，返回规范化裸版本号）
func ValidateReleaseVersion(raw string) (string, error) {
	version, _ := NormalizeReleaseVersion(raw)
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if version == "" || strings.ContainsAny(version, `/\:*?"<>|`) || strings.Contains(version, "..") || strings.ContainsAny(version, " \t\r\n") {
		return "", fmt.Errorf("CAMOUFOX_VERSION %q 格式无效", raw)
	}
	if _, ok := ParseFirefoxMajor(version); !ok {
		return "", fmt.Errorf("CAMOUFOX_VERSION %q 不是有效的浏览器版本标签", raw)
	}
	return version, nil
}

// camoufoxVersionWarning 构造实际版本与内置版本不一致时的提醒文案
func camoufoxVersionWarning(version string) string {
	bare, _ := NormalizeReleaseVersion(version)
	if bare == "" || bare == camoufoxRelease {
		return ""
	}
	major, ok := ParseFirefoxMajor(bare)
	if ok && major != camoufoxFirefoxMajor {
		return fmt.Sprintf("当前使用的 Camoufox 版本为 %s（Firefox %d），内置版本为 %s（Firefox %d），账户指纹按内置版本生成，两者不一致，未随本版本验证过，不建议使用", bare, major, camoufoxRelease, camoufoxFirefoxMajor)
	}
	return fmt.Sprintf("当前使用的 Camoufox 版本为 %s，内置版本为 %s，未随本版本验证过，不建议使用", bare, camoufoxRelease)
}

// ValidateExecutablePath 校验 CAMOUFOX_PATH（可执行文件本体或安装目录）并读取版本与能力信息
func ValidateExecutablePath(path string) (string, CamoufoxBuildInfo, error) {
	return validateExecutablePathForOS(path, runtime.GOOS)
}

func validateExecutablePathForOS(raw string, hostOS string) (string, CamoufoxBuildInfo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", CamoufoxBuildInfo{}, errors.New("Camoufox 路径为空")
	}
	absolute, err := filepath.Abs(trimmed)
	if err != nil {
		return "", CamoufoxBuildInfo{}, fmt.Errorf("解析 Camoufox 路径: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", CamoufoxBuildInfo{}, fmt.Errorf("Camoufox 路径不存在: %s", absolute)
		}
		return "", CamoufoxBuildInfo{}, fmt.Errorf("读取 Camoufox 路径: %w", err)
	}
	executable := absolute
	if info.IsDir() {
		resolved, resolveErr := resolveExecutableInDir(absolute, hostOS)
		if resolveErr != nil {
			return "", CamoufoxBuildInfo{}, resolveErr
		}
		executable = resolved
	}
	build, err := inspectBuild(executable, hostOS)
	if err != nil {
		return "", CamoufoxBuildInfo{}, err
	}
	return executable, build, nil
}

// camoufoxNames 是 Camoufox 各发行包中可执行文件与 macOS 应用使用的名字
var camoufoxNames = []string{"camoufox", "camoucat"}

// camoufoxExecutableNames 返回 hostOS 上 Camoufox 可执行文件的文件名，按优先顺序排列
func camoufoxExecutableNames(hostOS string) []string {
	var names []string
	for _, name := range camoufoxNames {
		switch hostOS {
		case "windows":
			names = append(names, name+".exe")
		case "linux":
			names = append(names, name+"-bin", name)
		default:
			names = append(names, name)
		}
	}
	return names
}

// resolveExecutableInDir 在给定的 Camoufox 安装目录（或 macOS .app）内定位可执行文件
func resolveExecutableInDir(dir string, hostOS string) (string, error) {
	var candidates []string
	for _, name := range camoufoxExecutableNames(hostOS) {
		if hostOS == "darwin" {
			bundle := strings.ToUpper(name[:1]) + name[1:] + ".app"
			candidates = append(candidates,
				filepath.Join(dir, bundle, "Contents", "MacOS", name),
				filepath.Join(dir, "Contents", "MacOS", name),
			)
		}
		candidates = append(candidates, filepath.Join(dir, name))
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("目录 %s 中没有找到 Camoufox 可执行文件", dir)
}

// IsCamoufoxExecutableName 判断文件名是否为各平台 Camoufox 可执行文件
func IsCamoufoxExecutableName(name string) bool {
	lower := strings.ToLower(name)
	return slices.ContainsFunc([]string{"windows", "linux", "darwin"}, func(hostOS string) bool {
		return slices.Contains(camoufoxExecutableNames(hostOS), lower)
	})
}
