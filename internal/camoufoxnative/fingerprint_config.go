package camoufoxnative

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

var firefoxVersionPattern = regexp.MustCompile(`\b1[0-9]{2}\.0\b`)

const camoufoxFirefoxMajor = 159

type savedFingerprint struct {
	FirefoxVersion int             `json:"firefox_version"`
	Locale         string          `json:"locale"`
	Timezone       string          `json:"timezone"`
	Config         map[string]any  `json:"config"`
	Rhythm         *rhythm.Rhythm  `json:"rhythm,omitempty"`
	Profile        *AccountProfile `json:"profile,omitempty"`
}

// fingerprintMu 串行化账户指纹文件的读写
var fingerprintMu sync.Mutex

// PersistAccountFingerprint 将隔离登录指纹保存到账户目录
func PersistAccountFingerprint(sourceDirectory string, targetDirectory string) error {
	fingerprintMu.Lock()
	defer fingerprintMu.Unlock()
	source := filepath.Join(sourceDirectory, "camoufox-fingerprint.json")
	data, err := os.ReadFile(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取隔离登录 Camoufox 指纹: %w", err)
	}
	var saved savedFingerprint
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("解析隔离登录 Camoufox 指纹: %w", err)
	}
	if len(saved.Config) == 0 {
		return fmt.Errorf("隔离登录 Camoufox 指纹为空")
	}
	return writeAccountCamoufoxConfig(filepath.Join(targetDirectory, "camoufox-fingerprint.json"), saved)
}

// buildCamoufoxConfigAndProfile 按硬件档位联合生成 Windows Firefox 指纹与配套账户持久化行为特征
func buildCamoufoxConfigAndProfile(ffVersion int, locale string, timezone string) (map[string]any, AccountProfile, error) {
	locale = normalizeLocale(locale)
	version := fmt.Sprintf("%d.0", ffVersion)
	userAgent := fmt.Sprintf("Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:%s) Gecko/20100101 Firefox/%s", version, version)
	hw := sampleWindowsHardware()
	config := map[string]any{
		"navigator.userAgent":           userAgent,
		"navigator.appVersion":          "5.0 (Windows)",
		"navigator.oscpu":               "Windows NT 10.0; Win64; x64",
		"navigator.platform":            "Win32",
		"navigator.hardwareConcurrency": hw.threads,
		"screen.colorDepth":             24,
		"screen.pixelDepth":             24,
		"headers.User-Agent":            userAgent,
	}
	if hw.touchPoints > 0 {
		config["navigator.maxTouchPoints"] = hw.touchPoints
	}
	chromeHeight := windowsChromeHeight
	if hw.bookmarksToolbar {
		chromeHeight = windowsBookmarksChromeHeight
	}
	applyWindowsDisplayGeometry(config, hw.display, hw.scale, chromeHeight)
	config["showcursor"] = false
	config["fonts"] = windowsFontSubset(locale)
	config["AudioContext:sampleRate"] = hw.audioSampleRate
	config["AudioContext:maxChannelCount"] = hw.audioMaxChannels
	maps.Copy(config, hw.webgl)
	maps.Copy(config, mediaDevicesMap(hw.mediaCounts))
	applyLocaleTimezone(config, locale, timezone)
	normalizeCamoufoxConfig(config)
	return config, newAccountProfile(hw.frameRate, hw.bookmarksToolbar, hw.audioSampleRate, hw.audioMaxChannels), nil
}

// generateAndSaveAccountFingerprintLocked 按当前版本生成并原子写入新账户指纹，调用方须持有 fingerprintMu
func generateAndSaveAccountFingerprintLocked(path string, ffVersion int, locale string, timezone string) (savedFingerprint, error) {
	locale = normalizeLocale(locale)
	timezone = strings.TrimSpace(timezone)
	if timezone == "" {
		timezone = "UTC"
	}
	config, profile, err := buildCamoufoxConfigAndProfile(ffVersion, locale, timezone)
	if err != nil {
		return savedFingerprint{}, err
	}
	account := rhythm.New()
	saved := savedFingerprint{FirefoxVersion: ffVersion, Locale: locale, Timezone: timezone, Config: config, Rhythm: &account, Profile: &profile}
	if err := writeAccountCamoufoxConfig(path, saved); err != nil {
		return savedFingerprint{}, err
	}
	return saved, nil
}

func hasMediaDeviceConfig(config map[string]any) bool {
	for _, key := range []string{"mediaDevices:enabled", "mediaDevices:micros", "mediaDevices:webcams", "mediaDevices:speakers"} {
		if _, ok := config[key]; !ok {
			return false
		}
	}
	return true
}

// fingerprintMissingRequiredField 判断已保存指纹是否缺少当前版本必需且不由近期修补补齐的字段
func fingerprintMissingRequiredField(saved savedFingerprint) bool {
	if len(saved.Config) == 0 || saved.Rhythm == nil {
		return true
	}
	if saved.Rhythm.Press <= 0 || saved.Rhythm.Hold <= 0 || saved.Rhythm.Proof <= 0 ||
		saved.Rhythm.Control <= 0 || saved.Rhythm.Key <= 0 || saved.Rhythm.Release <= 0 {
		return true
	}
	if userAgent, _ := saved.Config["navigator.userAgent"].(string); strings.TrimSpace(userAgent) == "" {
		return true
	}
	if width, _ := integer(saved.Config, "screen.width"); width <= 0 {
		return true
	}
	if height, _ := integer(saved.Config, "screen.height"); height <= 0 {
		return true
	}
	if renderer, _ := saved.Config["webGl:renderer"].(string); strings.TrimSpace(renderer) == "" {
		return true
	}
	if len(fontList(saved.Config["fonts"])) == 0 {
		return true
	}
	return !hasMediaDeviceConfig(saved.Config)
}

// loadAccountCamoufoxConfig 读取或首次生成账户指纹，缺必需字段时按当前版本重新生成并写回
func loadAccountCamoufoxConfig(storageStatePath string, ffVersion int, locale string, timezone string) (map[string]any, error) {
	locale = normalizeLocale(locale)
	timezone = strings.TrimSpace(timezone)
	if timezone == "" {
		timezone = "UTC"
	}
	path := filepath.Join(filepath.Dir(storageStatePath), "camoufox-fingerprint.json")
	fingerprintMu.Lock()
	defer fingerprintMu.Unlock()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		saved, buildErr := generateAndSaveAccountFingerprintLocked(path, ffVersion, locale, timezone)
		if buildErr != nil {
			return nil, buildErr
		}
		return saved.Config, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取账户 Camoufox 指纹: %w", err)
	}
	var saved savedFingerprint
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, fmt.Errorf("解析账户 Camoufox 指纹: %w", err)
	}
	if fingerprintMissingRequiredField(saved) {
		oldVersion := saved.FirefoxVersion
		regenerated, buildErr := generateAndSaveAccountFingerprintLocked(path, ffVersion, locale, timezone)
		if buildErr != nil {
			return nil, buildErr
		}
		slog.Warn("账户浏览器指纹来自过旧的版本，已重新生成", "account", filepath.Base(filepath.Dir(storageStatePath)), "old_firefox_version", oldVersion)
		return regenerated.Config, nil
	}
	changed := false
	if saved.Rhythm.FillMissing() {
		changed = true
	}
	if saved.FirefoxVersion != ffVersion {
		version := fmt.Sprintf("%d.0", ffVersion)
		for _, key := range []string{"navigator.userAgent", "navigator.appVersion", "headers.User-Agent"} {
			if value, ok := saved.Config[key].(string); ok {
				saved.Config[key] = replaceFirefoxVersion(value, version)
			}
		}
		saved.FirefoxVersion = ffVersion
		changed = true
	}
	if saved.Locale != locale || saved.Timezone != timezone {
		localeChanged := saved.Locale != locale
		applyLocaleTimezone(saved.Config, locale, timezone)
		if localeChanged {
			saved.Config["fonts"] = windowsFontSubset(locale)
		}
		saved.Locale = locale
		saved.Timezone = timezone
		changed = true
	}
	before, err := json.Marshal(saved.Config)
	if err != nil {
		return nil, fmt.Errorf("编码账户 Camoufox 指纹: %w", err)
	}
	normalizeCamoufoxConfig(saved.Config)
	after, err := json.Marshal(saved.Config)
	if err != nil {
		return nil, fmt.Errorf("编码账户 Camoufox 指纹: %w", err)
	}
	if saved.Profile == nil {
		// 已有指纹未记录 Profile 时按无书签栏 85 px 几何生成，补齐时保持 bookmarks_toolbar=false
		profile := newAccountProfile(inferAccountFrameRate(saved.Config), false, drawAudioSampleRate(), drawAudioMaxChannels(false))
		saved.Profile = &profile
		changed = true
	} else if saved.Profile.fillMissing(saved.Config) {
		changed = true
	}
	if changed || string(before) != string(after) {
		if err := writeAccountCamoufoxConfig(path, saved); err != nil {
			return nil, err
		}
	}
	return saved.Config, nil
}

func normalizeLocale(locale string) string {
	locale = strings.TrimSpace(locale)
	if locale == "" {
		return "en-US"
	}
	return locale
}

// LocaleLanguages 返回与真实 Firefox 一致的区域语言优先级列表，非英语账户按 Mozilla 默认规则追加 en-US 与 en 回退
func LocaleLanguages(locale string) []string {
	locale = normalizeLocale(locale)
	language, _, found := strings.Cut(locale, "-")
	var values []string
	if found {
		values = []string{locale, strings.ToLower(language)}
	} else {
		values = []string{locale}
	}
	if !strings.EqualFold(language, "en") {
		values = append(values, "en-US", "en")
	}
	return values
}

// AcceptLanguageHeader 按 Firefox 的权重递减规则生成 Accept-Language 请求头
func AcceptLanguageHeader(locale string) string {
	values := LocaleLanguages(locale)
	parts := make([]string, len(values))
	parts[0] = values[0]
	for i := 1; i < len(values); i++ {
		q := max(1, 10-i)
		parts[i] = fmt.Sprintf("%s;q=0.%d", values[i], q)
	}
	return strings.Join(parts, ",")
}

func localeValues(locale string) []string {
	return LocaleLanguages(locale)
}

// packagedUILocale 将区域标签映射到 Camoufox 159 内置的 7 个界面语言包（en-US、de、fr、ja、ko、zh-CN、zh-TW）
// 防止未打包语种（如 en-GB、en-SG、nl-NL）缺少 chrome://necko/locale/necko.properties 而阻塞 session.new
// 仅影响界面语言包，navigator.language、Accept-Language 与 Intl 仍按原区域标签输出
func packagedUILocale(locale string) string {
	language, region, _ := strings.Cut(strings.TrimSpace(locale), "-")
	switch strings.ToLower(language) {
	case "zh":
		switch strings.ToUpper(region) {
		case "TW", "HK", "MO":
			return "zh-TW"
		default:
			return "zh-CN"
		}
	case "de":
		return "de"
	case "fr":
		return "fr"
	case "ja":
		return "ja"
	case "ko":
		return "ko"
	default:
		return "en-US"
	}
}

// prepareAccountLaunchConfig 调整启动期配置副本的非英语回退语言与无头窗口几何，使负偏移最大化坐标与内窗尺寸自洽
func prepareAccountLaunchConfig(config map[string]any, headless bool) {
	if language, _ := config["navigator.language"].(string); language != "" {
		config["locale:all"] = strings.Join(LocaleLanguages(language), ", ")
	}
	if !headless {
		return
	}
	availW, hasAW := integer(config, "screen.availWidth")
	availH, hasAH := integer(config, "screen.availHeight")
	sx, hasSX := integer(config, "window.screenX")
	sy, hasSY := integer(config, "window.screenY")
	ow, hasOW := integer(config, "window.outerWidth")
	oh, hasOH := integer(config, "window.outerHeight")
	if (hasSX && sx < 0) || (hasSY && sy < 0) {
		if hasAW && hasOW && ow > availW {
			config["window.outerWidth"] = availW
		}
		if hasAH && hasOH && oh > availH {
			config["window.outerHeight"] = availH
		}
		if hasSX && sx < 0 {
			config["window.screenX"] = 0
		}
		if hasSY && sy < 0 {
			config["window.screenY"] = 0
		}
	}
	if hasOW && ow > 0 && hasOH && oh > 0 {
		delete(config, "window.innerWidth")
		delete(config, "window.innerHeight")
	}
}

func applyLocaleTimezone(config map[string]any, locale string, timezone string) {
	language, region, found := strings.Cut(locale, "-")
	config["navigator.language"] = locale
	config["locale:language"] = strings.ToLower(language)
	if found {
		config["locale:region"] = strings.ToUpper(region)
	} else {
		delete(config, "locale:region")
	}
	config["locale:all"] = strings.Join(localeValues(locale), ", ")
	config["timezone"] = timezone
	config["voices"] = windowsVoices(locale)
}

// writeAccountCamoufoxConfig 先写入同目录临时文件并刷盘，再以 os.Rename 替换账户指纹文件
func writeAccountCamoufoxConfig(path string, saved savedFingerprint) error {
	encoded, err := json.Marshal(saved)
	if err != nil {
		return fmt.Errorf("编码账户 Camoufox 指纹: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("创建账户 Camoufox 指纹临时文件: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(encoded); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("写入账户 Camoufox 指纹: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("同步账户 Camoufox 指纹: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭账户 Camoufox 指纹临时文件: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("写入账户 Camoufox 指纹: %w", err)
	}
	return nil
}

// sessionVariables 是 Firefox 以 root 运行时检查属主的环境变量
var sessionVariables = []string{"HOME", "XDG_RUNTIME_DIR", "XAUTHORITY"}

// camoufoxEnvironment 序列化指纹 JSON 并按 2047 字节 UTF-8 字符边界分片为 CAMOU_CONFIG_1..N 环境变量
func camoufoxEnvironment(config map[string]any) ([]string, error) {
	encoded, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("编码 Camoufox 指纹: %w", err)
	}
	values := make(map[string]string)
	for _, item := range os.Environ() {
		name, value, ok := strings.Cut(item, "=")
		if ok && !strings.HasPrefix(name, "CAMOU_CONFIG_") && (!slices.Contains(sessionVariables, name) || !foreignUserPath(value)) {
			values[name] = value
		}
	}
	const chunkSize = 2047
	for offset, index := 0, 1; offset < len(encoded); index++ {
		end := min(offset+chunkSize, len(encoded))
		for end < len(encoded) && end > offset && !utf8.RuneStart(encoded[end]) {
			end--
		}
		values[fmt.Sprintf("CAMOU_CONFIG_%d", index)] = string(encoded[offset:end])
		offset = end
	}
	env := make([]string, 0, len(values))
	for name, value := range values {
		env = append(env, name+"="+value)
	}
	return env, nil
}

func replaceFirefoxVersion(value, version string) string {
	return firefoxVersionPattern.ReplaceAllString(value, version)
}

// windowsProfileJSON 为 Camoufox 官方启动器的 Windows 字体清单
