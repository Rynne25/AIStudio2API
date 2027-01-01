package config

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type configField struct {
	key string
	set func(*Config, string) error
	get func(Config) string
}

// configFields 按写入 .env 的固定顺序列出全部配置键
var configFields = []configField{
	textField("AISTUDIO_AUTH_STATES", func(c *Config) *string { return &c.AuthStates }, strings.TrimSpace),
	textField("LISTEN_ADDR", func(c *Config) *string { return &c.ListenAddr }, strings.TrimSpace),
	textField("PREVIEW_LISTEN_ADDR", func(c *Config) *string { return &c.PreviewListenAddr }, strings.TrimSpace),
	textField("PROXY_API_KEY", func(c *Config) *string { return &c.ProxyAPIKey }, strings.TrimSpace),
	textField("API_KEY_ACCOUNTS", func(c *Config) *string { return &c.APIKeyAccounts }, strings.TrimSpace),
	textField("PROXY", func(c *Config) *string { return &c.Proxy }, strings.TrimSpace),
	durationField("INIT_TIMEOUT", func(c *Config) *time.Duration { return &c.InitTimeout }),
	durationField("REQUEST_TIMEOUT", func(c *Config) *time.Duration { return &c.RequestTimeout }),
	nonNegativeIntField("WARM_WORKER_LIMIT", func(c *Config) *int { return &c.WarmWorkerLimit }),
	intField("MAX_ACTIVE_WORKERS", func(c *Config) *int { return &c.MaxActiveWorkers }),
	intField("WARM_STARTUP_CONCURRENCY", func(c *Config) *int { return &c.WarmStartupConcurrency }),
	intField("PER_ACCOUNT_CONCURRENCY", func(c *Config) *int { return &c.PerAccountConcurrency }),
	textField("ROUTING_STRATEGY", func(c *Config) *string { return &c.RoutingStrategy }, strings.TrimSpace),
	textField("ACCOUNT_ORDER", func(c *Config) *string { return &c.AccountOrder }, strings.TrimSpace),
	{
		key: "MAX_ACCOUNT_SWITCHES",
		set: setMaxAccountSwitches,
		get: func(c Config) string { return strconv.Itoa(c.MaxAccountSwitches) },
	},
	textField("ACCOUNT_SWITCH_INTERVAL", func(c *Config) *string { return &c.AccountSwitchInterval }, lowerTrim),
	textField("MAX_QUOTA_SWITCHES", func(c *Config) *string { return &c.MaxQuotaSwitches }, lowerTrim),
	textField("MAX_HIGH_DEMAND_SWITCHES", func(c *Config) *string { return &c.MaxHighDemandSwitches }, lowerTrim),
	{
		key: "UPSTREAM_CHANNELS",
		set: func(c *Config, value string) error { c.UpstreamChannels = parseUpstreamChannels(value); return nil },
		get: func(c Config) string { return strings.Join(c.UpstreamChannels, ",") },
	},
	textField("MODEL_MAPPING", func(c *Config) *string { return &c.ModelMapping }, strings.TrimSpace),
	textField("MODEL_GROUPS", func(c *Config) *string { return &c.ModelGroups }, strings.TrimSpace),
	textField("MODEL_CHANNELS", func(c *Config) *string { return &c.ModelChannels }, strings.TrimSpace),
	textField("MODEL_ACCOUNTS", func(c *Config) *string { return &c.ModelAccounts }, strings.TrimSpace),
	textField("HIDE_MODELS", func(c *Config) *string { return &c.HideModels }, strings.TrimSpace),
	textField("GENERATE_CONTENT_ACCOUNTS", func(c *Config) *string { return &c.GenerateContentAccounts }, strings.TrimSpace),
	textField("BUILD_CHAT_ACCOUNTS", func(c *Config) *string { return &c.BuildChatAccounts }, strings.TrimSpace),
	textField("WAA_BACKEND", func(c *Config) *string { return &c.WAABackend }, lowerTrim),
	boolField("CAMOUFOX_HEADED", func(c *Config) *bool { return &c.CamoufoxHeaded }),
	textField("CAMOUFOX_BROWSER_MODE", func(c *Config) *string { return &c.CamoufoxBrowserMode }, lowerTrim),
	textField("CAMOUFOX_PATH", func(c *Config) *string { return &c.CamoufoxPath }, strings.TrimSpace),
	textField("CAMOUFOX_VERSION", func(c *Config) *string { return &c.CamoufoxVersion }, strings.TrimSpace),
	textField("MEDIA_OUTPUT", func(c *Config) *string { return &c.MediaOutput }, lowerTrim),
	textField("MEDIA_BASE_URL", func(c *Config) *string { return &c.MediaBaseURL }, strings.TrimSpace),
	boolField("AUTO_START", func(c *Config) *bool { return &c.AutoStart }),
	boolField("HIDE_DOCK_ICON", func(c *Config) *bool { return &c.HideDockIcon }),
	boolField("REQUEST_BODY_LOG", func(c *Config) *bool { return &c.RequestBodyLog }),
	boolField("LOG_FILE", func(c *Config) *bool { return &c.LogFile }),
	intField("LOG_MAX_TOTAL_MB", func(c *Config) *int { return &c.LogMaxTotalMB }),
	boolField("ADMIN_AUTH_ENABLED", func(c *Config) *bool { return &c.AdminAuthEnabled }),
	textField("ADMIN_USERNAME", func(c *Config) *string { return &c.AdminUsername }, strings.TrimSpace),
	textField("ADMIN_PASSWORD", func(c *Config) *string { return &c.AdminPassword }, nil),
	boolField("BUILD_NATIVE_NONSTREAM", func(c *Config) *bool { return &c.BuildNativeNonstream }),
	boolField("BUILD_CHAT_MODELS", func(c *Config) *bool { return &c.BuildChatModels }),
	textField("BUILD_CHAT_PROTOCOL", func(c *Config) *string { return &c.BuildChatProtocol }, lowerTrim),
	boolField("NONSTREAM_KEEPALIVE", func(c *Config) *bool { return &c.NonstreamKeepalive }),
	boolField("FAKE_STREAM", func(c *Config) *bool { return &c.FakeStream }),
	boolField("YOUTUBE_LINKS", func(c *Config) *bool { return &c.YouTubeLinks }),
	textField("YOUTUBE_LINKS_PROCESSING", func(c *Config) *string { return &c.YouTubeLinksProcessing }, lowerTrim),
	boolField("FILE_SHARING", func(c *Config) *bool { return &c.FileSharing }),
	boolField("FILE_SHARING_UPLOADS", func(c *Config) *bool { return &c.FileSharingUploads }),
	boolField("FILE_SHARING_VIDEOS", func(c *Config) *bool { return &c.FileSharingVideos }),
	boolField("STRIP_THOUGHT_SIGNATURES", func(c *Config) *bool { return &c.StripThoughtSignatures }),
	boolField("SEARCH_MODEL_ALIASES", func(c *Config) *bool { return &c.SearchModelAliases }),
	boolField("DISCOVER_HIDDEN_MODELS", func(c *Config) *bool { return &c.DiscoverHiddenModels }),
	boolField("GOOGLE_SEARCH", func(c *Config) *bool { return &c.GoogleSearch }),
	textField("FIRST_EVENT_HEDGE", func(c *Config) *string { return &c.FirstEventHedge }, lowerTrim),
	textField("FIRST_EVENT_HEDGE_MODELS", func(c *Config) *string { return &c.FirstEventHedgeModels }, strings.TrimSpace),
	textField("FIRST_EVENT_TIMEOUT", func(c *Config) *string { return &c.FirstEventTimeout }, lowerTrim),
	boolField("CONTINUATION_REWRITE", func(c *Config) *bool { return &c.ContinuationRewrite }),
	textField("CONTINUATION_PROMPT", func(c *Config) *string { return &c.ContinuationPrompt }, strings.TrimSpace),
	intField("OUTPUT_CONTINUATION_STEP", func(c *Config) *int { return &c.OutputContinuationStep }),
	boolField("REPLY_TOOL", func(c *Config) *bool { return &c.ReplyTool }),
	textField("USER_MESSAGE_REWRITE", func(c *Config) *string { return &c.UserMessageRewrite }, lowerTrim),
	boolField("THINKING_GUARD", func(c *Config) *bool { return &c.ThinkingGuard }),
	textField("SILLYTAVERN_API_KEYS", func(c *Config) *string { return &c.SillyTavernAPIKeys }, strings.TrimSpace),
	boolField("ANTIGRAVITY_MITM_ENABLED", func(c *Config) *bool { return &c.AntigravityMITMEnabled }),
	textField("ANTIGRAVITY_MITM_LISTEN", func(c *Config) *string { return &c.AntigravityMITMListen }, strings.TrimSpace),
	textField("ANTIGRAVITY_MITM_DIR", func(c *Config) *string { return &c.AntigravityMITMDir }, strings.TrimSpace),
	boolField("ANTIGRAVITY_MITM_HOSTS_AUTO", func(c *Config) *bool { return &c.AntigravityMITMHostsAuto }),
	boolField("ANTIGRAVITY_MITM_FAILSAFE", func(c *Config) *bool { return &c.AntigravityMITMFailsafe }),
	boolField("ANTIGRAVITY_MITM_FAILSAFE_429", func(c *Config) *bool { return &c.AntigravityMITMFailsafe429 }),
	boolField("ANTIGRAVITY_MITM_BYPASS", func(c *Config) *bool { return &c.AntigravityMITMBypass }),
	boolField("ANTIGRAVITY_MITM_HIDE_NATIVE", func(c *Config) *bool { return &c.AntigravityMITMHideNative }),
	boolField("ANTIGRAVITY_MITM_INSECURE_UPSTREAM", func(c *Config) *bool { return &c.AntigravityMITMInsecureUpstream }),
	boolField("ANTIGRAVITY_MITM_OVERRIDE_IDE_VERSION", func(c *Config) *bool { return &c.AntigravityMITMOverrideIDEVersion }),
	intField("ANTIGRAVITY_MITM_HOLD_MS", func(c *Config) *int { return &c.AntigravityMITMHoldMs }),
	boolField("TOKEN_SAVER_ENABLED", func(c *Config) *bool { return &c.TokenSaverEnabled }),
	boolField("TOKEN_SAVER_PUBLIC_API", func(c *Config) *bool { return &c.TokenSaverPublicAPI }),
	textField("TOKEN_SAVER_CONFIG", func(c *Config) *string { return &c.TokenSaverConfig }, strings.TrimSpace),
}

var configFieldByKey = func() map[string]configField {
	byKey := make(map[string]configField, len(configFields))
	for _, field := range configFields {
		byKey[field.key] = field
	}
	return byKey
}()

func boolField(key string, field func(*Config) *bool) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := strconv.ParseBool(strings.TrimSpace(value))
			if err != nil {
				return fmt.Errorf("%s 必须是 true 或 false", key)
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return strconv.FormatBool(*field(&c)) },
	}
}

func intField(key string, field func(*Config) *int) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := parsePositiveInt(key, value)
			if err != nil {
				return err
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return strconv.Itoa(*field(&c)) },
	}
}

func nonNegativeIntField(key string, field func(*Config) *int) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || parsed < 0 {
				return fmt.Errorf("%s 必须是非负整数", key)
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return strconv.Itoa(*field(&c)) },
	}
}

func durationField(key string, field func(*Config) *time.Duration) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := parsePositiveDuration(key, value)
			if err != nil {
				return err
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return (*field(&c)).String() },
	}
}

func textField(key string, field func(*Config) *string, normalize func(string) string) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			if normalize != nil {
				value = normalize(value)
			}
			*field(c) = value
			return nil
		},
		get: func(c Config) string { return *field(&c) },
	}
}

func lowerTrim(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

var errMaxAccountSwitches = fmt.Errorf("MAX_ACCOUNT_SWITCHES 必须是 0 或正整数")

// setMaxAccountSwitches 设置非额度失败的换号次数，0 表示不换号
func setMaxAccountSwitches(c *Config, value string) error {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return errMaxAccountSwitches
	}
	c.MaxAccountSwitches = parsed
	return nil
}

type configCheck struct {
	keys  []string
	check func(Config) error
}

var configChecks = []configCheck{
	{[]string{"AISTUDIO_AUTH_STATES"}, func(c Config) error {
		if strings.TrimSpace(c.AuthStates) == "" {
			return fmt.Errorf("AISTUDIO_AUTH_STATES 不能为空")
		}
		return nil
	}},
	{[]string{"LISTEN_ADDR"}, func(c Config) error { return validateListenAddr("LISTEN_ADDR", c.ListenAddr) }},
	{[]string{"PREVIEW_LISTEN_ADDR"}, func(c Config) error { return validateListenAddr("PREVIEW_LISTEN_ADDR", c.PreviewListenAddr) }},
	{[]string{"LISTEN_ADDR", "PREVIEW_LISTEN_ADDR"}, func(c Config) error {
		if listenPort(c.ListenAddr) == listenPort(c.PreviewListenAddr) {
			return fmt.Errorf("PREVIEW_LISTEN_ADDR 的端口不能与 LISTEN_ADDR 相同")
		}
		return nil
	}},
	{[]string{"PROXY"}, func(c Config) error {
		for _, proxy := range ProxyList(c.Proxy) {
			if err := ValidateProxy(proxy); err != nil {
				return err
			}
		}
		return nil
	}},
	{[]string{"INIT_TIMEOUT"}, func(c Config) error {
		if c.InitTimeout <= 0 {
			return fmt.Errorf("INIT_TIMEOUT 必须是正数时长")
		}
		return nil
	}},
	{[]string{"REQUEST_TIMEOUT"}, func(c Config) error {
		if c.RequestTimeout <= 0 {
			return fmt.Errorf("REQUEST_TIMEOUT 必须是正数时长")
		}
		return nil
	}},
	{[]string{"WARM_WORKER_LIMIT", "MAX_ACTIVE_WORKERS"}, func(c Config) error {
		if c.MaxActiveWorkers < c.WarmWorkerLimit {
			return fmt.Errorf("MAX_ACTIVE_WORKERS 必须大于或等于 WARM_WORKER_LIMIT")
		}
		return nil
	}},
	{[]string{"WARM_STARTUP_CONCURRENCY", "MAX_ACTIVE_WORKERS"}, func(c Config) error {
		if c.WarmStartupConcurrency <= 0 || c.WarmStartupConcurrency > c.MaxActiveWorkers {
			return fmt.Errorf("WARM_STARTUP_CONCURRENCY 必须是 1 到 MAX_ACTIVE_WORKERS")
		}
		return nil
	}},
	{[]string{"PER_ACCOUNT_CONCURRENCY"}, func(c Config) error {
		if c.PerAccountConcurrency <= 0 {
			return fmt.Errorf("PER_ACCOUNT_CONCURRENCY 必须是正整数")
		}
		return nil
	}},
	{[]string{"ROUTING_STRATEGY"}, func(c Config) error {
		if c.RoutingStrategy != "round-robin" && c.RoutingStrategy != "fill-first" {
			return fmt.Errorf("ROUTING_STRATEGY 必须是 round-robin 或 fill-first")
		}
		return nil
	}},
	{[]string{"MAX_ACCOUNT_SWITCHES"}, func(c Config) error {
		if c.MaxAccountSwitches < 0 {
			return errMaxAccountSwitches
		}
		return nil
	}},
	{[]string{"ACCOUNT_SWITCH_INTERVAL"}, func(c Config) error {
		_, err := ParseAccountSwitchInterval(c.AccountSwitchInterval)
		return err
	}},
	{[]string{"MAX_QUOTA_SWITCHES"}, func(c Config) error {
		_, _, err := ParseMaxQuotaSwitches(c.MaxQuotaSwitches)
		return err
	}},
	{[]string{"MAX_HIGH_DEMAND_SWITCHES"}, func(c Config) error {
		_, _, err := ParseMaxHighDemandSwitches(c.MaxHighDemandSwitches)
		return err
	}},
	{[]string{"UPSTREAM_CHANNELS"}, func(c Config) error { return validateUpstreamChannels(c.UpstreamChannels) }},
	{[]string{"MODEL_MAPPING"}, func(c Config) error {
		_, err := ParseModelMapping(c.ModelMapping)
		return err
	}},
	{[]string{"MODEL_GROUPS"}, func(c Config) error {
		_, err := ParseModelGroups(c.ModelGroups)
		return err
	}},
	{[]string{"MODEL_CHANNELS"}, func(c Config) error {
		_, err := ParseModelChannels(c.ModelChannels)
		return err
	}},
	{[]string{"MODEL_ACCOUNTS"}, func(c Config) error {
		_, err := ParseModelAccounts(c.ModelAccounts)
		return err
	}},
	{[]string{"API_KEY_ACCOUNTS"}, func(c Config) error {
		_, err := ParseAPIKeyAccounts(c.APIKeyAccounts, c.ProxyAPIKey)
		return err
	}},
	{[]string{"WAA_BACKEND"}, func(c Config) error {
		if c.WAABackend != WAABackendCamoufox && c.WAABackend != WAABackendSpiderMonkey {
			return fmt.Errorf("WAA_BACKEND 必须是 camoufox 或 spidermonkey")
		}
		return nil
	}},
	{[]string{"CAMOUFOX_BROWSER_MODE"}, func(c Config) error {
		if c.CamoufoxBrowserMode != CamoufoxBrowserModeIsolated && c.CamoufoxBrowserMode != CamoufoxBrowserModeShared {
			return fmt.Errorf("CAMOUFOX_BROWSER_MODE 必须是 isolated 或 shared")
		}
		return nil
	}},
	{[]string{"FIRST_EVENT_HEDGE"}, func(c Config) error {
		_, _, err := ParseFirstEventHedge(c.FirstEventHedge)
		return err
	}},
	{[]string{"FIRST_EVENT_TIMEOUT"}, func(c Config) error {
		_, err := ParseFirstEventTimeout(c.FirstEventTimeout)
		return err
	}},
	{[]string{"MEDIA_OUTPUT"}, func(c Config) error {
		if c.MediaOutput != MediaOutputInline && c.MediaOutput != MediaOutputURL {
			return fmt.Errorf("MEDIA_OUTPUT 必须是 inline 或 url")
		}
		return nil
	}},
	{[]string{"YOUTUBE_LINKS_PROCESSING"}, func(c Config) error {
		if c.YouTubeLinksProcessing != YouTubeLinksProcessingDefault && c.YouTubeLinksProcessing != YouTubeLinksProcessingAgentic {
			return fmt.Errorf("YOUTUBE_LINKS_PROCESSING 必须是 default 或 agentic")
		}
		return nil
	}},
	{[]string{"OUTPUT_CONTINUATION_STEP"}, func(c Config) error {
		if c.OutputContinuationStep < 1 || c.OutputContinuationStep > MaxOutputContinuationStep {
			return fmt.Errorf("OUTPUT_CONTINUATION_STEP 必须是 1 到 %d 的整数", MaxOutputContinuationStep)
		}
		return nil
	}},
	{[]string{"USER_MESSAGE_REWRITE"}, func(c Config) error {
		switch c.UserMessageRewrite {
		case UserMessageRewriteOff, UserMessageRewriteTraditional, UserMessageRewriteMartian:
			return nil
		default:
			return fmt.Errorf("USER_MESSAGE_REWRITE 必须是 off、traditional 或 martian")
		}
	}},
	{[]string{"BUILD_CHAT_PROTOCOL"}, func(c Config) error {
		switch c.BuildChatProtocol {
		case BuildChatProtocolAuto, BuildChatProtocolAgency, BuildChatProtocolLegacy:
			return nil
		default:
			return fmt.Errorf("BUILD_CHAT_PROTOCOL 必须是 auto、agency 或 legacy")
		}
	}},
	{[]string{"MEDIA_BASE_URL"}, func(c Config) error {
		if c.MediaBaseURL == "" {
			return nil
		}
		base, err := url.Parse(c.MediaBaseURL)
		if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
			return fmt.Errorf("MEDIA_BASE_URL 必须是 http 或 https 地址")
		}
		return nil
	}},
	{[]string{"LOG_MAX_TOTAL_MB"}, func(c Config) error {
		if c.LogMaxTotalMB < 2*LogFileMB {
			return fmt.Errorf("LOG_MAX_TOTAL_MB 不能小于 %d", 2*LogFileMB)
		}
		return nil
	}},
	{[]string{"ANTIGRAVITY_MITM_LISTEN"}, func(c Config) error {
		return validateListenAddr("ANTIGRAVITY_MITM_LISTEN", c.AntigravityMITMListen)
	}},
	{[]string{"ANTIGRAVITY_MITM_DIR"}, func(c Config) error {
		if strings.TrimSpace(c.AntigravityMITMDir) == "" {
			return fmt.Errorf("ANTIGRAVITY_MITM_DIR 不能为空")
		}
		return nil
	}},
	{[]string{"TOKEN_SAVER_CONFIG"}, func(c Config) error {
		if strings.TrimSpace(c.TokenSaverConfig) == "" {
			return fmt.Errorf("TOKEN_SAVER_CONFIG 不能为空")
		}
		return nil
	}},
}
