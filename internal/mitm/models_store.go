package mitm

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultCustomModels returns the curated AIStudio models pre-seeded on fresh installs
// so the Antigravity model picker works out of the box without manual setup.
func DefaultCustomModels() []CustomModel {
	return []CustomModel{
		{
			ID:               "as-aistudio2api-gemini-3.8-flash",
			DisplayName:      "Gemini 3.8 Flash",
			TargetModel:      "aistudio2api/gemini-3.8-flash",
			TagTitle:         "AIStudio",
			SupportsImages:   true,
			SupportsThinking: true,
			ThinkingLevels:   []string{"low", "medium", "high"},
			ThinkingBudget:   24576,
			MaxTokens:        1048576,
			MaxOutputTokens:  65535,
			Enabled:          true,
		},
		{
			ID:               "as-gemini-4-neon",
			DisplayName:      "Gemini 4 Neon",
			TargetModel:      "aistudio2api/gemini-4-neon",
			TagTitle:         "AIStudio",
			SupportsImages:   true,
			SupportsThinking: true,
			ThinkingLevels:   []string{"low", "medium", "high", "xhigh"},
			ThinkingBudget:   24576,
			MaxTokens:        1048576,
			MaxOutputTokens:  65535,
			Enabled:          true,
		},
		{
			ID:               "as-gemini-4-hydrogen",
			DisplayName:      "Gemini 4 Hydrogen",
			TargetModel:      "aistudio2api/gemini-4-hydrogen",
			TagTitle:         "AIStudio",
			SupportsImages:   true,
			SupportsThinking: true,
			ThinkingLevels:   []string{"low", "medium", "high", "xhigh"},
			ThinkingBudget:   24576,
			MaxTokens:        1048576,
			MaxOutputTokens:  65535,
			Enabled:          true,
		},
		{
			ID:               "as-aistudio2api-gemini-3.1-pro-preview",
			DisplayName:      "Gemini 3.1 Pro Preview",
			TargetModel:      "aistudio2api/gemini-3.1-pro-preview",
			TagTitle:         "AIStudio",
			SupportsImages:   true,
			SupportsThinking: true,
			ThinkingLevels:   []string{"low", "medium", "high", "xhigh"},
			ThinkingBudget:   24576,
			MaxTokens:        1048576,
			MaxOutputTokens:  65535,
			Enabled:          true,
		},
		{
			ID:               "as-gemini-helium",
			DisplayName:      "Gemini Helium",
			TargetModel:      "aistudio2api/gemini-helium",
			TagTitle:         "AIStudio",
			SupportsImages:   true,
			SupportsThinking: true,
			ThinkingLevels:   []string{"low", "medium", "high", "xhigh"},
			ThinkingBudget:   24576,
			MaxTokens:        1048576,
			MaxOutputTokens:  65535,
			Enabled:          true,
		},
		{
			ID:               "as-gemini-4-carbon",
			DisplayName:      "Gemini 4 Carbon",
			TargetModel:      "aistudio2api/gemini-4-carbon",
			TagTitle:         "AIStudio",
			SupportsImages:   true,
			SupportsThinking: true,
			ThinkingLevels:   []string{"low", "medium", "high"},
			ThinkingBudget:   24576,
			MaxTokens:        1048576,
			MaxOutputTokens:  65535,
			Enabled:          false,
		},
		{
			ID:               "as-gemini-4-argon",
			DisplayName:      "Gemini 4 Argon",
			TargetModel:      "aistudio2api/gemini-4-argon",
			TagTitle:         "AIStudio",
			SupportsImages:   true,
			SupportsThinking: true,
			ThinkingLevels:   []string{"low", "medium", "high", "xhigh"},
			ThinkingBudget:   24576,
			MaxTokens:        1048576,
			MaxOutputTokens:  65535,
			Enabled:          false,
		},
	}
}

// EnsureDefaultCustomModels writes DefaultCustomModels to custom-models.json only when
// the file does not exist yet, preserving any user customizations or deletions.
func EnsureDefaultCustomModels(dir string) (bool, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false, nil
	}
	path := filepath.Join(dir, customModelsFileName)
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	store := CustomModelsStore{toolKeyAntigravity: DefaultCustomModels()}
	if err := SaveJSONAtomic(path, store); err != nil {
		return false, err
	}
	return true, nil
}

// ModelsSnapshot summarizes custom Antigravity models and active alias entries.
type ModelsSnapshot struct {
	CustomModels []CustomModel `json:"customModels"`
	AliasCount   int           `json:"aliasCount"`
}

// ModelsSnapshot returns a copy of loaded custom models and the alias count.
func (r *ModelResolver) ModelsSnapshot() ModelsSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	models := make([]CustomModel, len(r.customModels))
	for i, m := range r.customModels {
		models[i] = cloneCustomModel(m)
	}
	return ModelsSnapshot{
		CustomModels: models,
		AliasCount:   len(r.aliases),
	}
}

// ModelsSnapshot returns a copy of loaded custom models and alias count from the gateway resolver.
func (g *Gateway) ModelsSnapshot() ModelsSnapshot {
	g.mu.RLock()
	resolver := g.resolver
	g.mu.RUnlock()
	if resolver == nil {
		return ModelsSnapshot{CustomModels: []CustomModel{}}
	}
	return resolver.ModelsSnapshot()
}

// NormalizeCustomModel validates and fills defaults for an AIStudio-to-Antigravity custom model.
func NormalizeCustomModel(m CustomModel) (CustomModel, error) {
	m.ID = strings.TrimSpace(m.ID)
	m.DisplayName = strings.TrimSpace(m.DisplayName)
	m.TargetModel = strings.TrimSpace(m.TargetModel)
	m.TagTitle = strings.TrimSpace(m.TagTitle)

	if m.TargetModel == "" {
		return m, fmt.Errorf("targetModel is required")
	}
	if !strings.Contains(m.TargetModel, "/") {
		m.TargetModel = localPrefix + m.TargetModel
	}
	if m.ID == "" {
		base := strings.TrimPrefix(m.TargetModel, localPrefix)
		m.ID = "as-" + sanitizeModelID(base)
	}
	if strings.ContainsAny(m.ID, " /\\?#") {
		return m, fmt.Errorf("invalid model id %q", m.ID)
	}
	if m.DisplayName == "" {
		base := strings.TrimPrefix(m.TargetModel, localPrefix)
		m.DisplayName = base
	}
	if m.TagTitle == "" {
		m.TagTitle = "AIStudio"
	}
	if m.SupportsThinking {
		levels := make([]string, 0, len(m.ThinkingLevels))
		for _, lv := range m.ThinkingLevels {
			lv = strings.TrimSpace(strings.ToLower(lv))
			if lv != "" && !slices.Contains(levels, lv) {
				levels = append(levels, lv)
			}
		}
		if len(levels) == 0 {
			levels = []string{"low", "medium", "high"}
		}
		m.ThinkingLevels = levels
		if m.ThinkingBudget <= 0 {
			m.ThinkingBudget = 24576
		}
	} else {
		m.ThinkingLevels = nil
		m.ThinkingBudget = 0
	}
	if m.MaxTokens <= 0 {
		m.MaxTokens = 1048576
	}
	if m.MaxOutputTokens <= 0 {
		m.MaxOutputTokens = 65535
	}
	return m, nil
}

// UpsertCustomModel inserts or replaces a custom model in custom-models.json and reloads the resolver.
func (g *Gateway) UpsertCustomModel(model CustomModel) (ModelsSnapshot, error) {
	normalized, err := NormalizeCustomModel(model)
	if err != nil {
		return ModelsSnapshot{}, err
	}
	g.mu.RLock()
	dir := g.cfg.Dir
	resolver := g.resolver
	g.mu.RUnlock()
	if strings.TrimSpace(dir) == "" {
		return ModelsSnapshot{}, fmt.Errorf("mitm dir is empty")
	}

	path := filepath.Join(dir, customModelsFileName)
	var store CustomModelsStore
	if _, err := loadJSONOptional(path, &store); err != nil {
		return ModelsSnapshot{}, err
	}
	if store == nil {
		store = CustomModelsStore{}
	}
	list := append([]CustomModel(nil), store[toolKeyAntigravity]...)
	replaced := false
	for i := range list {
		if strings.EqualFold(list[i].ID, normalized.ID) {
			list[i] = normalized
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, normalized)
	}
	store[toolKeyAntigravity] = list
	if err := SaveJSONAtomic(path, store); err != nil {
		return ModelsSnapshot{}, err
	}
	if resolver != nil {
		if err := resolver.Reload(); err != nil {
			return ModelsSnapshot{}, err
		}
		return resolver.ModelsSnapshot(), nil
	}
	return ModelsSnapshot{CustomModels: list}, nil
}

// DeleteCustomModel removes a custom model by ID from custom-models.json and reloads the resolver.
func (g *Gateway) DeleteCustomModel(id string) (ModelsSnapshot, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ModelsSnapshot{}, fmt.Errorf("model id is required")
	}
	g.mu.RLock()
	dir := g.cfg.Dir
	resolver := g.resolver
	g.mu.RUnlock()
	if strings.TrimSpace(dir) == "" {
		return ModelsSnapshot{}, fmt.Errorf("mitm dir is empty")
	}

	path := filepath.Join(dir, customModelsFileName)
	var store CustomModelsStore
	if _, err := loadJSONOptional(path, &store); err != nil {
		return ModelsSnapshot{}, err
	}
	if store == nil {
		store = CustomModelsStore{}
	}
	list := store[toolKeyAntigravity]
	next := make([]CustomModel, 0, len(list))
	removed := false
	for _, item := range list {
		if strings.EqualFold(item.ID, id) {
			removed = true
			continue
		}
		next = append(next, item)
	}
	if !removed {
		return ModelsSnapshot{}, fmt.Errorf("custom model %q not found", id)
	}
	store[toolKeyAntigravity] = next
	if err := SaveJSONAtomic(path, store); err != nil {
		return ModelsSnapshot{}, err
	}
	if resolver != nil {
		if err := resolver.Reload(); err != nil {
			return ModelsSnapshot{}, err
		}
		return resolver.ModelsSnapshot(), nil
	}
	return ModelsSnapshot{CustomModels: next}, nil
}

func cloneCustomModel(m CustomModel) CustomModel {
	if len(m.ThinkingLevels) > 0 {
		m.ThinkingLevels = append([]string(nil), m.ThinkingLevels...)
	}
	return m
}

func sanitizeModelID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
