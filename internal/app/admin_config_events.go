package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

func (admin *runtimeAdmin) RuntimeConfig(context.Context) (api.RuntimeConfig, error) {
	cfg, err := config.Load(admin.configPath)
	if err != nil {
		return api.RuntimeConfig{}, err
	}
	value := runtimeConfigDTO(cfg)
	value.ActiveProxy = admin.currentActiveProxy()
	value.ProxyPool = admin.proxyPoolStatus()
	return value, nil
}

// UpdateRuntimeConfig 校验并持久化 .env，随后立即热应用账户路由选择并推送目录快照
// 其余热更项由 runtimeManager 应用，生效时机见 docs/development.md「配置、账户和持久状态」
func (admin *runtimeAdmin) UpdateRuntimeConfig(_ context.Context, value api.RuntimeConfig) (api.RuntimeConfig, error) {
	saved, err := config.Load(admin.configPath)
	if err != nil {
		return api.RuntimeConfig{}, err
	}
	password := saved.AdminPassword
	if value.AdminPassword != nil {
		password = *value.AdminPassword
	}
	initTimeout, err := time.ParseDuration(value.InitTimeout)
	if err != nil {
		return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("INIT_TIMEOUT 无效: %w", err))
	}
	requestTimeout, err := time.ParseDuration(value.RequestTimeout)
	if err != nil {
		return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("REQUEST_TIMEOUT 无效: %w", err))
	}
	buildChatProtocol := strings.ToLower(strings.TrimSpace(value.BuildChatProtocol))
	if buildChatProtocol == "" {
		buildChatProtocol = saved.BuildChatProtocol
	}
	camoufoxBrowserMode := strings.ToLower(strings.TrimSpace(value.CamoufoxBrowserMode))
	if camoufoxBrowserMode == "" {
		camoufoxBrowserMode = saved.CamoufoxBrowserMode
	}
	camoufoxPath := strings.TrimSpace(value.CamoufoxPath)
	camoufoxVersion := strings.TrimSpace(value.CamoufoxVersion)
	if camoufoxVersion != "" {
		if _, err := camoufoxnative.ValidateReleaseVersion(camoufoxVersion); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(err)
		}
	}
	if camoufoxPath != "" {
		if _, _, err := camoufoxnative.ValidateExecutablePath(camoufoxPath); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("CAMOUFOX_PATH: %w", err))
		}
	}
	cfg := config.Config{
		AutoStart:      value.AutoStart,
		HideDockIcon:   value.HideDockIcon,
		RequestBodyLog: value.RequestBodyLog,
		LogFile:        value.LogFile, LogMaxTotalMB: value.LogMaxTotalMB,
		AdminAuthEnabled: value.AdminAuthEnabled, AdminUsername: strings.TrimSpace(value.AdminUsername), AdminPassword: password,
		BuildNativeNonstream: value.BuildNativeNonstream,
		NonstreamKeepalive:   value.NonstreamKeepalive, FakeStream: value.FakeStream, YouTubeLinks: value.YouTubeLinks, YouTubeLinksProcessing: strings.ToLower(strings.TrimSpace(value.YouTubeLinksProcessing)),
		SearchModelAliases: value.SearchModelAliases, DiscoverHiddenModels: value.DiscoverHiddenModels, GoogleSearch: value.GoogleSearch, StripThoughtSignatures: value.StripThoughtSignatures,
		ContinuationRewrite: value.ContinuationRewrite, ContinuationPrompt: strings.TrimSpace(value.ContinuationPrompt), OutputContinuationStep: value.OutputContinuationStep,
		ReplyTool: value.ReplyTool, UserMessageRewrite: strings.ToLower(strings.TrimSpace(value.UserMessageRewrite)), ThinkingGuard: value.ThinkingGuard,
		FirstEventHedge: strings.ToLower(strings.TrimSpace(value.FirstEventHedge)), FirstEventHedgeModels: strings.TrimSpace(value.FirstEventHedgeModels), FirstEventTimeout: strings.ToLower(strings.TrimSpace(value.FirstEventTimeout)), AuthStates: value.AuthStates, ListenAddr: value.ListenAddr, PreviewListenAddr: value.PreviewListenAddr,
		ProxyAPIKey: value.APIKey, Proxy: value.Proxy, InitTimeout: initTimeout, RequestTimeout: requestTimeout,
		WarmWorkerLimit: value.WarmWorkerLimit, MaxActiveWorkers: value.MaxActiveWorkers,
		WarmStartupConcurrency: value.WarmStartupConcurrency,
		PerAccountConcurrency:  value.PerAccountConcurrency,
		RoutingStrategy:        value.RoutingStrategy,
		AccountOrder:           strings.TrimSpace(value.AccountOrder),
		MaxAccountSwitches:     value.MaxAccountSwitches,
		AccountSwitchInterval:  strings.ToLower(strings.TrimSpace(value.AccountSwitchInterval)),
		MaxQuotaSwitches:       strings.ToLower(strings.TrimSpace(value.MaxQuotaSwitches)),
		MaxHighDemandSwitches:  strings.ToLower(strings.TrimSpace(value.MaxHighDemandSwitches)),
		FileSharing:            value.FileSharing,
		FileSharingUploads:     value.FileSharingUploads,
		FileSharingVideos:      value.FileSharingVideos,
		UpstreamChannels:       value.UpstreamChannels,
		ModelMapping:           strings.TrimSpace(value.ModelMapping),
		ModelGroups:            strings.TrimSpace(value.ModelGroups),
		ModelChannels:          strings.TrimSpace(value.ModelChannels),
		ModelAccounts:          strings.TrimSpace(value.ModelAccounts),
		APIKeyAccounts:         strings.TrimSpace(value.APIKeyAccounts),
		WAABackend:             value.WAABackend,
		CamoufoxHeaded:         value.CamoufoxHeaded,
		CamoufoxBrowserMode:    camoufoxBrowserMode,
		CamoufoxPath:           camoufoxPath,
		CamoufoxVersion:        camoufoxVersion,
		MediaOutput:            strings.ToLower(strings.TrimSpace(value.MediaOutput)),
		MediaBaseURL:           strings.TrimSpace(value.MediaBaseURL),
		BuildChatModels:        value.BuildChatModels, BuildChatProtocol: buildChatProtocol, HideModels: strings.TrimSpace(value.HideModels),
		GenerateContentAccounts: strings.TrimSpace(value.GenerateContentAccounts), SillyTavernAPIKeys: strings.TrimSpace(value.SillyTavernAPIKeys),
		BuildChatAccounts:                 strings.TrimSpace(value.BuildChatAccounts),
		AntigravityMITMEnabled:            saved.AntigravityMITMEnabled,
		AntigravityMITMListen:             saved.AntigravityMITMListen,
		AntigravityMITMDir:                saved.AntigravityMITMDir,
		AntigravityMITMHostsAuto:          saved.AntigravityMITMHostsAuto,
		AntigravityMITMFailsafe:           saved.AntigravityMITMFailsafe,
		AntigravityMITMFailsafe429:        saved.AntigravityMITMFailsafe429,
		AntigravityMITMBypass:             saved.AntigravityMITMBypass,
		AntigravityMITMHideNative:         saved.AntigravityMITMHideNative,
		AntigravityMITMInsecureUpstream:   saved.AntigravityMITMInsecureUpstream,
		AntigravityMITMOverrideIDEVersion: saved.AntigravityMITMOverrideIDEVersion,
		AntigravityMITMHoldMs:             saved.AntigravityMITMHoldMs,
		TokenSaverEnabled:                 saved.TokenSaverEnabled,
		TokenSaverPublicAPI:               saved.TokenSaverPublicAPI,
		TokenSaverConfig:                  saved.TokenSaverConfig,
	}.KeepEnvironment(saved)
	if err := cfg.Validate(); err != nil {
		return api.RuntimeConfig{}, invalidConfigError(err)
	}
	if err := cfg.Save(admin.configPath); err != nil {
		return api.RuntimeConfig{}, err
	}
	admin.ApplyAccountSelection(cfg)
	admin.requests.log("service", "INFO", "服务配置已保存")
	models, _ := admin.CatalogModels(context.Background())
	admin.requests.publish(api.AdminEvent{Type: "models", Data: map[string]any{"models": models}})
	value = runtimeConfigDTO(cfg)
	value.ActiveProxy = admin.currentActiveProxy()
	value.ProxyPool = admin.proxyPoolStatus()
	return value, nil
}

// ApplyAccountSelection 让 cfg 中的账户选择策略、账户顺序与模型限定的通道和账户作用于之后的选号
func (admin *runtimeAdmin) ApplyAccountSelection(cfg config.Config) {
	admin.pool.SetRoutingStrategy(cfg.RoutingStrategy)
	admin.pool.SetAccountOrder(accountOrder(cfg.AccountOrder))
	admin.pool.SetModelChannels(modelChannels(cfg.ModelChannels))
	admin.pool.SetModelAccounts(modelAccounts(cfg.ModelAccounts))
}

func (admin *runtimeAdmin) Cooldowns(context.Context) ([]api.AdminCooldown, error) {
	statuses := admin.pool.Status()
	cooldowns := make([]api.AdminCooldown, 0)
	now := time.Now()
	for _, account := range statuses {
		models := make(map[string]struct{}, len(account.Models))
		for _, modelID := range account.Models {
			models[modelID] = struct{}{}
		}
		effective := make(map[string]aistudio.CooldownState)
		scopes := make(map[string]string)
		if global, ok := account.Cooldowns["*"]; ok && global.Active(now) {
			for modelID := range models {
				effective[modelID] = global
				scopes[modelID] = "*"
			}
		}
		for key, cooldown := range account.Cooldowns {
			if key == "*" || !cooldown.Active(now) {
				continue
			}
			if key == aistudio.SearchCooldownScope {
				effective[key] = cooldown
				scopes[key] = key
				continue
			}
			modelID, build := strings.CutPrefix(key, string(aistudio.ChannelBuild)+":")
			if _, ok := models[modelID]; !ok && !build {
				continue
			}
			if current, ok := effective[key]; !ok || cooldown.Until.After(current.Until) {
				effective[key] = cooldown
				scopes[key] = key
			}
		}
		modelIDs := make([]string, 0, len(effective))
		for modelID := range effective {
			modelIDs = append(modelIDs, modelID)
		}
		sort.Strings(modelIDs)
		for _, key := range modelIDs {
			cooldown := effective[key]
			channel := string(aistudio.ChannelPlayground)
			modelID, build := strings.CutPrefix(key, string(aistudio.ChannelBuild)+":")
			if key == aistudio.SearchCooldownScope {
				channel = aistudio.SearchCooldownScope
			} else if build {
				channel = string(aistudio.ChannelBuild)
			} else if admin.pool.AssistantModel(modelID) {
				channel = string(aistudio.ChannelAssistant)
			}
			cooldowns = append(cooldowns, api.AdminCooldown{
				AccountID: account.ID, AccountLabel: account.Label, Channel: channel,
				ModelID: modelID, Scope: scopes[key], Until: cooldown.Until, Reason: cooldown.Reason,
			})
		}
	}
	return cooldowns, nil
}

// ClearCooldown 手动清除账户在一个作用域上的冷却，并推送新的冷却列表与账户状态
func (admin *runtimeAdmin) ClearCooldown(ctx context.Context, accountID string, scope string) error {
	account, err := admin.account(accountID)
	if err != nil {
		return err
	}
	if err := admin.pool.ClearCooldown(accountID, scope); err != nil {
		return err
	}
	admin.requests.log(account.Label, "INFO", "冷却已手动清除", "scope", scope)
	cooldowns, _ := admin.Cooldowns(ctx)
	admin.requests.publish(api.AdminEvent{Type: "cooldowns", Data: cooldowns})
	admin.requests.publishAccounts(admin.pool, admin.store)
	return nil
}

func (admin *runtimeAdmin) Requests(context.Context) ([]api.AdminRequest, error) {
	return admin.requests.list(), nil
}

func (admin *runtimeAdmin) CancelRequest(_ context.Context, id string) error {
	return admin.requests.cancel(id)
}

// adminEventSource 提供管理事件流的当前快照
type adminEventSource interface {
	CatalogModels(context.Context) ([]aistudio.Model, error)
	Status(context.Context) (api.AdminStatus, error)
	Accounts(context.Context) ([]api.AdminAccount, error)
	// AccountsChanged 返回账户的租约或状态下一次变化时关闭的通道
	AccountsChanged() <-chan struct{}
	Cooldowns(context.Context) ([]api.AdminCooldown, error)
}

// AccountsChanged 返回账户池的租约或状态下一次变化时关闭的通道
func (admin *runtimeAdmin) AccountsChanged() <-chan struct{} {
	return admin.pool.Changed()
}

// CatalogModels 返回当前运行时完整目录与各模型可用通道
func (admin *runtimeAdmin) CatalogModels(ctx context.Context) ([]aistudio.Model, error) {
	return admin.service.catalogModels(), nil
}

// openAdminEvents 创建绑定进程生命周期的管理事件流，按内容去重并合并高频请求引起的快照刷新
// 初始快照顺序与去重规则见 docs/logging.md「管理事件流」
func openAdminEvents(
	ctx context.Context,
	lifecycle context.Context,
	requests *requestRegistry,
	source adminEventSource,
) (<-chan api.AdminEvent, error) {
	eventCtx, cancel := context.WithCancel(ctx)
	stopLifecycle := context.AfterFunc(lifecycle, cancel)
	subscriber := requests.subscribe(eventCtx)
	models, err := source.CatalogModels(eventCtx)
	if err != nil {
		stopLifecycle()
		cancel()
		return nil, err
	}
	status, err := source.Status(eventCtx)
	if err != nil {
		stopLifecycle()
		cancel()
		return nil, err
	}
	changed := source.AccountsChanged()
	accounts, err := source.Accounts(eventCtx)
	if err != nil {
		stopLifecycle()
		cancel()
		return nil, err
	}
	cooldowns, err := source.Cooldowns(eventCtx)
	if err != nil {
		stopLifecycle()
		cancel()
		return nil, err
	}
	live := requests.activateSubscriber(
		subscriber,
		[]api.AdminEvent{
			{Type: "status", Data: status},
			{Type: "models", Data: map[string]any{"models": models}},
			{Type: "accounts", Data: map[string]any{"accounts": accounts}},
		},
		[]api.AdminEvent{{Type: "cooldowns", Data: cooldowns}},
	)
	events := make(chan api.AdminEvent, 16)
	go func() {
		defer stopLifecycle()
		defer cancel()
		defer close(events)
		var refreshTimer *time.Timer
		var refresh <-chan time.Time
		refreshAccounts := false
		refreshCooldowns := false
		defer func() {
			if refreshTimer != nil {
				refreshTimer.Stop()
			}
		}()
		// sent 是本连接各类快照最近一次发出的内容，内容相同的快照跳过发送，状态快照不比较生成时刻
		sent := map[string][]byte{}
		send := func(event api.AdminEvent) bool {
			switch event.Type {
			case "status", "models", "accounts", "cooldowns":
				data := event.Data
				isStatus := false
				if status, ok := data.(api.AdminStatus); ok {
					status.Time = time.Time{}
					data = status
					isStatus = true
				}
				encoded, err := json.Marshal(data)
				if err == nil && bytes.Equal(encoded, sent[event.Type]) {
					return true
				}
				sent[event.Type] = encoded
				if err == nil && !isStatus {
					event.Data = json.RawMessage(encoded)
				}
			}
			select {
			case events <- event:
				return true
			case <-eventCtx.Done():
				return false
			}
		}
		// scheduleRefresh 在 adminRequestRefreshLatency 后推送一次快照，已排定时沿用
		scheduleRefresh := func() {
			if refresh != nil {
				return
			}
			if refreshTimer == nil {
				refreshTimer = time.NewTimer(adminRequestRefreshLatency)
			} else {
				refreshTimer.Reset(adminRequestRefreshLatency)
			}
			refresh = refreshTimer.C
		}
		// seen 是本连接各活动请求最近一次的状态与执行账户，只有输出时刻变化的请求事件不刷新快照
		seen := map[string][2]string{}
		scheduleRequestRefresh := func(event api.AdminEvent) {
			request := event.Data.(api.AdminRequest)
			current := [2]string{request.State, request.AccountID}
			if seen[request.ID] == current {
				return
			}
			if request.State == "queued" || request.State == "running" {
				seen[request.ID] = current
			} else {
				delete(seen, request.ID)
			}
			if request.State != "queued" {
				refreshAccounts = true
			}
			if request.State != "queued" && request.State != "running" {
				refreshCooldowns = true
			}
			scheduleRefresh()
		}
		syncChanged := func() {
			if current := source.AccountsChanged(); current != changed {
				changed = current
				refreshAccounts = true
				scheduleRefresh()
			}
		}
		for {
			select {
			case <-changed:
				syncChanged()
			case event, ok := <-live:
				if !ok {
					return
				}
				if !send(event) {
					return
				}
				switch event.Type {
				case "request":
					scheduleRequestRefresh(event)
				case "status", "accounts", "models":
					syncChanged()
				}
			case <-refresh:
				refresh = nil
				accountsChanged := refreshAccounts
				cooldownsChanged := refreshCooldowns
				refreshAccounts = false
				refreshCooldowns = false
				updates, err := adminRequestStateUpdates(eventCtx, source, accountsChanged, cooldownsChanged)
				if err != nil {
					return
				}
				for _, update := range updates {
					if !send(update) {
						return
					}
				}
			case <-eventCtx.Done():
				return
			}
		}
	}()
	return events, nil
}

// adminRequestStateUpdates 合并请求状态引起的管理页快照变化
func adminRequestStateUpdates(
	ctx context.Context,
	source adminEventSource,
	accountsChanged bool,
	cooldownsChanged bool,
) ([]api.AdminEvent, error) {
	status, err := source.Status(ctx)
	if err != nil {
		return nil, err
	}
	updates := []api.AdminEvent{{Type: "status", Data: status}}
	if accountsChanged {
		accounts, accountsErr := source.Accounts(ctx)
		if accountsErr != nil {
			return nil, accountsErr
		}
		updates = append(updates, api.AdminEvent{Type: "accounts", Data: map[string]any{"accounts": accounts}})
	}
	if cooldownsChanged {
		cooldowns, cooldownsErr := source.Cooldowns(ctx)
		if cooldownsErr != nil {
			return nil, cooldownsErr
		}
		updates = append(updates, api.AdminEvent{Type: "cooldowns", Data: cooldowns})
	}
	return updates, nil
}

// version 是编译时写入的版本号
var version string

// managedBy 是编译时写入的更新管理方，非空时在线更新由该分发方负责
var managedBy string

// buildVersion 返回链接时写入的版本号，没有时读取 Go 构建信息
func buildVersion() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(devel)"
	}
	return info.Main.Version
}

func runtimeConfigDTO(cfg config.Config) api.RuntimeConfig {
	dto := api.RuntimeConfig{
		AutoStart:      cfg.AutoStart,
		HideDockIcon:   cfg.HideDockIcon,
		RequestBodyLog: cfg.RequestBodyLog,
		LogFile:        cfg.LogFile, LogMaxTotalMB: cfg.LogMaxTotalMB,
		AdminAuthEnabled: cfg.AdminAuthEnabled, AdminUsername: cfg.AdminUsername,
		AdminPasswordSet: cfg.AdminPassword != "", SavedAdminPassword: cfg.AdminPassword,
		BuildNativeNonstream: cfg.BuildNativeNonstream,
		NonstreamKeepalive:   cfg.NonstreamKeepalive, FakeStream: cfg.FakeStream, YouTubeLinks: cfg.YouTubeLinks, YouTubeLinksProcessing: cfg.YouTubeLinksProcessing,
		SearchModelAliases: cfg.SearchModelAliases, DiscoverHiddenModels: cfg.DiscoverHiddenModels, GoogleSearch: cfg.GoogleSearch, StripThoughtSignatures: cfg.StripThoughtSignatures,
		ContinuationRewrite: cfg.ContinuationRewrite, ContinuationPrompt: cfg.ContinuationPrompt, OutputContinuationStep: cfg.OutputContinuationStep,
		ReplyTool: cfg.ReplyTool, UserMessageRewrite: cfg.UserMessageRewrite, ThinkingGuard: cfg.ThinkingGuard,
		FirstEventHedge: cfg.FirstEventHedge, FirstEventHedgeModels: cfg.FirstEventHedgeModels, FirstEventTimeout: cfg.FirstEventTimeout, AuthStates: cfg.AuthStates, ListenAddr: cfg.ListenAddr, APIKey: cfg.ProxyAPIKey,
		ActiveListenAddr:  cfg.ListenAddr,
		PreviewListenAddr: cfg.PreviewListenAddr, ActivePreviewListenAddr: cfg.PreviewListenAddr,
		Proxy: cfg.Proxy, InitTimeout: cfg.InitTimeout.String(), RequestTimeout: cfg.RequestTimeout.String(),
		WarmWorkerLimit: cfg.WarmWorkerLimit, MaxActiveWorkers: cfg.MaxActiveWorkers,
		WarmStartupConcurrency:   cfg.WarmStartupConcurrency,
		PerAccountConcurrency:    cfg.PerAccountConcurrency,
		RoutingStrategy:          cfg.RoutingStrategy,
		AccountOrder:             cfg.AccountOrder,
		MaxAccountSwitches:       cfg.MaxAccountSwitches,
		AccountSwitchInterval:    cfg.AccountSwitchInterval,
		MaxQuotaSwitches:         cfg.MaxQuotaSwitches,
		MaxHighDemandSwitches:    cfg.MaxHighDemandSwitches,
		FileSharing:              cfg.FileSharing,
		FileSharingUploads:       cfg.FileSharingUploads,
		FileSharingVideos:        cfg.FileSharingVideos,
		UpstreamChannels:         cfg.UpstreamChannels,
		ModelMapping:             cfg.ModelMapping,
		ModelGroups:              cfg.ModelGroups,
		ModelChannels:            cfg.ModelChannels,
		ModelAccounts:            cfg.ModelAccounts,
		APIKeyAccounts:           cfg.APIKeyAccounts,
		WAABackend:               cfg.WAABackend,
		CamoufoxHeaded:           cfg.CamoufoxHeaded,
		CamoufoxBrowserMode:      cfg.CamoufoxBrowserMode,
		CamoufoxPath:             cfg.CamoufoxPath,
		CamoufoxVersion:          cfg.CamoufoxVersion,
		CamoufoxBuiltinVersion:   camoufoxnative.BuiltinVersion(),
		CamoufoxFirefoxMajor:     camoufoxnative.FirefoxMajor(),
		CamoufoxDisplayAvailable: camoufoxHasDisplay(),
		MediaOutput:              cfg.MediaOutput,
		MediaBaseURL:             cfg.MediaBaseURL,
		Environment:              append([]string{}, cfg.Environment...),
		Invalid:                  invalidConfigDTO(cfg.Invalid),
		BuildChatModels:          cfg.BuildChatModels, BuildChatProtocol: cfg.BuildChatProtocol, HideModels: cfg.HideModels,
		GenerateContentAccounts: cfg.GenerateContentAccounts, SillyTavernAPIKeys: cfg.SillyTavernAPIKeys,
		BuildChatAccounts: cfg.BuildChatAccounts,
	}
	if build, ok := camoufoxnative.ResolveBuildNotice(); ok {
		dto.CamoufoxActiveVersion = build.Version
		dto.CamoufoxVersionWarning = build.Warning
		dto.CamoufoxUnavailableFeatures = build.UnavailableFeatures
	}
	return dto
}

func invalidConfigDTO(values []config.InvalidValue) []api.InvalidConfigValue {
	result := make([]api.InvalidConfigValue, 0, len(values))
	for _, value := range values {
		result = append(result, api.InvalidConfigValue{Key: value.Key, Value: value.Value, Reason: value.Reason})
	}
	return result
}

var _ generationAdmin = (*runtimeAdmin)(nil)
