package mitm

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	placeholderRangeStart = 900
	placeholderRangeEnd   = 1649
	placeholderFallStart  = 700
	placeholderFallEnd    = 899
	defaultTagTitle       = "AIStudio"
	defaultMaxTokens      = 1048576
	defaultMaxOutTokens   = 65535
	defaultThinkBudget    = 24576
	minThinkBudget        = 128
	googleIconURL         = "https://www.gstatic.com/lamda/images/gemini_sparkle_v002_d4735304ff6292a690345.svg"
)

var placeholderIDRe = regexp.MustCompile(`^MODEL_PLACEHOLDER_M(\d+)$`)

var defaultSupportedMimeTypes = map[string]bool{
	"text/plain":       true,
	"text/markdown":    true,
	"text/html":        true,
	"text/csv":         true,
	"application/json": true,
	"application/pdf":  true,
	"image/jpeg":       true,
	"image/png":        true,
	"image/webp":       true,
}

// ModelQuota describes live account/quota availability for a local target model.
type ModelQuota struct {
	RemainingFraction float64
	ResetTime         string
}

// QuotaProvider returns live per-model quota availability keyed by local model ID (without "aistudio2api/").
type QuotaProvider func() map[string]ModelQuota

// MutateCatalog removes hidden models, injects enabled custom models, and persists newly allocated placeholders.
func (r *ModelResolver) MutateCatalog(rawJSON []byte) ([]byte, error) {
	return r.MutateCatalogWithQuotas(rawJSON, nil)
}

// MutateCatalogWithQuotas behaves like MutateCatalog while populating each injected model's quotaInfo from quotas.
func (r *ModelResolver) MutateCatalogWithQuotas(rawJSON []byte, quotas map[string]ModelQuota) ([]byte, error) {
	var catalog map[string]any
	if err := json.Unmarshal(rawJSON, &catalog); err != nil {
		return nil, fmt.Errorf("mitm: parse catalog: %w", err)
	}
	if catalog == nil {
		catalog = map[string]any{}
	}

	r.mu.Lock()

	modelsMap, _ := catalog["models"].(map[string]any)
	if modelsMap == nil {
		modelsMap = map[string]any{}
		catalog["models"] = modelsMap
	}
	groupedMap, _ := catalog["groupedModels"].(map[string]any)
	if groupedMap == nil {
		groupedMap = map[string]any{}
		catalog["groupedModels"] = groupedMap
	}

	removeHiddenModels(catalog, modelsMap, groupedMap, r.hiddenModels)

	usedNums := scanUsedPlaceholders(modelsMap)
	usedPlaceholders := make(map[string]string, len(r.placeholders))
	revPlaceholders := make(map[string]string, len(r.placeholders))
	for ph, id := range r.placeholders {
		usedPlaceholders[ph] = id
		revPlaceholders[id] = ph
		if m := placeholderIDRe.FindStringSubmatch(ph); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				usedNums[n] = true
			}
		}
	}

	baseMime := cloneSupportedMimes(modelsMap)
	existingNames := collectDisplayNames(modelsMap)
	hideNative := r.hideNative && hasEnabledCustomModel(r.customModels)
	if hideNative {
		// Keep defaultAgentModelId and upstream MIME metadata intact while hiding native entries.
		clear(modelsMap)
		clear(groupedMap)
		delete(catalog, "agentModelSorts")
		existingNames = map[string]bool{}
	}
	fallbackReset := nextDailyResetUTC(time.Now()).Format(time.RFC3339)

	placeholderDirty := false
	allocPlaceholder := func(modelID string) string {
		if existing, ok := revPlaceholders[modelID]; ok && existing != "" {
			return existing
		}
		num := findFreePlaceholder(usedNums)
		if num < 0 {
			return ""
		}
		usedNums[num] = true
		ph := fmt.Sprintf("MODEL_PLACEHOLDER_M%d", num)
		usedPlaceholders[ph] = modelID
		revPlaceholders[modelID] = ph
		placeholderDirty = true
		return ph
	}

	var injectedIDs []string
	for _, cm := range r.customModels {
		if !cm.Enabled || cm.ID == "" || cm.TargetModel == "" {
			continue
		}
		tag := truncateTag(cm.TagTitle)
		maxTokens := cm.MaxTokens
		if maxTokens <= 0 {
			maxTokens = defaultMaxTokens
		}
		maxOut := cm.MaxOutputTokens
		if maxOut <= 0 {
			maxOut = defaultMaxOutTokens
		}
		budget := cm.ThinkingBudget
		if budget <= 0 {
			budget = defaultThinkBudget
		}
		provider := inferModelProvider(cm.TargetModel)
		mimes := buildMimeTypes(baseMime, cm.SupportsImages)
		quota, hasQuota := resolveModelQuota(cm.TargetModel, quotas, fallbackReset)

		if len(cm.ThinkingLevels) == 0 {
			ph := allocPlaceholder(cm.ID)
			displayName := resolveDisplayName(cm.DisplayName, tag, existingNames)
			modelsMap[cm.ID] = buildCatalogEntry(displayName, cm.SupportsImages, cm.SupportsThinking, budget, 0, maxTokens, maxOut, ph, provider, tag, quota, hasQuota, mimes)
			injectedIDs = append(injectedIDs, cm.ID)
			continue
		}

		var levels []map[string]any
		for _, rawLvl := range cm.ThinkingLevels {
			norm := strings.ToLower(strings.TrimSpace(rawLvl))
			if norm == "extra" {
				norm = "xhigh"
			}
			spec, ok := effortSpecs[norm]
			if !ok {
				continue
			}
			variantID := cm.ID + "-" + spec.suffix
			ph := allocPlaceholder(variantID)
			baseName := cm.DisplayName
			if baseName == "" {
				baseName = cm.ID
			}
			displayName := resolveDisplayName(fmt.Sprintf("%s (%s)", baseName, spec.displayName), tag, existingNames)
			modelsMap[variantID] = buildCatalogEntry(displayName, cm.SupportsImages, true, budget, spec.code, maxTokens, maxOut, ph, provider, tag, quota, hasQuota, mimes)
			injectedIDs = append(injectedIDs, variantID)
			levels = append(levels, map[string]any{
				"thinkingSuffix":      spec.suffix,
				"thinkingDisplayName": spec.displayName,
			})
		}
		if len(levels) > 0 {
			baseName := cm.DisplayName
			if baseName == "" {
				baseName = cm.ID
			}
			groupedMap[cm.ID] = map[string]any{
				"displayName":             baseName,
				"supportedThinkingLevels": levels,
			}
		}
	}

	if len(injectedIDs) > 0 {
		appendAgentModelSorts(catalog, injectedIDs)
		if hideNative {
			curDefault, _ := catalog["defaultAgentModelId"].(string)
			if _, ok := modelsMap[curDefault]; !ok {
				catalog["defaultAgentModelId"] = injectedIDs[0]
			}
		}
	}

	if placeholderDirty {
		r.placeholders = usedPlaceholders
		if r.dir != "" {
			if err := SaveJSONAtomic(filepath.Join(r.dir, placeholderFileName), r.placeholders); err != nil {
				r.mu.Unlock()
				return nil, err
			}
		}
	}
	r.mu.Unlock()

	return json.Marshal(catalog)
}

func nextDailyResetUTC(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.FixedZone("PST", -8*3600)
	}
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc).UTC()
}

func resolveModelQuota(targetModel string, quotas map[string]ModelQuota, fallbackReset string) (ModelQuota, bool) {
	if len(quotas) == 0 {
		return ModelQuota{}, false
	}
	id := strings.TrimSpace(targetModel)
	id = strings.TrimPrefix(id, localPrefix)
	id = strings.TrimPrefix(id, "models/")
	if idx := strings.IndexByte(id, '('); idx >= 0 {
		id = id[:idx]
	}
	id = strings.TrimSpace(id)
	q, ok := quotas[id]
	if !ok {
		return ModelQuota{}, false
	}
	rem := q.RemainingFraction
	if rem < 0 {
		rem = 0
	} else if rem > 1 {
		rem = 1
	}
	reset := q.ResetTime
	if reset == "" {
		reset = fallbackReset
	}
	return ModelQuota{
		RemainingFraction: rem,
		ResetTime:         reset,
	}, true
}

func buildCatalogEntry(displayName string, supportsImages, supportsThinking bool, budget, thinkingLevel, maxTokens, maxOut int, placeholder, provider, tag string, quota ModelQuota, hasQuota bool, mimes map[string]any) map[string]any {
	entry := map[string]any{
		"displayName":        displayName,
		"supportsImages":     supportsImages,
		"supportsThinking":   supportsThinking,
		"thinkingBudget":     budget,
		"minThinkingBudget":  minThinkBudget,
		"recommended":        true,
		"maxTokens":          maxTokens,
		"maxOutputTokens":    maxOut,
		"apiProvider":        "API_PROVIDER_GOOGLE_GEMINI",
		"modelProvider":      provider,
		"tagTitle":           tag,
		"supportedMimeTypes": mimes,
		"creditMultiplier":   1,
	}
	if hasQuota {
		entry["quotaInfo"] = map[string]any{
			"remainingFraction": quota.RemainingFraction,
			"resetTime":         quota.ResetTime,
		}
	}
	if thinkingLevel > 0 {
		entry["thinkingLevel"] = thinkingLevel
	}
	if placeholder != "" {
		entry["model"] = placeholder
		entry["modelOrAlias"] = map[string]any{"model": placeholder}
	}
	if provider == "MODEL_PROVIDER_GOOGLE" {
		entry["iconDetails"] = map[string]any{"url": googleIconURL}
	}
	return entry
}

func removeHiddenModels(catalog, modelsMap, groupedMap map[string]any, hidden []string) {
	if len(hidden) == 0 {
		return
	}
	hiddenSet := make(map[string]struct{}, len(hidden)*6)
	suffixes := []string{"low", "medium", "med", "high", "xhigh", "extra"}
	for _, id := range hidden {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		base := effortSuffixRe.ReplaceAllString(id, "")
		hiddenSet[id] = struct{}{}
		hiddenSet[base] = struct{}{}
		for _, s := range suffixes {
			hiddenSet[base+"-"+s] = struct{}{}
		}
	}
	for id := range hiddenSet {
		delete(modelsMap, id)
		delete(groupedMap, id)
	}
	sorts, ok := catalog["agentModelSorts"].([]any)
	if !ok {
		return
	}
	for _, s := range sorts {
		sortObj, ok := s.(map[string]any)
		if !ok {
			continue
		}
		groups, ok := sortObj["groups"].([]any)
		if !ok {
			continue
		}
		keptGroups := make([]any, 0, len(groups))
		for _, g := range groups {
			groupObj, ok := g.(map[string]any)
			if !ok {
				continue
			}
			ids, ok := groupObj["modelIds"].([]any)
			if !ok {
				keptGroups = append(keptGroups, g)
				continue
			}
			keptIDs := make([]any, 0, len(ids))
			for _, rawID := range ids {
				id, _ := rawID.(string)
				if _, drop := hiddenSet[id]; !drop {
					keptIDs = append(keptIDs, rawID)
				}
			}
			if len(keptIDs) > 0 {
				groupObj["modelIds"] = keptIDs
				keptGroups = append(keptGroups, groupObj)
			}
		}
		sortObj["groups"] = keptGroups
	}
}

func hasEnabledCustomModel(custom []CustomModel) bool {
	for _, cm := range custom {
		if !cm.Enabled || cm.ID == "" || cm.TargetModel == "" {
			continue
		}
		if len(cm.ThinkingLevels) == 0 {
			return true
		}
		for _, lvl := range cm.ThinkingLevels {
			norm := strings.ToLower(strings.TrimSpace(lvl))
			if norm == "med" {
				norm = "medium"
			}
			if norm == "extra" {
				norm = "xhigh"
			}
			if _, ok := effortSpecs[norm]; ok {
				return true
			}
		}
	}
	return false
}

func appendAgentModelSorts(catalog map[string]any, injectedIDs []string) {
	sorts, ok := catalog["agentModelSorts"].([]any)
	if !ok || len(sorts) == 0 {
		ids := make([]any, 0, len(injectedIDs))
		for _, id := range injectedIDs {
			ids = append(ids, id)
		}
		catalog["agentModelSorts"] = []any{
			map[string]any{
				"displayName": "Recommended",
				"groups": []any{
					map[string]any{"modelIds": ids},
				},
			},
		}
		return
	}
	for _, s := range sorts {
		sortObj, ok := s.(map[string]any)
		if !ok {
			continue
		}
		groups, _ := sortObj["groups"].([]any)
		if len(groups) == 0 {
			ids := make([]any, 0, len(injectedIDs))
			for _, id := range injectedIDs {
				ids = append(ids, id)
			}
			sortObj["groups"] = []any{map[string]any{"modelIds": ids}}
			continue
		}
		first, ok := groups[0].(map[string]any)
		if !ok {
			continue
		}
		existing, _ := first["modelIds"].([]any)
		seen := make(map[string]struct{}, len(existing)+len(injectedIDs))
		for _, raw := range existing {
			if id, ok := raw.(string); ok {
				seen[id] = struct{}{}
			}
		}
		for _, id := range injectedIDs {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			existing = append(existing, id)
		}
		first["modelIds"] = existing
	}
}

func scanUsedPlaceholders(modelsMap map[string]any) map[int]bool {
	used := make(map[int]bool)
	record := func(v any) {
		s, ok := v.(string)
		if !ok {
			return
		}
		if m := placeholderIDRe.FindStringSubmatch(s); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				used[n] = true
			}
		}
	}
	for _, raw := range modelsMap {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		record(entry["model"])
		if alias, ok := entry["modelOrAlias"].(map[string]any); ok {
			record(alias["model"])
		}
	}
	return used
}

func findFreePlaceholder(used map[int]bool) int {
	for i := placeholderRangeStart; i <= placeholderRangeEnd; i++ {
		if !used[i] {
			return i
		}
	}
	for i := placeholderFallStart; i <= placeholderFallEnd; i++ {
		if !used[i] {
			return i
		}
	}
	return -1
}

func collectDisplayNames(modelsMap map[string]any) map[string]bool {
	names := make(map[string]bool, len(modelsMap))
	for _, raw := range modelsMap {
		if entry, ok := raw.(map[string]any); ok {
			if n, ok := entry["displayName"].(string); ok && n != "" {
				names[n] = true
			}
		}
	}
	return names
}

func resolveDisplayName(name, tag string, existing map[string]bool) string {
	candidate := name
	if existing[candidate] && tag != "" {
		candidate = fmt.Sprintf("%s [%s]", name, tag)
	}
	existing[candidate] = true
	return candidate
}

func truncateTag(tag string) string {
	t := strings.TrimSpace(tag)
	if t == "" {
		return defaultTagTitle
	}
	runes := []rune(t)
	if len(runes) > 24 {
		return string(runes[:24])
	}
	return t
}

func cloneSupportedMimes(modelsMap map[string]any) map[string]bool {
	for _, raw := range modelsMap {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		mimes, ok := entry["supportedMimeTypes"].(map[string]any)
		if !ok || len(mimes) == 0 {
			continue
		}
		out := make(map[string]bool, len(mimes))
		for k, v := range mimes {
			if b, ok := v.(bool); ok {
				out[k] = b
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	out := make(map[string]bool, len(defaultSupportedMimeTypes))
	for k, v := range defaultSupportedMimeTypes {
		out[k] = v
	}
	return out
}

func buildMimeTypes(base map[string]bool, supportsImages bool) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		if !supportsImages && strings.HasPrefix(k, "image/") {
			continue
		}
		out[k] = v
	}
	return out
}

func inferModelProvider(target string) string {
	lower := strings.ToLower(target)
	switch {
	case strings.Contains(lower, "claude") || strings.Contains(lower, "anthropic"):
		return "MODEL_PROVIDER_ANTHROPIC"
	case strings.Contains(lower, "gpt") || strings.Contains(lower, "openai"):
		return "MODEL_PROVIDER_OPENAI"
	case strings.Contains(lower, "deepseek"):
		return "MODEL_PROVIDER_DEEPSEEK"
	case strings.Contains(lower, "glm"):
		return "MODEL_PROVIDER_GLM"
	case strings.Contains(lower, "kimi"):
		return "MODEL_PROVIDER_KIMI"
	case strings.Contains(lower, "grok") || strings.Contains(lower, "xai"):
		return "MODEL_PROVIDER_XAI"
	case strings.Contains(lower, "gemini") || strings.Contains(lower, "google"):
		return "MODEL_PROVIDER_GOOGLE"
	default:
		return "MODEL_PROVIDER_ANTIGRAVITY"
	}
}
