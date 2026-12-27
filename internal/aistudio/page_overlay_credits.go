package aistudio

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// cookieBarRecord 是 Cookie 提示条在 localStorage 中记录的一次选择
type cookieBarRecord struct {
	Category string `json:"category"`
	Date     string `json:"date"`
	SiteID   string `json:"siteId"`
	Status   string `json:"status"`
	UUID     string `json:"uuid"`
}

// dismissOverlays 在页面启动完成后关闭启动弹层
// Google AI 方案账户未看过欢迎框时发 UpdateUserPreferences；2a.json 就绪且需显示提示条时发拒绝记录
func (runtime *goWAARuntime) dismissOverlays(ctx context.Context) {
	if !closedBefore(ctx, runtime.startupDone) {
		return
	}
	tier, _ := decodeBenefitTier(runtime.pageCatalog.Tier)
	if tier.HeaderValue() != "" && !welcomeSeen(runtime.preferences) {
		body := `[[null,null,null,null,null,null,null,null,null,null,null,1],[["has_seen_g1_welcome_dialog"]]]`
		runtime.sendPageRPCs(ctx, runtime.headers.Get("x-goog-api-key"), runtime.headers.Get("x-aistudio-visit-id"), runtime.headers.Get("x-goog-ext-519733851-bin"), []pageRPC{{"UpdateUserPreferences", body}})
	}
	if !closedBefore(ctx, runtime.cookieBarReady()) {
		return
	}
	_ = runtime.rejectCookieBar(ctx)
}

// requestGDPProfile 在权益 benefitTier 满足导航栏条件时读取 Google Developer Program 权益并处理额度入口
// 各请求在发出时带 extension 返回的日志上下文，GetLoggingContext 尚未返回时为空
func (runtime *goWAARuntime) requestGDPProfile(ctx context.Context, apiKey string, visitID string, benefitTier []byte, extension func() string) {
	if !runtime.pageFlags.requestsGDPProfile(benefitTier) {
		return
	}
	profile := runtime.sendPageRPCs(ctx, apiKey, visitID, extension(), []pageRPC{gdpProfileRPC})[0]
	runtime.loadGDPCredits(ctx, apiKey, visitID, extension(), profile)
}

// gdpProfile 是 GetGdpProfileAndBenefits 响应中决定导航栏额度入口的字段
type gdpProfile struct {
	// member 对应 0-based 下标 0（field 1）：账户已加入 Google Developer Program
	member bool
	// offers 对应 0-based 下标 1（field 2）的条数：可兑换的额度
	offers int
	// claimable 对应 0-based 下标 3（field 4）非空：可领取的每月额度
	claimable bool
}

// parseGDPProfile 解析 GetGdpProfileAndBenefits 的 JSPB 响应
func parseGDPProfile(body []byte) (gdpProfile, error) {
	var fields []json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return gdpProfile{}, err
	}
	field := func(index int) string {
		if index < len(fields) {
			return string(fields[index])
		}
		return "null"
	}
	var offers []json.RawMessage
	if err := json.Unmarshal([]byte(field(1)), &offers); err != nil {
		return gdpProfile{}, err
	}
	return gdpProfile{member: field(0) == "1" || field(0) == "true", offers: len(offers), claimable: field(3) != "null"}, nil
}

// billingTargetingFeature 是官网以 EvaluateTargeting 查询结算账号时的固定功能字段
const billingTargetingFeature = `[2,[2,3,4]]`

// loadGDPCredits 按官网导航栏规则处理 Google Developer Program 权益响应
// 已加入且有可兑换额度、或开启 gdpClaim 且未加入但可领取时查 ListBillingAccounts，再按开关查 EvaluateTargeting
func (runtime *goWAARuntime) loadGDPCredits(ctx context.Context, apiKey string, visitID string, extension string, body []byte) {
	profile, err := parseGDPProfile(body)
	if err != nil {
		return
	}
	flags := runtime.pageFlags
	claim := flags.gdpClaim && !profile.member && profile.claimable
	if claim || profile.member && profile.offers > 0 {
		if extension == "" {
			extension = runtime.currentLoggingExtension()
		}
		accounts := runtime.sendPageRPCs(ctx, apiKey, visitID, extension, []pageRPC{{"ListBillingAccounts", "[]"}})[0]
		if targeting := billingTargetingBody(accounts); flags.billingTargeting && targeting != "" {
			if extension == "" {
				extension = runtime.currentLoggingExtension()
			}
			runtime.sendPageRPCs(ctx, apiKey, visitID, extension, []pageRPC{{"EvaluateTargeting", targeting}})
		}
	}
}

// billingTargetingBody 按 ListBillingAccounts 响应顺序构造 EvaluateTargeting 正文
// 账号名去掉 billingAccounts/ 前缀，无结算账号时返回空串
func billingTargetingBody(accounts []byte) string {
	var response []json.RawMessage
	if json.Unmarshal(accounts, &response) != nil || len(response) == 0 {
		return ""
	}
	var list [][]json.RawMessage
	if json.Unmarshal(response[0], &list) != nil {
		return ""
	}
	ids := make([]string, 0, len(list))
	for _, account := range list {
		var name string
		if len(account) > 0 && json.Unmarshal(account[0], &name) == nil {
			ids = append(ids, strings.TrimPrefix(name, "billingAccounts/"))
		}
	}
	if len(ids) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(ids)
	return `[null,` + string(encoded) + `,` + billingTargetingFeature + `]`
}

// mediaDisclaimer 是 UserPreferences 中首次上传素材确认的 0-based 下标（field 2）与 field mask 名称
var mediaDisclaimer = bidiDisclaimer{index: 1, mask: "uploading_media_disclaimer_ack"}

// pageTokenLifetime 是页面载入时取得的 Drive access token 在上传附件时仍沿用的时长
const pageTokenLifetime = 50 * time.Minute

// insertPause 返回插入文件时相邻两步之间的停顿：点开插入菜单后点上传文件、选好文件、阅读确认框后点确认
func insertPause() time.Duration {
	return 800*time.Millisecond + rand.N(600*time.Millisecond)
}

// pauseContext 等待 duration，ctx 先结束时提前返回
func pauseContext(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// requestStartup 按 offsets 在 pageStarted 后分组并发发出 pageStartupRPCs
// GetUserPreferences 返回后关闭 preferencesReady，GenerateAccessToken 返回后关闭 tokenReady
// 全部启动请求结束后关闭 startupDone
func (runtime *goWAARuntime) requestStartup(ctx context.Context, apiKey string, visitID string, pageStarted time.Time, offsets [5]time.Duration) {
	runtime.startupDone, runtime.preferencesReady, runtime.tokenReady = make(chan struct{}), make(chan struct{}), make(chan struct{})
	started := runtime.startBackground(ctx, func(bg context.Context) {
		var group sync.WaitGroup
		for index, slot := range []int{0, 2, 3} {
			for position := range pageStartupRPCs[index] {
				group.Go(func() {
					pauseContext(bg, time.Until(pageStarted.Add(offsets[slot])))
					var body []byte
					status := 0
					if bg.Err() == nil {
						body, status = runtime.sendPageRPC(bg, apiKey, visitID, runtime.currentLoggingExtension(), pageStartupRPCs[index][position])
					}
					switch {
					case index == 0 && position == 0:
						runtime.preferences = body
						close(runtime.preferencesReady)
					case index == 1:
						if len(body) > 0 {
							runtime.accessToken, _ = parseFirstString(bytes.NewReader(body), "GenerateAccessToken", "bearer token")
							runtime.tokenAt = time.Now()
						}
						runtime.tokenStatus = status
						close(runtime.tokenReady)
					case index == 2 && position == 1:
						if len(body) > 0 {
							runtime.setPromoModels(bg, parseActiveModelPromos(body, time.Now()))
						}
					}
				})
			}
		}
		group.Wait()
		close(runtime.startupDone)
	})
	if !started {
		close(runtime.preferencesReady)
		close(runtime.tokenReady)
		close(runtime.startupDone)
	}
}

// closedBefore 等待 ready 关闭，ctx 先结束时返回 false
func welcomeSeen(preferences []byte) bool {
	var fields []json.RawMessage
	if json.Unmarshal(preferences, &fields) != nil || len(fields) < 12 {
		return false
	}
	value := string(fields[11])
	return value == "1" || value == "true"
}

// rejectCookieBar 在未记录提示条选择且当前地区需要显示时发出 CreateAuditRecord
// 随后将拒绝记录写入 pageStorage 并同步至活跃 VM，每个账户仅执行一次
func (runtime *goWAARuntime) rejectCookieBar(ctx context.Context) error {
	if _, ok := runtime.profile.LocalStorage[cookieBarStorageKey]; ok {
		return nil
	}
	notes := runtime.pageCache.notes(cookieBarConfigURL(runtime.cookieBarLanguage))
	if notes.ConsentOptional {
		return nil
	}
	text := notes.Consent
	key := runtime.pageCache.notes(cookieBarScript).AuditKey
	if text == "" || key == "" {
		return errors.New("Cookie 提示条文案或 API key 未载入")
	}
	now := time.Now()
	runtime.analytics.rejected(now)
	record := cookieBarRecord{Category: "2A", Date: now.UTC().Format("2006-01-02T15:04:05.000Z"), SiteID: cookieBarSite, Status: "REJECTED", UUID: newUUIDv4()}
	body, err := json.Marshal([]any{auditRecordBody(text, record), 264, []any{nil, nil, nil, nil, []any{runtime.userAgent, runtime.cookieBarLanguage}}, []any{now.UnixMilli(), now.UnixMilli()}})
	if err != nil {
		return err
	}
	headers := corsHeaders(auditRecordURL)
	headers.Set("Priority", "u=0")
	headers.Set("X-Goog-Api-Key", key)
	headers.Set("Content-Type", "application/json+protobuf")
	headers.Set("X-User-Agent", "grpc-web-javascript/0.1")
	runtime.drain(runtime.do(ctx, http.MethodPost, auditRecordURL, body, headers))
	encoded, err := json.Marshal([]cookieBarRecord{record})
	if err != nil {
		return err
	}
	cookieBarValue := string(encoded)
	runtime.storage.updateAsync(func(items map[string]string) bool {
		if items[cookieBarStorageKey] == cookieBarValue {
			return false
		}
		items[cookieBarStorageKey] = cookieBarValue
		return true
	})
	runtime.vmMu.Lock()
	vm := runtime.vm
	runtime.vmMu.Unlock()
	if vm != nil {
		_ = vm.SetLocalStorage(ctx, cookieBarStorageKey, cookieBarValue)
	}
	return nil
}

// auditRecordBody 编码 Cookie 提示条拒绝选择的审计记录（Base64 protobuf）
// 字段布局：field 2 拒绝选择（535/87/1/1=2），field 3 提示条正文与站点名（969/60），field 4/5 为记录 UUID（19/1）
func auditRecordBody(text string, record cookieBarRecord) string {
	field := func(number int, value []byte) []byte {
		out := appendVarint(nil, uint64(number<<3|2))
		out = appendVarint(out, uint64(len(value)))
		return append(out, value...)
	}
	varint := func(number int, value uint64) []byte {
		return appendVarint(appendVarint(nil, uint64(number<<3)), value)
	}
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	identifier := field(19, field(1, []byte(record.UUID)))
	message := join(
		field(2, join(varint(1, 535), field(2, field(87, field(1, varint(1, 2)))))),
		field(3, join(varint(1, 969), field(3, field(60, join(field(1, []byte(text)), field(2, []byte(record.SiteID))))))),
		field(4, identifier),
		field(5, identifier),
	)
	return base64.StdEncoding.EncodeToString(message)
}

// cookieBarConfigNotes 解析 2a.json 为缓存条目：required 为 false 时标记当前地区不需要提示条，否则推出提示条正文
func cookieBarConfigNotes(config []byte) (pageCacheNotes, error) {
	var parsed struct {
		Required *bool `json:"required"`
	}
	if err := json.Unmarshal(config, &parsed); err != nil {
		return pageCacheNotes{}, errors.New("Cookie 提示条文案无效")
	}
	if parsed.Required != nil && !*parsed.Required {
		return pageCacheNotes{ConsentOptional: true}, nil
	}
	text, err := cookieBarText(config)
	return pageCacheNotes{Consent: text}, err
}

// cookieBarText 按 2a.json 的文案推出提示条正文：站点名替换 [This site]，末尾接“了解详情”链接
func cookieBarText(config []byte) (string, error) {
	var parsed struct {
		Content struct {
			MainText string `json:"mainText"`
			MoreText string `json:"moreText"`
			MoreURL  string `json:"moreUrl"`
		} `json:"content"`
	}
	if err := json.Unmarshal(config, &parsed); err != nil || parsed.Content.MainText == "" {
		return "", errors.New("Cookie 提示条文案无效")
	}
	return strings.Replace(parsed.Content.MainText, "[This site]", cookieBarSite, 1) + " <a href='" + parsed.Content.MoreURL + "'>" + parsed.Content.MoreText + "</a>", nil
}
