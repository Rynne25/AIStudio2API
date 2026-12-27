package mitm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	DefaultListenAddr = ":443"
	DefaultDir        = "runtime/mitm"
)

// DefaultUpstreamDNS returns public non-loopback DNS servers used to bypass hosts redirection.
func DefaultUpstreamDNS() []string {
	return []string{"1.1.1.1:53", "8.8.8.8:53", "8.8.4.4:53", "1.0.0.1:53"}
}

// Default9RouterDir returns the default 9router MITM directory on Windows when APPDATA is set.
func Default9RouterDir() string {
	if runtime.GOOS == "windows" {
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			return filepath.Join(appData, "9router", "mitm")
		}
	}
	return ""
}

// Config configures the native Antigravity MITM gateway.
type Config struct {
	Enabled            bool     `json:"enabled"`
	ListenAddr         string   `json:"listenAddr"`
	Dir                string   `json:"dir"`
	HostsAutoManage    bool     `json:"hostsAutoManage"`
	UpstreamDNS        []string `json:"upstreamDns"`
	InsecureUpstream   bool     `json:"insecureUpstream"`
	FailsafeEnabled    bool     `json:"failsafeEnabled"`
	FailsafeOn429      bool     `json:"failsafeOn429"`
	HoldOnRestartMs    int      `json:"holdOnRestartMs"`
	OverrideIDEVersion bool     `json:"overrideIdeVersion"`
	BypassMode         bool     `json:"bypassMode"`
	HideNativeModels   bool     `json:"hideNativeModels"`
	Import9RouterDir   string   `json:"import9RouterDir"`
	HostsPath          string   `json:"hostsPath,omitempty"`
}

// DefaultConfig returns safe defaults (disabled listener, hosts auto-manage off).
func DefaultConfig() Config {
	return Config{
		ListenAddr:       DefaultListenAddr,
		Dir:              DefaultDir,
		HostsAutoManage:  false,
		UpstreamDNS:      DefaultUpstreamDNS(),
		HoldOnRestartMs:  DefaultHoldOnRestartMs,
		Import9RouterDir: Default9RouterDir(),
	}
}

// WithDefaults fills empty fields without altering explicitly set booleans.
func (c Config) WithDefaults() Config {
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = DefaultListenAddr
	}
	if strings.TrimSpace(c.Dir) == "" {
		c.Dir = DefaultDir
	}
	if len(c.UpstreamDNS) == 0 {
		c.UpstreamDNS = DefaultUpstreamDNS()
	} else {
		c.UpstreamDNS = append([]string(nil), c.UpstreamDNS...)
	}
	if strings.TrimSpace(c.Import9RouterDir) == "" {
		c.Import9RouterDir = Default9RouterDir()
	}
	if strings.TrimSpace(c.HostsPath) == "" {
		c.HostsPath = DefaultHostsPath()
	}
	if c.HoldOnRestartMs == 0 {
		c.HoldOnRestartMs = DefaultHoldOnRestartMs
	}
	return c
}

// AliasStore matches 9router aliases.json: {"antigravity": {"src": "target"}}.
type AliasStore map[string]map[string]string

// CustomModel matches an entry in 9router custom-models.json.
type CustomModel struct {
	ID               string   `json:"id"`
	DisplayName      string   `json:"displayName"`
	TargetModel      string   `json:"targetModel"`
	TagTitle         string   `json:"tagTitle,omitempty"`
	SupportsImages   bool     `json:"supportsImages"`
	SupportsThinking bool     `json:"supportsThinking"`
	ThinkingLevels   []string `json:"thinkingLevels,omitempty"`
	ThinkingBudget   int      `json:"thinkingBudget,omitempty"`
	MaxTokens        int      `json:"maxTokens,omitempty"`
	MaxOutputTokens  int      `json:"maxOutputTokens,omitempty"`
	Enabled          bool     `json:"enabled"`
}

// CustomModelsStore matches 9router custom-models.json: {"antigravity": [...]}.
type CustomModelsStore map[string][]CustomModel

// HiddenModels matches 9router hidden-models.json: {"antigravity": [...]}.
type HiddenModels map[string][]string

// PlaceholderMap matches 9router placeholder-map.json: {"MODEL_PLACEHOLDER_M900": "id"}.
type PlaceholderMap map[string]string

// FailsafeConfig matches legacy 9router failsafe-config.json for optional import migration.
type FailsafeConfig struct {
	Enabled       bool `json:"enabled"`
	FallbackOn429 bool `json:"fallbackOn429"`
}

// ReadLegacyFailsafeConfig reads failsafe-config.json from dir solely for one-time 9Router migration.
func ReadLegacyFailsafeConfig(dir string) (FailsafeConfig, bool, error) {
	if strings.TrimSpace(dir) == "" {
		return FailsafeConfig{}, false, nil
	}
	var cfg FailsafeConfig
	ok, err := loadJSONOptional(filepath.Join(dir, "failsafe-config.json"), &cfg)
	return cfg, ok, err
}

var importFileList = []struct {
	name string
	perm os.FileMode
}{
	{name: "rootCA.crt", perm: 0o644},
	{name: "rootCA.key", perm: 0o600},
	{name: "aliases.json", perm: 0o644},
	{name: "custom-models.json", perm: 0o644},
	{name: "hidden-models.json", perm: 0o644},
	{name: "placeholder-map.json", perm: 0o644},
	{name: "failsafe-config.json", perm: 0o644},
}

// ImportSummary reports which files were copied, skipped, or missing during import.
type ImportSummary struct {
	Copied  []string `json:"copied"`
	Skipped []string `json:"skipped"`
	Missing []string `json:"missing"`
}

// ImportFrom9Router copies CA and mapping files from srcDir to dstDir without modifying srcDir.
func ImportFrom9Router(srcDir, dstDir string, overwrite bool) (ImportSummary, error) {
	var summary ImportSummary
	if strings.TrimSpace(srcDir) == "" {
		return summary, fmt.Errorf("mitm: source 9router directory is empty")
	}
	if strings.TrimSpace(dstDir) == "" {
		return summary, fmt.Errorf("mitm: destination directory is empty")
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return summary, fmt.Errorf("mitm: create dir %s: %w", dstDir, err)
	}
	for _, entry := range importFileList {
		srcPath := filepath.Join(srcDir, entry.name)
		data, err := os.ReadFile(srcPath)
		if err != nil {
			if os.IsNotExist(err) {
				summary.Missing = append(summary.Missing, entry.name)
				continue
			}
			return summary, fmt.Errorf("mitm: read %s: %w", srcPath, err)
		}
		dstPath := filepath.Join(dstDir, entry.name)
		if !overwrite {
			if _, statErr := os.Stat(dstPath); statErr == nil {
				summary.Skipped = append(summary.Skipped, entry.name)
				continue
			}
		}
		if err := writeFileAtomic(dstPath, data, entry.perm); err != nil {
			return summary, fmt.Errorf("mitm: copy %s: %w", entry.name, err)
		}
		summary.Copied = append(summary.Copied, entry.name)
	}
	return summary, nil
}

// LoadJSONFile reads and decodes a JSON file into dst.
func LoadJSONFile(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func loadJSONOptional(path string, dst any) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return true, nil
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return false, fmt.Errorf("parse %s: %w", path, err)
	}
	return true, nil
}

// SaveJSONAtomic writes value as indented JSON using temp file + fsync + rename.
func SaveJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("mitm: marshal %s: %w", path, err)
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0o644)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".mitm-*.tmp")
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
	if err := os.Chmod(tmpName, perm); err != nil && runtime.GOOS != "windows" {
		return err
	}
	// On Windows os.Rename may fail if destination exists on older filesystems; remove is unnecessary on Go 1.20+ NTFS,
	// unless destination is read-only. Retry only if rename fails.
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
