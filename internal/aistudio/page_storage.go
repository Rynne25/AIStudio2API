package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pageStorage 是 SpiderMonkey 页面写入并落盘的 localStorage 项
// mu 保护 items、dirty、writing 与 done；writeLoop 在锁外执行原子写盘
type pageStorage struct {
	mu      sync.Mutex
	path    string
	items   map[string]string
	dirty   bool
	writing bool
	done    chan struct{}
}

// pageStorageRegistry 按规范化后的存储路径在同账户多个页面间共享同一 *pageStorage 实例（受 pageStorageRegistryMu 保护）
var (
	pageStorageRegistryMu sync.Mutex
	pageStorageRegistry   = map[string]*pageStorage{}
)

// loadPageStorage 读取或复用账户目录中页面写入的 localStorage 项，文件不存在时为空
func loadPageStorage(storageStatePath string) (*pageStorage, error) {
	target := filepath.Clean(filepath.Join(filepath.Dir(storageStatePath), pageStorageFile))
	pageStorageRegistryMu.Lock()
	defer pageStorageRegistryMu.Unlock()
	if existing, ok := pageStorageRegistry[target]; ok {
		return existing, nil
	}
	storage := &pageStorage{path: target, items: map[string]string{}}
	data, err := os.ReadFile(storage.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("读取页面 localStorage: %w", err)
	}
	if err == nil {
		if err := json.Unmarshal(data, &storage.items); err != nil {
			return nil, fmt.Errorf("解析页面 localStorage: %w", err)
		}
	}
	pageStorageRegistry[target] = storage
	return storage, nil
}

// snapshot 返回当前 localStorage 项的浅拷贝
func (storage *pageStorage) snapshot() map[string]string {
	storage.mu.Lock()
	defer storage.mu.Unlock()
	return maps.Clone(storage.items)
}

// updateAsync 持 mu 执行 mutate 合并更新，有变更时触发后台串行落盘，返回更新后的浅拷贝
func (storage *pageStorage) updateAsync(mutate func(items map[string]string) bool) map[string]string {
	storage.mu.Lock()
	changed := mutate(storage.items)
	snap := maps.Clone(storage.items)
	if changed && storage.path != "" {
		storage.dirty = true
		if !storage.writing {
			storage.writing = true
			storage.done = make(chan struct{})
			go storage.writeLoop()
		}
	}
	storage.mu.Unlock()
	return snap
}

func (storage *pageStorage) writeLoop() {
	for {
		storage.mu.Lock()
		if !storage.dirty {
			storage.writing = false
			close(storage.done)
			storage.mu.Unlock()
			return
		}
		storage.dirty = false
		data, err := json.Marshal(storage.items)
		storage.mu.Unlock()
		if err == nil {
			_ = atomicWriteExistingDirFile(storage.path, data, 0o600)
		}
	}
}

// flush 等待在途的后台落盘完成
func (storage *pageStorage) flush() {
	if storage == nil {
		return
	}
	for {
		storage.mu.Lock()
		if !storage.writing {
			storage.mu.Unlock()
			return
		}
		done := storage.done
		storage.mu.Unlock()
		<-done
	}
}

// fullModelName 返回带 models/ 前缀的模型名，空串返回空串
func fullModelName(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	return "models/" + strings.TrimPrefix(model, "models/")
}

// defaultUserPreference 返回官网新对话页临时对话模式（_.Uz）的默认用户偏好字段
func defaultUserPreference(defaultModel string) map[string]any {
	pref := map[string]any{
		"isAdvancedOpen":                       false,
		"isSafetySettingsOpen":                 false,
		"areToolsOpen":                         true,
		"autocompleteEnabled":                  true,
		"autosaveEnabled":                      false,
		"hasShownDrivePermissionDialog":        false,
		"hasDismissedDrivePermissionNudge":     false,
		"drawingColor":                         nil,
		"pinnedApplets":                        []any{},
		"lastUsedCloudRunDeploymentProjectId":  "",
		"hasSeenImageGenerationOnboarding":     false,
		"hasCompletedBuildTour":                false,
		"hasSeenArenaTabSwitchHint":            false,
		"hasSeenShareConfirmationDialog":       false,
		"designModeVersion":                    "focus_mode",
		"enterKeyBehavior":                     2,
		"theme":                                "system",
		"chatLayout":                           "bubble",
		"bidiOutputFormat":                     3,
		"codeAssistantMode":                    "DEFAULT",
		"codeAssistantModel":                   "default",
		"codeAssistantNotifications":           "default",
		"codeAssistantShowSuggestions":         true,
		"codeAssistantShowThoughtsAfterTurn":   false,
		"codeAssistantThinkingLevel":           "high",
		"isSystemInstructionsOpen":             true,
		"appletCustomSystemInstructions":       "",
		"getCodeLanguage":                      "Python",
		"getCodeHistoryToggle":                 false,
		"hasAcceptedContributorPromoDialog":    false,
		"enableSearchAsATool":                  true,
		"selectedSystemInstructionsConfigName": nil,
		"selectedFramework":                    0,
		"thinkingBudgetsByModel":               map[string]any{},
		"lastVisitedRouteToRedirectTo":         "prompts/new_chat",
		"buildDevModeEnabled":                  false,
		"buildMobileDevModeEnabled":            false,
		"buildMobileShowStatusBar":             false,
		"buildShowModelAndThinkingOnStartPage": false,
		"onboardingIntents":                    []any{},
		"audioDevice":                          "default",
		"dismissedPublishZeroStateApplets":     []any{},
		"monacoEditorTextWrap":                 false,
		"monacoEditorFontLigatures":            true,
		"monacoEditorMinimap":                  false,
		"monacoEditorFolding":                  false,
		"monacoEditorLineNumbers":              true,
		"monacoEditorStickyScrollEnabled":      true,
		"monacoEditorGuidesIndentation":        true,
	}
	if defaultModel != "" {
		full := fullModelName(defaultModel)
		pref["promptModel"] = full
		pref["_promptModelOverride"] = full
	}
	return pref
}

// syncUserPreference 按官网 dGb 与临时对话页逻辑合并 aiStudioUserPreference 与默认模型开关 45863024
// 返回编码后的 JSON 与选出的 promptModel（models/<ID>）
func syncUserPreference(raw string, defaultModel string) (string, string) {
	defaultFull := fullModelName(defaultModel)
	existing := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &existing)
	}
	merged := defaultUserPreference(defaultFull)
	for key, value := range existing {
		merged[key] = value
	}
	override, _ := existing["_promptModelOverride"].(string)
	savedPrompt, _ := existing["promptModel"].(string)
	promptModel := fullModelName(savedPrompt)
	if defaultFull != "" {
		if fullModelName(override) != defaultFull || promptModel == "" {
			promptModel = defaultFull
		}
		merged["_promptModelOverride"] = defaultFull
	}
	if promptModel != "" {
		merged["promptModel"] = promptModel
	}
	merged["autosaveEnabled"] = false
	merged["lastVisitedRouteToRedirectTo"] = "prompts/new_chat"
	encoded, err := json.Marshal(merged)
	if err != nil {
		return raw, promptModel
	}
	return string(encoded), promptModel
}

// withPromptModel 更新 aiStudioUserPreference 中的 promptModel，保留已有 _promptModelOverride 与其余字段
func withPromptModel(raw string, model string) string {
	full := fullModelName(model)
	if full == "" {
		return raw
	}
	existing := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &existing)
	}
	merged := defaultUserPreference("")
	for key, value := range existing {
		merged[key] = value
	}
	merged["promptModel"] = full
	merged["autosaveEnabled"] = false
	merged["lastVisitedRouteToRedirectTo"] = "prompts/new_chat"
	encoded, err := json.Marshal(merged)
	if err != nil {
		return raw
	}
	return string(encoded)
}

// updatePickedModelPreference 按官网模型选择器选中 model 后的规则更新 aiStudioUserPreference
// 写入 promptModel、lastSelectedModelCategory 与 _promptModelOverride
func updatePickedModelPreference(raw string, model string, defaultModel string, featured bool) string {
	defaultFull := fullModelName(defaultModel)
	modelFull := fullModelName(model)
	existing := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &existing)
	}
	merged := defaultUserPreference(defaultFull)
	for key, value := range existing {
		merged[key] = value
	}
	if modelFull != "" {
		merged["promptModel"] = modelFull
	}
	if featured {
		merged["lastSelectedModelCategory"] = featuredTab
	} else {
		merged["lastSelectedModelCategory"] = "All"
	}
	if defaultFull != "" {
		merged["_promptModelOverride"] = defaultFull
	}
	merged["autosaveEnabled"] = false
	merged["lastVisitedRouteToRedirectTo"] = "prompts/new_chat"
	encoded, err := json.Marshal(merged)
	if err != nil {
		return raw
	}
	return string(encoded)
}

// syncXapTourStorage 按官网 RXb 构造逻辑维护 xap-tour 与 xap-tour-expire（有效期 180 天）
func syncXapTourStorage(storage map[string]string, now time.Time) (string, string) {
	tour := storage[xapTourStorageKey]
	if expireRaw := strings.TrimSpace(storage[xapTourExpireStorageKey]); expireRaw != "" {
		if expireMs, err := strconv.ParseInt(expireRaw, 10, 64); err == nil && expireMs < now.UnixMilli() {
			tour = ""
		}
	}
	return tour, strconv.FormatInt(now.UnixMilli()+xapTourLifetimeMs, 10)
}

// parseActiveModelPromos 从 ListPromos 响应提取未过期的 /prompts/new_chat?model=<ID> 推广模型短名集合
// 0-based 字段 promo[12][0] 为过期 Unix 秒数，promo[4][1] 为目标路由列表
func parseActiveModelPromos(body []byte, now time.Time) map[string]bool {
	var root []json.RawMessage
	if json.Unmarshal(body, &root) != nil || len(root) == 0 {
		return nil
	}
	var promos [][]json.RawMessage
	if json.Unmarshal(root[0], &promos) != nil {
		return nil
	}
	active := map[string]bool{}
	for _, promo := range promos {
		if len(promo) < 5 {
			continue
		}
		if len(promo) > 12 && !isJSONNull(promo[12]) {
			var expire []string
			if json.Unmarshal(promo[12], &expire) == nil && len(expire) > 0 {
				if sec, err := strconv.ParseInt(expire[0], 10, 64); err == nil && sec <= now.Unix() {
					continue
				}
			}
		}
		var target []json.RawMessage
		if json.Unmarshal(promo[4], &target) != nil || len(target) < 2 {
			continue
		}
		var routes []string
		if json.Unmarshal(target[1], &routes) != nil {
			continue
		}
		for _, route := range routes {
			const prefix = "prompts/new_chat?model="
			if modelID, ok := strings.CutPrefix(route, prefix); ok {
				if cut := strings.IndexByte(modelID, '&'); cut >= 0 {
					modelID = modelID[:cut]
				}
				if modelID != "" {
					active[modelID] = true
				}
			}
		}
	}
	return active
}

// syncLocalStorageToVM 将多项 localStorage 更新同步到当前活跃 VM（短暂持 vmMu，不得在持 vmMu 时调用）
func (runtime *goWAARuntime) syncLocalStorageToVM(ctx context.Context, entries map[string]string) {
	runtime.vmMu.Lock()
	vm := runtime.vm
	runtime.vmMu.Unlock()
	if vm == nil {
		return
	}
	for name, value := range entries {
		_ = vm.SetLocalStorage(ctx, name, value)
	}
}

// persistPickedModel 在模型选择器点击后更新 aiStudioUserPreference 与推广关闭标记
// 通过后台任务异步调用 syncLocalStorageToVM（调用方持有 vmMu，不能同步重入）
func (runtime *goWAARuntime) persistPickedModel(ctx context.Context, model string, featured bool) {
	if runtime.storage == nil || model == "" {
		return
	}
	defaultModel := runtime.pageFlags.defaultModel
	shortID := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	isPromo := shortID != "" && runtime.isPromoModel(shortID)
	entries := map[string]string{}
	runtime.storage.updateAsync(func(items map[string]string) bool {
		updated := updatePickedModelPreference(items[userPreferenceStorageKey], model, defaultModel, featured)
		changed := items[userPreferenceStorageKey] != updated
		items[userPreferenceStorageKey] = updated
		entries[userPreferenceStorageKey] = updated
		if isPromo {
			promoKey := tryModelPromoPrefix + shortID
			if items[promoKey] != "true" {
				items[promoKey] = "true"
				changed = true
			}
			entries[promoKey] = "true"
		}
		return changed
	})
	runtime.startBackground(ctx, func(bg context.Context) {
		if bg.Err() == nil {
			runtime.syncLocalStorageToVM(bg, entries)
		}
	})
}

// setPromoModels 记录 ListPromos 返回的未过期推广模型集合，若当前页面模型在集合中则同步写入已关闭推广标记
func (runtime *goWAARuntime) setPromoModels(ctx context.Context, promos map[string]bool) {
	if len(promos) == 0 {
		return
	}
	runtime.promoMu.Lock()
	runtime.promoModels = promos
	runtime.promoMu.Unlock()
	if runtime.storage == nil || runtime.elements == nil {
		return
	}
	shortID := strings.TrimPrefix(runtime.elements.pageModel(), "models/")
	if shortID != "" && promos[shortID] {
		key := tryModelPromoPrefix + shortID
		wrote := false
		runtime.storage.updateAsync(func(items map[string]string) bool {
			if items[key] == "true" {
				return false
			}
			items[key] = "true"
			wrote = true
			return true
		})
		if wrote {
			runtime.syncLocalStorageToVM(ctx, map[string]string{key: "true"})
		}
	}
}

// isPromoModel 判断短模型 ID 是否在本页 ListPromos 返回的未过期推广模型中
func (runtime *goWAARuntime) isPromoModel(shortID string) bool {
	runtime.promoMu.Lock()
	defer runtime.promoMu.Unlock()
	return runtime.promoModels[shortID]
}
