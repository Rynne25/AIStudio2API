package app

import (
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

func TestRedactWatchdogSecrets(t *testing.T) {
	in := "auth failed with Bearer secret-token-123 and key AIzaSyD1234567890abcdef via http://user:pass123@127.0.0.1:8080"
	out := redactWatchdogSecrets(in)
	if strings.Contains(out, "secret-token-123") || strings.Contains(out, "AIzaSyD1234567890abcdef") || strings.Contains(out, "pass123") {
		t.Fatalf("secrets were not redacted: %s", out)
	}
	if !strings.Contains(out, "Bearer [REDACTED]") || !strings.Contains(out, "[REDACTED_KEY]") || !strings.Contains(out, "http://[REDACTED]@127.0.0.1:8080") {
		t.Fatalf("unexpected redaction output: %s", out)
	}
}

func TestDiagnoseLogsLayerAndRecentLogs(t *testing.T) {
	now := time.Now()
	reg := &requestRegistry{
		logs: []api.AdminLog{
			{Time: now.Add(-30 * time.Minute), Level: "ERROR", Source: "old", Message: "ignored old error"},
			{Time: now.Add(-2 * time.Minute), Level: "WARN", Source: "pool", Message: "warn 1"},
			{Time: now.Add(-1 * time.Minute), Level: "ERROR", Source: "mitm", Message: "Bearer tok123456 failed"},
		},
	}

	m := &runtimeManager{requests: reg}
	var metrics api.WatchdogMetrics
	issues := m.diagnoseLogsLayer(now, &metrics)
	if metrics.LogErrors != 1 || metrics.LogWarnings != 1 {
		t.Fatalf("expected 1 error and 1 warn, got %+v", metrics)
	}
	if len(issues) != 1 || issues[0].Severity != "warning" || issues[0].Layer != "logs" {
		t.Fatalf("unexpected issues: %+v", issues)
	}
	if strings.Contains(issues[0].Evidence[0], "tok123456") {
		t.Fatalf("expected secret redacted in evidence: %v", issues[0].Evidence)
	}
}

func TestSummarizeWatchdogReport(t *testing.T) {
	title, summary := summarizeWatchdogReport(nil, 0, 0)
	if title == "" || summary == "" {
		t.Fatal("expected non-empty ok summary")
	}

	issues := []api.WatchdogIssue{
		{Severity: "critical", Title: "Crit 1"},
		{Severity: "warning", Title: "Warn 1"},
	}
	title, summary = summarizeWatchdogReport(issues, 1, 1)
	if !strings.Contains(title, "1 sự cố nghiêm trọng") || !strings.Contains(summary, "Crit 1") {
		t.Fatalf("unexpected summary: %q / %q", title, summary)
	}
}
