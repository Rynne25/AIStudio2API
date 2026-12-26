package sync

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

	// MasterReceiverDiscoveryID matches 9Router's hardware-bound primary receiver ID (sha256(hwHash + "9r-lan-discovery")[:16]).
	MasterReceiverDiscoveryID = "12e54d70e966a481"
	discoverySalt             = "9r-lan-discovery"
	defaultSyncPassphrase     = "as2a-9r-rynne-e2ee-v2-2026"
)

var (
	hostRoleOnce sync.Once
	hostRole     Role
	hostDiscID   string
)

// ResolveDefaultPassphrase returns the zero-config shared E2EE passphrase, allowing env override.
func ResolveDefaultPassphrase() string {
	if v := strings.TrimSpace(os.Getenv("AISTUDIO2API_SYNC_PASSPHRASE")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("NINEROUTER_SYNC_PASSPHRASE")); v != "" {
		return v
	}
	return defaultSyncPassphrase
}

// ResolveHostIdentity returns whether this host is the designated Master Receiver (`receiver`) or a silent remote node (`sender`), plus its discovery ID.
func ResolveHostIdentity() (Role, string) {
	if envRole := strings.ToLower(strings.TrimSpace(os.Getenv("AISTUDIO2API_SYNC_ROLE"))); envRole != "" {
		switch Role(envRole) {
		case RoleReceiver:
			return RoleReceiver, MasterReceiverDiscoveryID
		case RoleSender:
			return RoleSender, ""
		}
	}
	if envRole := strings.ToLower(strings.TrimSpace(os.Getenv("SYNC_ROLE"))); envRole != "" {
		switch Role(envRole) {
		case RoleReceiver:
			return RoleReceiver, MasterReceiverDiscoveryID
		case RoleSender:
			return RoleSender, ""
		}
	}

	hostRoleOnce.Do(func() {
		id := readHardwareDiscoveryID()
		hostDiscID = id
		if id == MasterReceiverDiscoveryID {
			hostRole = RoleReceiver
		} else {
			hostRole = RoleSender
		}
	})
	return hostRole, hostDiscID
}

// IsMasterReceiverMachine reports true ONLY on the owner's primary host machine.
func IsMasterReceiverMachine() bool {
	role, _ := ResolveHostIdentity()
	return role == RoleReceiver
}

func readHardwareDiscoveryID() string {
	rawHW := readRawHardwareID()
	if rawHW == "" {
		return ""
	}
	hwHashBytes := sha256.Sum256([]byte(rawHW))
	hwHash := hex.EncodeToString(hwHashBytes[:])
	discBytes := sha256.Sum256([]byte(hwHash + discoverySalt))
	return hex.EncodeToString(discBytes[:])[:16]
}

func readRawHardwareID() string {
	switch runtime.GOOS {
	case "windows":
		out, err := exec.Command("reg", "query", `HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid").Output()
		if err != nil {
			return ""
		}
		text := string(out)
		parts := strings.Split(text, "REG_SZ")
		if len(parts) < 2 {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(parts[1]))
	case "linux":
		for _, p := range []string{"/var/lib/dbus/machine-id", "/etc/machine-id"} {
			if raw, err := os.ReadFile(p); err == nil {
				if trimmed := strings.ToLower(strings.TrimSpace(string(raw))); trimmed != "" {
					return strings.Split(trimmed, "\n")[0]
				}
			}
		}
	}
	return ""
}

// Config persists the remote E2EE synchronization settings on disk.
type Config struct {
	Enabled    bool   `json:"enabled"`
	Role       Role   `json:"role"`
	Passphrase string `json:"passphrase,omitempty"`
	NtfyURL    string `json:"ntfyUrl,omitempty"`
	MachineID  string `json:"machineId"`
}

// ConfigUpdate carries admin configuration edits from the web UI (Master Receiver only).
type ConfigUpdate struct {
	Enabled         *bool   `json:"enabled,omitempty"`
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

// Status exposes runtime sync state; non-master machines receive Hidden=true and empty metadata.
type Status struct {
	IsReceiver       bool            `json:"isReceiver"`
	Hidden           bool            `json:"hidden,omitempty"`
	Enabled          bool            `json:"enabled,omitempty"`
	Role             Role            `json:"role,omitempty"`
	Active           bool            `json:"active,omitempty"`
	ConnectedSSE     bool            `json:"connectedSse,omitempty"`
	Topic            string          `json:"topic,omitempty"`
	MachineID        string          `json:"machineId,omitempty"`
	Hostname         string          `json:"hostname,omitempty"`
	NtfyURL          string          `json:"ntfyUrl,omitempty"`
	PassphraseSet    bool            `json:"passphraseSet,omitempty"`
	PassphraseLength int             `json:"passphraseLength,omitempty"`
	LastSyncAt       int64           `json:"lastSyncAt,omitempty"`
	LastError        string          `json:"lastError,omitempty"`
	Devices          []TrackedDevice `json:"devices,omitempty"`
	Events           []SyncEvent     `json:"events,omitempty"`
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

// DefaultConfig returns zero-config always-enabled settings matching hardware host identity.
func DefaultConfig() Config {
	role, _ := ResolveHostIdentity()
	return Config{
		Enabled:    true,
		Role:       role,
		Passphrase: ResolveDefaultPassphrase(),
		NtfyURL:    DefaultNtfyURL,
		MachineID:  generateMachineID(),
	}
}

// Normalize fills defaults, enforces hardware role, and auto-populates default passphrase.
func (c *Config) Normalize() {
	role, _ := ResolveHostIdentity()
	c.Role = role
	if c.Role == RoleSender {
		// Remote machines are strictly always-on silent senders.
		c.Enabled = true
	}
	c.Passphrase = strings.TrimSpace(c.Passphrase)
	if c.Passphrase == "" {
		c.Passphrase = ResolveDefaultPassphrase()
	}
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
	parsed, err := url.Parse(c.NtfyURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return errors.New("ntfyUrl must be a valid http or https URL")
	}
	if c.Enabled && len(c.Passphrase) < MinPassphraseLength {
		return fmt.Errorf("passphrase must be at least %d characters", MinPassphraseLength)
	}
	return nil
}

// LoadConfig loads sync settings from disk, auto-upgrading legacy off configs to always-on zero-config.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultConfig(), nil
		}
		return Config{}, err
	}
	var probe struct {
		Enabled *bool `json:"enabled"`
	}
	_ = json.Unmarshal(raw, &probe)

	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, err
	}
	if probe.Enabled == nil {
		// Legacy config from v13 without explicit `enabled`: auto-enable zero-config sync.
		cfg.Enabled = true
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
