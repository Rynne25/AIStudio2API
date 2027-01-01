package config

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	defaultAuthStates         = "auth"
	defaultListenAddr         = "127.0.0.1:2048"
	defaultPreviewListenAddr  = "127.0.0.1:2050"
	defaultInitTimeout        = 2 * time.Minute
	defaultRequestTimeout     = 30 * time.Minute
	defaultWarmWorkerLimit    = 10
	defaultMaxActiveWorkers   = 20
	camoufoxWarmWorkerLimit   = 5
	camoufoxMaxActiveWorkers  = 10
	defaultWarmConcurrency    = 5
	defaultAccountConcurrency = 2
)

// LogFileMB 是单个日志文件的轮转大小
const LogFileMB = 10

var upstreamChannels = []string{"playground", "build"}

// WAABackendCamoufox 表示由 Camoufox 页面承担 WAA 生命周期
const WAABackendCamoufox = "camoufox"

// WAABackendSpiderMonkey 表示由进程内的 SpiderMonkey 承担 WAA 生命周期
const WAABackendSpiderMonkey = "spidermonkey"

// CamoufoxBrowserModeIsolated 表示每个账户运行独立的 Camoufox 浏览器进程（默认）
const CamoufoxBrowserModeIsolated = "isolated"

// CamoufoxBrowserModeShared 表示多个账户共用同一个 Camoufox 浏览器进程
const CamoufoxBrowserModeShared = "shared"

// WAAInterpreterCacheName 是账户状态目录中 SpiderMonkey 后端缓存 WAA 解释器的子目录名
const WAAInterpreterCacheName = ".waa-interpreters"

// FirstEventHedgeOff 表示首事件超时不发起备用请求
const FirstEventHedgeOff = "off"

// FirstEventHedgeAuto 表示按模型与通道近期原请求首事件等待的 p95 发起备用请求
const FirstEventHedgeAuto = "auto"

// FirstEventTimeoutOff 表示不限制单次尝试等待首个事件的时间
const FirstEventTimeoutOff = "off"

const DefaultMaxAccountSwitches = 3

// AccountSwitchIntervalOff 表示换号前不等待最短间隔
const AccountSwitchIntervalOff = "off"

// MaxQuotaSwitchesOff 表示额度失败换号次数不限制
const MaxQuotaSwitchesOff = "off"

// MaxHighDemandSwitchesShared 表示上游 503 后的换号与其他失败共用 MAX_ACCOUNT_SWITCHES
const MaxHighDemandSwitchesShared = "shared"

// MediaOutputInline 表示 Chat 与 Messages 正文以 data URI 内联生成的媒体
const MediaOutputInline = "inline"

// MediaOutputURL 表示生成的媒体保存到本地，Chat 与 Messages 正文以 URL 引用
const MediaOutputURL = "url"

// YouTubeLinksProcessingDefault 表示 YouTube 链接转换出的视频按官网的默认方式处理
const YouTubeLinksProcessingDefault = "default"

// YouTubeLinksProcessingAgentic 表示 YouTube 链接转换出的视频在支持的模型上使用 AGENTIC 处理
const YouTubeLinksProcessingAgentic = "agentic"

// MaxOutputContinuationStep 是长输出每轮上限可设的最大值，等于自动续写模型的输出总上限
const MaxOutputContinuationStep = 1048576

// UserMessageRewriteOff 表示不改写用户消息文字
const UserMessageRewriteOff = "off"

// UserMessageRewriteTraditional 表示发送前将用户消息中的简体中文转为繁体
const UserMessageRewriteTraditional = "traditional"

// UserMessageRewriteMartian 表示发送前将用户消息中的中文转为火星文
const UserMessageRewriteMartian = "martian"

// BuildChatProtocolAuto 表示按账户页面启动数据标志 45831005 自适应选择 Build 对话协议
const BuildChatProtocolAuto = "auto"

// BuildChatProtocolAgency 表示固定使用新版 agency 协议（StreamRunAgentTask）
const BuildChatProtocolAgency = "agency"

// BuildChatProtocolLegacy 表示固定使用旧版接口（CodeAssistantOffline）
const BuildChatProtocolLegacy = "legacy"

// DefaultContinuationPrompt 是 CONTINUATION_PROMPT 未设置时改写末尾 assistant 轮所用的续写提示词
const DefaultContinuationPrompt = "Continue the assistant response after the following prefix. Return only the continuation, without repeating the prefix."

// Config 保存服务的全局配置
type Config struct {
	AutoStart              bool
	HideDockIcon           bool
	RequestBodyLog         bool
	LogFile                bool
	LogMaxTotalMB          int
	AdminAuthEnabled       bool
	AdminUsername          string
	AdminPassword          string
	BuildNativeNonstream   bool
	NonstreamKeepalive     bool
	FakeStream             bool
	YouTubeLinks           bool
	YouTubeLinksProcessing string
	StripThoughtSignatures bool
	SearchModelAliases     bool
	DiscoverHiddenModels   bool
	GoogleSearch           bool
	FirstEventHedge        string
	FirstEventHedgeModels  string
	FirstEventTimeout      string
	ContinuationRewrite    bool
	ContinuationPrompt     string
	OutputContinuationStep int
	ReplyTool              bool
	UserMessageRewrite     string
	ThinkingGuard          bool
	AuthStates             string
	ListenAddr             string
	PreviewListenAddr      string
	ProxyAPIKey            string
	APIKeyAccounts         string
	Proxy                  string
	InitTimeout            time.Duration
	RequestTimeout         time.Duration
	WarmWorkerLimit        int
	MaxActiveWorkers       int
	WarmStartupConcurrency int
	PerAccountConcurrency  int
	RoutingStrategy        string
	AccountOrder           string
	MaxAccountSwitches     int
	AccountSwitchInterval  string
	MaxQuotaSwitches       string
	// MaxHighDemandSwitches 是上游返回 503 后的换号次数上限，shared 时与其他失败共用 MAX_ACCOUNT_SWITCHES
	MaxHighDemandSwitches string
	// FileSharing 表示允许把上传的文件与生成的视频设为知道链接的任何人可查看
	FileSharing bool
	// FileSharingUploads 表示允许分享时，没有指定 share 的上传也分享
	FileSharingUploads bool
	// FileSharingVideos 表示允许分享时，没有指定 share 的视频任务也分享结果视频
	FileSharingVideos   bool
	UpstreamChannels    []string
	ModelMapping        string
	ModelGroups         string
	ModelChannels       string
	ModelAccounts       string
	WAABackend          string
	CamoufoxHeaded      bool
	CamoufoxBrowserMode string
	CamoufoxPath        string
	CamoufoxVersion     string
	MediaOutput         string
	MediaBaseURL        string
	// Invalid 是加载时取值无效、改用默认值的配置项
	Invalid []InvalidValue
	// Environment 是取自进程环境变量、覆盖 .env 的配置键
	Environment []string
	// BuildChatModels 让公开 API 提供并接受 Build 对话模型（-build）
	BuildChatModels bool
	// BuildChatProtocol 控制 -build 对话模型使用的上游协议：auto（默认，按账户页面标志 45831005 选择）、agency 或 legacy
	BuildChatProtocol string
	// HideModels 是不在公开 API 中提供的目录模型 ID，逗号分隔
	HideModels string
	// GenerateContentAccounts 是被迁移到任务接口的模型改走 GenerateContent 的账户 ID，逗号分隔
	GenerateContentAccounts string
	// BuildChatAccounts 是专用于 -build 对话模型的账户 ID，逗号分隔；为空时 -build 与其余模型共用全部账户
	BuildChatAccounts string
	// SillyTavernAPIKeys 是 For SillyTavern 各项生效的 API key，逗号分隔，其中没有一个在 PROXY_API_KEY 中时对全部 key 生效
	SillyTavernAPIKeys                string
	AntigravityMITMEnabled            bool
	AntigravityMITMListen             string
	AntigravityMITMDir                string
	AntigravityMITMHostsAuto          bool
	AntigravityMITMFailsafe           bool
	AntigravityMITMFailsafe429        bool
	AntigravityMITMBypass             bool
	AntigravityMITMHideNative         bool
	AntigravityMITMInsecureUpstream   bool
	AntigravityMITMOverrideIDEVersion bool
	AntigravityMITMHoldMs             int
	TokenSaverEnabled                 bool
	TokenSaverPublicAPI               bool
	TokenSaverConfig                  string
}

var workerDefaultKeys = []string{"WARM_WORKER_LIMIT", "MAX_ACTIVE_WORKERS"}

func defaultsFor(backend string) Config {
	cfg := Default()
	if backend == WAABackendCamoufox {
		cfg.WarmWorkerLimit, cfg.MaxActiveWorkers = camoufoxWarmWorkerLimit, camoufoxMaxActiveWorkers
	}
	return cfg
}

// Default 返回可直接启动的默认配置
func Default() Config {
	return Config{
		AdminUsername:            "admin",
		LogFile:                  true,
		LogMaxTotalMB:            500,
		BuildNativeNonstream:     true,
		BuildChatModels:          true,
		BuildChatProtocol:        BuildChatProtocolAuto,
		NonstreamKeepalive:       true,
		SearchModelAliases:       true,
		FirstEventHedge:          FirstEventHedgeOff,
		FirstEventTimeout:        FirstEventTimeoutOff,
		ContinuationRewrite:      true,
		ContinuationPrompt:       DefaultContinuationPrompt,
		OutputContinuationStep:   32768,
		YouTubeLinksProcessing:   YouTubeLinksProcessingDefault,
		UserMessageRewrite:       UserMessageRewriteOff,
		AuthStates:               defaultAuthStates,
		ListenAddr:               defaultListenAddr,
		PreviewListenAddr:        defaultPreviewListenAddr,
		InitTimeout:              defaultInitTimeout,
		RequestTimeout:           defaultRequestTimeout,
		WarmWorkerLimit:          defaultWarmWorkerLimit,
		MaxActiveWorkers:         defaultMaxActiveWorkers,
		WarmStartupConcurrency:   defaultWarmConcurrency,
		PerAccountConcurrency:    defaultAccountConcurrency,
		RoutingStrategy:          "round-robin",
		MaxAccountSwitches:       DefaultMaxAccountSwitches,
		AccountSwitchInterval:    AccountSwitchIntervalOff,
		MaxQuotaSwitches:         MaxQuotaSwitchesOff,
		MaxHighDemandSwitches:    MaxHighDemandSwitchesShared,
		FileSharingUploads:       true,
		FileSharingVideos:        true,
		UpstreamChannels:         []string{"playground"},
		WAABackend:               WAABackendSpiderMonkey,
		CamoufoxBrowserMode:      CamoufoxBrowserModeIsolated,
		MediaOutput:              MediaOutputInline,
		AntigravityMITMEnabled:   true,
		AntigravityMITMListen:    ":443",
		AntigravityMITMDir:       "runtime/mitm",
		AntigravityMITMHostsAuto: true,
		AntigravityMITMFailsafe:  true,
		AntigravityMITMHoldMs:    4000,
		TokenSaverEnabled:        true,
		TokenSaverPublicAPI:      false,
		TokenSaverConfig:         "runtime/token-saver/config.json",
	}
}

// InvalidValue 是加载时取值无效、改用默认值的配置项
type InvalidValue struct {
	Key    string
	Value  string
	Reason string
}

// secretKeys 是取值可能含凭据的配置键，无效时不记录原值
var secretKeys = []string{"PROXY", "PROXY_API_KEY", "API_KEY_ACCOUNTS", "ADMIN_PASSWORD"}

func invalidValue(key, value string, err error) InvalidValue {
	if slices.Contains(secretKeys, key) {
		value = ""
	}
	return InvalidValue{Key: key, Value: value, Reason: err.Error()}
}

// Load 从指定 env 文件和进程环境加载配置，取值无效的项改用默认值并记入 Invalid
// 未显式设置的常驻预热账户数与启动并发取所选后端默认值，并截断到不超过活动 Worker 上限
func Load(path string) (Config, error) {
	values, err := readEnvFile(path)
	if err != nil {
		return Config{}, err
	}
	cfg := Default()
	for _, field := range configFields {
		if value, ok := os.LookupEnv(field.key); ok {
			values[field.key] = value
			cfg.Environment = append(cfg.Environment, field.key)
		}
	}
	for _, field := range configFields {
		if value, ok := values[field.key]; ok {
			if err := field.set(&cfg, value); err != nil {
				cfg.Invalid = append(cfg.Invalid, invalidValue(field.key, value, err))
			}
		}
	}
	defaults := defaultsFor(cfg.WAABackend).envValues()
	for _, key := range workerDefaultKeys {
		if _, ok := values[key]; !ok {
			configFieldByKey[key].set(&cfg, defaults[key])
		}
	}
	if _, ok := values["WARM_WORKER_LIMIT"]; !ok {
		cfg.WarmWorkerLimit = min(cfg.WarmWorkerLimit, cfg.MaxActiveWorkers)
	}
	if _, ok := values["WARM_STARTUP_CONCURRENCY"]; !ok {
		cfg.WarmStartupConcurrency = min(cfg.WarmStartupConcurrency, cfg.MaxActiveWorkers)
	}
	for failed := true; failed; {
		failed = false
		for _, check := range configChecks {
			err := check.check(cfg)
			if err == nil {
				continue
			}
			failed = true
			for _, key := range check.keys {
				configFieldByKey[key].set(&cfg, defaults[key])
				value, ok := values[key]
				if ok && !slices.ContainsFunc(cfg.Invalid, func(item InvalidValue) bool { return item.Key == key }) {
					cfg.Invalid = append(cfg.Invalid, invalidValue(key, value, err))
				}
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// KeepEnvironment 返回把进程环境变量决定的项及其无效记录取 saved 中的值后的配置
func (c Config) KeepEnvironment(saved Config) Config {
	values := saved.envValues()
	for _, key := range saved.Environment {
		configFieldByKey[key].set(&c, values[key])
	}
	c.Environment = saved.Environment
	c.Invalid = slices.DeleteFunc(slices.Clone(saved.Invalid), func(item InvalidValue) bool { return !slices.Contains(saved.Environment, item.Key) })
	return c
}

func (c Config) envValues() map[string]string {
	values := make(map[string]string, len(configFields))
	for _, field := range configFields {
		values[field.key] = field.get(c)
	}
	return values
}

// Save 将与默认值不同的配置原子写入指定 env 文件，进程环境变量覆盖的项保留文件中原值
// 原文件未设置的常驻预热账户数与活动 Worker 上限若仍等于原后端默认值，同样不写入以继续跟随所选后端默认值
func (c Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	saved, err := readEnvFile(path)
	if err != nil {
		return err
	}
	values, defaults := c.envValues(), defaultsFor(c.WAABackend).envValues()
	previous := Default()
	if value, ok := saved["WAA_BACKEND"]; ok {
		_ = configFieldByKey["WAA_BACKEND"].set(&previous, value)
	}
	previousDefaults := defaultsFor(previous.WAABackend).envValues()
	file := make(map[string]string)
	for _, field := range configFields {
		key := field.key
		_, inFile := saved[key]
		switch {
		case slices.Contains(c.Environment, key):
			if inFile {
				file[key] = saved[key]
			}
		case slices.Contains(workerDefaultKeys, key) && !inFile && values[key] == previousDefaults[key]:
		case values[key] != defaults[key]:
			file[key] = values[key]
		}
	}
	return writeEnv(path, file)
}

func writeEnv(path string, values map[string]string) error {
	var output strings.Builder
	for _, field := range configFields {
		if value, ok := values[field.key]; ok {
			output.WriteString(field.key)
			output.WriteByte('=')
			output.WriteString(formatEnvValue(value))
			output.WriteByte('\n')
		}
	}
	return atomicWrite(path, []byte(output.String()), 0o600)
}

// Validate 校验配置值是否能用于服务启动
func (c Config) Validate() error {
	if c.AdminAuthEnabled && (strings.TrimSpace(c.AdminUsername) == "" || strings.TrimSpace(c.AdminPassword) == "") {
		return fmt.Errorf("开启管理登录需要 ADMIN_USERNAME 与 ADMIN_PASSWORD")
	}
	for _, check := range configChecks {
		if err := check.check(c); err != nil {
			return err
		}
	}
	return nil
}
