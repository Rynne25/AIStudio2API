package app

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

func (m *runtimeManager) diagnoseLogsLayer(now time.Time, metrics *api.WatchdogMetrics) []api.WatchdogIssue {
	logs := m.requests.recentLogs(watchdogWindow, now)
	var errSamples []string
	for _, entry := range logs {
		level := strings.ToUpper(strings.TrimSpace(entry.Level))
		switch level {
		case "ERROR", "FATAL":
			metrics.LogErrors++
			errSamples = append(errSamples, redactWatchdogSecrets(fmt.Sprintf("[%s] %s: %s", level, entry.Source, entry.Message)))
		case "WARN", "WARNING":
			metrics.LogWarnings++
		}
	}
	if metrics.LogErrors == 0 {
		return nil
	}
	if len(errSamples) > 4 {
		errSamples = errSamples[len(errSamples)-4:]
	}
	severity := "warning"
	title := fmt.Sprintf("Logs ghi nhận %d lỗi trong 15 phút gần đây", metrics.LogErrors)
	if metrics.LogErrors >= 5 {
		if metrics.LogErrors >= 15 {
			severity = "critical"
		}
		title = fmt.Sprintf("Logs phát sinh %d lỗi liên tiếp trong 15 phút", metrics.LogErrors)
	}
	return []api.WatchdogIssue{{
		Severity:     severity,
		Layer:        "logs",
		Title:        title,
		RootCause:    fmt.Sprintf("Phát hiện %d log ERROR và %d log WARN trong bộ đệm runtime.", metrics.LogErrors, metrics.LogWarnings),
		Evidence:     errSamples,
		SuggestedFix: "Mở trang Logs để xem chi tiết nguyên nhân và xác định module phát sinh lỗi.",
		Route:        "/logs",
	}}
}

func (m *runtimeManager) diagnoseRequestsLayer(ctx context.Context, now time.Time, metrics *api.WatchdogMetrics) []api.WatchdogIssue {
	if m.ledger == nil {
		return nil
	}
	report, err := m.ledger.Usage(ctx, api.UsageQuery{From: now.Add(-watchdogWindow), To: now, Bucket: watchdogWindow, Location: time.Local})
	if err != nil {
		return nil
	}
	totals := report.Totals
	metrics.RecentRequests = totals.Requests
	metrics.FailedCount = totals.Failed
	metrics.RateLimitedCount = totals.RateLimited
	metrics.P95LatencyMS = totals.Duration.P95MS
	if totals.Requests > 0 {
		metrics.ErrorRatePct = float64(totals.Failed) * 100 / float64(totals.Requests)
	}

	evidence := m.recentFailedRequestEvidence(ctx, now)
	var issues []api.WatchdogIssue
	if totals.Failed >= 3 || (totals.Requests >= 5 && metrics.ErrorRatePct >= 35) {
		sev := "warning"
		if totals.Failed >= 8 || metrics.ErrorRatePct >= 60 {
			sev = "critical"
		}
		issues = append(issues, api.WatchdogIssue{
			Severity:     sev,
			Layer:        "requests",
			Title:        fmt.Sprintf("Tỉ lệ lỗi API tăng cao (%d lỗi, %.0f%% thất bại)", totals.Failed, metrics.ErrorRatePct),
			RootCause:    fmt.Sprintf("Trong 15 phút có %d request (%d lỗi, %d bị 429).", totals.Requests, totals.Failed, totals.RateLimited),
			Evidence:     evidence,
			SuggestedFix: "Kiểm tra trang Usage để xem model/tài khoản nào đang trả lỗi hoặc timeout.",
			Route:        "/usage",
		})
	}
	if totals.RateLimited >= 3 {
		sev := "warning"
		if totals.RateLimited >= 10 {
			sev = "critical"
		}
		issues = append(issues, api.WatchdogIssue{
			Severity:     sev,
			Layer:        "requests",
			Title:        fmt.Sprintf("Bão giới hạn tốc độ / hết quota (%d lần 429)", totals.RateLimited),
			RootCause:    "Upstream liên tục trả về giới hạn tốc độ hoặc hết hạn mức trong 15 phút qua.",
			Evidence:     evidence,
			SuggestedFix: "Kiểm tra Quota tài khoản, thêm tài khoản dự phòng hoặc giảm tải đồng thời.",
			Route:        "/accounts",
		})
	}
	if totals.Duration.P95MS >= 25000 {
		sev := "warning"
		if totals.Duration.P95MS >= 45000 {
			sev = "critical"
		}
		issues = append(issues, api.WatchdogIssue{
			Severity:     sev,
			Layer:        "requests",
			Title:        fmt.Sprintf("Độ trễ phản hồi tăng mạnh (p95: %.1fs)", totals.Duration.P95MS/1000),
			RootCause:    fmt.Sprintf("Độ trễ p95 đạt %.1fs (trung bình %.1fs) trong 15 phút gần đây.", totals.Duration.P95MS/1000, totals.Duration.AvgMS/1000),
			Evidence:     evidence,
			SuggestedFix: "Kiểm tra Proxy Pool hoặc model đang bị nghẽn từ phía upstream.",
			Route:        "/usage",
		})
	}
	return issues
}

func (m *runtimeManager) recentFailedRequestEvidence(ctx context.Context, now time.Time) []string {
	page, err := m.ledger.Records(ctx, api.UsageRecordQuery{From: now.Add(-watchdogWindow), To: now, Limit: 20})
	if err != nil {
		return nil
	}
	var evidence []string
	for _, rec := range page.Items {
		if rec.State != "failed" && rec.Status < 400 {
			continue
		}
		msg := redactWatchdogSecrets(strings.TrimSpace(rec.Error))
		evidence = append(evidence, fmt.Sprintf("%s/%s -> HTTP %d %s", rec.Account, rec.Model, rec.Status, msg))
		if len(evidence) >= 4 {
			break
		}
	}
	return evidence
}

func (m *runtimeManager) diagnoseAccountsLayer(ctx context.Context, now time.Time, metrics *api.WatchdogMetrics) []api.WatchdogIssue {
	accounts, err := m.Accounts(ctx)
	if err != nil {
		return nil
	}
	cooldowns, _ := m.Cooldowns(ctx)
	coolingMap := make(map[string]string)
	for _, cd := range cooldowns {
		if cd.Until.After(now) {
			coolingMap[cd.AccountID] = cd.Reason
		}
	}

	var readyCount int
	var expiredLabels, errorEvidence, proxyEvidence []string
	for _, acct := range accounts {
		if !acct.Enabled {
			continue
		}
		metrics.EnabledAccounts++
		_, isCooling := coolingMap[acct.ID]
		if isCooling {
			metrics.CoolingAccounts++
		}
		if acct.VerificationRequired || acct.LoginExpiring || acct.State == "expired" || acct.State == "restricted" {
			metrics.ExpiredAccounts++
			expiredLabels = append(expiredLabels, acct.Label)
		}
		if acct.State == "error" || acct.CatalogError != "" {
			metrics.ErrorAccounts++
			ev := redactWatchdogSecrets(fmt.Sprintf("%s (%s): %s", acct.Label, acct.State, acct.CatalogError))
			errorEvidence = append(errorEvidence, ev)
			if isProxyErrorText(acct.CatalogError) || isProxyErrorText(acct.Message) {
				proxyEvidence = append(proxyEvidence, ev)
			}
		}
		if !isCooling && (acct.State == "ready" || acct.State == "busy") && !acct.VerificationRequired {
			readyCount++
		}
	}

	var issues []api.WatchdogIssue
	if metrics.EnabledAccounts > 0 && readyCount == 0 {
		issues = append(issues, api.WatchdogIssue{
			Severity:     "critical",
			Layer:        "accounts",
			Title:        "Toàn bộ tài khoản đang bật đều không khả dụng",
			RootCause:    fmt.Sprintf("%d tài khoản đang bật: %d đang làm mát, %d lỗi, %d hết hạn/cần xác minh.", metrics.EnabledAccounts, metrics.CoolingAccounts, metrics.ErrorAccounts, metrics.ExpiredAccounts),
			Evidence:     capEvidence(errorEvidence, 4),
			SuggestedFix: "Mở trang Accounts để đăng nhập lại tài khoản hết hạn hoặc xóa cooldown.",
			Route:        "/accounts",
		})
	} else if len(expiredLabels) > 0 {
		issues = append(issues, api.WatchdogIssue{
			Severity:     "warning",
			Layer:        "accounts",
			Title:        fmt.Sprintf("%d tài khoản cần làm mới cookie / xác minh lại", len(expiredLabels)),
			RootCause:    "Cookie phiên đăng nhập sắp hết hạn hoặc bị Google yêu cầu xác minh bổ sung.",
			Evidence:     capEvidence(expiredLabels, 4),
			SuggestedFix: "Thực hiện Re-auth hoặc kiểm tra xác minh cho các tài khoản được liệt kê.",
			Route:        "/accounts",
		})
	}
	if len(proxyEvidence) > 0 {
		issues = append(issues, api.WatchdogIssue{
			Severity:     "warning",
			Layer:        "accounts",
			Title:        fmt.Sprintf("Phát hiện %d lỗi kết nối Proxy trên tài khoản", len(proxyEvidence)),
			RootCause:    "Proxy cấu hình cho tài khoản không phản hồi hoặc từ chối kết nối.",
			Evidence:     capEvidence(proxyEvidence, 4),
			SuggestedFix: "Kiểm tra lại Proxy của tài khoản hoặc chuyển sang kết nối trực tiếp / proxy dự phòng.",
			Route:        "/accounts",
		})
	}
	return issues
}

func (m *runtimeManager) diagnoseRuntimeLayer(ctx context.Context, metrics *api.WatchdogMetrics) []api.WatchdogIssue {
	var issues []api.WatchdogIssue
	if st, err := m.Status(ctx); err == nil {
		metrics.ServiceRunning = st.Running
		metrics.CamoufoxReady = st.Camoufox.Ready
		if !st.Running && st.State != "LAUNCHING" {
			issues = append(issues, api.WatchdogIssue{
				Severity:     "warning",
				Layer:        "runtime",
				Title:        "Dịch vụ AIStudio2API đang ở trạng thái dừng",
				RootCause:    fmt.Sprintf("Trạng thái hiện tại: %s.", st.State),
				Evidence:     []string{fmt.Sprintf("state=%s, running=%v", st.State, st.Running)},
				SuggestedFix: "Bấm Khởi động dịch vụ trên bảng điều khiển để tiếp tục phục vụ request.",
				Route:        "/settings",
			})
		}
		if st.Camoufox.Error != "" {
			issues = append(issues, api.WatchdogIssue{
				Severity:     "warning",
				Layer:        "runtime",
				Title:        "Camoufox / WAA runtime gặp lỗi chuẩn bị",
				RootCause:    redactWatchdogSecrets(st.Camoufox.Error),
				Evidence:     []string{redactWatchdogSecrets(st.Camoufox.Error)},
				SuggestedFix: "Kiểm tra kết nối mạng hoặc tải lại Camoufox trong phần Settings.",
				Route:        "/settings",
			})
		}
	}
	if m.antigravity != nil {
		if agSt, err := m.antigravity.Status(ctx); err == nil {
			metrics.MITMRunning = agSt.Gateway.Running
			if agSt.MITM.Enabled && !agSt.Gateway.Running {
				issues = append(issues, api.WatchdogIssue{
					Severity:     "warning",
					Layer:        "runtime",
					Title:        "Antigravity MITM Gateway đang tắt dù đã bật cấu hình",
					RootCause:    redactWatchdogSecrets(agSt.Gateway.LastError),
					Evidence:     []string{fmt.Sprintf("mitmEnabled=true, running=false, addr=%s", agSt.MITM.ListenAddr)},
					SuggestedFix: "Mở trang Antigravity để kiểm tra cổng lắng nghe, quyền quản trị hoặc chạy Doctor.",
					Route:        "/antigravity",
				})
			}
		}
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	allocMB := mem.Alloc / (1024 * 1024)
	if allocMB >= 1400 {
		sev := "warning"
		if allocMB >= 2200 {
			sev = "critical"
		}
		issues = append(issues, api.WatchdogIssue{
			Severity:     sev,
			Layer:        "runtime",
			Title:        fmt.Sprintf("Mức sử dụng RAM tiến trình cao (%d MB Alloc)", allocMB),
			RootCause:    "Bộ nhớ heap đang vượt ngưỡng cảnh báo, có thể do nhiều worker hoặc request đồng thời.",
			Evidence:     []string{fmt.Sprintf("allocMB=%d, sysMB=%d", allocMB, mem.Sys/(1024*1024))},
			SuggestedFix: "Kiểm tra số worker WAA đang mở hoặc khởi động lại dịch vụ nếu RAM tiếp tục tăng.",
			Route:        "/logs",
		})
	}
	return issues
}

func isProxyErrorText(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "proxy") || strings.Contains(lower, "socks") || strings.Contains(lower, "dial tcp")
}

func capEvidence(items []string, limit int) []string {
	if len(items) <= limit {
		return items
	}
	return items[:limit]
}
