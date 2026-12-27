package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

func (c *Client) prewarmDriveUpload(ctx context.Context, accountID string) {
	if prewarmer, ok := c.transport.(driveUploadPrewarmer); ok {
		prewarmer.PrewarmDriveUpload(ctx, accountID)
	} else if prewarmer, ok := c.static.(driveUploadPrewarmer); ok {
		prewarmer.PrewarmDriveUpload(ctx, accountID)
	}
}

// startDriveDiscoveryAsync 在后台启动账户首次 Drive discovery
func (c *Client) startDriveDiscoveryAsync(ctx context.Context, account *Account) {
	if starter, ok := c.transport.(driveDiscoveryStarter); ok {
		starter.StartDriveDiscoveryAsync(ctx, account)
	} else if starter, ok := c.static.(driveDiscoveryStarter); ok {
		starter.StartDriveDiscoveryAsync(ctx, account)
	}
}

// InlineMediaTiming 记录一次内联附件处理的分项耗时与命中数量
type InlineMediaTiming struct {
	TokenFolder time.Duration
	Upload      time.Duration
	Reused      int
	Uploaded    int
}

type inlineMediaTimingKey struct{}

// ContextWithInlineMediaTiming 返回注入内联附件分项耗时记录器的上下文
func ContextWithInlineMediaTiming(ctx context.Context, timing *InlineMediaTiming) context.Context {
	return context.WithValue(ctx, inlineMediaTimingKey{}, timing)
}

func inlineMediaTimingFrom(ctx context.Context) *InlineMediaTiming {
	timing, _ := ctx.Value(inlineMediaTimingKey{}).(*InlineMediaTiming)
	return timing
}

// driveLookupFlightTimeout 是账户级令牌、应用文件夹共享查询与后台 discovery 的单次超时上限
const driveLookupFlightTimeout = 30 * time.Second

// driveCacheMatchesAccount 判断缓存项属于 account 的认证代次 authGen，account 为 nil 时不比较
func driveCacheMatchesAccount(entry cachedDriveValue, account *Account, authGen uint64) bool {
	if account == nil {
		return true
	}
	return entry.account == account && entry.authGen == authGen
}

// cachedDriveValueFor 返回 table 中该账户仍有效的缓存值，ttl 大于 0 时超过它的项视为过期
func (c *Client) cachedDriveValueFor(table *map[string]cachedDriveValue, accountID string, account *Account, authGen uint64, ttl time.Duration) string {
	c.driveCacheMu.Lock()
	defer c.driveCacheMu.Unlock()
	entry, ok := (*table)[accountID]
	if !ok || entry.value == "" || !driveCacheMatchesAccount(entry, account, authGen) || (ttl > 0 && time.Since(entry.at) > ttl) {
		return ""
	}
	return entry.value
}

// storeDriveValueFor 按账户指针与认证代次写入 table，at 为零值时按当前时刻记，同一账户已有更新代次的项时不覆盖
func (c *Client) storeDriveValueFor(table *map[string]cachedDriveValue, accountID string, account *Account, authGen uint64, value string, at time.Time) {
	if value == "" {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	entry := cachedDriveValue{value: value, account: account, authGen: authGen, at: at}
	c.driveCacheMu.Lock()
	if *table == nil {
		*table = make(map[string]cachedDriveValue)
	}
	if prev, ok := (*table)[accountID]; ok && account != nil && prev.account == account && prev.authGen > authGen {
		c.driveCacheMu.Unlock()
		return
	}
	(*table)[accountID] = entry
	c.driveCacheMu.Unlock()
}

// invalidateDriveValue 在 table 中该账户的缓存值等于 oldValue 时删除它，oldValue 为空时无条件删除
func (c *Client) invalidateDriveValue(table *map[string]cachedDriveValue, accountID, oldValue string) {
	c.driveCacheMu.Lock()
	if entry, ok := (*table)[accountID]; ok && (oldValue == "" || entry.value == oldValue) {
		delete(*table, accountID)
	}
	c.driveCacheMu.Unlock()
}

// doCancellableFlight 合并同键并发请求，run 不持有任何请求的租约，全部等待方取消时中止；timeout 大于 0 时附带超时
func doCancellableFlight[K comparable, V any](
	ctx context.Context,
	mu *sync.Mutex,
	table *map[K]*cancellableFlight[V],
	key K,
	account *Account,
	timeout time.Duration,
	run func(context.Context) (V, error),
) (V, error) {
	mu.Lock()
	if *table == nil {
		*table = make(map[K]*cancellableFlight[V])
	}
	flight := (*table)[key]
	if flight != nil {
		flight.waiters++
		mu.Unlock()
	} else {
		baseCtx := context.WithoutCancel(ctx)
		if account != nil {
			baseCtx = contextWithFlightAccount(baseCtx, account)
		}
		var flightCtx context.Context
		var cancel context.CancelFunc
		if timeout > 0 {
			flightCtx, cancel = context.WithTimeout(baseCtx, timeout)
		} else {
			flightCtx, cancel = context.WithCancel(baseCtx)
		}
		flight = &cancellableFlight[V]{waiters: 1, cancel: cancel, done: make(chan struct{})}
		(*table)[key] = flight
		mu.Unlock()
		go func() {
			defer func() {
				cancel()
				mu.Lock()
				if (*table)[key] == flight {
					delete(*table, key)
				}
				mu.Unlock()
				close(flight.done)
			}()
			flight.value, flight.err = run(flightCtx)
		}()
	}
	select {
	case <-flight.done:
		return flight.value, flight.err
	case <-ctx.Done():
		mu.Lock()
		flight.waiters--
		stop := flight.waiters == 0
		if stop && (*table)[key] == flight {
			delete(*table, key)
		}
		mu.Unlock()
		if stop {
			flight.cancel()
		}
		var zero V
		return zero, ctx.Err()
	}
}

// cachedDriveTokenFor 返回仍在 pageTokenLifetime 内的 Drive access token 缓存
func (c *Client) cachedDriveTokenFor(accountID string, account *Account, authGen uint64) string {
	return c.cachedDriveValueFor(&c.driveTokens, accountID, account, authGen, pageTokenLifetime)
}

func (c *Client) storeDriveTokenFor(accountID string, account *Account, authGen uint64, token string, at time.Time) {
	c.storeDriveValueFor(&c.driveTokens, accountID, account, authGen, token, at)
}

func (c *Client) invalidateDriveToken(accountID, oldToken string) {
	c.invalidateDriveValue(&c.driveTokens, accountID, oldToken)
}

// fetchDriveTokenFor 优先命中缓存，否则按账户合并并发查询 Drive access token 并回写缓存
func (c *Client) fetchDriveTokenFor(ctx context.Context, accountID string, account *Account, authGen uint64) (string, error) {
	if cached := c.cachedDriveTokenFor(accountID, account, authGen); cached != "" {
		return cached, nil
	}
	return doCancellableFlight(ctx, &c.driveCacheMu, &c.driveTokenFlights, accountID, account, driveLookupFlightTimeout, func(fetchCtx context.Context) (string, error) {
		if cached := c.cachedDriveTokenFor(accountID, account, authGen); cached != "" {
			return cached, nil
		}
		token, err := c.GenerateAccessToken(fetchCtx, accountID)
		if err != nil {
			return "", err
		}
		c.storeDriveTokenFor(accountID, account, authGen, token, time.Now())
		return token, nil
	})
}

// cachedAppFolderFor 返回无 TTL 过期的账户应用文件夹 ID 缓存
func (c *Client) cachedAppFolderFor(accountID string, account *Account, authGen uint64) string {
	return c.cachedDriveValueFor(&c.appFolders, accountID, account, authGen, 0)
}

func (c *Client) storeAppFolderFor(accountID string, account *Account, authGen uint64, folder string) {
	c.storeDriveValueFor(&c.appFolders, accountID, account, authGen, folder, time.Time{})
}

func (c *Client) invalidateAppFolder(accountID, oldFolder string) {
	c.invalidateDriveValue(&c.appFolders, accountID, oldFolder)
}

// fetchAppFolderFor 按账户指针与认证代次读取或申请账户应用文件夹 ID，onSent 在 GetAppFolder 发出后回调
func (c *Client) fetchAppFolderFor(ctx context.Context, accountID string, account *Account, authGen uint64, onSent func()) (string, error) {
	if cached := c.cachedAppFolderFor(accountID, account, authGen); cached != "" {
		return cached, nil
	}
	return doCancellableFlight(ctx, &c.driveCacheMu, &c.appFolderFlights, accountID, account, driveLookupFlightTimeout, func(fetchCtx context.Context) (string, error) {
		if cached := c.cachedAppFolderFor(accountID, account, authGen); cached != "" {
			return cached, nil
		}
		if onSent != nil {
			var once sync.Once
			fire := func() { once.Do(onSent) }
			fetchCtx = withRequestWroteHeaders(fetchCtx, fire)
			defer fire()
		}
		folder, err := c.appFolder(fetchCtx, accountID)
		if err != nil {
			return "", err
		}
		markAppFolderCalled(fetchCtx, accountID)
		c.storeAppFolderFor(accountID, account, authGen, folder)
		return folder, nil
	})
}

// doInlineUpload 合并同账户同一个待上传内联附件的并发上传，run 不持有任何请求的租约，全部等待方取消时中止
func (c *Client) doInlineUpload(ctx context.Context, accountID string, account *Account, key inlineMediaKey, run func(context.Context) (FileRef, error)) (FileRef, error) {
	return doCancellableFlight(ctx, &c.inlineUploadMu, &c.inlineUploads, inlineUploadFlightKey{accountID: accountID, key: key}, account, 0, run)
}

// driveUploadState 是同一批并发上传共享的账户令牌与应用文件夹，tokenFromCache 与 folderFromCache 表示取值在这批上传开始前就已存在
// 约束：token 与 folder 由 mu 保护，tokenFromCache 与 folderFromCache 创建后只读
type driveUploadState struct {
	mu              sync.Mutex
	token, folder   string
	tokenFromCache  bool
	folderFromCache bool
}

func (state *driveUploadState) current() (token, folder string) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.token, state.folder
}

// resolve 返回这批上传当前使用的令牌与应用文件夹：共享取值，账户缓存中有取值时以缓存为准
func (state *driveUploadState) resolve(c *Client, accountID string, account *Account, authGen uint64) (token, folder string) {
	token, folder = state.current()
	if fresh := c.cachedDriveTokenFor(accountID, account, authGen); fresh != "" {
		token = fresh
	}
	if fresh := c.cachedAppFolderFor(accountID, account, authGen); fresh != "" {
		folder = fresh
	}
	return token, folder
}

// refreshForRetry 在 401（缓存令牌）或 404（缓存应用文件夹）时失效缓存并刷新，返回重试所需的令牌与文件夹
// 不满足重试条件时返回 retry=false，刷新失败时返回刷新错误
// 刷新后优先取账户缓存中的最新值，调用方须在重试前重置数据读取器
func (c *Client) refreshForRetry(ctx context.Context, accountID string, account *Account, authGen uint64, state *driveUploadState, uploadErr error, useToken, useFolder string) (token, folder string, retry bool, err error) {
	switch driveUploadHTTPStatus(uploadErr) {
	case http.StatusUnauthorized:
		if !state.tokenFromCache {
			return "", "", false, nil
		}
		c.invalidateDriveToken(accountID, useToken)
		refreshed, refreshErr := c.fetchDriveTokenFor(ctx, accountID, account, authGen)
		if refreshErr != nil {
			return "", "", false, refreshErr
		}
		state.mu.Lock()
		state.token = refreshed
		state.mu.Unlock()
		_, folder = state.resolve(c, accountID, account, authGen)
		return refreshed, folder, true, nil
	case http.StatusNotFound:
		if !state.folderFromCache {
			return "", "", false, nil
		}
		c.invalidateAppFolder(accountID, useFolder)
		refreshed, refreshErr := c.fetchAppFolderFor(ctx, accountID, account, authGen, nil)
		if refreshErr != nil {
			return "", "", false, refreshErr
		}
		state.mu.Lock()
		state.folder = refreshed
		state.mu.Unlock()
		token, _ = state.resolve(c, accountID, account, authGen)
		return token, refreshed, true, nil
	}
	return "", "", false, nil
}

// checkImage 由页面发出官网插入图片时的 CheckImage，响应与错误都不影响上传
func (c *Client) checkImage(ctx context.Context, accountID string, blob *Blob) {
	if !strings.HasPrefix(blob.MIME, "image/") {
		return
	}
	if rawB64 := blob.RawBase64(); len(rawB64) >= 4096 {
		mimeJSON, _ := json.Marshal(blob.MIME)
		prefix := make([]byte, 0, len(mimeJSON)+6)
		prefix = append(prefix, `[[`...)
		prefix = append(prefix, mimeJSON...)
		prefix = append(prefix, `,"`...)
		_, _ = c.readRPCParts(issuedByPage(ctx), "CheckImage", accountID, [][]byte{prefix, rawB64, []byte(`"]]`)})
		return
	}
	body, _ := json.Marshal([][]any{{blob.MIME, BlobBase64JSON{blob: blob}}})
	_, _ = c.readRPC(issuedByPage(ctx), "CheckImage", accountID, body)
}

// checkImageAsync 与内联图片的上传同时由页面发出官网插入图片时的 CheckImage，响应与错误都不影响上传；返回的函数取消尚未完成的检查，上传不等待检查
func (c *Client) checkImageAsync(ctx context.Context, accountID string, blob *Blob) context.CancelFunc {
	if !strings.HasPrefix(blob.MIME, "image/") {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	go c.checkImage(ctx, accountID, blob)
	return cancel
}

// GenerateAccessToken 获取网页账户授权的短期 bearer token
func (c *Client) GenerateAccessToken(ctx context.Context, accountID string) (string, error) {
	response, err := c.do(ctx, "GenerateAccessToken", accountID, "", []byte(`["users/me"]`), false)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	return parseFirstString(response.Body, "GenerateAccessToken", "bearer token")
}

// appFolder 以官网对话附件上传前的 GetAppFolder 读取账户的应用文件夹 ID
func (c *Client) appFolder(ctx context.Context, accountID string) (string, error) {
	response, err := c.do(ctx, "GetAppFolder", accountID, "", []byte("[]"), false)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	return parseFirstString(response.Body, "GetAppFolder", "应用文件夹 ID")
}

// parseFirstString 读取响应数组索引 0 的非空字符串，name 为错误中的字段名
func parseFirstString(source io.Reader, method string, name string) (string, error) {
	raw, err := io.ReadAll(newSparseJSONReader(source))
	if err != nil {
		return "", fmt.Errorf("读取 %s: %w", method, err)
	}
	root, err := rawArray(raw, "$", raw)
	if err != nil {
		return "", withMethod(err, method)
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return "", &ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: "缺少 " + name, Raw: raw}
	}
	value, err := rawString(root[0], "$[0]", raw)
	if err != nil {
		return "", withMethod(err, method)
	}
	if strings.TrimSpace(value) == "" {
		return "", &ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: name + " 为空", Raw: raw}
	}
	return value, nil
}

// uploadFile 上传文件并返回可用于 GenerateContent 的 Drive 引用与本次上传使用的 access token
func (c *Client) uploadFile(ctx context.Context, request UploadRequest) (FileRef, string, error) {
	if strings.TrimSpace(request.Name) == "" || strings.TrimSpace(request.MIME) == "" || request.Size == 0 || request.Reader == nil {
		return FileRef{}, "", fmt.Errorf("上传文件需要名称、MIME 和数据")
	}
	token, err := c.GenerateAccessToken(ctx, request.AccountID)
	if err != nil {
		return FileRef{}, "", err
	}
	if request.Size > 0 {
		if request.Folder, err = c.appFolder(ctx, request.AccountID); err != nil {
			return FileRef{}, "", err
		}
	}
	file, err := c.transport.(DriveTransport).UploadDrive(ctx, request.AccountID, token, request)
	return file, token, err
}

func (c *Client) deleteDriveFile(ctx context.Context, accountID string, token string, fileID string) error {
	return c.transport.(DriveTransport).DeleteDrive(ctx, accountID, token, fileID)
}

// DriveSharer 负责把 Drive 文件设为知道链接的任何人可查看
type DriveSharer interface {
	ShareDrive(ctx context.Context, accountID string, token string, fileID string) error
}

func (c *Client) shareDriveFile(ctx context.Context, accountID string, token string, fileID string) error {
	return c.transport.(DriveSharer).ShareDrive(ctx, accountID, token, fileID)
}

// UploadFile 获取账户并发槽位（按 perAccountConcurrency 分配）完成 Drive 上传并持久化资源绑定
// 未指定账户且未在上下文固定租约时按空闲槽位优先遍历候选账户，仅在尚未读取请求体且遇确定认证失效时换号重试
func (s *PooledService) UploadFile(ctx context.Context, request UploadRequest) (FileRef, error) {
	fields := UploadFields{Purpose: request.Purpose, ExpiresAfter: request.ExpiresAfter, Share: request.Share}
	resolved := request.ResolveFields == nil
	opts := s.requestOptions()
	selection := AccountSelection{AccountID: request.AccountID}
	_, pinned := AccountLeaseFromContext(ctx)
	automatic := request.AccountID == "" && !pinned
	source := request.Reader
	maxAttempts := 1
	var candidateAccountIDs []string
	if automatic {
		var err error
		if candidateAccountIDs, err = s.pool.fileUploadAccountIDs(ctx); err != nil {
			return FileRef{}, err
		}
		maxAttempts = len(candidateAccountIDs)
	}
	var file FileRef
	var uploadErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if automatic {
			selection.AccountID = candidateAccountIDs[attempt]
		}
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if uploadErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return file, uploadErr
			}
			return FileRef{}, err
		}
		request.AccountID = lease.Account().ID
		attemptCtx := ContextWithAccountLease(ctx, lease)
		counter := newUploadCountingReader(source)
		request.Reader = counter
		var token string
		file, token, uploadErr = s.client.uploadFile(attemptCtx, request)
		if uploadErr == nil && !resolved {
			fields, uploadErr = request.ResolveFields(attemptCtx)
			resolved = uploadErr == nil
		}
		var share bool
		if uploadErr == nil {
			share, uploadErr = shareFile(opts, fields.Share, opts.FileSharingUploads)
		}
		if uploadErr == nil && share {
			uploadErr = s.client.shareDriveFile(attemptCtx, request.AccountID, token, file.ID)
		}
		if uploadErr == nil {
			metadata := counter.metadata(fields.Purpose, request.Alias)
			metadata.CreatedAt = time.Now().UTC()
			if fields.ExpiresAfter > 0 {
				metadata.ExpiresAt = metadata.CreatedAt.Add(fields.ExpiresAfter)
			}
			metadata.Shared = share
			uploadErr = lease.BindFileResource(attemptCtx, file, metadata)
		}
		if uploadErr != nil && file.ID != "" {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(attemptCtx), driveCleanupTimeout)
			cleanupErr := s.client.deleteDriveFile(cleanupCtx, request.AccountID, token, file.ID)
			cancel()
			if cleanupErr != nil && !driveFileNotFound(cleanupErr, "DriveDelete") {
				slog.Warn("Drive 文件回收失败", "account", request.AccountID, "file", file.ID, "error", cleanupErr)
			}
		}
		authFailure := DefinitiveAuthenticationFailure(uploadErr)
		driveUnavailable := false
		switch {
		case driveAuthorizationMissing(uploadErr):
			s.pool.recordDriveAccess(lease.Account(), DriveDenied)
			driveUnavailable = true
		case driveStorageQuotaExceeded(uploadErr):
			s.pool.markDriveFull(lease.Account())
			driveUnavailable = true
		}
		stateErr := error(nil)
		if authFailure {
			stateErr = lease.ConfirmAuthenticationFailure(ctx, uploadErr)
		} else if uploadErr == nil {
			stateErr = errors.Join(
				lease.MarkAuthenticationValid(),
				s.pool.ClearCooldownIfGeneration(
					request.AccountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
				),
			)
		}
		uploadErr = errors.Join(uploadErr, stateErr)
		releaseErr := error(nil)
		if owned {
			releaseErr = lease.Release()
			uploadErr = errors.Join(uploadErr, releaseErr)
		}
		if uploadErr == nil || !automatic || !authFailure && !errors.Is(uploadErr, ErrRenewalUnfinished) && !driveUnavailable || counter.count != 0 || stateErr != nil || releaseErr != nil {
			return file, uploadErr
		}
	}
	return file, uploadErr
}

// fileUploadAccountIDs 返回请求所属 API key 可用且 Drive 可用的上传候选账户，有空闲并发槽位的在前，同组内已授权 Drive 的在前
// 候选账户都没有可用的 Drive 时返回 ErrNoDriveAccount，没有候选账户时返回 ErrNoEligibleAccount
func (p *AccountPool) fileUploadAccountIDs(ctx context.Context) ([]string, error) {
	selection := p.ScopedSelection(ctx, AccountSelection{})
	selection.RequireDrive = true
	p.mu.Lock()
	defer p.mu.Unlock()
	available := make([]*Account, 0, len(p.accounts))
	busy := make([]*Account, 0, len(p.accounts))
	indices, err := p.selectionIndicesLocked(selection)
	if err != nil {
		return nil, err
	}
	for _, index := range indices {
		account := p.accounts[index]
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if account.active < p.perAccountConcurrency {
			available = append(available, account)
			continue
		}
		busy = append(busy, account)
	}
	now := time.Now()
	ids := make([]string, 0, len(available)+len(busy))
	for _, group := range [][]*Account{available, busy} {
		slices.SortStableFunc(group, func(left, right *Account) int {
			return p.driveRankLocked(left, now) - p.driveRankLocked(right, now)
		})
		for _, account := range group {
			ids = append(ids, account.ID)
		}
	}
	if len(ids) == 0 {
		return nil, ErrNoEligibleAccount
	}
	return ids, nil
}

// FileMetadata 返回公开上传文件的持久元数据
func (s *PooledService) FileMetadata(ctx context.Context, fileID string) (FileMetadata, error) {
	return s.pool.FileMetadata(ctx, fileID)
}

// BindFileResource 保存上传文件的账户绑定与公开元数据，metadata 提供大小、用途、公开文件名、摘要、视频时长、创建时间与到期时间，创建时间为零时取当前时间
func (l *AccountLease) BindFileResource(ctx context.Context, file FileRef, metadata FileMetadata) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.bindFileResource(ctx, file, l.account.ID, metadata)
}

func (p *AccountPool) bindFileResource(ctx context.Context, file FileRef, accountID string, metadata FileMetadata) error {
	p.fileBindMu.Lock()
	defer p.fileBindMu.Unlock()
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[file.ID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", file.ID, owner)
		}
		if metadata.Alias != "" {
			for resourceID, owner := range p.resources {
				if resourceID != file.ID && p.byID[owner].runtime.Resources[resourceID].Alias == metadata.Alias {
					return false, nil, &fileAliasExistsError{alias: metadata.Alias}
				}
			}
		}
		createdAt := metadata.CreatedAt
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		if existing, exists := runtimeState.Resources[file.ID]; exists && !existing.CreatedAt.IsZero() {
			createdAt = existing.CreatedAt
		}
		runtimeState.Resources[file.ID] = ResourceBinding{
			Kind: "drive-file", Name: file.Name, MIME: file.MIME, Size: metadata.Size, Purpose: metadata.Purpose, CreatedAt: createdAt,
			Alias: metadata.Alias, SHA256: metadata.SHA256, VideoDuration: metadata.VideoDuration, ExpiresAt: metadata.ExpiresAt,
			Shared: metadata.Shared,
		}
		return true, nil, nil
	})
	return err
}

// FileMetadata 返回 runtime-state 中的公开文件元数据，受 API key 账户范围限制时范围外文件返回 ErrResourceNotFound
func (p *AccountPool) FileMetadata(ctx context.Context, fileID string) (FileMetadata, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return FileMetadata{}, fmt.Errorf("%w: 文件 ID 为空", ErrResourceNotFound)
	}
	bound, allowed := p.apiKeyScope(ctx)
	if err := p.refreshScopedResource(ctx, fileID, bound, allowed); err != nil {
		return FileMetadata{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	accountID, exists := p.resources[fileID]
	if !exists || bound && !accountAllowed(allowed, accountID) {
		return FileMetadata{}, fmt.Errorf("%w: %s", ErrResourceNotFound, fileID)
	}
	binding, exists := p.byID[accountID].runtime.Resources[fileID]
	if !exists || binding.Kind != "drive-file" || binding.Name == "" || binding.MIME == "" || binding.Size <= 0 || binding.Purpose == "" {
		return FileMetadata{}, fmt.Errorf("%w: %s", ErrResourceNotFound, fileID)
	}
	return binding.fileMetadata(fileID), nil
}

func (binding ResourceBinding) fileMetadata(fileID string) FileMetadata {
	return FileMetadata{
		ID: fileID, Name: binding.Name, MIME: binding.MIME, Purpose: binding.Purpose, Size: binding.Size, CreatedAt: binding.CreatedAt,
		Alias: binding.Alias, SHA256: binding.SHA256, VideoDuration: binding.VideoDuration, ExpiresAt: binding.ExpiresAt,
		Shared: binding.Shared,
	}
}

// ListFiles 返回全部公开上传文件的持久元数据
func (s *PooledService) ListFiles(ctx context.Context) ([]FileMetadata, error) {
	return s.pool.ListFiles(ctx)
}

// refreshRuntimes 刷新账户的 runtime-state，bound 为 true 时只刷新 allowed 中的账户，账户目录已删除的账户标记为不可用
func (p *AccountPool) refreshRuntimes(ctx context.Context, bound bool, allowed map[string]struct{}) error {
	p.mu.Lock()
	accounts := make([]*Account, 0, len(p.accounts))
	for _, account := range p.accounts {
		if !bound || accountAllowed(allowed, account.ID) {
			accounts = append(accounts, account)
		}
	}
	p.mu.Unlock()
	var failures []error
	for _, result := range p.refreshAccountRuntimes(ctx, accounts) {
		if errors.Is(result.err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(result.account)
		} else if result.err != nil {
			failures = append(failures, result.err)
		}
	}
	return errors.Join(failures...)
}

// ListFiles 刷新可见账户 runtime-state 后返回当前 API key 可见的公开上传文件，按创建时间从新到旧排列
func (p *AccountPool) ListFiles(ctx context.Context) ([]FileMetadata, error) {
	bound, allowed := p.apiKeyScope(ctx)
	if err := p.refreshRuntimes(ctx, bound, allowed); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	files := []FileMetadata{}
	for fileID, accountID := range p.resources {
		if bound && !accountAllowed(allowed, accountID) {
			continue
		}
		binding := p.byID[accountID].runtime.Resources[fileID]
		if binding.Kind != "drive-file" || binding.Name == "" || binding.MIME == "" || binding.Size <= 0 || binding.Purpose == "" {
			continue
		}
		files = append(files, binding.fileMetadata(fileID))
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].CreatedAt.Equal(files[j].CreatedAt) {
			return files[i].CreatedAt.After(files[j].CreatedAt)
		}
		return files[i].ID < files[j].ID
	})
	return files, nil
}

// DownloadFile 通过资源所属账户下载 Drive 文件，调用方须关闭返回的 MediaStream.Body 以释放租约
func (s *PooledService) DownloadFile(ctx context.Context, fileID string) (MediaStream, error) {
	lease, owned, err := resolveAccountLease(ctx, s.pool, AccountSelection{ResourceID: strings.TrimSpace(fileID)})
	if err != nil {
		return MediaStream{}, err
	}
	accountID := lease.Account().ID
	token, downloadErr := s.client.GenerateAccessToken(ContextWithAccountLease(ctx, lease), accountID)
	var media MediaStream
	if downloadErr == nil {
		media, downloadErr = s.client.transport.(DriveTransport).DownloadDrive(ContextWithAccountLease(ctx, lease), accountID, token, fileID)
	}
	if DefinitiveAuthenticationFailure(downloadErr) {
		downloadErr = errors.Join(downloadErr, lease.ConfirmAuthenticationFailure(ctx, downloadErr))
	} else if downloadErr == nil {
		downloadErr = errors.Join(
			lease.MarkAuthenticationValid(),
			s.pool.ClearCooldownIfGeneration(
				accountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
			),
		)
	}
	if downloadErr == nil && owned {
		media.Body = &releaseReadCloser{body: media.Body, release: lease.Release}
	} else if owned {
		downloadErr = errors.Join(downloadErr, lease.Release())
	}
	if driveFileNotFound(downloadErr, "DriveDownload") {
		unbindErr := s.pool.unbindResourceContext(ctx, fileID)
		if errors.Is(unbindErr, ErrResourceNotFound) {
			unbindErr = nil
		}
		downloadErr = errors.Join(&fileReferenceNotFoundError{fileID: fileID}, unbindErr)
	}
	return media, downloadErr
}

// DeleteFile 使用资源创建账户删除 Drive 文件和持久绑定
func (s *PooledService) DeleteFile(ctx context.Context, fileID string) error {
	fileID = strings.TrimSpace(fileID)
	if _, err := s.pool.FileMetadata(ctx, fileID); err != nil {
		return err
	}
	return s.deleteDriveResource(ctx, fileID)
}

// deleteDriveResource 使用资源创建账户删除已绑定的 Drive 文件并解除绑定，上游文件已不存在时解除绑定并返回文件引用不存在
func (s *PooledService) deleteDriveResource(ctx context.Context, fileID string) error {
	lease, owned, err := resolveAccountLease(ctx, s.pool, AccountSelection{ResourceID: fileID})
	if err != nil {
		return err
	}
	accountID := lease.Account().ID
	attemptCtx := ContextWithAccountLease(ctx, lease)
	token, deleteErr := s.client.GenerateAccessToken(attemptCtx, accountID)
	if deleteErr == nil {
		deleteErr = s.client.deleteDriveFile(attemptCtx, accountID, token, fileID)
	}
	stateErr := error(nil)
	if DefinitiveAuthenticationFailure(deleteErr) {
		stateErr = lease.ConfirmAuthenticationFailure(ctx, deleteErr)
	} else if deleteErr == nil {
		stateErr = errors.Join(
			lease.MarkAuthenticationValid(),
			s.pool.ClearCooldownIfGeneration(
				accountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
			),
		)
	}
	missing := driveFileNotFound(deleteErr, "DriveDelete")
	unbindErr := error(nil)
	if deleteErr == nil || missing {
		unbindErr = s.pool.unbindResourceContext(ctx, fileID)
		if errors.Is(unbindErr, ErrResourceNotFound) {
			unbindErr = nil
		}
	}
	if missing {
		deleteErr = &fileReferenceNotFoundError{fileID: fileID}
	}
	deleteErr = errors.Join(deleteErr, stateErr, unbindErr)
	if owned {
		deleteErr = errors.Join(deleteErr, lease.Release())
	}
	return deleteErr
}

func driveFileNotFound(err error, method string) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && rpcError.Method == method && rpcError.StatusCode == http.StatusNotFound
}

// uploadFailureSummary 汇总一次内联附件上传批次的逐项失败，区分满额、缺 Drive 授权与其他错误，并保留首个确定认证失效
type uploadFailureSummary struct {
	quota       int
	authMissing int
	other       int
	authErr     error
}

// add 记录一条失败；callerCanceled 为 false 时跳过同批 cancelUploads 引发的 context.Canceled
func (s *uploadFailureSummary) add(cause error, callerCanceled bool) {
	if cause == nil {
		return
	}
	if s.authErr == nil && DefinitiveAuthenticationFailure(cause) {
		s.authErr = cause
	}
	switch {
	case driveStorageQuotaExceeded(cause):
		s.quota++
	case driveAuthorizationMissing(cause):
		s.authMissing++
	case errors.Is(cause, context.Canceled) && !callerCanceled:
	default:
		s.other++
	}
}

func (s uploadFailureSummary) allAuthMissing() bool {
	return s.authMissing > 0 && s.quota == 0 && s.other == 0
}

func (s uploadFailureSummary) allQuotaExceeded() bool {
	return s.quota > 0 && s.authMissing == 0 && s.other == 0
}

// allErrorsMatch 判断 err 非空且展开合并错误后的每个非空子错误都满足 match
func allErrorsMatch(err error, match func(error) bool) bool {
	if err == nil {
		return false
	}
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			matched := false
			for _, sub := range joined.Unwrap() {
				if sub == nil {
					continue
				}
				if !allErrorsMatch(sub, match) {
					return false
				}
				matched = true
			}
			return matched
		}
	}
	return match(err)
}

// driveAuthorizationMissing 判断错误（及合并错误的全部子错误）均因账户仅缺少 Google Drive 授权被拒绝
func driveAuthorizationMissing(err error) bool {
	return allErrorsMatch(err, func(item error) bool {
		var rpcError *RPCError
		return errors.As(item, &rpcError) && (rpcError.Method == "GenerateAccessToken" || rpcError.Method == "GetAppFolder") &&
			rpcError.StatusCode == http.StatusUnauthorized && rpcError.Code == 16 &&
			strings.Contains(strings.ToLower(rpcError.Message), "unauthorized_client")
	})
}

// driveStorageQuotaExceeded 判断错误（及合并错误的全部子错误）均因 Drive 账户存储空间已满被拒绝，包括续传的初始化与分块上传
func driveStorageQuotaExceeded(err error) bool {
	return allErrorsMatch(err, func(item error) bool {
		var rpcError *RPCError
		return errors.As(item, &rpcError) && slices.Contains([]string{"DriveUpload", "DriveUploadInit", "DriveUploadChunk"}, rpcError.Method) &&
			rpcError.StatusCode == http.StatusForbidden && strings.Contains(rpcError.Message, `"storageQuotaExceeded"`)
	})
}

// pageCachedDriveToken 读取账户当前常驻 WAA 页面中仍在有效期的 Drive access token
func pageCachedDriveToken(accountID string) (string, time.Time) {
	if worker := pageWorker(accountID); worker != nil {
		if page, ok := worker.current().(*goWAARuntime); ok {
			return page.pageTokenEntry()
		}
	}
	return "", time.Time{}
}

// CopyFileReferencesToLease 将跨账户文件引用复制到目标账户并返回改写后的内容
// 来源账户按 ID 升序逐一获取一次租约以避免跨账户死锁，不同文件最多 inlineMediaUploadConcurrency 并发复制
