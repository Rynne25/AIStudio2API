package mitm

import (
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	aliasesFileName      = "aliases.json"
	customModelsFileName = "custom-models.json"
	hiddenModelsFileName = "hidden-models.json"
	placeholderFileName  = "placeholder-map.json"
	failsafeFileName     = "failsafe-config.json"
	toolKeyAntigravity   = "antigravity"
	localPrefix          = "aistudio2api/"
)

// InterceptedHosts are the Google Cloud Code hosts redirected by Antigravity MITM.
var InterceptedHosts = []string{
	"daily-cloudcode-pa.googleapis.com",
	"cloudcode-pa.googleapis.com",
}

// IsInterceptedHost checks whether host (with optional port) is one of the Antigravity hosts.
func IsInterceptedHost(host string) bool {
	h := normalizeHost(host)
	for _, target := range InterceptedHosts {
		if h == target {
			return true
		}
	}
	return false
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(host)
	if stripped, _, err := net.SplitHostPort(h); err == nil {
		h = stripped
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

var (
	tieredFlashRe    = regexp.MustCompile(`^(gemini-3\.[67]-flash)-tiered$`)
	effortSuffixRe   = regexp.MustCompile(`-(low|medium|med|high|xhigh|x-high|extra)$`)
	tieredBaseModels = map[string]bool{
		"gemini-4-neon":     true,
		"gemini-4-hydrogen": true,
		"gemini-4-argon":    true,
		"gemini-4-carbon":   true,
		"claude-opus-5-5":   true,
		"claude-sonnet-5-5": true,
	}
	modelSynonyms = map[string]string{
		"gemini-default": "gemini-4-hydrogen-medium",
	}
)

type effortSpec struct {
	suffix       string
	displayName  string
	code         int
	routerEffort string
}

var effortSpecs = map[string]effortSpec{
	"low":    {suffix: "low", displayName: "Low", code: 1, routerEffort: "low"},
	"medium": {suffix: "medium", displayName: "Medium", code: 2, routerEffort: "medium"},
	"high":   {suffix: "high", displayName: "High", code: 3, routerEffort: "high"},
	"xhigh":  {suffix: "xhigh", displayName: "Extra High", code: 100, routerEffort: "xhigh"},
}

// Resolution describes the result of resolving an Antigravity model name.
type Resolution struct {
	OriginalModel  string
	MappedTarget   string
	IsLocal        bool
	Model          string
	ThinkingLevel  string
	ThinkingBudget *int
}

// ModelResolver performs thread-safe alias, custom-model, placeholder, and thinking normalization.
type ModelResolver struct {
	dir           string
	mu            sync.RWMutex
	placeholders  PlaceholderMap
	aliases       map[string]string
	customTargets map[string]string
	customModels  []CustomModel
	hiddenModels  []string
	hideNative    bool
	failsafe      FailsafeConfig
	prefixKeys    []string
}

// SetHideNativeModels toggles hiding upstream native Antigravity models when custom models exist.
func (r *ModelResolver) SetHideNativeModels(hide bool) {
	r.mu.Lock()
	r.hideNative = hide
	r.mu.Unlock()
}

// NewModelResolver creates a resolver backed by dir (may be empty for pure in-memory tests).
func NewModelResolver(dir string) (*ModelResolver, error) {
	r := &ModelResolver{
		dir:           dir,
		placeholders:  PlaceholderMap{},
		aliases:       map[string]string{},
		customTargets: map[string]string{},
	}
	if dir != "" {
		if err := r.Reload(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Reload re-reads all 9router-compatible JSON mapping files from disk atomically.
func (r *ModelResolver) Reload() error {
	if r.dir == "" {
		return nil
	}
	var (
		aliasStore   AliasStore
		customStore  CustomModelsStore
		hiddenStore  HiddenModels
		placeholders PlaceholderMap
		failsafe     FailsafeConfig
	)
	if _, err := loadJSONOptional(filepath.Join(r.dir, aliasesFileName), &aliasStore); err != nil {
		return err
	}
	if _, err := loadJSONOptional(filepath.Join(r.dir, customModelsFileName), &customStore); err != nil {
		return err
	}
	if _, err := loadJSONOptional(filepath.Join(r.dir, hiddenModelsFileName), &hiddenStore); err != nil {
		return err
	}
	if _, err := loadJSONOptional(filepath.Join(r.dir, placeholderFileName), &placeholders); err != nil {
		return err
	}
	if _, err := loadJSONOptional(filepath.Join(r.dir, failsafeFileName), &failsafe); err != nil {
		return err
	}

	aliases := copyStringMap(aliasStore[toolKeyAntigravity])
	customModels := append([]CustomModel(nil), customStore[toolKeyAntigravity]...)
	hiddenModels := append([]string(nil), hiddenStore[toolKeyAntigravity]...)
	if placeholders == nil {
		placeholders = PlaceholderMap{}
	}
	customTargets := buildCustomTargets(customModels)
	prefixKeys := collectPrefixKeys(customTargets, aliases)

	r.mu.Lock()
	r.aliases = aliases
	r.customModels = customModels
	r.hiddenModels = hiddenModels
	r.placeholders = placeholders
	r.customTargets = customTargets
	r.failsafe = failsafe
	r.prefixKeys = prefixKeys
	r.mu.Unlock()
	return nil
}

// SetData replaces in-memory mapping state (useful for tests or programmatic updates).
func (r *ModelResolver) SetData(aliases map[string]string, custom []CustomModel, hidden []string, placeholders PlaceholderMap) {
	a := copyStringMap(aliases)
	c := append([]CustomModel(nil), custom...)
	h := append([]string(nil), hidden...)
	p := copyStringMap(placeholders)
	ct := buildCustomTargets(c)
	pk := collectPrefixKeys(ct, a)

	r.mu.Lock()
	r.aliases = a
	r.customModels = c
	r.hiddenModels = h
	r.placeholders = p
	r.customTargets = ct
	r.prefixKeys = pk
	r.mu.Unlock()
}

// Failsafe returns the loaded failsafe configuration.
func (r *ModelResolver) Failsafe() FailsafeConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.failsafe
}

func isNoMapModel(m string) bool {
	return len(m) >= 4 && strings.EqualFold(m[:3], "tab") && (m[3] == '_' || m[3] == '-')
}

func hasLocalPrefix(target string) bool {
	return len(target) >= len(localPrefix) && strings.EqualFold(target[:len(localPrefix)], localPrefix)
}

// Resolve maps an incoming Antigravity model + optional raw thinkingLevel to either a local AIStudio2API route or passthrough.
func (r *ModelResolver) Resolve(rawModel string, rawThinkingLevel any) Resolution {
	m := strings.TrimPrefix(strings.TrimSpace(rawModel), "models/")
	res := Resolution{OriginalModel: m}
	if m == "" || isNoMapModel(m) {
		return res
	}

	r.mu.RLock()
	if mapped, ok := r.placeholders[m]; ok && mapped != "" {
		m = mapped
	}
	if isNoMapModel(m) {
		r.mu.RUnlock()
		return res
	}

	m = applyTieredRewrite(m, rawThinkingLevel)
	target := r.lookupLocked(m)
	r.mu.RUnlock()

	if target == "" {
		return res
	}
	res.MappedTarget = target
	if !hasLocalPrefix(target) {
		return res
	}

	modelBody := strings.TrimSpace(target[len(localPrefix):])
	if modelBody == "" {
		return res
	}
	res.IsLocal = true

	// Parse optional targetModel(effort|budget) suffix.
	if open := strings.LastIndex(modelBody, "("); open >= 0 && strings.HasSuffix(modelBody, ")") {
		suffix := strings.TrimSpace(modelBody[open+1 : len(modelBody)-1])
		res.Model = strings.TrimSpace(modelBody[:open])
		if level, budget, omit := NormalizeThinkingValue(suffix); !omit {
			res.ThinkingLevel = level
			res.ThinkingBudget = budget
		}
		return res
	}

	res.Model = modelBody
	if rawThinkingLevel != nil {
		if level, budget, omit := NormalizeThinkingValue(rawThinkingLevel); !omit {
			res.ThinkingLevel = level
			res.ThinkingBudget = budget
		}
	}
	return res
}

func (r *ModelResolver) lookupLocked(m string) string {
	syn, hasSyn := modelSynonyms[m]
	if t := r.exactOrSwapLocked(m); t != "" {
		return t
	}
	if hasSyn {
		if t := r.exactOrSwapLocked(syn); t != "" {
			return t
		}
	}
	if t := r.prefixLookupLocked(m); t != "" {
		return t
	}
	if hasSyn {
		return r.prefixLookupLocked(syn)
	}
	return ""
}

func (r *ModelResolver) exactOrSwapLocked(c string) string {
	if t := exactLookup(c, r.customTargets, r.aliases); t != "" {
		return t
	}
	if swapped := swapExtraXHigh(c); swapped != "" {
		return exactLookup(swapped, r.customTargets, r.aliases)
	}
	return ""
}

func (r *ModelResolver) prefixLookupLocked(c string) string {
	for _, prefix := range r.prefixKeys {
		if strings.HasPrefix(c, prefix) && (len(c) == len(prefix) || c[len(prefix)] == '-' || c[len(prefix)] == '(') {
			if t := exactLookup(prefix, r.customTargets, r.aliases); t != "" {
				return t
			}
		}
	}
	return ""
}

func exactLookup(key string, customTargets, aliases map[string]string) string {
	if t, ok := customTargets[key]; ok && t != "" {
		return t
	}
	if t, ok := aliases[key]; ok && t != "" {
		return t
	}
	return ""
}

func swapExtraXHigh(model string) string {
	if strings.HasSuffix(model, "-xhigh") {
		return strings.TrimSuffix(model, "-xhigh") + "-extra"
	}
	if strings.HasSuffix(model, "-extra") {
		return strings.TrimSuffix(model, "-extra") + "-xhigh"
	}
	return ""
}

func applyTieredRewrite(model string, rawThinkingLevel any) string {
	if rawThinkingLevel == nil {
		return model
	}
	level, _, omit := NormalizeThinkingValue(rawThinkingLevel)
	if omit || level == "" {
		return model
	}
	if match := tieredFlashRe.FindStringSubmatch(model); match != nil {
		switch level {
		case "low", "minimal":
			return match[1] + "-low"
		case "high", "xhigh":
			return match[1] + "-high"
		default:
			return match[1] + "-medium"
		}
	}
	if tieredBaseModels[model] {
		if rawStr, ok := rawThinkingLevel.(string); ok && strings.EqualFold(strings.TrimSpace(rawStr), "extra") {
			return model + "-extra"
		}
		switch level {
		case "minimal", "low":
			return model + "-low"
		case "medium":
			return model + "-medium"
		case "high":
			return model + "-high"
		case "xhigh":
			return model + "-xhigh"
		}
	}
	return model
}

// NormalizeThinkingValue converts Antigravity/9router thinkingLevel strings or integers into AIStudio2API values.
// Returns omitBudget=true when value is -1 or "auto".
func NormalizeThinkingValue(raw any) (level string, budget *int, omitBudget bool) {
	switch v := raw.(type) {
	case nil:
		return "", nil, false
	case int:
		return normalizeThinkingInt(v)
	case int64:
		return normalizeThinkingInt(int(v))
	case float64:
		return normalizeThinkingInt(int(v))
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		switch s {
		case "", "thinking_level_unspecified":
			return "", nil, false
		case "auto", "-1":
			return "", nil, true
		case "none":
			return "none", nil, false
		case "minimal":
			return "minimal", nil, false
		case "low":
			return "low", nil, false
		case "medium", "med":
			return "medium", nil, false
		case "high":
			return "high", nil, false
		case "xhigh", "x-high", "extra", "extra_high", "max":
			return "xhigh", nil, false
		default:
			if n, err := strconv.Atoi(s); err == nil {
				return normalizeThinkingInt(n)
			}
			return "", nil, false
		}
	default:
		return "", nil, false
	}
}

func normalizeThinkingInt(n int) (string, *int, bool) {
	switch n {
	case -1:
		return "", nil, true
	case 0:
		zero := 0
		return "", &zero, false
	case 1:
		return "low", nil, false
	case 2:
		return "medium", nil, false
	case 3:
		return "high", nil, false
	case 4:
		return "minimal", nil, false
	case 5, 100:
		return "xhigh", nil, false
	default:
		if n > 0 {
			b := n
			return "", &b, false
		}
		return "", nil, true
	}
}

func extractModelFromURLPath(urlPath string) string {
	const marker = "/models/"
	idx := strings.Index(urlPath, marker)
	if idx < 0 {
		return ""
	}
	rest := urlPath[idx+len(marker):]
	end := strings.IndexAny(rest, "/:")
	if end >= 0 {
		rest = rest[:end]
	}
	if rest == "" {
		return ""
	}
	return strings.TrimPrefix(rest, "models/")
}

// ExtractModelFromRequest extracts the model ID from the URL path (/models/<id>:action) or request JSON body.
func ExtractModelFromRequest(urlPath string, body map[string]any) string {
	if m := extractModelFromURLPath(urlPath); m != "" {
		return m
	}
	if body != nil {
		if m, ok := body["model"].(string); ok && strings.TrimSpace(m) != "" {
			return strings.TrimPrefix(strings.TrimSpace(m), "models/")
		}
		if req, ok := body["request"].(map[string]any); ok {
			if m, ok := req["model"].(string); ok && strings.TrimSpace(m) != "" {
				return strings.TrimPrefix(strings.TrimSpace(m), "models/")
			}
		}
	}
	return ""
}

// ExtractThinkingLevel pulls thinkingConfig.thinkingLevel from either outer.request.generationConfig or outer.generationConfig.
func ExtractThinkingLevel(body map[string]any) any {
	if body == nil {
		return nil
	}
	check := func(m map[string]any) any {
		gc, ok := m["generationConfig"].(map[string]any)
		if !ok {
			return nil
		}
		tc, ok := gc["thinkingConfig"].(map[string]any)
		if !ok {
			return nil
		}
		return tc["thinkingLevel"]
	}
	if req, ok := body["request"].(map[string]any); ok {
		if v := check(req); v != nil {
			return v
		}
	}
	return check(body)
}

func buildCustomTargets(models []CustomModel) map[string]string {
	out := make(map[string]string, len(models)*4)
	for _, cm := range models {
		if !cm.Enabled || cm.ID == "" || cm.TargetModel == "" {
			continue
		}
		out[cm.ID] = cm.TargetModel
		base := stripParenSuffix(cm.TargetModel)
		for _, lvl := range cm.ThinkingLevels {
			norm := strings.ToLower(strings.TrimSpace(lvl))
			if norm == "extra" {
				norm = "xhigh"
			}
			spec, ok := effortSpecs[norm]
			if !ok {
				continue
			}
			out[cm.ID+"-"+spec.suffix] = fmt.Sprintf("%s(%s)", base, spec.routerEffort)
		}
	}
	return out
}

func stripParenSuffix(model string) string {
	if open := strings.LastIndex(model, "("); open >= 0 && strings.HasSuffix(model, ")") {
		return strings.TrimSpace(model[:open])
	}
	return strings.TrimSpace(model)
}

func collectPrefixKeys(customTargets, aliases map[string]string) []string {
	seen := make(map[string]struct{}, len(customTargets)+len(aliases))
	for k := range customTargets {
		if len(k) >= 3 {
			seen[k] = struct{}{}
		}
	}
	for k := range aliases {
		if len(k) >= 3 {
			seen[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}

func copyStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
