package app

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

const (
	watchdogCacheTTL = 15 * time.Second
	watchdogWindow   = 15 * time.Minute
)

type watchdogCache struct {
	mu        sync.Mutex
	expiresAt time.Time
	report    api.WatchdogReport
	valid     bool
}

var (
	watchdogBearerRe = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
	watchdogKeyRe    = regexp.MustCompile(`\b(AIza[0-9A-Za-z\-_]{12,}|sk-[A-Za-z0-9\-_]{12,})`)
	watchdogProxyRe  = regexp.MustCompile(`(https?|socks5h?)://[^\s:@/]+:[^\s@/]+@`)
)

func redactWatchdogSecrets(input string) string {
	s := watchdogBearerRe.ReplaceAllString(input, "Bearer [REDACTED]")
	s = watchdogKeyRe.ReplaceAllString(s, "[REDACTED_KEY]")
	s = watchdogProxyRe.ReplaceAllString(s, "$1://[REDACTED]@")
	if len(s) > 260 {
		return s[:257] + "..."
	}
	return s
}

func (r *requestRegistry) recentLogs(window time.Duration, now time.Time) []api.AdminLog {
	if r == nil {
		return nil
	}
	cutoff := now.Add(-window)
	r.mu.Lock()
	defer r.mu.Unlock()
	start := len(r.logs)
	for i := len(r.logs) - 1; i >= 0; i-- {
		if r.logs[i].Time.Before(cutoff) {
			break
		}
		start = i
	}
	if start >= len(r.logs) {
		return nil
	}
	out := make([]api.AdminLog, len(r.logs)-start)
	copy(out, r.logs[start:])
	return out
}

// DiagnoseWatchdog runs an on-demand 4-layer health diagnostic with a 15s in-memory cache.
func (m *runtimeManager) DiagnoseWatchdog(ctx context.Context, forceRefresh bool) (api.WatchdogReport, error) {
	now := time.Now()
	if !forceRefresh {
		m.watchdog.mu.Lock()
		if m.watchdog.valid && now.Before(m.watchdog.expiresAt) {
			cached := m.watchdog.report
			cached.Cached = true
			m.watchdog.mu.Unlock()
			return cached, nil
		}
		m.watchdog.mu.Unlock()
	}

	report := m.buildWatchdogReport(ctx, now)
	m.watchdog.mu.Lock()
	m.watchdog.report = report
	m.watchdog.expiresAt = time.Now().Add(watchdogCacheTTL)
	m.watchdog.valid = true
	m.watchdog.mu.Unlock()
	return report, nil
}

func (m *runtimeManager) buildWatchdogReport(ctx context.Context, now time.Time) api.WatchdogReport {
	var issues []api.WatchdogIssue
	var metrics api.WatchdogMetrics

	issues = append(issues, m.diagnoseLogsLayer(now, &metrics)...)
	issues = append(issues, m.diagnoseRequestsLayer(ctx, now, &metrics)...)
	issues = append(issues, m.diagnoseAccountsLayer(ctx, now, &metrics)...)
	issues = append(issues, m.diagnoseRuntimeLayer(ctx, &metrics)...)

	severity := "ok"
	criticals, warnings := 0, 0
	for _, issue := range issues {
		if issue.Severity == "critical" {
			criticals++
			severity = "critical"
		} else {
			warnings++
			if severity == "ok" {
				severity = "warning"
			}
		}
	}

	title, summary := summarizeWatchdogReport(issues, criticals, warnings)
	if issues == nil {
		issues = []api.WatchdogIssue{}
	}
	return api.WatchdogReport{
		Severity:    severity,
		Title:       title,
		Summary:     summary,
		Issues:      issues,
		Metrics:     metrics,
		GeneratedAt: now.UTC(),
	}
}

func summarizeWatchdogReport(issues []api.WatchdogIssue, criticals, warnings int) (string, string) {
	if len(issues) == 0 {
		return "Hệ thống đang hoạt động ổn định",
			"Không phát hiện lỗi nghiêm trọng trên cả 4 lớp (Logs, Requests API, Tài khoản, và Runtime/Sidecar)."
	}
	title := fmt.Sprintf("Phát hiện %d cảnh báo cần lưu ý", warnings)
	if criticals > 0 {
		title = fmt.Sprintf("Phát hiện %d sự cố nghiêm trọng và %d cảnh báo", criticals, warnings)
	}
	limit := min(4, len(issues))
	parts := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		parts = append(parts, fmt.Sprintf("%d. %s", i+1, issues[i].Title))
	}
	return title, strings.Join(parts, " · ")
}
