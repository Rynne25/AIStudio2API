package mitm

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	poolScheduleFileName  = "antigravity-pool-schedule.json"
	defaultAutoPingAnchor = "09:30"
	defaultAutoPingWindow = 5
	defaultAutoPingSlots  = 3
)

// PoolAutoPingConfig defines anchored daily local-time warmup scheduling (matches 9router's quotaPingSchedule).
type PoolAutoPingConfig struct {
	Enabled     bool     `json:"enabled"`
	Anchor      string   `json:"anchor"`
	WindowHours int      `json:"windowHours"`
	SlotsPerDay int      `json:"slotsPerDay"`
	Model       string   `json:"model,omitempty"`
	AccountIDs  []string `json:"accountIds,omitempty"` // empty = all healthy accounts
	LastSlotKey string   `json:"lastSlotKey,omitempty"`
	LastRunAt   string   `json:"lastRunAt,omitempty"`
	LastResult  string   `json:"lastResult,omitempty"`
}

// Normalize fills defaults and bounds for PoolAutoPingConfig.
func (c PoolAutoPingConfig) Normalize() PoolAutoPingConfig {
	h, m, err := parseAnchorHHMM(c.Anchor)
	if err != nil {
		h, m = 9, 30
	}
	c.Anchor = fmt.Sprintf("%02d:%02d", h, m)
	if c.WindowHours < 1 {
		c.WindowHours = defaultAutoPingWindow
	}
	if c.WindowHours > 24 {
		c.WindowHours = 24
	}
	if c.SlotsPerDay < 1 {
		c.SlotsPerDay = defaultAutoPingSlots
	}
	if c.SlotsPerDay > 8 {
		c.SlotsPerDay = 8
	}
	c.Model = strings.TrimSpace(c.Model)
	seen := make(map[string]bool, len(c.AccountIDs))
	cleaned := make([]string, 0, len(c.AccountIDs))
	for _, id := range c.AccountIDs {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			cleaned = append(cleaned, id)
		}
	}
	c.AccountIDs = cleaned
	return c
}

// SlotLabels returns the daily HH:MM local-time slots derived from Anchor, WindowHours, and SlotsPerDay.
func (c PoolAutoPingConfig) SlotLabels() []string {
	n := c.Normalize()
	h, m, _ := parseAnchorHHMM(n.Anchor)
	startMin := h*60 + m
	slots := make([]string, 0, n.SlotsPerDay)
	seen := make(map[string]bool, n.SlotsPerDay)
	for i := 0; i < n.SlotsPerDay; i++ {
		total := (startMin + i*n.WindowHours*60) % 1440
		lbl := fmt.Sprintf("%02d:%02d", total/60, total%60)
		if !seen[lbl] {
			seen[lbl] = true
			slots = append(slots, lbl)
		}
	}
	sort.Strings(slots)
	return slots
}

// NextSlot returns the next scheduled wall-clock execution time after now.
func (c PoolAutoPingConfig) NextSlot(now time.Time) time.Time {
	labels := c.SlotLabels()
	if len(labels) == 0 {
		return time.Time{}
	}
	loc := now.Location()
	for dayOffset := 0; dayOffset <= 1; dayOffset++ {
		base := now.AddDate(0, 0, dayOffset)
		for _, lbl := range labels {
			h, m, _ := parseAnchorHHMM(lbl)
			cand := time.Date(base.Year(), base.Month(), base.Day(), h, m, 0, 0, loc)
			if cand.After(now) {
				return cand
			}
		}
	}
	return time.Time{}
}

func parseAnchorHHMM(raw string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return 0, 0, errors.New("invalid HH:MM anchor")
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, errors.New("anchor out of range")
	}
	return h, m, nil
}

// PoolAutoPingView extends PoolAutoPingConfig with derived schedule preview fields.
type PoolAutoPingView struct {
	PoolAutoPingConfig
	Slots   []string `json:"slots"`
	NextRun string   `json:"nextRun,omitempty"`
}

func (p *AntigravityPool) schedulePath() string {
	return filepath.Join(p.dir, poolScheduleFileName)
}

func (p *AntigravityPool) loadSchedule() {
	var cfg PoolAutoPingConfig
	if err := LoadJSONFile(p.schedulePath(), &cfg); err != nil {
		p.autoPing = PoolAutoPingConfig{}.Normalize()
		return
	}
	p.autoPing = cfg.Normalize()
}

func (p *AntigravityPool) saveScheduleLocked() error {
	if p.dir == "" {
		return nil
	}
	data, err := json.MarshalIndent(p.autoPing, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p.schedulePath(), append(data, '\n'), 0o600)
}

// AutoPingStatus returns the current schedule configuration and next execution preview.
func (p *AntigravityPool) AutoPingStatus() PoolAutoPingView {
	p.mu.Lock()
	cfg := p.autoPing.Normalize()
	now := p.now()
	p.mu.Unlock()
	v := PoolAutoPingView{
		PoolAutoPingConfig: cfg,
		Slots:              cfg.SlotLabels(),
	}
	if cfg.Enabled {
		if next := cfg.NextSlot(now); !next.IsZero() {
			v.NextRun = next.UTC().Format(time.RFC3339)
		}
	}
	return v
}

// UpdateAutoPingConfig saves anchored auto-ping settings and starts/keeps the scheduler loop.
func (p *AntigravityPool) UpdateAutoPingConfig(next PoolAutoPingConfig) (PoolAutoPingView, error) {
	n := next.Normalize()
	p.mu.Lock()
	n.LastSlotKey = p.autoPing.LastSlotKey
	n.LastRunAt = p.autoPing.LastRunAt
	n.LastResult = p.autoPing.LastResult
	p.autoPing = n
	err := p.saveScheduleLocked()
	p.mu.Unlock()
	if err != nil {
		return p.AutoPingStatus(), err
	}
	return p.AutoPingStatus(), nil
}

func (p *AntigravityPool) startAutoPingLoop() {
	if p.dir == "" {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	if p.autoPingCancel != nil {
		p.autoPingCancel()
	}
	p.autoPingCancel = cancel
	p.mu.Unlock()
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.runDueAutoPing(ctx)
			}
		}
	}()
}

func (p *AntigravityPool) stopAutoPingLoop() {
	p.mu.Lock()
	cancel := p.autoPingCancel
	p.autoPingCancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (p *AntigravityPool) runDueAutoPing(ctx context.Context) {
	p.mu.Lock()
	cfg := p.autoPing.Normalize()
	if !cfg.Enabled || p.resolveClientSecretLocked() == "" {
		p.mu.Unlock()
		return
	}
	now := p.now()
	nowMin := now.Hour()*60 + now.Minute()
	dueSlot := ""
	for _, lbl := range cfg.SlotLabels() {
		h, m, _ := parseAnchorHHMM(lbl)
		slotMin := h*60 + m
		if nowMin >= slotMin && nowMin-slotMin <= 5 {
			key := fmt.Sprintf("%s@%s", now.Format("2006-01-02"), lbl)
			if key != cfg.LastSlotKey {
				dueSlot = key
				break
			}
		}
	}
	if dueSlot == "" {
		p.mu.Unlock()
		return
	}
	p.autoPing.LastSlotKey = dueSlot
	_ = p.saveScheduleLocked()
	accountIDs := append([]string(nil), cfg.AccountIDs...)
	model := cfg.Model
	p.mu.Unlock()

	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	var okCount, failCount, total int
	if len(accountIDs) == 0 {
		res, err := p.WarmupAccounts(runCtx, "", model)
		if err != nil {
			slog.Warn("mitm pool auto-ping failed", "slot", dueSlot, "error", err)
			p.recordAutoPingResult(dueSlot, fmt.Sprintf("error: %s", truncatePoolError(err.Error())))
			return
		}
		okCount, failCount, total = res.Succeeded, res.Failed, res.Total
	} else {
		for _, id := range accountIDs {
			res, err := p.WarmupAccounts(runCtx, id, model)
			if err != nil {
				failCount++
				continue
			}
			total += res.Total
			okCount += res.Succeeded
			failCount += res.Failed
		}
	}
	p.recordAutoPingResult(dueSlot, fmt.Sprintf("%d/%d ok (%d err)", okCount, total, failCount))
}

func (p *AntigravityPool) recordAutoPingResult(slotKey, summary string) {
	p.mu.Lock()
	p.autoPing.LastSlotKey = slotKey
	p.autoPing.LastRunAt = p.now().UTC().Format(time.RFC3339)
	p.autoPing.LastResult = summary
	_ = p.saveScheduleLocked()
	p.mu.Unlock()
}

// ============================================================================
// Local IDE / CLI Active Client Detection & Account Switcher
// ============================================================================

// ActiveClientTarget summarizes the account currently active in one local Antigravity client store.
type ActiveClientTarget struct {
	Target          string `json:"target"`
	Path            string `json:"path,omitempty"`
	Exists          bool   `json:"exists"`
	MatchedID       string `json:"matchedId,omitempty"`
	MatchedEmail    string `json:"matchedEmail,omitempty"`
	HasRefreshToken bool   `json:"hasRefreshToken"`
}

// ActiveClientsStatus reports detected accounts across local Antigravity stores.
type ActiveClientsStatus struct {
	Clients []ActiveClientTarget `json:"clients"`
}

// SwitchAccountResult describes the outcome of applying a pool account to local Antigravity stores.
type SwitchAccountResult struct {
	AccountID string   `json:"accountId"`
	Email     string   `json:"email"`
	Target    string   `json:"target"`
	Updated   []string `json:"updated"`
	BackedUp  []string `json:"backedUp,omitempty"`
}

var rtExtractRe = regexp.MustCompile(`1//[a-zA-Z0-9_\-.]+`)

func candidateIDEStateDBs() []string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		return []string{
			filepath.Join(appData, "Antigravity IDE", "User", "globalStorage", "state.vscdb"),
			filepath.Join(appData, "Antigravity", "User", "globalStorage", "state.vscdb"),
		}
	case "darwin":
		return []string{
			filepath.Join(home, "Library", "Application Support", "Antigravity IDE", "User", "globalStorage", "state.vscdb"),
			filepath.Join(home, "Library", "Application Support", "Antigravity", "User", "globalStorage", "state.vscdb"),
		}
	default:
		return []string{
			filepath.Join(home, ".config", "Antigravity IDE", "User", "globalStorage", "state.vscdb"),
			filepath.Join(home, ".config", "Antigravity", "User", "globalStorage", "state.vscdb"),
		}
	}
}

func cliTokenFilePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
}

// DetectActiveClients inspects local Antigravity state.vscdb and CLI token files and matches them to pool accounts.
func (p *AntigravityPool) DetectActiveClients() ActiveClientsStatus {
	p.mu.Lock()
	byRT := make(map[string]struct{ id, email string }, len(p.entries))
	for _, e := range p.entries {
		if e.refreshToken != "" {
			byRT[e.refreshToken] = struct{ id, email string }{e.id, e.email}
		}
	}
	p.mu.Unlock()

	var out ActiveClientsStatus
	for _, dbPath := range candidateIDEStateDBs() {
		label := "2.0"
		if strings.Contains(strings.ToLower(dbPath), "antigravity ide") {
			label = "ide"
		}
		t := ActiveClientTarget{Target: label, Path: dbPath}
		if _, err := os.Stat(dbPath); err == nil {
			t.Exists = true
			if rt := readRefreshTokenFromStateDB(dbPath); rt != "" {
				t.HasRefreshToken = true
				if m, ok := byRT[rt]; ok {
					t.MatchedID = m.id
					t.MatchedEmail = m.email
				}
			}
		}
		out.Clients = append(out.Clients, t)
	}

	cliPath := cliTokenFilePath()
	cli := ActiveClientTarget{Target: "cli", Path: cliPath}
	if raw, err := os.ReadFile(cliPath); err == nil {
		cli.Exists = true
		var parsed struct {
			Token struct {
				RefreshToken string `json:"refresh_token"`
			} `json:"token"`
			RefreshToken string `json:"refresh_token"`
		}
		rt := ""
		if json.Unmarshal(raw, &parsed) == nil {
			rt = strings.TrimSpace(parsed.Token.RefreshToken)
			if rt == "" {
				rt = strings.TrimSpace(parsed.RefreshToken)
			}
		}
		if rt != "" {
			cli.HasRefreshToken = true
			if m, ok := byRT[rt]; ok {
				cli.MatchedID = m.id
				cli.MatchedEmail = m.email
			}
		}
	}
	out.Clients = append(out.Clients, cli)
	return out
}

func readRefreshTokenFromStateDB(dbPath string) string {
	tmp, err := os.CreateTemp("", "ag-state-*.vscdb")
	if err != nil {
		return ""
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	src, err := os.Open(dbPath)
	if err != nil {
		return ""
	}
	dst, err := os.Create(tmpPath)
	if err != nil {
		_ = src.Close()
		return ""
	}
	_, copyErr := io.Copy(dst, io.LimitReader(src, 32<<20))
	_ = dst.Close()
	_ = src.Close()
	if copyErr != nil {
		return ""
	}

	db, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(tmpPath)+"?mode=ro&_busy_timeout=1500")
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()

	for _, key := range []string{"antigravityUnifiedStateSync.oauthToken", "jetskiStateSync.agentManagerInitState"} {
		var val string
		if err := db.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, key).Scan(&val); err != nil || val == "" {
			continue
		}
		if rt := extractRTFromUnifiedVal(val); rt != "" {
			return rt
		}
	}
	return ""
}

func extractRTFromUnifiedVal(raw string) string {
	if m := rtExtractRe.FindString(raw); m != "" {
		return m
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return ""
	}
	if m := rtExtractRe.FindString(string(decoded)); m != "" {
		return m
	}
	// Try one more base64 layer inside protobuf value.
	var tryScan func([]byte, int) string
	tryScan = func(b []byte, depth int) string {
		if depth > 5 {
			return ""
		}
		if m := rtExtractRe.FindString(string(b)); m != "" {
			return m
		}
		fields := parseProtoWire(b)
		for _, v := range fields {
			if m := tryScan(v, depth+1); m != "" {
				return m
			}
			s := strings.TrimSpace(string(v))
			if dec, err := base64.StdEncoding.DecodeString(s); err == nil && len(dec) > 4 {
				if m := tryScan(dec, depth+1); m != "" {
					return m
				}
			} else if dec, err := base64.RawStdEncoding.DecodeString(s); err == nil && len(dec) > 4 {
				if m := tryScan(dec, depth+1); m != "" {
					return m
				}
			}
		}
		return ""
	}
	return tryScan(decoded, 0)
}

func parseProtoWire(buf []byte) [][]byte {
	var out [][]byte
	off := 0
	for off < len(buf) {
		tag, n := binary.Uvarint(buf[off:])
		if n <= 0 {
			break
		}
		off += n
		switch tag & 7 {
		case 0:
			_, vn := binary.Uvarint(buf[off:])
			if vn <= 0 {
				return out
			}
			off += vn
		case 1:
			off += 8
		case 2:
			ln, lnBytes := binary.Uvarint(buf[off:])
			if lnBytes <= 0 || off+lnBytes+int(ln) > len(buf) {
				return out
			}
			off += lnBytes
			out = append(out, buf[off:off+int(ln)])
			off += int(ln)
		case 5:
			off += 4
		default:
			return out
		}
	}
	return out
}

func pbVarint(v uint64) []byte {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(b[:], v)
	return b[:n]
}

func pbTag(field uint64, wire uint64) []byte {
	return pbVarint((field << 3) | wire)
}

func pbBytes(field uint64, data []byte) []byte {
	var out []byte
	out = append(out, pbTag(field, 2)...)
	out = append(out, pbVarint(uint64(len(data)))...)
	out = append(out, data...)
	return out
}

func pbString(field uint64, s string) []byte {
	return pbBytes(field, []byte(s))
}

func pbVarintField(field uint64, v uint64) []byte {
	var out []byte
	out = append(out, pbTag(field, 0)...)
	out = append(out, pbVarint(v)...)
	return out
}

func buildOAuthUnifiedTokenPayload(accessToken, refreshToken string, expiresAt time.Time, isGcpTos bool) string {
	expSec := uint64(expiresAt.Unix())
	if expiresAt.IsZero() {
		expSec = uint64(time.Now().Add(time.Hour).Unix())
	}
	var inner []byte
	inner = append(inner, pbString(1, accessToken)...)
	inner = append(inner, pbString(2, "Bearer")...)
	inner = append(inner, pbString(3, refreshToken)...)
	inner = append(inner, pbBytes(4, pbVarintField(1, expSec))...)
	innerB64 := base64.StdEncoding.EncodeToString(inner)

	tokenEntry := append(pbString(1, "oauthTokenInfoSentinelKey"), pbBytes(2, pbString(1, innerB64))...)
	authCtx, _ := json.Marshal(map[string]any{
		"context": map[string]any{
			"isGcpTos": isGcpTos,
		},
	})
	authEntry := append(pbString(1, "authStateWithContextSentinelKey"), pbBytes(2, pbString(1, string(authCtx)))...)

	var outer []byte
	outer = append(outer, pbBytes(1, tokenEntry)...)
	outer = append(outer, pbBytes(1, authEntry)...)
	return base64.StdEncoding.EncodeToString(outer)
}

func buildUserStatusPayload(email string) string {
	emailEntry := append(pbString(1, "email"), pbBytes(2, pbString(1, email))...)
	var outer []byte
	outer = append(outer, pbBytes(1, emailEntry)...)
	return base64.StdEncoding.EncodeToString(outer)
}

func randomHex16() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// SwitchLocalAccount refreshes the target pool account and writes its credentials to local Antigravity IDE/2.0/CLI stores.
// It always creates a .bak backup before modifying state.vscdb.
func (p *AntigravityPool) SwitchLocalAccount(ctx context.Context, id, target string) (SwitchAccountResult, error) {
	id = strings.TrimSpace(id)
	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" {
		target = "ide"
	}
	if target != "ide" && target != "2.0" && target != "cli" && target != "all" {
		return SwitchAccountResult{}, fmt.Errorf("mitm pool: unsupported switch target %q", target)
	}

	p.mu.Lock()
	var entry *poolEntry
	for _, e := range p.entries {
		if e.id == id {
			entry = e
			break
		}
	}
	if entry == nil {
		p.mu.Unlock()
		return SwitchAccountResult{}, errors.New("mitm pool: account not found")
	}
	email := entry.email
	rt := entry.refreshToken
	exp := entry.expiresAt
	accessTok := entry.accessToken
	hasSecret := p.resolveClientSecretLocked() != ""
	p.mu.Unlock()

	if hasSecret {
		if tok, err := p.ensureToken(ctx, entry, true); err == nil {
			accessTok = tok
			p.mu.Lock()
			exp = entry.expiresAt
			p.mu.Unlock()
		}
	}

	res := SwitchAccountResult{
		AccountID: id,
		Email:     email,
		Target:    target,
	}

	wantDB := func(dbPath string) bool {
		if target == "all" {
			return true
		}
		isIDE := strings.Contains(strings.ToLower(dbPath), "antigravity ide")
		return (target == "ide" && isIDE) || (target == "2.0" && !isIDE)
	}

	if target == "ide" || target == "2.0" || target == "all" {
		payload := buildOAuthUnifiedTokenPayload(accessTok, rt, exp, false)
		userStatus := buildUserStatusPayload(email)
		for _, dbPath := range candidateIDEStateDBs() {
			if !wantDB(dbPath) {
				continue
			}
			if _, err := os.Stat(dbPath); err != nil {
				continue
			}
			bakPath := dbPath + ".bak-aistudio"
			if err := copyFileOnce(dbPath, bakPath); err == nil {
				res.BackedUp = append(res.BackedUp, bakPath)
			}
			if err := injectStateDB(dbPath, payload, userStatus, email); err != nil {
				return res, fmt.Errorf("mitm pool: update %s: %w", dbPath, err)
			}
			res.Updated = append(res.Updated, dbPath)
		}
	}

	if target == "cli" || target == "all" {
		cliPath := cliTokenFilePath()
		if err := os.MkdirAll(filepath.Dir(cliPath), 0o700); err != nil {
			return res, err
		}
		body, _ := json.MarshalIndent(map[string]any{
			"token": map[string]any{
				"access_token":  accessTok,
				"token_type":    "Bearer",
				"refresh_token": rt,
				"expiry":        exp.UTC().Format(time.RFC3339),
			},
			"email": email,
			"id":    randomHex16(),
		}, "", "  ")
		if err := writeFileAtomic(cliPath, append(body, '\n'), 0o600); err != nil {
			return res, err
		}
		res.Updated = append(res.Updated, cliPath)
	}

	if len(res.Updated) == 0 {
		return res, fmt.Errorf("mitm pool: no local Antigravity target found for %q", target)
	}
	return res, nil
}

func injectStateDB(dbPath, oauthPayload, userStatusPayload, email string) error {
	db, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(dbPath)+"?_busy_timeout=3000")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT INTO ItemTable (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	pairs := [][2]string{
		{"antigravityUnifiedStateSync.oauthToken", oauthPayload},
		{"antigravityUnifiedStateSync.userStatus", userStatusPayload},
		{"antigravity.profileEmail", email},
	}
	for _, kv := range pairs {
		if _, err := stmt.Exec(kv[0], kv[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func copyFileOnce(srcPath, dstPath string) error {
	if _, err := os.Stat(dstPath); err == nil {
		return nil
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	return err
}
