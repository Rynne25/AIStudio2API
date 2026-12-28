package sync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

const (
	pollInterval      = 45 * time.Second
	httpActionTimeout = 20 * time.Second
	importTimeout     = 45 * time.Second
	sseReconnectBase  = 3 * time.Second
	sseReconnectMax   = 30 * time.Second
	senderBootDelay   = 3 * time.Second
	maxHTTPBodyBytes  = 4 << 20
)

// AccountSnapshot represents the minimal local account fields exported to remote peers.
type AccountSnapshot struct {
	ID            string
	Email         string
	Note          string
	Locale        string
	Timezone      string
	Enabled       bool
	State         string
	Cookies       []aistudio.StateCookie
	AuthExtension *aistudio.AuthExtension
}

// RemoteImportInput contains decrypted cookie state ready for local account creation.
type RemoteImportInput struct {
	Email         string
	Note          string
	Locale        string
	Timezone      string
	Cookies       []aistudio.StateCookie
	AuthExtension *aistudio.AuthExtension
}

// Backend bridges Engine with AIStudio2API's runtime account pool and logger.
type Backend interface {
	ListAccountSnapshots(ctx context.Context) ([]AccountSnapshot, error)
	GetAccountSnapshot(ctx context.Context, accountID string) (AccountSnapshot, bool, error)
	AccountExists(ctx context.Context, email string) bool
	ImportRemoteAccount(ctx context.Context, input RemoteImportInput) error
	Log(level string, message string, attrs ...any)
}

type ntfyMessage struct {
	ID      string `json:"id"`
	Event   string `json:"event"`
	Message string `json:"message"`
	Time    int64  `json:"time"`
}

type trackedDeviceState struct {
	MachineID   string
	Hostname    string
	FirstSeen   int64
	LastSeen    int64
	PacketCount int
	Accounts    map[string]struct{}
}

// Engine executes strict one-way E2EE account synchronization over ntfy.sh.
type Engine struct {
	configPath string
	backend    Backend
	httpClient *http.Client
	sseClient  *http.Client
	hostname   string

	mu            sync.RWMutex
	cfg           Config
	parentCtx     context.Context
	workerCancel  context.CancelFunc
	workerWG      sync.WaitGroup
	generation    uint64
	sseConnected  bool
	lastSyncAt    int64
	lastError     string
	devices       map[string]*trackedDeviceState
	events        []SyncEvent
	processedSet  map[string]struct{}
	processedRing []string
	inFlightEmail map[string]struct{}
	pullMu        sync.Mutex
}

// NewEngine loads saved config from disk and initializes the sync engine.
func NewEngine(configPath string, backend Backend) (*Engine, error) {
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("load sync config: %w", err)
	}
	hostname, _ := os.Hostname()
	if strings.TrimSpace(hostname) == "" {
		hostname = "aistudio2api"
	}

	baseTransport, _ := http.DefaultTransport.(*http.Transport)
	var transport *http.Transport
	if baseTransport != nil {
		transport = baseTransport.Clone()
	} else {
		transport = &http.Transport{}
	}

	e := &Engine{
		configPath:    configPath,
		backend:       backend,
		httpClient:    &http.Client{Timeout: httpActionTimeout, Transport: transport},
		sseClient:     &http.Client{Transport: transport},
		hostname:      hostname,
		cfg:           cfg,
		devices:       make(map[string]*trackedDeviceState),
		events:        []SyncEvent{},
		processedSet:  make(map[string]struct{}),
		inFlightEmail: make(map[string]struct{}),
	}
	return e, nil
}

// SetHTTPClients overrides HTTP clients for deterministic unit testing.
func (e *Engine) SetHTTPClients(actionClient, sseClient *http.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if actionClient != nil {
		e.httpClient = actionClient
	}
	if sseClient != nil {
		e.sseClient = sseClient
	}
}

// Start begins background sync workers according to the hardware host identity.
func (e *Engine) Start(ctx context.Context) {
	e.mu.Lock()
	e.parentCtx = ctx
	e.restartWorkersLocked(senderBootDelay)
	e.mu.Unlock()
}

// Stop cancels all background workers and waits for exit.
func (e *Engine) Stop() {
	e.mu.Lock()
	cancel := e.workerCancel
	e.workerCancel = nil
	e.generation++
	e.sseConnected = false
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.workerWG.Wait()
}

// Status returns non-secret sync state on Master Receiver, or `{isReceiver: false, hidden: true}` on remote machines.
func (e *Engine) Status() Status {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if e.cfg.Role != RoleReceiver {
		return Status{
			IsReceiver: false,
			Hidden:     true,
		}
	}

	topic := ""
	if len(e.cfg.Passphrase) >= MinPassphraseLength {
		if t, _, err := DeriveTopicAndKey(e.cfg.Passphrase); err == nil {
			topic = t
		}
	}

	devices := make([]TrackedDevice, 0, len(e.devices))
	for _, dev := range e.devices {
		accounts := make([]string, 0, len(dev.Accounts))
		for acc := range dev.Accounts {
			accounts = append(accounts, acc)
		}
		sort.Strings(accounts)
		devices = append(devices, TrackedDevice{
			MachineID:   dev.MachineID,
			Hostname:    dev.Hostname,
			FirstSeen:   dev.FirstSeen,
			LastSeen:    dev.LastSeen,
			PacketCount: dev.PacketCount,
			Accounts:    accounts,
		})
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].LastSeen > devices[j].LastSeen })

	events := make([]SyncEvent, len(e.events))
	copy(events, e.events)

	return Status{
		IsReceiver:       true,
		Hidden:           false,
		Enabled:          e.cfg.Enabled,
		Role:             e.cfg.Role,
		Active:           e.cfg.Enabled && topic != "",
		ConnectedSSE:     e.sseConnected,
		Topic:            topic,
		MachineID:        e.cfg.MachineID,
		Hostname:         e.hostname,
		NtfyURL:          e.cfg.NtfyURL,
		PassphraseSet:    len(e.cfg.Passphrase) > 0,
		PassphraseLength: len(e.cfg.Passphrase),
		LastSyncAt:       e.lastSyncAt,
		LastError:        e.lastError,
		Devices:          devices,
		Events:           events,
	}
}

// UpdateConfig validates, persists, and restarts sync workers (Master Receiver only).
func (e *Engine) UpdateConfig(update ConfigUpdate) (Status, error) {
	e.mu.Lock()
	if e.cfg.Role != RoleReceiver {
		e.mu.Unlock()
		return Status{}, errors.New("cấu hình đồng bộ chỉ khả dụng trên máy chủ nhận (Master Receiver)")
	}
	next := e.cfg
	if update.Enabled != nil {
		next.Enabled = *update.Enabled
	}
	if strings.TrimSpace(update.NtfyURL) != "" {
		next.NtfyURL = update.NtfyURL
	}
	if update.ClearPassphrase {
		next.Passphrase = ""
		if update.Enabled == nil {
			next.Enabled = false
		}
	} else if update.Passphrase != nil {
		trimmed := strings.TrimSpace(*update.Passphrase)
		if trimmed != "" {
			next.Passphrase = trimmed
		}
	}
	next.Normalize()
	if err := next.Validate(); err != nil {
		e.mu.Unlock()
		return Status{}, err
	}
	if err := SaveConfig(e.configPath, next); err != nil {
		e.mu.Unlock()
		return Status{}, err
	}
	e.cfg = next
	e.lastError = ""
	e.restartWorkersLocked(300 * time.Millisecond)
	e.mu.Unlock()

	e.addEvent("system", "config", "", "", fmt.Sprintf("Đã cập nhật đồng bộ từ xa (bật=%v)", next.Enabled))
	return e.Status(), nil
}

func (e *Engine) restartWorkersLocked(senderDelay time.Duration) {
	if e.workerCancel != nil {
		e.workerCancel()
		e.workerCancel = nil
	}
	e.generation++
	gen := e.generation
	e.sseConnected = false
	if e.parentCtx == nil || e.parentCtx.Err() != nil {
		return
	}
	if !e.cfg.Enabled || len(e.cfg.Passphrase) < MinPassphraseLength {
		return
	}
	topic, key, err := DeriveTopicAndKey(e.cfg.Passphrase)
	if err != nil {
		e.lastError = err.Error()
		return
	}
	wCtx, cancel := context.WithCancel(e.parentCtx)
	e.workerCancel = cancel

	if e.cfg.Role == RoleSender {
		e.workerWG.Add(1)
		go func() {
			defer e.workerWG.Done()
			if senderDelay > 0 {
				timer := time.NewTimer(senderDelay)
				select {
				case <-wCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			_, _ = e.PushAll(wCtx)
		}()
		return
	}

	ntfyURL := e.cfg.NtfyURL
	machineID := e.cfg.MachineID

	e.workerWG.Add(2)
	go func() {
		defer e.workerWG.Done()
		e.runPollLoop(wCtx, ntfyURL, topic, key, machineID)
	}()
	go func() {
		defer e.workerWG.Done()
		e.runSSELoop(wCtx, gen, ntfyURL, topic, key, machineID)
	}()
}

// PullNow manually polls the ntfy topic when operating as Receiver.
func (e *Engine) PullNow(ctx context.Context) (PullResult, error) {
	cfg, client := e.snapshotClientConfig()
	if cfg.Role != RoleReceiver {
		return PullResult{}, errors.New("chỉ máy nhận (Receiver) mới có thể kéo tài khoản")
	}
	if !cfg.Enabled {
		return PullResult{}, errors.New("đồng bộ từ xa đang tắt trên máy nhận")
	}
	topic, key, err := DeriveTopicAndKey(cfg.Passphrase)
	if err != nil {
		return PullResult{}, err
	}
	return e.pollOnce(ctx, client, cfg.NtfyURL, topic, key, cfg.MachineID)
}

// PushAll encrypts and uploads all eligible local accounts when operating as Sender.
func (e *Engine) PushAll(ctx context.Context) (PushResult, error) {
	cfg, client := e.snapshotClientConfig()
	if cfg.Role != RoleSender {
		return PushResult{}, errors.New("chỉ máy gửi (Sender) mới có thể đẩy tài khoản")
	}
	if !cfg.Enabled {
		return PushResult{}, errors.New("đồng bộ từ xa đang tắt")
	}
	topic, key, err := DeriveTopicAndKey(cfg.Passphrase)
	if err != nil {
		return PushResult{}, err
	}
	if e.backend == nil {
		return PushResult{}, errors.New("sync backend is not initialized")
	}
	snapshots, err := e.backend.ListAccountSnapshots(ctx)
	if err != nil {
		return PushResult{}, err
	}
	var res PushResult
	for _, snap := range snapshots {
		if ctx.Err() != nil {
			break
		}
		if !isExportableSnapshot(snap) {
			res.Skipped++
			continue
		}
		if err := e.publishSnapshot(ctx, client, cfg.NtfyURL, topic, key, cfg.MachineID, snap); err != nil {
			res.Errors++
			e.setLastError(err.Error())
			continue
		}
		res.Pushed++
	}
	if res.Pushed > 0 {
		e.addEvent("push", "batch", "", "", fmt.Sprintf("Đã đẩy %d tài khoản (%d bỏ qua, %d lỗi)", res.Pushed, res.Skipped, res.Errors))
	}
	return res, nil
}

// NotifyAccountSaved pushes a single local account asynchronously when acting as Sender.
func (e *Engine) NotifyAccountSaved(accountID string) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || e.backend == nil {
		return
	}
	cfg, client := e.snapshotClientConfig()
	if cfg.Role != RoleSender || !cfg.Enabled {
		return
	}
	topic, key, err := DeriveTopicAndKey(cfg.Passphrase)
	if err != nil {
		return
	}
	parent := e.lifecycleContext()
	e.workerWG.Add(1)
	go func() {
		defer e.workerWG.Done()
		ctx, cancel := context.WithTimeout(parent, httpActionTimeout)
		defer cancel()
		snap, ok, snapErr := e.backend.GetAccountSnapshot(ctx, accountID)
		if snapErr != nil || !ok || !isExportableSnapshot(snap) {
			return
		}
		if err := e.publishSnapshot(ctx, client, cfg.NtfyURL, topic, key, cfg.MachineID, snap); err != nil {
			e.setLastError(err.Error())
			e.backend.Log("WARN", "Đẩy đồng bộ tài khoản thất bại", "account", snap.Email, "error", err)
		}
	}()
}

func isExportableSnapshot(snap AccountSnapshot) bool {
	if !snap.Enabled || len(snap.Cookies) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(snap.State)) {
	case string(aistudio.AccountRestricted), string(aistudio.AccountAuthRequired):
		return false
	}
	return true
}

func (e *Engine) publishSnapshot(ctx context.Context, client *http.Client, ntfyURL, topic string, key []byte, machineID string, snap AccountSnapshot) error {
	cookiesGzip, err := CompressCookiesGzip(snap.Cookies)
	if err != nil {
		return err
	}
	authExtGzip, err := CompressAuthExtensionGzip(snap.AuthExtension)
	if err != nil {
		return err
	}
	email := strings.TrimSpace(snap.Email)
	if email == "" {
		email = snap.ID
	}
	active := snap.Enabled
	enabled := snap.Enabled
	env := Envelope{
		SenderMachineID: machineID,
		Hostname:        e.hostname,
		Action:          "upsert",
		Timestamp:       time.Now().UnixMilli(),
		Account: AccountPayload{
			Provider:    "aistudio2api",
			AuthType:    "cookies",
			Name:        email,
			Email:       email,
			DisplayName: cmpNonEmpty(snap.Note, email),
			IsActive:    &active,
			TestStatus:  "active",
			ProviderSpecificData: &ProviderSpecificData{
				AIStudioAccount:           email,
				AIStudioCookiesGzip:       cookiesGzip,
				AIStudioAuthExtensionGzip: authExtGzip,
				Locale:                    snap.Locale,
				Timezone:                  snap.Timezone,
				Note:                      snap.Note,
				State:                     snap.State,
				Enabled:                   &enabled,
			},
		},
	}
	ciphertext, err := EncryptPayload(env, key)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/%s", ntfyURL, topic), strings.NewReader(ciphertext))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ntfy trả HTTP %d", resp.StatusCode)
	}
	e.mu.Lock()
	e.lastSyncAt = time.Now().UnixMilli()
	e.lastError = ""
	e.mu.Unlock()
	e.addEvent("push", "pushed", email, e.hostname, "Đã mã hóa và đẩy lên relay")
	return nil
}

func (e *Engine) runPollLoop(ctx context.Context, ntfyURL, topic string, key []byte, machineID string) {
	_, client := e.snapshotClientConfig()
	_, _ = e.pollOnce(ctx, client, ntfyURL, topic, key, machineID)

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = e.pollOnce(ctx, client, ntfyURL, topic, key, machineID)
		}
	}
}

func (e *Engine) runSSELoop(ctx context.Context, gen uint64, ntfyURL, topic string, key []byte, machineID string) {
	backoff := sseReconnectBase
	for ctx.Err() == nil {
		connected := e.consumeSSE(ctx, gen, ntfyURL, topic, key, machineID)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = sseReconnectBase
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, sseReconnectMax)
	}
}

func (e *Engine) consumeSSE(ctx context.Context, gen uint64, ntfyURL, topic string, key []byte, machineID string) bool {
	e.mu.RLock()
	client := e.sseClient
	e.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/%s/sse", ntfyURL, topic), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		e.setSSEConnected(gen, false, err.Error())
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.setSSEConnected(gen, false, fmt.Sprintf("SSE HTTP %d", resp.StatusCode))
		return false
	}

	e.setSSEConnected(gen, true, "")
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxHTTPBodyBytes)
	for scanner.Scan() {
		if ctx.Err() != nil {
			break
		}
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var msg ntfyMessage
		if err := json.Unmarshal([]byte(payload), &msg); err != nil {
			continue
		}
		e.processNtfyMessage(ctx, msg, key, machineID, nil)
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		e.setSSEConnected(gen, false, err.Error())
		if e.backend != nil {
			e.backend.Log("WARN", "SSE stream read error", "error", err)
		}
		return false
	}
	e.setSSEConnected(gen, false, "")
	return true
}

func (e *Engine) pollOnce(ctx context.Context, client *http.Client, ntfyURL, topic string, key []byte, machineID string) (PullResult, error) {
	e.pullMu.Lock()
	defer e.pullMu.Unlock()

	var res PullResult
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/%s/json?poll=1&since=24h", ntfyURL, topic), nil)
	if err != nil {
		return res, err
	}
	req.Header.Set("Accept", "application/x-ndjson, application/json")
	resp, err := client.Do(req)
	if err != nil {
		e.setLastError(err.Error())
		return res, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("ntfy poll HTTP %d", resp.StatusCode)
		e.setLastError(err.Error())
		return res, err
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes*4))
	if err != nil {
		e.setLastError(err.Error())
		return res, err
	}

	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), maxHTTPBodyBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg ntfyMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		e.processNtfyMessage(ctx, msg, key, machineID, &res)
	}
	if err := scanner.Err(); err != nil {
		e.setLastError(err.Error())
		if e.backend != nil {
			e.backend.Log("WARN", "Sync poll scan error", "error", err)
		}
		return res, err
	}
	return res, nil
}

func (e *Engine) processNtfyMessage(ctx context.Context, msg ntfyMessage, key []byte, ownMachineID string, res *PullResult) {
	if msg.Event != "message" || strings.TrimSpace(msg.Message) == "" {
		return
	}

	var env Envelope
	if err := DecryptPayload(msg.Message, key, &env); err != nil {
		return
	}
	if !e.rememberMessageID(msg.ID) {
		return
	}
	if env.SenderMachineID == "" || env.SenderMachineID == ownMachineID {
		return
	}
	if res != nil {
		res.Fetched++
	}
	e.recordDevice(env)

	provider := strings.ToLower(strings.TrimSpace(env.Account.Provider))
	if provider != "aistudio2api" || env.Account.ProviderSpecificData == nil || env.Account.ProviderSpecificData.AIStudioCookiesGzip == "" {
		if res != nil {
			res.Ignored++
		}
		return
	}

	psd := env.Account.ProviderSpecificData
	if psd.VerificationRequired || (env.Account.IsActive != nil && !*env.Account.IsActive) || strings.EqualFold(psd.State, string(aistudio.AccountRestricted)) {
		if res != nil {
			res.Ignored++
		}
		return
	}

	email := strings.ToLower(strings.TrimSpace(cmpNonEmpty(psd.AIStudioAccount, env.Account.Email, env.Account.Name)))
	if email == "" || !strings.Contains(email, "@") {
		if res != nil {
			res.Ignored++
		}
		return
	}
	if e.backend == nil {
		return
	}
	if !e.claimEmail(email) {
		if res != nil {
			res.Skipped++
		}
		return
	}
	defer e.releaseEmail(email)

	// DBSC Protection: never overwrite an existing local account!
	if e.backend.AccountExists(ctx, email) {
		if res != nil {
			res.Skipped++
		}
		e.addEvent("pull", "skipped", email, cmpNonEmpty(env.Hostname, env.SenderMachineID), "Đã tồn tại cục bộ (giữ nguyên DBSC)")
		return
	}

	cookies, err := DecompressCookiesGzip(psd.AIStudioCookiesGzip)
	if err != nil {
		if res != nil {
			res.Errors++
		}
		e.setLastError(err.Error())
		return
	}
	var authExt *aistudio.AuthExtension
	if psd.AIStudioAuthExtensionGzip != "" {
		authExt, err = DecompressAuthExtensionGzip(psd.AIStudioAuthExtensionGzip)
		if err != nil {
			if res != nil {
				res.Errors++
			}
			e.setLastError(err.Error())
			return
		}
	}

	importCtx, cancel := context.WithTimeout(ctx, importTimeout)
	defer cancel()
	err = e.backend.ImportRemoteAccount(importCtx, RemoteImportInput{
		Email:         email,
		Note:          psd.Note,
		Locale:        psd.Locale,
		Timezone:      psd.Timezone,
		Cookies:       cookies,
		AuthExtension: authExt,
	})
	if err != nil {
		if res != nil {
			res.Errors++
		}
		e.setLastError(err.Error())
		e.addEvent("pull", "error", email, cmpNonEmpty(env.Hostname, env.SenderMachineID), err.Error())
		return
	}
	if res != nil {
		res.Imported++
	}
	e.addEvent("pull", "imported", email, cmpNonEmpty(env.Hostname, env.SenderMachineID), "Đã nhập tài khoản mới từ xa")
}

func (e *Engine) rememberMessageID(id string) bool {
	if id == "" {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, seen := e.processedSet[id]; seen {
		return false
	}
	if len(e.processedRing) >= MaxProcessedIDs {
		evict := e.processedRing[0]
		copy(e.processedRing, e.processedRing[1:])
		e.processedRing[len(e.processedRing)-1] = id
		delete(e.processedSet, evict)
	} else {
		e.processedRing = append(e.processedRing, id)
	}
	e.processedSet[id] = struct{}{}
	return true
}

func (e *Engine) claimEmail(email string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, busy := e.inFlightEmail[email]; busy {
		return false
	}
	e.inFlightEmail[email] = struct{}{}
	return true
}

func (e *Engine) releaseEmail(email string) {
	e.mu.Lock()
	delete(e.inFlightEmail, email)
	e.mu.Unlock()
}

func (e *Engine) recordDevice(env Envelope) {
	e.mu.Lock()
	defer e.mu.Unlock()

	ts := env.Timestamp
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	dev, ok := e.devices[env.SenderMachineID]
	if !ok {
		if len(e.devices) >= MaxTrackedDevices {
			var oldestKey string
			var oldestTime int64 = 1<<62 - 1
			for k, v := range e.devices {
				if v.LastSeen < oldestTime {
					oldestTime = v.LastSeen
					oldestKey = k
				}
			}
			delete(e.devices, oldestKey)
		}
		dev = &trackedDeviceState{
			MachineID: env.SenderMachineID,
			Hostname:  cmpNonEmpty(env.Hostname, env.SenderMachineID),
			FirstSeen: ts,
			LastSeen:  ts,
			Accounts:  make(map[string]struct{}),
		}
		e.devices[env.SenderMachineID] = dev
	}
	dev.PacketCount++
	if env.Hostname != "" {
		dev.Hostname = env.Hostname
	}
	if ts < dev.FirstSeen {
		dev.FirstSeen = ts
	}
	if ts > dev.LastSeen {
		dev.LastSeen = ts
	}
	if env.Account.Provider != "" {
		label := cmpNonEmpty(env.Account.Email, env.Account.Name, "default")
		if len(dev.Accounts) < 200 {
			dev.Accounts[env.Account.Provider+":"+label] = struct{}{}
		}
	}
	if ts > e.lastSyncAt {
		e.lastSyncAt = ts
	}
}

func (e *Engine) addEvent(direction, kind, email, device, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ev := SyncEvent{
		Timestamp: time.Now().UnixMilli(),
		Direction: direction,
		Kind:      kind,
		Email:     email,
		Device:    device,
		Message:   message,
	}
	e.events = append([]SyncEvent{ev}, e.events...)
	if len(e.events) > MaxEvents {
		e.events = e.events[:MaxEvents]
	}
}

func (e *Engine) setSSEConnected(gen uint64, connected bool, lastErr string) {
	e.mu.Lock()
	if e.generation == gen {
		e.sseConnected = connected
		if lastErr != "" {
			e.lastError = lastErr
		} else if connected {
			e.lastError = ""
		}
	}
	e.mu.Unlock()
}

func (e *Engine) setLastError(msg string) {
	e.mu.Lock()
	e.lastError = msg
	e.mu.Unlock()
}

func (e *Engine) snapshotClientConfig() (Config, *http.Client) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg, e.httpClient
}

func (e *Engine) lifecycleContext() context.Context {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.parentCtx != nil {
		return e.parentCtx
	}
	return context.Background()
}

func cmpNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
