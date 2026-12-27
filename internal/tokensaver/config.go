package tokensaver

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	DefaultEventsPath = "runtime/token-saver/events.jsonl"
	DedupCacheSafe    = "cache-safe"
	DedupRecency      = "recency"
	StrategyHybrid    = "hybrid"
	StrategyAgg       = "aggressive"
)

// Config controls all 5 token-saver layers and telemetry output.
type Config struct {
	Enabled                  bool   `json:"enabled"`
	RTKEnabled               bool   `json:"rtkEnabled"`
	JSONPruneEnabled         bool   `json:"jsonPruneEnabled"`
	ToonEnabled              bool   `json:"toonEnabled"`
	ToolSchemaCompactEnabled bool   `json:"toolSchemaCompactEnabled"`
	CompactEnabled           bool   `json:"compactEnabled"`
	ToolDedupEnabled         bool   `json:"toolDedupEnabled"`
	ToolDedupMode            string `json:"toolDedupMode"`
	PonytailEnabled          bool   `json:"ponytailEnabled"`
	PonytailLevel            string `json:"ponytailLevel"`
	ShortCallSkipEnabled     bool   `json:"shortCallSkipEnabled"`
	ShortCallMinChars        int    `json:"shortCallMinChars"`
	EpochThresholdTokens     int    `json:"epochThresholdTokens"`
	KeepRecentTurns          int    `json:"keepRecentTurns"`
	KeepThoughtTurns         int    `json:"keepThoughtTurns"`
	KeepRecentMediaTurns     int    `json:"keepRecentMediaTurns"`
	MediaInlineLimitBytes    int64  `json:"mediaInlineLimitBytes"`
	MediaTargetBytes         int64  `json:"mediaTargetBytes"`
	CompactStrategy          string `json:"compactStrategy"`
	EventsPath               string `json:"eventsPath"`
	InjectCodemodeHint       bool   `json:"injectCodemodeHint"`
}

func DefaultConfig() Config {
	return Config{
		Enabled:                  true,
		RTKEnabled:               true,
		JSONPruneEnabled:         true,
		ToonEnabled:              true,
		ToolSchemaCompactEnabled: true,
		CompactEnabled:           true,
		ToolDedupEnabled:         true,
		ToolDedupMode:            DedupCacheSafe,
		PonytailEnabled:          true,
		PonytailLevel:            "full",
		ShortCallSkipEnabled:     false,
		ShortCallMinChars:        1500,
		EpochThresholdTokens:     120000,
		KeepRecentTurns:          4,
		KeepThoughtTurns:         2,
		KeepRecentMediaTurns:     2,
		MediaInlineLimitBytes:    5500000,
		MediaTargetBytes:         4000000,
		CompactStrategy:          StrategyHybrid,
		EventsPath:               DefaultEventsPath,
		InjectCodemodeHint:       true,
	}
}

func normalizeConfig(cfg Config) Config {
	def := DefaultConfig()
	switch strings.ToLower(strings.TrimSpace(cfg.ToolDedupMode)) {
	case DedupRecency:
		cfg.ToolDedupMode = DedupRecency
	default:
		cfg.ToolDedupMode = DedupCacheSafe
	}
	switch strings.ToLower(strings.TrimSpace(cfg.PonytailLevel)) {
	case "lite", "full", "ultra":
		cfg.PonytailLevel = strings.ToLower(strings.TrimSpace(cfg.PonytailLevel))
	case "":
		cfg.PonytailLevel = ""
	default:
		cfg.PonytailLevel = def.PonytailLevel
	}
	switch strings.ToLower(strings.TrimSpace(cfg.CompactStrategy)) {
	case StrategyAgg:
		cfg.CompactStrategy = StrategyAgg
	default:
		cfg.CompactStrategy = StrategyHybrid
	}
	if cfg.ShortCallMinChars <= 0 {
		cfg.ShortCallMinChars = def.ShortCallMinChars
	}
	if cfg.EpochThresholdTokens <= 0 {
		cfg.EpochThresholdTokens = def.EpochThresholdTokens
	}
	if cfg.KeepRecentTurns < 0 {
		cfg.KeepRecentTurns = def.KeepRecentTurns
	}
	if cfg.KeepThoughtTurns < 0 {
		cfg.KeepThoughtTurns = def.KeepThoughtTurns
	}
	if cfg.KeepRecentMediaTurns <= 0 {
		cfg.KeepRecentMediaTurns = def.KeepRecentMediaTurns
	}
	if cfg.MediaInlineLimitBytes <= 0 {
		cfg.MediaInlineLimitBytes = def.MediaInlineLimitBytes
	}
	if cfg.MediaTargetBytes <= 0 {
		cfg.MediaTargetBytes = def.MediaTargetBytes
	}
	return cfg
}

// LoadConfig reads JSON config over defaults; missing file returns DefaultConfig.
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return DefaultConfig(), err
	}
	return normalizeConfig(cfg), nil
}

// SaveConfig atomically writes cfg to path using a temp file and rename.
func SaveConfig(path string, cfg Config) error {
	cfg = normalizeConfig(cfg)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".tokensaver-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
