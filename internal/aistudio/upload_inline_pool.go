package aistudio

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const inlineMediaIdle = time.Hour

// inlineAsyncDriveImageMaxBytes 是 Drive 可用且未命中缓存时，单张图片首轮内联并后台上传 Drive 的原始字节上限
const inlineAsyncDriveImageMaxBytes int64 = 6 << 20

// inlineAsyncDriveOtherMaxBytes 是 Drive 可用且未命中缓存时，单个非图片附件首轮内联并后台上传 Drive 的原始字节上限
const inlineAsyncDriveOtherMaxBytes int64 = 4 << 20

// inlineAsyncDriveTotalMaxBytes 是单次请求未命中缓存附件走首轮内联并后台上传 Drive 的总原始字节上限
const inlineAsyncDriveTotalMaxBytes int64 = 6 << 20

// inlineAsyncUploadTimeout 是首轮内联后后台异步上传 Drive 的单次超时上限
const inlineAsyncUploadTimeout = 2 * time.Minute

// inlineMediaPreferDriveBytes 是选号时组内先选已授权 Drive 账户的原始媒体总量门槛
const inlineMediaPreferDriveBytes int64 = 8 << 20

// maxInlineMediaFallbackBytes 是 Drive 不可用的账户内联发送附件的原始媒体上限（测到能成功的最大值，非上游硬上限）
const maxInlineMediaFallbackBytes int64 = 200 << 20

// ErrNoDriveAccount 表示请求的附件只能经 Google Drive 发送，而可选的账户都没有可用的 Drive
var ErrNoDriveAccount = fmt.Errorf("%w：没有可用 Google Drive 的账户", ErrNoEligibleAccount)

// InlineMediaDriveRequiredError 表示附件无法内联发送（超过上限或上游不接受该类型内联）
// 且当前账户无法使用 Google Drive（无授权或空间已满）
type InlineMediaDriveRequiredError struct {
	SizeBytes     int64
	InlineLimit   int64
	QuotaExceeded bool
	// DriveOnlyMIME 是所选模型只能从 Drive 读取的附件类型，为空表示原因是大小超过上限
	DriveOnlyMIME string
}

func (e *InlineMediaDriveRequiredError) Error() string {
	reason := "account lacks Google Drive authorization"
	if e.QuotaExceeded {
		reason = "account Google Drive storage quota is full"
	}
	if e.DriveOnlyMIME != "" {
		return fmt.Sprintf("this model can only read %s attachments from Google Drive, and %s", e.DriveOnlyMIME, reason)
	}
	if e.SizeBytes > 0 {
		return fmt.Sprintf("attachment size %s exceeds inline limit %s and %s", formatInlineBytes(e.SizeBytes), formatInlineBytes(e.InlineLimit), reason)
	}
	return fmt.Sprintf("attachment exceeds inline limit %s and %s", formatInlineBytes(e.InlineLimit), reason)
}

func (e *InlineMediaDriveRequiredError) HTTPStatus() int {
	if e.DriveOnlyMIME != "" {
		return http.StatusBadRequest
	}
	return http.StatusRequestEntityTooLarge
}

func (e *InlineMediaDriveRequiredError) ErrorCode() string {
	if e.DriveOnlyMIME != "" {
		return "invalid_request"
	}
	return "file_too_large"
}

func formatInlineBytes(n int64) string {
	if n >= 1<<20 {
		if n%(1<<20) == 0 {
			return fmt.Sprintf("%d MiB", n>>20)
		}
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	}
	if n >= 1<<10 && n%(1<<10) == 0 {
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// AsyncUploadGate 协调首轮内联的后台 Drive 上传时机：主请求收到首事件后再启动，避免与首轮 GenerateContent 争抢上行带宽
type AsyncUploadGate struct {
	done    chan struct{}
	once    sync.Once
	aborted atomic.Bool
}

// NewAsyncUploadGate 返回初始阻塞的后台上传门控
func NewAsyncUploadGate() *AsyncUploadGate {
	return &AsyncUploadGate{done: make(chan struct{})}
}

// Release 放行等待中的后台上传
func (g *AsyncUploadGate) Release() {
	g.once.Do(func() { close(g.done) })
}

// Abort 在尚未 Release 时取消等待中的后台上传，避免失败或放弃的尝试白传 Drive
func (g *AsyncUploadGate) Abort() {
	g.once.Do(func() {
		g.aborted.Store(true)
		close(g.done)
	})
}

func (g *AsyncUploadGate) wait() bool {
	if g == nil {
		return true
	}
	<-g.done
	return !g.aborted.Load()
}

type asyncUploadGateKey struct{}

// ContextWithAsyncUploadGate 把后台上传门控挂到请求上下文，供首轮内联的后台 Drive 上传等待主请求发出并收到首事件
func ContextWithAsyncUploadGate(ctx context.Context, gate *AsyncUploadGate) context.Context {
	return context.WithValue(ctx, asyncUploadGateKey{}, gate)
}

func asyncUploadGateFrom(ctx context.Context) *AsyncUploadGate {
	gate, _ := ctx.Value(asyncUploadGateKey{}).(*AsyncUploadGate)
	return gate
}

// driveQuotaFullTTL 是 Drive 存储空间已满的账户不再尝试上传的时长
const driveQuotaFullTTL = 15 * time.Minute

type driveFullEntry struct {
	account *Account
	until   time.Time
}

// markDriveFull 记下账户 Drive 存储空间已满，driveQuotaFullTTL 内该账户的附件直接内联
func (p *AccountPool) markDriveFull(account *Account) {
	if account == nil {
		return
	}
	p.mu.Lock()
	if p.driveFull == nil {
		p.driveFull = make(map[string]driveFullEntry)
	}
	p.driveFull[account.ID] = driveFullEntry{account: account, until: time.Now().Add(driveQuotaFullTTL)}
	p.mu.Unlock()
}

// DriveFull 表示有账户因 Drive 存储空间已满而不能上传附件
func (p *AccountPool) DriveFull() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, entry := range p.driveFull {
		if now.Before(entry.until) {
			return true
		}
	}
	return false
}

// recordDriveUpload 记下账户实测上传 Drive 成功：授权状态记为已授权，并清除空间已满的记录
func (p *AccountPool) recordDriveUpload(account *Account) {
	if account == nil {
		return
	}
	p.mu.Lock()
	if entry, ok := p.driveFull[account.ID]; ok && entry.account == account {
		delete(p.driveFull, account.ID)
	}
	p.mu.Unlock()
	p.recordDriveAccess(account, DriveGranted)
}

// recordDriveAccess 记下账户的 Drive 授权状态并写入 runtime-state.json，状态不变时不落盘
func (p *AccountPool) recordDriveAccess(account *Account, access DriveAccess) {
	if account == nil || access == "" {
		return
	}
	p.mu.Lock()
	same := p.byID[account.ID] != account || account.runtime.Drive == access
	p.mu.Unlock()
	if same {
		return
	}
	if _, err := p.updateRuntime(account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := runtimeState.Drive != access
		runtimeState.Drive = access
		return changed, nil, nil
	}); err != nil {
		slog.Warn("账户 Drive 授权状态保存失败", "account", account.ID, "error", err)
	}
}

// ObservePageDriveAccess 在后台等账户页面载入时的 GenerateAccessToken 返回，把得知的 Drive 授权状态记入账户运行态
func (p *AccountPool) ObservePageDriveAccess(accountID string, worker *NativeWorker) {
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil || worker == nil {
		return
	}
	go func() {
		p.recordDriveAccess(account, worker.pageDriveAccess())
	}()
}

// pageDriveAccess 等当前页面载入时的 GenerateAccessToken 返回，返回它表明的 Drive 授权状态，请求失败时为空串
func (worker *NativeWorker) pageDriveAccess() DriveAccess {
	if page, ok := worker.current().(*goWAARuntime); ok && page.tokenReady != nil {
		<-page.tokenReady
	}
	return accountPageDrive(worker.accountID)
}

// driveRank 是 PreferDrive 选号时账户的先后：已授权 Drive、状态未知、Drive 不可用
const (
	driveRankGranted = iota
	driveRankUnknown
	driveRankUnavailable
)

func (p *AccountPool) driveRankLocked(account *Account, now time.Time) int {
	if unavailable, _ := p.driveUnavailableLocked(account.ID, account, now); unavailable {
		return driveRankUnavailable
	}
	if account.runtime.Drive == DriveGranted || accountPageDrive(account.ID) == DriveGranted {
		return driveRankGranted
	}
	return driveRankUnknown
}

// driveUnavailableLocked 判断账户此刻不能经 Drive 发送附件，第二个返回值表示原因是存储空间已满
// 依据依次为空间已满的记录、常驻页面载入时的令牌结果与 runtime-state.json 中的授权状态
func (p *AccountPool) driveUnavailableLocked(accountID string, account *Account, now time.Time) (bool, bool) {
	if entry, ok := p.driveFull[accountID]; ok {
		if (account == nil || entry.account == account) && now.Before(entry.until) {
			return true, true
		}
		delete(p.driveFull, accountID)
	}
	switch accountPageDrive(accountID) {
	case DriveDenied:
		return true, false
	case DriveGranted:
		return false, false
	}
	if account == nil {
		account = p.byID[accountID]
	}
	return account != nil && account.runtime.Drive == DriveDenied, false
}

func (p *AccountPool) driveUnavailableState(accountID string, account *Account, now time.Time) (bool, bool) {
	p.mu.Lock()
	unavailable, quota := p.driveUnavailableLocked(accountID, account, now)
	p.mu.Unlock()
	return unavailable, quota
}

// inlineMediaTotal 返回请求中经 Drive 或内联发送的附件原始字节总数，keepImages 为真时不计 Interactions 可内联的图片
// driveOnly 是 keepImages 为真时首个只能经 Drive 引用的附件的 MIME
func inlineMediaTotal(contents []Content, keepImages bool) (total int64, driveOnly string) {
	for i := range contents {
		for j := range contents[i].Parts {
			blob := contents[i].Parts[j].InlineData
			if blob == nil || keepImages && interactionInline(contents[i].Role, blob.MIME) {
				continue
			}
			total += int64(blob.Size())
			if _, _, _, ok := interactionMediaType(blob.MIME); keepImages && !ok {
				driveOnly = cmp.Or(driveOnly, blob.MIME)
			}
		}
	}
	return total, driveOnly
}

// RequestPrefersDrive 判断请求的附件总量超过 inlineMediaPreferDriveBytes，选号时组内先选已授权 Drive 的账户
func RequestPrefersDrive(contents []Content, keepImages bool) bool {
	total, _ := inlineMediaTotal(contents, keepImages)
	return total > inlineMediaPreferDriveBytes
}

// RequestDriveRequirement 返回请求的附件只能经 Drive 发送时的报错：附件总量超过内联上限，或 keepImages 为真时含上游不接受内联的类型；可以内联时返回 nil
func RequestDriveRequirement(contents []Content, keepImages bool) *InlineMediaDriveRequiredError {
	return driveRequirement(inlineMediaTotal(contents, keepImages))
}

// driveRequirement 返回 total 字节附件在 Drive 不可用的账户上不能内联时的报错，driveOnly 是只能经 Drive 引用的附件的 MIME；可以内联时返回 nil
func driveRequirement(total int64, driveOnly string) *InlineMediaDriveRequiredError {
	if driveOnly == "" && total <= maxInlineMediaFallbackBytes {
		return nil
	}
	return &InlineMediaDriveRequiredError{SizeBytes: total, InlineLimit: maxInlineMediaFallbackBytes, DriveOnlyMIME: driveOnly}
}

// RequestNeedsSyncDriveUpload 判断请求携带的内联附件在新账户上是否需要同步上传到 Drive
// 可走首轮内联加后台上传的小附件（单图 ≤6 MiB、非图片 ≤4 MiB、整批 ≤6 MiB 且非 keepImages 非图片）换号无同步上传等待，返回 false
func RequestNeedsSyncDriveUpload(contents []Content, keepImages bool) bool {
	var seen map[inlineMediaKey]struct{}
	var total int64
	for i := range contents {
		for j := range contents[i].Parts {
			part := contents[i].Parts[j]
			blob := part.InlineData
			if blob == nil || keepImages && interactionInline(contents[i].Role, blob.MIME) {
				continue
			}
			if keepImages {
				return true
			}
			if seen == nil {
				seen = make(map[inlineMediaKey]struct{})
			}
			key := inlineMediaKeyOf(part)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			size := int64(blob.Size())
			limit := inlineAsyncDriveOtherMaxBytes
			if strings.HasPrefix(strings.ToLower(blob.MIME), "image/") {
				limit = inlineAsyncDriveImageMaxBytes
			}
			if size > limit {
				return true
			}
			total += size
			if total > inlineAsyncDriveTotalMaxBytes {
				return true
			}
		}
	}
	return false
}

// accountPageDrive 非阻塞读取账户常驻页面载入时 GenerateAccessToken 表明的 Drive 授权状态，没有页面或未返回时为空串
func accountPageDrive(accountID string) DriveAccess {
	worker := pageWorker(accountID)
	if worker == nil {
		return ""
	}
	switch page := worker.current().(type) {
	case *goWAARuntime:
		return page.driveAccessFast()
	case camoufoxRuntime:
		token, _, denied := page.Worker.DriveAccessToken()
		switch {
		case token != "":
			return DriveGranted
		case denied:
			return DriveDenied
		}
	}
	return ""
}

// readBoundedInlineMedia 按上限读取待回退内联发送的媒体数据，超限时立即停读并返回 tooLarge=true
func readBoundedInlineMedia(reader io.ReadSeeker, knownSize int64, limit int64) ([]byte, bool, error) {
	if knownSize > limit {
		return nil, true, nil
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return nil, false, err
	}
	var buf bytes.Buffer
	if knownSize > 0 {
		buf.Grow(int(knownSize) + 1)
	}
	if _, err := buf.ReadFrom(io.LimitReader(reader, limit+1)); err != nil {
		return nil, false, err
	}
	if int64(buf.Len()) > limit {
		return nil, true, nil
	}
	return buf.Bytes(), false, nil
}

// inlineMediaKey 以 MIME、内容的 SHA-256 摘要与请求给出的文件名标识一个内联附件
type inlineMediaKey struct {
	mime   string
	sha256 string
	name   string
}

func inlineMediaKeyOf(part Part) inlineMediaKey {
	digest := part.InlineData.SHA256()
	return inlineMediaKey{mime: part.InlineData.MIME, sha256: base64.StdEncoding.EncodeToString(digest[:]), name: part.DisplayName}
}

// InlineMediaAccounts 按命中未过期内联附件的总字节数降序（次按附件数降序）返回候选账户列表；allowed 非空时只考虑其中的账户
func (p *AccountPool) InlineMediaAccounts(contents []Content, allowed []string) []string {
	keys := make(map[inlineMediaKey]int64)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData != nil {
				key := inlineMediaKeyOf(part)
				if _, seen := keys[key]; !seen {
					keys[key] = int64(part.InlineData.Size())
				}
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	var allowedSet map[string]struct{}
	if len(allowed) > 0 {
		allowedSet = make(map[string]struct{}, len(allowed))
		for _, accountID := range allowed {
			allowedSet[accountID] = struct{}{}
		}
	}
	type candidate struct {
		id    string
		bytes int64
		hits  int
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().UTC()
	matched := make([]candidate, 0, len(p.accounts))
	for _, account := range p.accounts {
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if allowedSet != nil {
			if _, ok := allowedSet[account.ID]; !ok {
				continue
			}
		}
		var hitBytes int64
		hits := 0
		var seen map[inlineMediaKey]struct{}
		for _, binding := range account.runtime.Resources {
			if binding.Kind != "inline-media" || !binding.expiresAt().After(now) {
				continue
			}
			key := inlineMediaKey{mime: binding.MIME, sha256: binding.SHA256, name: binding.DisplayName}
			size, want := keys[key]
			if !want {
				continue
			}
			if seen == nil {
				seen = make(map[inlineMediaKey]struct{}, len(keys))
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			hitBytes += size
			hits++
		}
		if hits > 0 {
			matched = append(matched, candidate{id: account.ID, bytes: hitBytes, hits: hits})
		}
	}
	if len(matched) == 0 {
		return nil
	}
	sort.SliceStable(matched, func(left, right int) bool {
		if matched[left].bytes != matched[right].bytes {
			return matched[left].bytes > matched[right].bytes
		}
		return matched[left].hits > matched[right].hits
	})
	result := make([]string, len(matched))
	for index, item := range matched {
		result[index] = item.id
	}
	return result
}

// claimInlineMedia 在当前账户已上传且未到期、ctx 没有排除的内联附件中查找 keys 并刷新命中项的使用时间，返回命中的文件与已到期待删除的附件
func (l *AccountLease) claimInlineMedia(ctx context.Context, keys []inlineMediaKey, busy func(string) bool) (map[inlineMediaKey]FileRef, []string, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return nil, nil, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	wanted := make(map[inlineMediaKey]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	skipped := skippedInlineMedia(ctx)
	var found map[inlineMediaKey]FileRef
	var expired []string
	_, err := l.pool.updateRuntimeContext(ctx, l.account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		found, expired = make(map[inlineMediaKey]FileRef, len(keys)), nil
		now := time.Now().UTC()
		for id, binding := range runtimeState.Resources {
			if binding.Kind != "inline-media" {
				continue
			}
			key := inlineMediaKey{mime: binding.MIME, sha256: binding.SHA256, name: binding.DisplayName}
			if !binding.expiresAt().After(now) {
				if !busy(id) {
					expired = append(expired, id)
				}
			} else if _, claimed := found[key]; wanted[key] && !claimed && !slices.Contains(skipped, id) {
				found[key] = FileRef{ID: id, Name: binding.Name, MIME: binding.MIME}
				binding.UsedAt = now
				runtimeState.Resources[id] = binding
			}
		}
		return len(found) > 0, nil, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return found, expired, nil
}

// claimExpiredResources 解除当前账户已到期的非 Drive 资源的绑定，返回已到期待删除的 Drive 文件，进行中的请求引用的内联附件除外
func (l *AccountLease) claimExpiredResources(ctx context.Context, busy func(string) bool) ([]string, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return nil, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	var expired []string
	_, err := l.pool.updateRuntimeContext(ctx, l.account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		expired = nil
		changed := false
		now := time.Now().UTC()
		for id, binding := range runtimeState.Resources {
			at := binding.expiresAt()
			if at.IsZero() || at.After(now) || binding.Kind == "inline-media" && busy(id) {
				continue
			}
			if binding.driveFile() {
				expired = append(expired, id)
			} else {
				delete(runtimeState.Resources, id)
				changed = true
			}
		}
		return changed, nil, nil
	})
	return expired, err
}

// ReclaimExpiredResources 删除各账户已到期的资源，没有空闲槽位的账户跳过本轮
func (s *PooledService) ReclaimExpiredResources(ctx context.Context) error {
	var reclaimErr error
	for _, accountID := range s.pool.resourceOwners() {
		reclaimErr = errors.Join(reclaimErr, s.reclaimExpiredResources(ctx, accountID))
	}
	return reclaimErr
}

// reclaimExpiredResources 解除账户中到期的非 Drive 资源的绑定，删除到期的 Drive 文件后解除其绑定，删除失败的文件保留绑定留待下一轮
func (s *PooledService) reclaimExpiredResources(ctx context.Context, accountID string) error {
	lease, _, _ := s.pool.TryAcquireFor(ctx, AccountSelection{AccountID: accountID})
	if lease == nil {
		return nil
	}
	leaseCtx := ContextWithAccountLease(ctx, lease)
	expired, err := lease.claimExpiredResources(leaseCtx, s.inlineMediaBusy)
	if err != nil || len(expired) == 0 {
		return errors.Join(err, lease.Release())
	}
	token, err := s.client.GenerateAccessToken(leaseCtx, accountID)
	if err != nil {
		return errors.Join(err, lease.Release())
	}
	copies := &TemporaryFileCopies{client: s.client, lease: lease}
	for _, id := range expired {
		copies.copies = append(copies.copies, temporaryDriveCopy{id: id, token: token, bound: true})
	}
	return errors.Join(copies.cleanup(leaseCtx), lease.Release())
}

type inlineMediaBinding struct {
	file FileRef
	key  inlineMediaKey
	size int64
}

// bindInlineMediaBatchAccount 在单次运行状态事务中把一批已上传内联附件批量记录到账户资源，已存在同账户绑定时幂等跳过，account 已不是池中当前实例时返回 ErrAccountNotFound
func (p *AccountPool) bindInlineMediaBatchAccount(ctx context.Context, account *Account, items []inlineMediaBinding) error {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	accountID := account.ID
	_, err := p.updateRuntimeContext(ctx, accountID, func(current *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if current != account {
			return false, nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
		}
		now := time.Now().UTC()
		changed := false
		for _, item := range items {
			if owner, exists := p.resources[item.file.ID]; exists && owner != accountID {
				return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", item.file.ID, owner)
			}
			if existing, exists := runtimeState.Resources[item.file.ID]; exists && existing.Kind == "inline-media" {
				continue
			}
			runtimeState.Resources[item.file.ID] = ResourceBinding{
				Kind: "inline-media", Name: item.file.Name, MIME: item.file.MIME, Size: item.size, SHA256: item.key.sha256, CreatedAt: now, UsedAt: now, DisplayName: item.key.name,
			}
			changed = true
		}
		return changed, nil, nil
	})
	return err
}

// inlineMediaUploadConcurrency 是单次请求并发上传 Drive 附件的上限，对齐官网多图现场峰值并发
const inlineMediaUploadConcurrency = 12

// driveUploadHTTPStatus 返回 DriveUpload 错误的 HTTP 状态码，非 DriveUpload 错误时返回 0
func driveUploadHTTPStatus(err error) int {
	var rpcError *RPCError
	if errors.As(err, &rpcError) && rpcError.Method == "DriveUpload" {
		return rpcError.StatusCode
	}
	return 0
}

// useInlineMedia 记录进行中的请求引用了 ids，返回释放这些引用的函数
func (s *PooledService) useInlineMedia(ids []string) func() {
	s.inlineMediaMu.Lock()
	if s.inlineMediaUses == nil {
		s.inlineMediaUses = make(map[string]int)
	}
	for _, id := range ids {
		s.inlineMediaUses[id]++
	}
	s.inlineMediaMu.Unlock()
	return func() {
		s.inlineMediaMu.Lock()
		defer s.inlineMediaMu.Unlock()
		for _, id := range ids {
			if s.inlineMediaUses[id]--; s.inlineMediaUses[id] <= 0 {
				delete(s.inlineMediaUses, id)
			}
		}
	}
}

// inlineMediaBusy 表示本进程进行中的请求是否引用内联附件 id
func (s *PooledService) inlineMediaBusy(id string) bool {
	s.inlineMediaMu.Lock()
	defer s.inlineMediaMu.Unlock()
	return s.inlineMediaUses[id] > 0
}

type inlineMediaUploadJob struct {
	key  inlineMediaKey
	name string
	blob *Blob
}

// canAsyncInlineDriveUpload 判断一批未命中缓存的附件是否适合首轮内联发出并后台上传到 Drive
func canAsyncInlineDriveUpload(pending []inlineMediaUploadJob, pendingBytes int64) bool {
	if len(pending) == 0 || pendingBytes > inlineAsyncDriveTotalMaxBytes {
		return false
	}
	for _, job := range pending {
		limit := inlineAsyncDriveOtherMaxBytes
		if strings.HasPrefix(strings.ToLower(job.blob.MIME), "image/") {
			limit = inlineAsyncDriveImageMaxBytes
		}
		if int64(job.blob.Size()) > limit {
			return false
		}
	}
	return true
}

// lookupBoundInlineMedia 检查账户资源缓存中是否已存在未到期且不在 skipped 中的同内容内联附件绑定
func (p *AccountPool) lookupBoundInlineMedia(account *Account, key inlineMediaKey, skipped []string) (FileRef, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if current := p.byID[account.ID]; current != account {
		return FileRef{}, false
	}
	now := time.Now().UTC()
	for id, binding := range account.runtime.Resources {
		if binding.Kind != "inline-media" || !binding.expiresAt().After(now) || slices.Contains(skipped, id) {
			continue
		}
		if binding.MIME == key.mime && binding.SHA256 == key.sha256 && binding.DisplayName == key.name {
			return FileRef{ID: id, Name: binding.Name, MIME: binding.MIME}, true
		}
	}
	return FileRef{}, false
}

// uploadAndBindInlineMedia 并发上传 pending 到 targetAccount 的 Drive（同账户同内容在途去重）并批量写入绑定
// background 为真时在上传前按官网先后发出页面 CheckImage RPC；取消或绑定失败时回收已上传的孤儿文件
