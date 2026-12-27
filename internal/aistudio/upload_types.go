package aistudio

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"sync"
	"time"
)

const driveAPIBase = "https://www.googleapis.com/drive/v3/files"

// driveUploadURL 是官网 gapi 上传 Drive 文件的地址，其后接页面的 API key
const driveUploadURL = "https://content.googleapis.com/upload/drive/v3/files?uploadType=multipart&key="

// driveDiscoveryURL 是 gapi 加载 Drive v3 时读取 discovery 文档的地址，%s 为页面的 API key
const driveDiscoveryURL = "https://clients6.google.com/discovery/v1/apis/drive/v3/rest?pp=0&fields=kind%%2Cname%%2Cversion%%2CrootUrl%%2CservicePath%%2Cresources%%2Cparameters%%2Cmethods%%2CbatchPath%%2Cid&key=%s&%%24unique=gc953"

// gapiBoundary 是官网 gapi 多部分上传的分隔串，依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
const gapiBoundary = "uhgzr7onafciig6fij3kisl4q"
const driveResumableUploadURL = "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&fields=id"

// driveUploadChunkSize 是未知长度文件 resumable 分块上传的单块字节数（8 MiB，须为 256 KiB 的整数倍）
const driveUploadChunkSize = 8 << 20

// driveCleanupTimeout 是删除临时、孤儿或过期 Drive 文件及解除绑定时的单次超时
const driveCleanupTimeout = 5 * time.Second

// UploadRequest 描述一次 Drive 文件上传
// Size > 0 走 multipart/related，Size < 0 走 resumable 分块上传（MaxSize > 0 时限制上限），单位为字节
type UploadRequest struct {
	AccountID string
	// Alias 是客户端指定的公开文件名
	Alias   string
	Name    string
	MIME    string
	Purpose string
	Size    int64
	MaxSize int64
	Reader  io.Reader
	// RawBase64 是与 Reader 原始内容等价的已校验标准 Base64 切片，multipart 上传直接透传以省去解码再重编码
	RawBase64 []byte
	// ExpiresAfter 是文件自上传起的有效期，为 0 时不过期
	ExpiresAfter time.Duration
	// ResolveFields 在文件内容上传后返回最终的用途与有效期，非空时取代 Purpose 与 ExpiresAfter
	ResolveFields func(context.Context) (UploadFields, error)
	// Folder 是 GetAppFolder 返回的应用文件夹 ID，已知长度的上传放入该文件夹
	Folder string
	// Share 是请求是否把文件设为知道链接的任何人可查看，nil 时按设置
	Share *bool
}

// UploadFields 是上传请求中可以位于文件内容之后的字段
type UploadFields struct {
	Purpose      string
	ExpiresAfter time.Duration
	// Share 是请求是否分享文件，nil 时按设置
	Share *bool
}

// ErrFileSharingDisabled 表示请求要求分享文件而设置里没有允许分享
var ErrFileSharingDisabled = fmt.Errorf("%w: share links are off in Settings → Service → Share links", ErrInvalidArgument)

// DriveFileLink 返回 Drive 文件可嵌入播放与预览的链接
func DriveFileLink(fileID string) string {
	return "https://drive.google.com/file/d/" + url.PathEscape(fileID) + "/preview"
}

// shareFile 按请求的 share 与设置决定是否分享文件，share 为空时取 byDefault；设置不允许分享而请求要求分享时返回 ErrFileSharingDisabled
func shareFile(options RequestOptions, share *bool, byDefault bool) (bool, error) {
	if share == nil {
		return options.FileSharing && byDefault, nil
	}
	if *share && !options.FileSharing {
		return false, ErrFileSharingDisabled
	}
	return *share, nil
}

type uploadTooLargeError struct {
	limit int64
}

func (err *uploadTooLargeError) Error() string {
	return fmt.Sprintf("file exceeds %d bytes", err.limit)
}

func (err *uploadTooLargeError) HTTPStatus() int {
	return http.StatusRequestEntityTooLarge
}

func (err *uploadTooLargeError) ErrorCode() string {
	return "file_too_large"
}

// fileAliasExistsError 表示客户端指定的公开文件名已属于另一个文件
type fileAliasExistsError struct {
	alias string
}

func (err *fileAliasExistsError) Error() string {
	return err.alias + " already exists."
}

func (err *fileAliasExistsError) HTTPStatus() int {
	return http.StatusConflict
}

// uploadCountingReader 统计读出的字节数并计算 SHA-256 与 MP4 时长
type uploadCountingReader struct {
	reader   io.Reader
	count    int64
	digest   hash.Hash
	duration mp4Duration
}

func newUploadCountingReader(source io.Reader) *uploadCountingReader {
	return &uploadCountingReader{reader: source, digest: sha256.New()}
}

func (reader *uploadCountingReader) Read(target []byte) (int, error) {
	count, err := reader.reader.Read(target)
	reader.count += int64(count)
	reader.digest.Write(target[:count])
	_, _ = reader.duration.Write(target[:count])
	return count, err
}

// metadata 返回已读出内容的大小、摘要与视频时长
func (reader *uploadCountingReader) metadata(purpose string, alias string) FileMetadata {
	return FileMetadata{
		Size: reader.count, Purpose: purpose, Alias: alias,
		SHA256: base64.StdEncoding.EncodeToString(reader.digest.Sum(nil)), VideoDuration: reader.duration.duration,
	}
}

type boundedUploadReader struct {
	reader    io.Reader
	remaining int64
	limit     int64
}

func (reader *boundedUploadReader) Read(target []byte) (int, error) {
	if reader.remaining > 0 {
		if int64(len(target)) > reader.remaining {
			target = target[:int(reader.remaining)]
		}
		count, err := reader.reader.Read(target)
		reader.remaining -= int64(count)
		return count, err
	}
	var probe [1]byte
	count, err := reader.reader.Read(probe[:])
	if count > 0 {
		return 0, &uploadTooLargeError{limit: reader.limit}
	}
	return 0, err
}

// FileMetadata 表示已上传文件的持久元数据
type FileMetadata struct {
	ID        string
	Name      string
	MIME      string
	Purpose   string
	Size      int64
	CreatedAt time.Time
	// Alias 是客户端上传时指定的公开文件名
	Alias string
	// SHA256 是文件内容的 SHA-256 摘要，Base64 编码
	SHA256 string
	// VideoDuration 是 MP4 与 QuickTime 视频的时长
	VideoDuration time.Duration
	// ExpiresAt 是文件的到期时间，零值表示不过期
	ExpiresAt time.Time
	// Shared 表示文件已设为知道链接的任何人可查看，链接由 DriveFileLink 给出
	Shared bool
}

// MediaStream 表示需要调用方关闭的媒体响应流
type MediaStream struct {
	Body io.ReadCloser
	MIME string
	Name string
	Size int64
}

type releaseReadCloser struct {
	body    io.ReadCloser
	release func() error
	once    sync.Once
	err     error
}

type contextWithoutAccountLease struct {
	context.Context
}

func (ctx contextWithoutAccountLease) Value(key any) any {
	if _, ok := key.(accountLeaseContextKey); ok {
		return nil
	}
	return ctx.Context.Value(key)
}

type temporaryDriveCopy struct {
	id    string
	token string
	bound bool
}

// TemporaryFileCopies 保存一次请求创建的临时 Drive 文件
type TemporaryFileCopies struct {
	client  *Client
	lease   *AccountLease
	copies  []temporaryDriveCopy
	sources map[string]struct{}
	// release 释放本次请求对内联附件文件的引用
	release func()
	// reused 是本次请求复用的已上传内联附件文件
	reused []FileRef
	once   sync.Once
	err    error
}

// Count 返回本次请求创建的临时文件数
func (copies *TemporaryFileCopies) Count() int {
	return len(copies.copies)
}

// SourceAccountIDs 返回临时文件的来源账户
func (copies *TemporaryFileCopies) SourceAccountIDs() []string {
	result := make([]string, 0, len(copies.sources))
	for accountID := range copies.sources {
		result = append(result, accountID)
	}
	sort.Strings(result)
	return result
}

// Cleanup 在目标账户租约释放前删除全部临时 Drive 副本
func (copies *TemporaryFileCopies) Cleanup() error {
	return copies.cleanup(context.Background())
}

// cleanup 以 parent 为父 context 同时删除全部临时 Drive 副本，删除成功或文件已不存在的副本解除绑定，删除失败的保留绑定
func (copies *TemporaryFileCopies) cleanup(parent context.Context) error {
	copies.once.Do(func() {
		if copies.release != nil {
			copies.release()
		}
		var lazyToken string
		var lazyTokenErr error
		if slices.ContainsFunc(copies.copies, func(copy temporaryDriveCopy) bool { return copy.token == "" }) {
			account, authGen := copies.lease.Account(), copies.lease.AuthGeneration()
			lazyToken = copies.client.cachedDriveTokenFor(account.ID, account, authGen)
			if lazyToken == "" {
				var at time.Time
				if lazyToken, at = pageCachedDriveToken(account.ID); lazyToken != "" {
					copies.client.storeDriveTokenFor(account.ID, account, authGen, lazyToken, at)
				}
			}
			if lazyToken == "" {
				tokenCtx, cancel := context.WithTimeout(ContextWithAccountLease(parent, copies.lease), driveCleanupTimeout)
				lazyToken, lazyTokenErr = copies.client.fetchDriveTokenFor(tokenCtx, account.ID, account, authGen)
				cancel()
			}
		}
		errs := make([]error, len(copies.copies))
		boundDeleted := make([]string, len(copies.copies))
		sem := make(chan struct{}, min(len(copies.copies), inlineMediaUploadConcurrency))
		var group sync.WaitGroup
		for index, copy := range copies.copies {
			token := copy.token
			if token == "" {
				if lazyTokenErr != nil {
					errs[index] = lazyTokenErr
					continue
				}
				token = lazyToken
			}
			group.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				cleanupCtx, cancel := context.WithTimeout(parent, driveCleanupTimeout)
				defer cancel()
				cleanupCtx = ContextWithAccountLease(cleanupCtx, copies.lease)
				deleteErr := copies.client.deleteDriveFile(
					cleanupCtx, copies.lease.Account().ID, token, copy.id,
				)
				if driveFileNotFound(deleteErr, "DriveDelete") {
					deleteErr = nil
				}
				if deleteErr == nil && copy.bound {
					boundDeleted[index] = copy.id
				}
				errs[index] = deleteErr
			})
		}
		group.Wait()
		var toUnbind []string
		for _, id := range boundDeleted {
			if id != "" {
				toUnbind = append(toUnbind, id)
			}
		}
		if len(toUnbind) > 0 {
			unbindCtx, cancel := context.WithTimeout(parent, driveCleanupTimeout)
			errs = append(errs, copies.lease.pool.unbindResourcesContext(unbindCtx, copies.lease.Account().ID, toUnbind))
			cancel()
		}
		slices.Reverse(errs)
		copies.err = errors.Join(errs...)
	})
	return copies.err
}

// InlineMediaFiles 返回 contents 中由内联附件上传成的 Drive 文件 ID，以及是否引用了其他 Drive 文件
func InlineMediaFiles(contents []Content) (inline []string, others bool) {
	for _, content := range contents {
		for _, part := range content.Parts {
			switch {
			case part.File == nil:
			case part.File.inlineMIME != "":
				inline = append(inline, part.File.ID)
			default:
				others = true
			}
		}
	}
	return inline, others
}

type skippedInlineMediaKey struct{}

// ContextWithoutInlineMedia 返回不复用 ids 这些已上传内联附件的上下文，其中的附件重新上传
func ContextWithoutInlineMedia(ctx context.Context, ids []string) context.Context {
	return context.WithValue(ctx, skippedInlineMediaKey{}, ids)
}

func skippedInlineMedia(ctx context.Context) []string {
	ids, _ := ctx.Value(skippedInlineMediaKey{}).([]string)
	return ids
}

// ExpireInlineMedia 使账户中 ids 对应的内联附件立即到期，之后的请求重新上传相同附件，文件在没有进行中的请求引用后删除
func (p *AccountPool) ExpireInlineMedia(ctx context.Context, accountID string, ids []string) error {
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil {
		return nil
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := false
		for _, id := range ids {
			if binding, exists := runtimeState.Resources[id]; exists && binding.Kind == "inline-media" {
				binding.UsedAt = time.Time{}
				runtimeState.Resources[id] = binding
				changed = true
			}
		}
		return changed, nil, nil
	})
	return err
}

// ForgetMissingInlineMedia 在生成请求返回 404 时查询本次复用的内联附件文件，解除 Drive 中已不存在的文件的绑定，返回是否有复用的文件已不存在
func (copies *TemporaryFileCopies) ForgetMissingInlineMedia(ctx context.Context, cause error) (bool, error) {
	var rpcError *RPCError
	if len(copies.reused) == 0 || !errors.As(cause, &rpcError) ||
		!modelBoundRPCMethod(rpcError.Method) || rpcError.StatusCode != http.StatusNotFound {
		return false, nil
	}
	drive := copies.client.transport.(DriveFileChecker)
	accountID := copies.lease.Account().ID
	ctx = ContextWithAccountLease(ctx, copies.lease)
	token, err := copies.client.GenerateAccessToken(ctx, accountID)
	if err != nil {
		return false, err
	}
	forgot := false
	for _, file := range copies.reused {
		exists, err := drive.DriveFileExists(ctx, accountID, token, file.ID)
		if err != nil {
			return forgot, err
		}
		if exists {
			continue
		}
		if err := copies.lease.pool.unbindResourceContext(ctx, file.ID); err != nil && !errors.Is(err, ErrResourceNotFound) {
			return forgot, err
		}
		forgot = true
	}
	return forgot, nil
}

func (closer *releaseReadCloser) Read(target []byte) (int, error) {
	return closer.body.Read(target)
}

func (closer *releaseReadCloser) Close() error {
	closer.once.Do(func() {
		closer.err = closer.body.Close()
		closer.err = errors.Join(closer.err, closer.release())
	})
	return closer.err
}

type fileReferenceNotFoundError struct {
	fileID string
}

func (err *fileReferenceNotFoundError) Error() string {
	return fmt.Sprintf("文件引用不存在: %s", err.fileID)
}

func (err *fileReferenceNotFoundError) Unwrap() error {
	return ErrResourceNotFound
}

func (err *fileReferenceNotFoundError) HTTPStatus() int {
	return http.StatusNotFound
}

func (err *fileReferenceNotFoundError) ErrorCode() string {
	return "file_not_found"
}

// FileService 定义公开文件 API 依赖的能力
type FileService interface {
	UploadFile(context.Context, UploadRequest) (FileRef, error)
	FileMetadata(context.Context, string) (FileMetadata, error)
	ListFiles(context.Context) ([]FileMetadata, error)
	DownloadFile(context.Context, string) (MediaStream, error)
	DeleteFile(context.Context, string) error
}

// DriveTransport 负责使用账户固定出口访问 Google Drive
type DriveTransport interface {
	UploadDrive(context.Context, string, string, UploadRequest) (FileRef, error)
	DownloadDrive(context.Context, string, string, string) (MediaStream, error)
	DeleteDrive(context.Context, string, string, string) error
}

// DriveFileChecker 负责使用账户固定出口查询 Drive 文件是否存在
type DriveFileChecker interface {
	DriveFileExists(context.Context, string, string, string) (bool, error)
}

// driveUploadPrewarmer 在查令牌与文件夹的同时预拨 Drive 上传主机与 discovery 主机连接
type driveUploadPrewarmer interface {
	PrewarmDriveUpload(context.Context, string)
}

// driveDiscoveryStarter 在后台启动账户首次 Drive discovery
type driveDiscoveryStarter interface {
	StartDriveDiscoveryAsync(context.Context, *Account)
}

// prewarmDriveUpload 预拨账户 Drive 上传主机与 discovery 主机的连接
