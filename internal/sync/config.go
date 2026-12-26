package sync

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Role defines the strict one-way synchronization mode of this node.
type Role string

const (
	RoleOff      Role = "off"
	RoleReceiver Role = "receiver"
	RoleSender   Role = "sender"

	DefaultNtfyURL      = "https://ntfy.sh"
	MinPassphraseLength = 12
	MaxEvents           = 50
	MaxTrackedDevices   = 64
	MaxProcessedIDs     = 5000
)

// Config persists the remote E2EE synchronization settings on disk.
type Config struct {
	Role       Role   `json:"role"`
	Passphrase string `json:"passphrase,omitempty"`
	NtfyURL    string `json:"ntfyUrl,omitempty"`
	MachineID  string `json:"machineId"`
}

// ConfigUpdate carries admin configuration edits from the web UI.
type ConfigUpdate struct {
	Role            Role    `json:"role"`
	Passphrase      *string `json:"passphrase,omitempty"`
	ClearPassphrase bool    `json:"clearPassphrase,omitempty"`
	NtfyURL         string  `json:"ntfyUrl,omitempty"`
}

// TrackedDevice summarizes packets received from a remote sender machine.
type TrackedDevice struct {
	MachineID   string   `json:"machineId"`
	Hostname    string   `json:"hostname"`
	FirstSeen   int64    `json:"firstSeen"`
	LastSeen    int64    `json:"lastSeen"`
	PacketCount int      `json:"packetCount"`
	Accounts    []string `json:"accounts"`
}

// SyncEvent describes a single sync activity item for the UI feed.
type SyncEvent struct {
	Timestamp int64  `json:"timestamp"`
	Direction string `json:"direction"`
	Kind      string `json:"kind"`
	Email     string `json:"email,omitempty"`
	Device    string `json:"device,omitempty"`
	Message   string `json:"message"`
}

// Status exposes non-secret runtime sync state to the admin API.
type Status struct {
	Role             Role            `json:"role"`
	Active           bool            `json:"active"`
	ConnectedSSE     bool            `json:"connectedSse"`
	Topic            string          `json:"topic,omitempty"`
	MachineID        string          `json:"machineId"`
	Hostname         string          `json:"hostname"`
	NtfyURL          string          `json:"ntfyUrl"`
	PassphraseSet    bool            `json:"passphraseSet"`
	PassphraseLength int             `json:"passphraseLength"`
	LastSyncAt       int64           `json:"lastSyncAt,omitempty"`
	LastError        string          `json:"lastError,omitempty"`
	Devices          []TrackedDevice `json:"devices"`
	Events           []SyncEvent     `json:"events"`
}

// PullResult reports the outcome of a manual or periodic pull batch.
type PullResult struct {
	Fetched  int `json:"fetched"`
	Imported int `json:"imported"`
	Skipped  int `json:"skipped"`
	Ignored  int `json:"ignored"`
	Errors   int `json:"errors"`
}

// PushResult reports the outcome of pushing eligible local accounts.
type PushResult struct {
	Pushed  int `json:"pushed"`
	Skipped int `json:"skipped"`
	Errors  int `json:"errors"`
}

// Envelope matches 9Router universalSyncEngine v2 JSON wire payload.
type Envelope struct {
	SenderMachineID string         `json:"senderMachineId"`
	Hostname        string         `json:"hostname,omitempty"`
	Account         AccountPayload `json:"account"`
	Action          string         `json:"action"`
	Timestamp       int64          `json:"timestamp"`
}

// AccountPayload carries normalized account metadata inside Envelope.
type AccountPayload struct {
	Provider             string                `json:"provider"`
	AuthType             string                `json:"authType,omitempty"`
	Name                 string                `json:"name,omitempty"`
	Email                string                `json:"email,omitempty"`
	DisplayName          string                `json:"displayName,omitempty"`
	IsActive             *bool                 `json:"isActive,omitempty"`
	TestStatus           string                `json:"testStatus,omitempty"`
	ProviderSpecificData *ProviderSpecificData `json:"providerSpecificData,omitempty"`
}

// ProviderSpecificData matches 9Router's aistudio2apiSync providerSpecificData layout.
type ProviderSpecificData struct {
	AIStudioAccount      string `json:"aistudioAccount,omitempty"`
	AIStudioCookiesGzip  string `json:"aistudioCookiesGzip,omitempty"`
	Locale               string `json:"locale,omitempty"`
	Timezone             string `json:"timezone,omitempty"`
	Note                 string `json:"note,omitempty"`
	State                string `json:"state,omitempty"`
	Enabled              *bool  `json:"enabled,omitempty"`
	VerificationRequired bool   `json:"verificationRequired,omitempty"`
}

// DefaultConfig returns safe disabled defaults with a persistent machine ID.
func DefaultConfig() Config {
	return Config{
		Role:      RoleOff,
		NtfyURL:   DefaultNtfyURL,
		MachineID: generateMachineID(),
	}
}

// Normalize fills defaults and normalizes whitespace/URLs without failing.
func (c *Config) Normalize() {
	switch Role(strings.ToLower(strings.TrimSpace(string(c.Role)))) {
	case RoleReceiver:
		c.Role = RoleReceiver
	case RoleSender:
		c.Role = RoleSender
	default:
		c.Role = RoleOff
	}
	c.Passphrase = strings.TrimSpace(c.Passphrase)
	c.NtfyURL = strings.TrimRight(strings.TrimSpace(c.NtfyURL), "/")
	if c.NtfyURL == "" {
		c.NtfyURL = DefaultNtfyURL
	}
	if strings.TrimSpace(c.MachineID) == "" {
		c.MachineID = generateMachineID()
	}
}

// Validate checks sync config constraints before persisting or starting the engine.
func (c Config) Validate() error {
	switch c.Role {
	case RoleOff, RoleReceiver, RoleSender:
	default:
		return fmt.Errorf("invalid sync role: %q", c.Role)
	}
	parsed, err := url.Parse(c.NtfyURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return errors.New("ntfyUrl must be a valid http or https URL")
	}
	if c.Role != RoleOff && len(c.Passphrase) < MinPassphraseLength {
		return fmt.Errorf("passphrase must be at least %d characters", MinPassphraseLength)
	}
	return nil
}

// LoadConfig loads sync settings from disk, returning DefaultConfig if absent.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultConfig(), nil
		}
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, err
	}
	cfg.Normalize()
	return cfg, nil
}

// SaveConfig atomically writes the sync configuration with restrictive permissions.
func SaveConfig(path string, cfg Config) error {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func generateMachineID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("as2a_%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
