package tokensaver

import "strings"

// PresetInfo describes a named TokenSaver configuration preset for UI/API use.
type PresetInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Badge       string `json:"badge"`
	Description string `json:"description"`
	Config      Config `json:"config"`
}

func buildSafePreset() Config {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.RTKEnabled = true
	cfg.JSONPruneEnabled = true
	cfg.ToonEnabled = true
	cfg.ToolSchemaCompactEnabled = true
	cfg.CompactEnabled = true
	cfg.ToolDedupEnabled = true
	cfg.ToolDedupMode = DedupCacheSafe
	cfg.CompactStrategy = StrategyHybrid
	cfg.PonytailEnabled = false
	cfg.PonytailLevel = ""
	return normalizeConfig(cfg)
}

func buildBalancedPreset() Config {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.RTKEnabled = true
	cfg.JSONPruneEnabled = true
	cfg.ToonEnabled = true
	cfg.ToolSchemaCompactEnabled = true
	cfg.CompactEnabled = true
	cfg.ToolDedupEnabled = true
	cfg.ToolDedupMode = DedupCacheSafe
	cfg.CompactStrategy = StrategyHybrid
	cfg.PonytailEnabled = true
	cfg.PonytailLevel = "full"
	return normalizeConfig(cfg)
}

func buildMaxPreset() Config {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.RTKEnabled = true
	cfg.JSONPruneEnabled = true
	cfg.ToonEnabled = true
	cfg.ToolSchemaCompactEnabled = true
	cfg.CompactEnabled = true
	cfg.ToolDedupEnabled = true
	cfg.ToolDedupMode = DedupRecency
	cfg.CompactStrategy = StrategyAgg
	cfg.PonytailEnabled = true
	cfg.PonytailLevel = "ultra"
	return normalizeConfig(cfg)
}

// PresetConfig returns the normalized Config for a named preset ("safe",
// "balanced", "max", with "lossless" accepted as an alias for "safe").
func PresetConfig(name string) (Config, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "safe", "lossless":
		return buildSafePreset(), true
	case "balanced":
		return buildBalancedPreset(), true
	case "max":
		return buildMaxPreset(), true
	default:
		return Config{}, false
	}
}

// Presets returns all built-in TokenSaver presets in display order.
func Presets() []PresetInfo {
	return []PresetInfo{
		{
			ID:          "safe",
			Name:        "An toàn tuyệt đối",
			Badge:       "0% đổi văn phong",
			Description: "Chỉ bật RTK, JSON Prune, TOON, Tool Schema, Compact và Tool Dedup (Cache-Safe); tắt Ponytail.",
			Config:      buildSafePreset(),
		},
		{
			ID:          "balanced",
			Name:        "Cân bằng & Giữ Cache",
			Badge:       "Khuyên dùng",
			Description: "Bật trọn bộ nén đầu vào (RTK + JSON Prune + TOON + Dedup Cache-Safe + Compact Hybrid) và Ponytail Full.",
			Config:      buildBalancedPreset(),
		},
		{
			ID:          "max",
			Name:        "Tiết kiệm tối đa",
			Badge:       "Nén sâu nhất",
			Description: "Dedup Recency + Compact Aggressive + Ponytail Ultra — tối đa hóa lượng token tiết kiệm.",
			Config:      buildMaxPreset(),
		},
	}
}
