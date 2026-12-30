package mitm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultQuotaModelsURL  = "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels"
	defaultQuotaSummaryURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
	defaultWarmupURL       = "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent"
	defaultPoolUserAgent   = "antigravity/1.19.6"
	defaultClientVersion   = "1.19.6"
	defaultWarmupModel     = "gemini-2.5-flash"
	defaultMaxOpBodyBytes  = 2 << 20
)

var defaultWarmupModels = []string{
	"gemini-2.5-flash",
	"gemini-2.5-pro",
	"claude-sonnet-4-5",
}

// PoolQuotaGroup represents one model or weekly/session quota bucket for an account.
type PoolQuotaGroup struct {
	Key                 string  `json:"key"`
	DisplayName         string  `json:"displayName,omitempty"`
	RemainingPercentage float64 `json:"remainingPercentage"`
	ResetAt             string  `json:"resetAt,omitempty"`
	Unlimited           bool    `json:"unlimited,omitempty"`
	Category            string  `json:"category,omitempty"`
}

// PoolQuotaSnapshot caches the latest fetched quota telemetry for one pool account.
type PoolQuotaSnapshot struct {
	FetchedAt     string           `json:"fetchedAt"`
	Groups        []PoolQuotaGroup `json:"groups,omitempty"`
	MinRemaining  float64          `json:"minRemaining"`
	SoonestReset  string           `json:"soonestReset,omitempty"`
	Error         string           `json:"error,omitempty"`
}

// PoolWarmupItem describes the warmup outcome for one account.
type PoolWarmupItem struct {
	ID              string `json:"id"`
	Email           string `json:"email"`
	OK              bool   `json:"ok"`
	Model           string `json:"model,omitempty"`
	StatusCode      int    `json:"statusCode,omitempty"`
	Error           string `json:"error,omitempty"`
	ValidationURL   string `json:"validationUrl,omitempty"`
	AppealURL       string `json:"appealUrl,omitempty"`
	DisableReason   string `json:"disableReason,omitempty"`
}

// PoolWarmupResult summarizes a single or batch warmup run.
type PoolWarmupResult struct {
	Total     int              `json:"total"`
	Succeeded int              `json:"succeeded"`
	Failed    int              `json:"failed"`
	Items     []PoolWarmupItem `json:"items,omitempty"`
}

// PoolExportAccount is the portable JSON export item for standalone pool accounts.
type PoolExportAccount struct {
	Email        string `json:"email"`
	RefreshToken string `json:"refreshToken"`
	Tier         string `json:"tier,omitempty"`
	ProjectID    string `json:"projectId,omitempty"`
	Priority     int    `json:"priority,omitempty"`
	SourceActive bool   `json:"sourceActive"`
}

type googleErrorInfo struct {
	StatusCode    int
	Message       string
	ReasonCode    string
	ValidationURL string
	AppealURL     string
	IsVerify      bool
	IsToS         bool
}

func parseGoogleErrorInfo(body []byte, statusCode int) googleErrorInfo {
	info := googleErrorInfo{
		StatusCode: statusCode,
		Message:    fmt.Sprintf("HTTP %d", statusCode),
	}
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Details []struct {
				Type     string            `json:"@type"`
				Reason   string            `json:"reason"`
				Metadata map[string]string `json:"metadata"`
				Links    []struct {
					Description string `json:"description"`
					URL         string `json:"url"`
				} `json:"links"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		if m := strings.TrimSpace(parsed.Error.Message); m != "" {
			info.Message = fmt.Sprintf("HTTP %d: %s", statusCode, m)
		}
		for _, d := range parsed.Error.Details {
			if r := strings.TrimSpace(d.Reason); r != "" && info.ReasonCode == "" {
				info.ReasonCode = r
			}
			for _, k := range []string{"validation_url", "verification_url", "verify_url"} {
				if u := safeHTTPSURL(d.Metadata[k]); u != "" && info.ValidationURL == "" {
					info.ValidationURL = u
				}
			}
			for _, k := range []string{"appeal_url"} {
				if u := safeHTTPSURL(d.Metadata[k]); u != "" && info.AppealURL == "" {
					info.AppealURL = u
				}
			}
			for _, link := range d.Links {
				u := safeHTTPSURL(link.URL)
				if u == "" {
					continue
				}
				desc := strings.ToLower(link.Description)
				switch {
				case strings.Contains(desc, "appeal") && info.AppealURL == "":
					info.AppealURL = u
				case (strings.Contains(desc, "verify") || strings.Contains(desc, "validation") || strings.Contains(desc, "continue")) && info.ValidationURL == "":
					info.ValidationURL = u
				}
			}
		}
	}
	lower := strings.ToLower(info.Message + " " + info.ReasonCode)
	if strings.Contains(lower, "verify your account") ||
		strings.Contains(lower, "validation_required") ||
		strings.Contains(lower, "account verification") ||
		info.ValidationURL != "" {
		info.IsVerify = true
	}
	if strings.Contains(lower, "terms of service") ||
		strings.Contains(lower, "account has been disabled") ||
		strings.Contains(lower, "service has been disabled") ||
		strings.Contains(lower, "suspended") ||
		strings.Contains(lower, "tos_violation") {
		info.IsToS = true
	}
	return info
}

func safeHTTPSURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 1024 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

func normalizeAntigravityTier(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "":
		return ""
	case strings.Contains(s, "ultra"):
		return "ultra"
	case strings.Contains(s, "pro") || strings.Contains(s, "g1-pro") || strings.Contains(s, "plus") || strings.Contains(s, "standard"):
		return "pro"
	case strings.Contains(s, "enterprise") || strings.Contains(s, "business"):
		return "enterprise"
	case strings.Contains(s, "free") || strings.Contains(s, "legacy"):
		return "free"
	default:
		return trimMax(s, 32)
	}
}

func extractLoadCodeAssistMeta(body []byte) (projectID, tier string) {
	var parsed struct {
		Project any `json:"cloudaicompanionProject"`
		Paid    struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"paidTier"`
		Current struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"currentTier"`
		Allowed []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			IsDefault bool   `json:"isDefault"`
		} `json:"allowedTiers"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", ""
	}
	switch v := parsed.Project.(type) {
	case string:
		projectID = strings.TrimSpace(v)
	case map[string]any:
		if id, ok := v["id"].(string); ok {
			projectID = strings.TrimSpace(id)
		}
	}
	rawTier := strings.TrimSpace(parsed.Paid.ID)
	if rawTier == "" {
		rawTier = strings.TrimSpace(parsed.Paid.Name)
	}
	if rawTier == "" {
		rawTier = strings.TrimSpace(parsed.Current.ID)
	}
	if rawTier == "" {
		rawTier = strings.TrimSpace(parsed.Current.Name)
	}
	if rawTier == "" {
		for _, t := range parsed.Allowed {
			if t.IsDefault {
				if id := strings.TrimSpace(t.ID); id != "" {
					rawTier = id
				} else {
					rawTier = strings.TrimSpace(t.Name)
				}
				break
			}
		}
	}
	return projectID, normalizeAntigravityTier(rawTier)
}

func (p *AntigravityPool) SetQuotaEndpoints(modelsURL, summaryURL, warmupURL string) {
	p.mu.Lock()
	if strings.TrimSpace(modelsURL) != "" {
		p.quotaModelsURL = strings.TrimSpace(modelsURL)
	}
	if strings.TrimSpace(summaryURL) != "" {
		p.quotaSummaryURL = strings.TrimSpace(summaryURL)
	}
	if strings.TrimSpace(warmupURL) != "" {
		p.warmupURL = strings.TrimSpace(warmupURL)
	}
	p.mu.Unlock()
}

func (p *AntigravityPool) quotaClientLocked() *http.Client {
	if p.checkClient != nil {
		return p.checkClient
	}
	return p.oauthClient
}

func (p *AntigravityPool) fetchAccountQuota(ctx context.Context, client *http.Client, accessToken, projectID string) PoolQuotaSnapshot {
	p.mu.Lock()
	modelsURL := p.quotaModelsURL
	summaryURL := p.quotaSummaryURL
	p.mu.Unlock()
	if modelsURL == "" {
		modelsURL = defaultQuotaModelsURL
	}
	if summaryURL == "" {
		summaryURL = defaultQuotaSummaryURL
	}
	snap := PoolQuotaSnapshot{
		FetchedAt:    p.now().UTC().Format(time.RFC3339),
		MinRemaining: 100,
	}

	payload := map[string]any{}
	if strings.TrimSpace(projectID) != "" {
		payload["project"] = strings.TrimSpace(projectID)
	}
	bodyBytes, _ := json.Marshal(payload)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, modelsURL, bytes.NewReader(bodyBytes))
	if err == nil {
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", defaultPoolUserAgent)
		req.Header.Set("X-Client-Name", "antigravity")
		req.Header.Set("X-Client-Version", defaultClientVersion)
		resp, doErr := client.Do(req)
		if doErr != nil {
			snap.Error = truncatePoolError(doErr.Error())
		} else {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, defaultMaxOpBodyBytes))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				snap.Groups = append(snap.Groups, parseAvailableModelQuotas(raw)...)
			} else {
				info := parseGoogleErrorInfo(raw, resp.StatusCode)
				snap.Error = truncatePoolError(info.Message)
			}
		}
	}

	// Best-effort weekly/session summary overlay.
	if summaryURL != "" {
		req2, err2 := http.NewRequestWithContext(ctx, http.MethodPost, summaryURL, bytes.NewReader(bodyBytes))
		if err2 == nil {
			req2.Header.Set("Authorization", "Bearer "+accessToken)
			req2.Header.Set("Content-Type", "application/json")
			req2.Header.Set("User-Agent", defaultPoolUserAgent)
			req2.Header.Set("X-Client-Name", "antigravity")
			req2.Header.Set("X-Client-Version", defaultClientVersion)
			if resp2, doErr := client.Do(req2); doErr == nil {
				raw2, _ := io.ReadAll(io.LimitReader(resp2.Body, defaultMaxOpBodyBytes))
				_ = resp2.Body.Close()
				if resp2.StatusCode >= 200 && resp2.StatusCode < 300 {
					snap.Groups = append(snap.Groups, parseWeeklyQuotaSummary(raw2)...)
				}
			}
		}
	}

	hasBounded := false
	var soonest time.Time
	for _, g := range snap.Groups {
		if g.Unlimited {
			continue
		}
		if !hasBounded || g.RemainingPercentage < snap.MinRemaining {
			snap.MinRemaining = g.RemainingPercentage
			hasBounded = true
		}
		if g.ResetAt != "" {
			if t, err := time.Parse(time.RFC3339, g.ResetAt); err == nil {
				if soonest.IsZero() || t.Before(soonest) {
					soonest = t
				}
			}
		}
	}
	if !hasBounded {
		snap.MinRemaining = -1
	}
	if !soonest.IsZero() {
		snap.SoonestReset = soonest.UTC().Format(time.RFC3339)
	}
	sort.Slice(snap.Groups, func(i, j int) bool {
		if snap.Groups[i].Category != snap.Groups[j].Category {
			return snap.Groups[i].Category < snap.Groups[j].Category
		}
		return snap.Groups[i].Key < snap.Groups[j].Key
	})
	return snap
}

func parseAvailableModelQuotas(raw []byte) []PoolQuotaGroup {
	var parsed struct {
		Models map[string]struct {
			DisplayName string `json:"displayName"`
			QuotaInfo   struct {
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"quotaInfo"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Models) == 0 {
		return nil
	}
	out := make([]PoolQuotaGroup, 0, len(parsed.Models))
	for key, info := range parsed.Models {
		if info.QuotaInfo.RemainingFraction == nil {
			continue
		}
		frac := *info.QuotaInfo.RemainingFraction
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
		name := strings.TrimSpace(info.DisplayName)
		if name == "" {
			name = key
		}
		resetAt := ""
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(info.QuotaInfo.ResetTime)); err == nil {
			resetAt = t.UTC().Format(time.RFC3339)
		}
		out = append(out, PoolQuotaGroup{
			Key:                 key,
			DisplayName:         name,
			RemainingPercentage: float64(int(frac*1000+0.5)) / 10,
			ResetAt:             resetAt,
			Category:            "model",
		})
	}
	return out
}

func parseWeeklyQuotaSummary(raw []byte) []PoolQuotaGroup {
	var parsed struct {
		Groups []struct {
			DisplayName string `json:"displayName"`
			Buckets     []struct {
				BucketID          string   `json:"bucketId"`
				DisplayName       string   `json:"displayName"`
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"buckets"`
		} `json:"groups"`
		QuotaSummary struct {
			Groups []struct {
				DisplayName string `json:"displayName"`
				Buckets     []struct {
					BucketID          string   `json:"bucketId"`
					DisplayName       string   `json:"displayName"`
					RemainingFraction *float64 `json:"remainingFraction"`
					ResetTime         string   `json:"resetTime"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"quotaSummary"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	groups := parsed.Groups
	if len(groups) == 0 {
		groups = parsed.QuotaSummary.Groups
	}
	var out []PoolQuotaGroup
	for _, g := range groups {
		gName := strings.TrimSpace(g.DisplayName)
		for _, b := range g.Buckets {
			if b.RemainingFraction == nil {
				continue
			}
			frac := *b.RemainingFraction
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			label := strings.TrimSpace(b.DisplayName)
			if label == "" {
				label = gName
			} else if gName != "" && !strings.Contains(strings.ToLower(label), strings.ToLower(gName)) {
				label = gName + " · " + label
			}
			key := strings.TrimSpace(b.BucketID)
			if key == "" {
				key = "summary_" + sanitizeModelID(strings.ToLower(label))
			}
			resetAt := ""
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(b.ResetTime)); err == nil {
				resetAt = t.UTC().Format(time.RFC3339)
			}
			out = append(out, PoolQuotaGroup{
				Key:                 key,
				DisplayName:         label,
				RemainingPercentage: float64(int(frac*1000+0.5)) / 10,
				ResetAt:             resetAt,
				Category:            "summary",
			})
		}
	}
	return out
}

// WarmupAccounts sends a minimal generateContent ping to activate quota timers for one or all active accounts.
func (p *AntigravityPool) WarmupAccounts(ctx context.Context, id, model string) (PoolWarmupResult, error) {
	targetID := strings.TrimSpace(id)
	p.mu.Lock()
	if p.resolveClientSecretLocked() == "" {
		p.mu.Unlock()
		return PoolWarmupResult{}, errors.New("mitm pool: OAuth client secret not configured (set ANTIGRAVITY_OAUTH_CLIENT_SECRET or configure in Pool settings)")
	}
	warmupURL := p.warmupURL
	if warmupURL == "" {
		warmupURL = defaultWarmupURL
	}
	client := p.quotaClientLocked()
	var targets []*poolEntry
	for _, e := range p.entries {
		if targetID != "" && e.id != targetID {
			continue
		}
		if targetID == "" && e.disabled {
			continue
		}
		targets = append(targets, e)
	}
	p.mu.Unlock()

	if targetID != "" && len(targets) == 0 {
		return PoolWarmupResult{}, errors.New("mitm pool: account not found")
	}

	candidates := defaultWarmupModels
	if m := strings.TrimSpace(model); m != "" {
		candidates = []string{m}
	}

	res := PoolWarmupResult{
		Total: len(targets),
		Items: make([]PoolWarmupItem, len(targets)),
	}
	sem := make(chan struct{}, defaultPoolCheckWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, entry := range targets {
		select {
		case <-ctx.Done():
			wg.Wait()
			return res, ctx.Err()
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(idx int, e *poolEntry) {
			defer wg.Done()
			defer func() { <-sem }()
			item := p.warmupSingleAccount(ctx, client, warmupURL, e, candidates)
			mu.Lock()
			res.Items[idx] = item
			if item.OK {
				res.Succeeded++
			} else {
				res.Failed++
			}
			mu.Unlock()
		}(i, entry)
	}
	wg.Wait()
	p.schedulePersist()
	return res, nil
}

func (p *AntigravityPool) warmupSingleAccount(ctx context.Context, client *http.Client, warmupURL string, entry *poolEntry, candidates []string) PoolWarmupItem {
	item := PoolWarmupItem{ID: entry.id, Email: entry.email}
	tok, err := p.ensureToken(ctx, entry, false)
	if err != nil {
		item.Error = truncatePoolError(err.Error())
		if strings.Contains(strings.ToLower(err.Error()), "invalid_grant") {
			item.DisableReason = "invalid_grant"
		}
		return item
	}
	p.mu.Lock()
	projectID := entry.projectID
	p.mu.Unlock()

	refreshed401 := false
	for _, model := range candidates {
		item.Model = model
		payload := map[string]any{
			"model": model,
			"request": map[string]any{
				"contents": []map[string]any{
					{"role": "user", "parts": []map[string]string{{"text": "hi"}}},
				},
				"generationConfig": map[string]any{"maxOutputTokens": 16},
			},
		}
		if projectID != "" {
			payload["project"] = projectID
		}
		bodyBytes, _ := json.Marshal(payload)

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, warmupURL, bytes.NewReader(bodyBytes))
		if err != nil {
			item.Error = truncatePoolError(err.Error())
			continue
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", defaultPoolUserAgent)
		req.Header.Set("X-Client-Name", "antigravity")
		req.Header.Set("X-Client-Version", defaultClientVersion)
		req.Header.Set("x-request-source", "local")

		resp, err := client.Do(req)
		if err != nil {
			item.Error = truncatePoolError(err.Error())
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		item.StatusCode = resp.StatusCode

		if resp.StatusCode == http.StatusUnauthorized && !refreshed401 {
			refreshed401 = true
			if newTok, rErr := p.ensureToken(ctx, entry, true); rErr == nil {
				tok = newTok
				continue
			}
		}

		now := p.now()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			p.mu.Lock()
			entry.lastWarmupAt = now
			entry.lastWarmupModel = model
			entry.lastUsedAt = now
			entry.successCount++
			entry.lastError = ""
			entry.lastErrorCode = 0
			p.mu.Unlock()
			item.OK = true
			item.Error = ""
			return item
		}

		info := parseGoogleErrorInfo(raw, resp.StatusCode)
		item.Error = truncatePoolError(info.Message)
		item.ValidationURL = info.ValidationURL
		item.AppealURL = info.AppealURL
		p.mu.Lock()
		entry.lastError = item.Error
		entry.lastErrorCode = resp.StatusCode
		entry.lastErrorAt = now
		if info.ValidationURL != "" {
			entry.validationURL = info.ValidationURL
		}
		if info.AppealURL != "" {
			entry.appealURL = info.AppealURL
		}
		if resp.StatusCode == http.StatusForbidden {
			if info.IsVerify {
				entry.disabled = true
				entry.validationBlock = true
				entry.disableReason = "validation_blocked"
				item.DisableReason = "validation_blocked"
			} else if info.IsToS {
				entry.disabled = true
				entry.disableReason = "tos_disabled"
				item.DisableReason = "tos_disabled"
			}
		}
		p.mu.Unlock()
		if info.IsVerify || info.IsToS {
			return item
		}
	}
	return item
}

// ExportAccounts exports standalone pool accounts (including refresh tokens) for user-initiated backup.
func (p *AntigravityPool) ExportAccounts() []PoolExportAccount {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]PoolExportAccount, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, PoolExportAccount{
			Email:        e.email,
			RefreshToken: e.refreshToken,
			Tier:         e.tier,
			ProjectID:    e.projectID,
			Priority:     e.priority,
			SourceActive: e.sourceActive,
		})
	}
	return out
}

// syncInactiveDefaults ensures accounts whose imported sourceActive=false are marked disabled
// when no persisted state file entry exists yet (prevents inactive accounts showing as Healthy).
func (p *AntigravityPool) syncInactiveDefaults() {
	var st persistedPoolState
	hasState := LoadJSONFile(p.statePath(), &st) == nil
	changed := false
	p.mu.Lock()
	for _, e := range p.entries {
		if hasState {
			if _, exists := st.Accounts[e.id]; exists {
				continue
			}
		}
		if !e.sourceActive && !e.disabled {
			e.disabled = true
			e.disableReason = "source_inactive"
			changed = true
		}
	}
	p.mu.Unlock()
	if changed {
		p.schedulePersist()
	}
}

// SetAccountPriority updates the rotation priority of one pool account.
func (p *AntigravityPool) SetAccountPriority(id string, priority int) bool {
	target := strings.TrimSpace(id)
	if target == "" {
		return false
	}
	found := false
	p.mu.Lock()
	for _, e := range p.entries {
		if e.id == target {
			e.priority = priority
			found = true
			break
		}
	}
	p.mu.Unlock()
	if found {
		_ = p.saveAccounts()
	}
	return found
}
