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

	// Primary receiver hardware ID can be overridden via AISTUDIO2API_SYNC_MASTER_ID.
	discoverySalt = "aistudio2api-lan-discovery"
)

var (
	hostRoleOnce sync.Once
	hostRole     Role
	hostDiscID   string
)

// ResolveDefaultPassphrase returns the E2EE passphrase from environment variables if configured, or empty string otherwise.
func ResolveDefaultPassphrase() string {
	if v := strings.TrimSpace(os.Getenv("AISTUDIO2API_SYNC_PASSPHRASE")); v != "" {
		return v
	}
	return ""
}

// ResolveHostIdentity returns whether this host is the designated Master Receiver (`receiver`) or a silent remote node (`sender`), plus its discovery ID.
func ResolveHostIdentity() (Role, string) {
	if envRole := strings.ToLower(strings.TrimSpace(os.Getenv("AISTUDIO2API_SYNC_ROLE"))); envRole != "" {
		switch Role(envRole) {
		case RoleReceiver:
			return RoleReceiver, readHardwareDiscoveryID()
		case RoleSender:
			return RoleSender, ""
		}
	}
	if envRole := strings.ToLower(strings.TrimSpace(os.Getenv("SYNC_ROLE"))); envRole != "" {
		switch Role(envRole) {
		case RoleReceiver:
			return RoleReceiver, readHardwareDiscoveryID()
		case RoleSender:
			return RoleSender, ""
		}
	}

	hostRoleOnce.Do(func() {
		id := readHardwareDiscoveryID()
		hostDiscID = id
		masterID := strings.TrimSpace(strings.ToLower(os.Getenv("AISTUDIO2API_SYNC_MASTER_ID")))
		if masterID != "" && id != "" && id == masterID {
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

// Envelope defines AIStudio2API's encrypted sync v2 JSON wire payload.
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

// ProviderSpecificData carries account cookie sync metadata inside AccountPayload.
type ProviderSpecificData struct {
	AIStudioAccount           string `json:"aistudioAccount,omitempty"`
	AIStudioCookiesGzip       string `json:"aistudioCookiesGzip,omitempty"`
	AIStudioAuthExtensionGzip string `json:"aistudioAuthExtensionGzip,omitempty"`
	Locale                    string `json:"locale,omitempty"`
	Timezone                  string `json:"timezone,omitempty"`
	Note                      string `json:"note,omitempty"`
	State                     string `json:"state,omitempty"`
	Enabled                   *bool  `json:"enabled,omitempty"`
	VerificationRequired      bool   `json:"verificationRequired,omitempty"`
}

// DefaultConfig returns disabled-by-default sync settings matching hardware host identity.
func DefaultConfig() Config {
	role, _ := ResolveHostIdentity()
	return Config{
		Enabled:    false,
		Role:       role,
		Passphrase: ResolveDefaultPassphrase(),
		NtfyURL:    DefaultNtfyURL,
		MachineID:  generateMachineID(),
	}
}

// Normalize trims fields, enforces hardware role, and fills non-secret defaults.
func (c *Config) Normalize() {
	role, _ := ResolveHostIdentity()
	c.Role = role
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
	parsed, err := url.Parse(c.NtfyURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return errors.New("ntfyUrl must be a valid http or https URL")
	}
	if c.Enabled && len(c.Passphrase) < MinPassphraseLength {
		return fmt.Errorf("passphrase must be at least %d characters", MinPassphraseLength)
	}
	return nil
}

// LoadConfig loads sync settings from disk without auto-enabling legacy configs.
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
	tmpFile, err := os.CreateTemp(dir, ".sync-cfg-*.tmp")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func generateMachineID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("as2a_%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
