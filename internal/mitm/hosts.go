package mitm

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	hostsMarkerStart = "# AIStudio2API-MITM-START"
	hostsMarkerEnd   = "# AIStudio2API-MITM-END"
)

// DefaultHostsPath returns the platform hosts file location.
func DefaultHostsPath() string {
	if runtime.GOOS == "windows" {
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = `C:\Windows`
		}
		return filepath.Join(root, "System32", "drivers", "etc", "hosts")
	}
	return "/etc/hosts"
}

// HostsStatus summarizes whether AIStudio2API or external tools (e.g. 9router) manage intercepted hosts.
type HostsStatus struct {
	Path            string   `json:"path"`
	ManagedActive   bool     `json:"managedActive"`
	ExternalEntries bool     `json:"externalEntries"`
	ExternalLines   []string `json:"externalLines,omitempty"`
	ActiveHosts     []string `json:"activeHosts,omitempty"`
}

// HostsManager safely adds and removes marked MITM entries with CRLF atomic writes.
type HostsManager struct {
	path        string
	hosts       []string
	mu          sync.Mutex
	cachedValid bool
	cachedMtime time.Time
	cachedSize  int64
	cached      HostsStatus
}

// NewHostsManager creates a HostsManager targeting path (defaults to DefaultHostsPath).
func NewHostsManager(path string) *HostsManager {
	if strings.TrimSpace(path) == "" {
		path = DefaultHostsPath()
	}
	return &HostsManager{
		path:  path,
		hosts: append([]string(nil), InterceptedHosts...),
	}
}

// Status inspects the hosts file without modifying it, reusing the parsed snapshot while
// file mtime and size are unchanged.
func (hm *HostsManager) Status() (HostsStatus, error) {
	hm.mu.Lock()
	defer hm.mu.Unlock()
	if info, statErr := os.Stat(hm.path); statErr == nil {
		if hm.cachedValid && info.Size() == hm.cachedSize && info.ModTime().Equal(hm.cachedMtime) {
			return cloneHostsStatus(hm.cached), nil
		}
		raw, err := os.ReadFile(hm.path)
		if err != nil {
			return HostsStatus{Path: hm.path}, err
		}
		status := hm.inspect(string(raw))
		hm.cached = status
		hm.cachedMtime = info.ModTime()
		hm.cachedSize = info.Size()
		hm.cachedValid = true
		return cloneHostsStatus(status), nil
	} else if !os.IsNotExist(statErr) {
		return HostsStatus{Path: hm.path}, statErr
	}
	hm.cachedValid = false
	return hm.inspect(""), nil
}

func cloneHostsStatus(in HostsStatus) HostsStatus {
	if len(in.ActiveHosts) > 0 {
		in.ActiveHosts = append([]string(nil), in.ActiveHosts...)
	}
	if len(in.ExternalLines) > 0 {
		in.ExternalLines = append([]string(nil), in.ExternalLines...)
	}
	return in
}

// Apply writes the marked MITM block. When external bare entries exist (e.g. 9router) and takeOver is false,
// the file is left untouched so both tools can coexist safely.
func (hm *HostsManager) Apply(takeOver bool) (HostsStatus, error) {
	hm.mu.Lock()
	defer hm.mu.Unlock()

	raw, err := os.ReadFile(hm.path)
	if err != nil && !os.IsNotExist(err) {
		return HostsStatus{Path: hm.path}, err
	}
	content := string(raw)
	status := hm.inspect(content)
	if status.ExternalEntries && !takeOver {
		return status, nil
	}

	cleaned := hm.stripLines(content, takeOver)
	var b strings.Builder
	for _, line := range cleaned {
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	b.WriteString(hostsMarkerStart + "\r\n")
	for _, host := range hm.hosts {
		b.WriteString("127.0.0.1 " + host + "\r\n")
		b.WriteString("::1 " + host + "\r\n")
	}
	b.WriteString(hostsMarkerEnd + "\r\n")

	next := b.String()
	if next != content {
		if err := writeHostsAtomic(hm.path, []byte(next)); err != nil {
			return status, err
		}
	}
	hm.cachedValid = false
	return hm.inspect(next), nil
}

// Remove deletes only the AIStudio2API marked block, preserving all unrelated and external entries.
func (hm *HostsManager) Remove() error {
	hm.mu.Lock()
	defer hm.mu.Unlock()
	hm.cachedValid = false

	raw, err := os.ReadFile(hm.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	content := string(raw)
	status := hm.inspect(content)
	if !status.ManagedActive && !hasHostsMarkers(content) {
		return nil
	}
	cleaned := hm.stripLines(content, false)
	var b strings.Builder
	for _, line := range cleaned {
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	return writeHostsAtomic(hm.path, []byte(b.String()))
}

func hasHostsMarkers(content string) bool {
	for _, rawLine := range splitLines(content) {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == hostsMarkerStart || trimmed == hostsMarkerEnd {
			return true
		}
	}
	return false
}

func (hm *HostsManager) inspect(content string) HostsStatus {
	status := HostsStatus{Path: hm.path}
	inBlock := false
	activeSet := make(map[string]struct{})
	for _, rawLine := range splitLines(content) {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == hostsMarkerStart {
			inBlock = true
			continue
		}
		if trimmed == hostsMarkerEnd {
			inBlock = false
			continue
		}
		matchedHost := hm.matchManagedHost(trimmed)
		if matchedHost == "" {
			continue
		}
		activeSet[matchedHost] = struct{}{}
		if inBlock {
			status.ManagedActive = true
		} else {
			status.ExternalEntries = true
			status.ExternalLines = append(status.ExternalLines, trimmed)
		}
	}
	for _, h := range hm.hosts {
		if _, ok := activeSet[h]; ok {
			status.ActiveHosts = append(status.ActiveHosts, h)
		}
	}
	return status
}

func (hm *HostsManager) stripLines(content string, stripExternal bool) []string {
	lines := splitLines(content)
	out := make([]string, 0, len(lines))
	inBlock := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == hostsMarkerStart {
			inBlock = true
			continue
		}
		if trimmed == hostsMarkerEnd {
			inBlock = false
			continue
		}
		if inBlock {
			continue
		}
		if stripExternal && hm.matchManagedHost(trimmed) != "" {
			continue
		}
		out = append(out, line)
	}
	// Trim trailing blank lines before appending a fresh block.
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return out
}

func (hm *HostsManager) matchManagedHost(trimmedLine string) string {
	if trimmedLine == "" || strings.HasPrefix(trimmedLine, "#") {
		return ""
	}
	// Strip inline comment.
	if idx := strings.IndexByte(trimmedLine, '#'); idx >= 0 {
		trimmedLine = strings.TrimSpace(trimmedLine[:idx])
	}
	fields := strings.Fields(trimmedLine)
	if len(fields) < 2 {
		return ""
	}
	for _, field := range fields[1:] {
		norm := strings.ToLower(strings.TrimSuffix(field, "."))
		for _, target := range hm.hosts {
			if norm == target {
				return target
			}
		}
	}
	return ""
}

func splitLines(content string) []string {
	if content == "" {
		return nil
	}
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	if normalized == "" {
		return nil
	}
	return strings.Split(normalized, "\n")
}

// writeHostsAtomic performs write(.new) -> backup(.bak) -> rename(.new -> path) with rollback.
func writeHostsAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	newPath := path + ".new"
	bakPath := path + ".bak"

	if err := os.WriteFile(newPath, data, 0o644); err != nil {
		return fmt.Errorf("mitm: write hosts temp: %w", err)
	}
	_ = os.Remove(bakPath)

	hadOriginal := false
	if _, err := os.Stat(path); err == nil {
		hadOriginal = true
		if err := os.Rename(path, bakPath); err != nil {
			_ = os.Remove(newPath)
			return fmt.Errorf("mitm: backup hosts: %w", err)
		}
	}
	if err := os.Rename(newPath, path); err != nil {
		_ = os.Remove(newPath)
		if hadOriginal {
			_ = os.Rename(bakPath, path)
		}
		return fmt.Errorf("mitm: replace hosts: %w", err)
	}
	if hadOriginal {
		_ = os.Remove(bakPath)
	}
	return nil
}

// FlushDNS runs ipconfig /flushdns on Windows; it is a no-op on other OSes.
// Never call during unit tests.
func FlushDNS() error {
	if runtime.GOOS != "windows" {
		return nil
	}
	return flushDNSWindows()
}
