package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type slotProcess struct {
	cmd  *exec.Cmd
	pid  int
	done chan struct{}
}

const defaultMaxDrainWait = 45 * time.Second

type autoDeployer struct {
	sw           *switcher
	runtimeDir   string
	watchBinary  string
	slotExes     map[slotID]string
	slotPreviews map[slotID]string

	mu             sync.Mutex
	procs          map[slotID]*slotProcess
	stopHook       func(slotID)
	drainInterval  time.Duration
	maxDrainWait   time.Duration
	disabled       atomic.Bool
	deploying      bool
	drainingSlot   slotID
	drainStartedAt time.Time
	drainStuck     bool
	lastSig        string
	pendingSig     string
	pendingStable  int
	failedSig      string
	lastError      string
	lastDeployAt   time.Time
}

func newAutoDeployer(sw *switcher, runtimeDir, watchBinary string) *autoDeployer {
	return &autoDeployer{
		sw:           sw,
		runtimeDir:   runtimeDir,
		watchBinary:  watchBinary,
		maxDrainWait: defaultMaxDrainWait,
		slotExes: map[slotID]string{
			slotA: filepath.Join(runtimeDir, "aistudio2api-a.exe"),
			slotB: filepath.Join(runtimeDir, "aistudio2api-b.exe"),
		},
		slotPreviews: map[slotID]string{
			slotA: "127.0.0.1:2150",
			slotB: "127.0.0.1:2151",
		},
		procs: make(map[slotID]*slotProcess),
	}
}

func fileSig(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return "", false
	}
	return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano()), true
}

func (d *autoDeployer) seedBaseline() {
	if d.watchBinary == "" {
		return
	}
	if sig, ok := fileSig(d.watchBinary); ok {
		d.mu.Lock()
		d.lastSig = sig
		d.mu.Unlock()
	}
}

type autoDeploySnapshot struct {
	Enabled        bool   `json:"enabled"`
	WatchBinary    string `json:"watchBinary,omitempty"`
	Deploying      bool   `json:"deploying"`
	DrainingSlot   string `json:"drainingSlot,omitempty"`
	DrainStartedAt string `json:"drainStartedAt,omitempty"`
	DrainStuck     bool   `json:"drainStuck,omitempty"`
	LastError      string `json:"lastError,omitempty"`
	LastDeployAt   string `json:"lastDeployAt,omitempty"`
	LastSig        string `json:"lastSig,omitempty"`
}

func (d *autoDeployer) snapshot() autoDeploySnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := autoDeploySnapshot{
		Enabled:      !d.disabled.Load(),
		WatchBinary:  d.watchBinary,
		Deploying:    d.deploying,
		DrainingSlot: string(d.drainingSlot),
		DrainStuck:   d.drainStuck,
		LastError:    d.lastError,
		LastSig:      d.lastSig,
	}
	if !d.drainStartedAt.IsZero() {
		s.DrainStartedAt = d.drainStartedAt.UTC().Format(time.RFC3339)
	}
	if !d.lastDeployAt.IsZero() {
		s.LastDeployAt = d.lastDeployAt.UTC().Format(time.RFC3339)
	}
	return s
}

func (d *autoDeployer) runWatcher(ctx context.Context) {
	if d.watchBinary == "" {
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.tick(ctx)
		}
	}
}

func (d *autoDeployer) tick(ctx context.Context) {
	if !d.isEnabled() {
		return
	}
	sig, ok := fileSig(d.watchBinary)
	if !ok {
		return
	}
	d.mu.Lock()
	if d.deploying || sig == d.lastSig || sig == d.failedSig {
		d.pendingSig = ""
		d.pendingStable = 0
		d.mu.Unlock()
		return
	}
	// Require 2 consecutive identical stat reads so we never deploy a half-written build.
	if sig != d.pendingSig {
		d.pendingSig = sig
		d.pendingStable = 1
		d.mu.Unlock()
		return
	}
	d.pendingStable++
	if d.pendingStable < 2 {
		d.mu.Unlock()
		return
	}
	d.pendingSig = ""
	d.pendingStable = 0
	d.mu.Unlock()

	if err := d.Deploy(ctx, d.watchBinary, sig); err != nil {
		d.mu.Lock()
		d.failedSig = sig
		d.mu.Unlock()
		slog.Warn("auto-deploy failed (won't retry same binary)", "binary", d.watchBinary, "error", err)
	}
}

func (d *autoDeployer) Deploy(ctx context.Context, sourceExe, sig string) error {
	d.mu.Lock()
	if d.deploying {
		d.mu.Unlock()
		return fmt.Errorf("deploy already in progress")
	}
	d.deploying = true
	d.lastError = ""
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		d.deploying = false
		d.mu.Unlock()
	}()

	active := d.sw.activeSlot().id
	target := slotB
	if active == slotB {
		target = slotA
	}
	targetExe := d.slotExes[target]
	targetState := d.sw.slots[target]

	d.stopSlotProcess(target)
	if err := copyFileAtomic(sourceExe, targetExe); err != nil {
		d.recordErr(err)
		return fmt.Errorf("copy binary to slot %s: %w", target, err)
	}

	proc, err := d.startSlotProcess(target, targetExe, targetState.httpAddr, targetState.tlsAddr, d.slotPreviews[target])
	if err != nil {
		d.recordErr(err)
		return fmt.Errorf("start slot %s: %w", target, err)
	}
	d.mu.Lock()
	d.procs[target] = proc
	d.mu.Unlock()

	// Wait up to 35s for new slot /health + MITM TLS port.
	if err := d.waitReady(ctx, targetState, 35*time.Second); err != nil {
		d.stopSlotProcess(target)
		d.recordErr(err)
		return fmt.Errorf("slot %s readiness failed: %w", target, err)
	}

	if err := d.sw.switchTo(ctx, target, false); err != nil {
		d.stopSlotProcess(target)
		d.recordErr(err)
		return fmt.Errorf("switch to slot %s failed: %w", target, err)
	}

	if sig == "" {
		sig, _ = fileSig(sourceExe)
	}
	d.mu.Lock()
	d.lastSig = sig
	d.failedSig = ""
	d.lastDeployAt = time.Now()
	d.lastError = ""
	d.mu.Unlock()

	// Drain old slot asynchronously without dropping active chats or aborting when an HTTP /deploy request finishes.
	go d.drainAndStop(context.WithoutCancel(ctx), active, 15*time.Second)
	slog.Info("zero-downtime deploy switched", "from", string(active), "to", string(target))
	return nil
}

func (d *autoDeployer) StartManagedSlot(slot slotID) error {
	targetExe := d.slotExes[slot]
	targetState := d.sw.slots[slot]
	if targetState == nil {
		return fmt.Errorf("unknown slot %s", slot)
	}
	proc, err := d.startSlotProcess(slot, targetExe, targetState.httpAddr, targetState.tlsAddr, d.slotPreviews[slot])
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.procs[slot] = proc
	d.mu.Unlock()
	return nil
}

func (d *autoDeployer) startSlotProcess(slot slotID, exe, httpAddr, tlsAddr, previewAddr string) (*slotProcess, error) {
	cmd := exec.Command(exe, "-open-ui=false")
	cmd.Dir = d.runtimeDir
	cmd.Env = append(os.Environ(),
		"LISTEN_ADDR="+httpAddr,
		"PREVIEW_LISTEN_ADDR="+previewAddr,
		"ANTIGRAVITY_MITM_ENABLED=true",
		"ANTIGRAVITY_MITM_LISTEN="+tlsAddr,
		"ANTIGRAVITY_MITM_HOSTS_AUTO=false",
		"AISTUDIO_INSTANCE_SUFFIX="+string(slot),
	)
	hideProcessWindow(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	sp := &slotProcess{
		cmd:  cmd,
		pid:  cmd.Process.Pid,
		done: make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(sp.done)
	}()
	slog.Info("started slot backend", "slot", string(slot), "pid", sp.pid, "http", httpAddr, "tls", tlsAddr)
	return sp, nil
}

func (d *autoDeployer) waitReady(ctx context.Context, st *slotState, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.sw.probeSlot(ctx, st); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return fmt.Errorf("timed out after %s waiting for %s / %s", timeout, st.httpAddr, st.tlsAddr)
}

func (d *autoDeployer) effectiveMaxDrainWait() time.Duration {
	if d.maxDrainWait > 0 {
		return d.maxDrainWait
	}
	if raw := strings.TrimSpace(os.Getenv("AISTUDIO_SWITCH_MAX_DRAIN_WAIT")); raw != "" {
		if val, err := time.ParseDuration(raw); err == nil && val > 0 {
			return val
		}
	}
	return defaultMaxDrainWait
}

func (d *autoDeployer) drainAndStop(ctx context.Context, slot slotID, timeout time.Duration) {
	st := d.sw.slots[slot]
	if st == nil {
		return
	}
	interval := d.drainInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	startedAt := time.Now()
	d.mu.Lock()
	d.drainingSlot = slot
	d.drainStartedAt = startedAt
	d.drainStuck = false
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		if d.drainingSlot == slot {
			d.drainingSlot = ""
			d.drainStartedAt = time.Time{}
			d.drainStuck = false
		}
		d.mu.Unlock()
	}()

	softDeadline := startedAt.Add(timeout)
	hardDeadline := startedAt.Add(d.effectiveMaxDrainWait())
	if hardDeadline.Before(softDeadline) {
		hardDeadline = softDeadline
	}
	warned := false
	for {
		if ctx.Err() != nil {
			return
		}
		activeConns := st.httpActive.Load() + st.tlsActive.Load()
		if activeConns == 0 {
			d.stopSlotProcess(slot)
			slog.Info("drained and stopped old slot", "slot", string(slot))
			return
		}
		now := time.Now()
		if now.After(hardDeadline) {
			d.stopSlotProcess(slot)
			slog.Warn("old slot exceeded max drain wait; forced stop", "slot", string(slot), "activeConns", activeConns)
			return
		}
		if !warned && now.After(softDeadline) {
			warned = true
			d.mu.Lock()
			if d.drainingSlot == slot {
				d.drainStuck = true
			}
			d.mu.Unlock()
			slog.Warn("old slot still has active connections after drain timeout; waiting until idle or max drain wait", "slot", string(slot), "activeConns", activeConns)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (d *autoDeployer) stopSlotProcess(slot slotID) {
	d.mu.Lock()
	proc := d.procs[slot]
	delete(d.procs, slot)
	hook := d.stopHook
	d.mu.Unlock()
	if hook != nil {
		hook(slot)
	}
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return
	}
	_ = proc.cmd.Process.Kill()
	select {
	case <-proc.done:
	case <-time.After(3 * time.Second):
	}
}

func (d *autoDeployer) recordErr(err error) {
	if err == nil {
		return
	}
	d.mu.Lock()
	d.lastError = err.Error()
	d.mu.Unlock()
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
