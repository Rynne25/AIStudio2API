package aistudio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

func (t *MakerSuiteHTTPTransport) UploadDrive(ctx context.Context, accountID string, token string, request UploadRequest) (_ FileRef, err error) {
	var account *Account
	if flightAccount, ok := flightAccountFromContext(ctx); ok && flightAccount.ID == accountID && t.pool.isCurrentAccount(flightAccount) {
		account = flightAccount
	} else {
		lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
		if err != nil {
			return FileRef{}, err
		}
		if owned {
			defer func() { err = errors.Join(err, lease.Release()) }()
		}
		account = lease.Account()
	}
	client, err := t.clientForAccount(account)
	if err != nil {
		return FileRef{}, err
	}
	if request.Size < 0 {
		return uploadDriveResumable(ctx, client, token, request)
	}
	headers, apiKey, err := t.gapiHeaders(ctx, account)
	if err != nil {
		return FileRef{}, err
	}
	discoverySent := t.startDriveDiscovery(ctx, account, client, headers, apiKey)
	headers.Set("Authorization", "Bearer "+token)
	uploadCtx := ctx
	if discoverySent != nil {
		if _, isBrowser := client.Transport.(*browserRoundTripper); isBrowser {
			uploadCtx = withBeforeActualRequest(ctx, func(waitCtx context.Context) {
				select {
				case <-discoverySent:
				case <-waitCtx.Done():
				}
			})
		} else {
			select {
			case <-discoverySent:
			case <-ctx.Done():
				return FileRef{}, ctx.Err()
			}
		}
	}
	return uploadDriveMultipart(uploadCtx, client, driveUploadURL+url.QueryEscape(apiKey), headers, request)
}

// clientDetails 按 JS encodeURIComponent 编码 gapi X-ClientDetails（appVersion、platform 与 User-Agent）
func clientDetails(appVersion, platform, userAgent string) string {
	return "appVersion=" + uriComponent(appVersion) + "&platform=" + uriComponent(platform) + "&userAgent=" + uriComponent(userAgent)
}

// cachedGapiFingerprint 返回账户指纹中的 appVersion 与 platform，按账户实例与指纹输入缓存
func (t *MakerSuiteHTTPTransport) cachedGapiFingerprint(account *Account) (gapiFingerprint, error) {
	key := account.StoragePath + "\x00" + account.Config.Locale + "\x00" + account.Config.Timezone
	t.gapiFpMu.Lock()
	if cached, ok := t.gapiFp[account.ID]; ok && cached.account == account && cached.key == key {
		t.gapiFpMu.Unlock()
		return cached.fp, nil
	}
	t.gapiFpMu.Unlock()
	fingerprint, err := camoufoxnative.AccountFingerprint(camoufoxnative.Options{StorageStatePath: account.StoragePath, Locale: account.Config.Locale, Timezone: account.Config.Timezone})
	if err != nil {
		return gapiFingerprint{}, err
	}
	appVersion, _ := fingerprint["navigator.appVersion"].(string)
	platform, _ := fingerprint["navigator.platform"].(string)
	entry := gapiFingerprint{appVersion: appVersion, platform: platform}
	t.gapiFpMu.Lock()
	if t.gapiFp == nil {
		t.gapiFp = make(map[string]cachedGapiFingerprint)
	}
	t.gapiFp[account.ID] = cachedGapiFingerprint{account: account, key: key, fp: entry}
	t.gapiFpMu.Unlock()
	return entry, nil
}

// gapiHeaders 构造官网 gapi 请求公共头并返回页面 API key，依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
// X-ClientDetails 取自账户固定指纹的 appVersion、platform 与 User-Agent
func (t *MakerSuiteHTTPTransport) gapiHeaders(ctx context.Context, account *Account) (http.Header, string, error) {
	public, err := t.headers.ProtocolHeaders(ctx, account.ID)
	if err != nil {
		return nil, "", fmt.Errorf("读取账户动态公共头: %w", err)
	}
	fp, err := t.cachedGapiFingerprint(account)
	if err != nil {
		return nil, "", fmt.Errorf("读取账户指纹: %w", err)
	}
	userAgent := public.Get("User-Agent")
	headers := http.Header{}
	headers.Set("User-Agent", userAgent)
	headers.Set("Accept", "*/*")
	if language := account.AcceptLanguage(); language != "" {
		headers.Set("Accept-Language", language)
	}
	headers.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("X-JavaScript-User-Agent", "google-api-javascript-client/1.1.0")
	headers.Set("X-Requested-With", "XMLHttpRequest")
	headers.Set("X-Goog-Encode-Response-If-Executable", "base64")
	headers.Set("X-ClientDetails", clientDetails(fp.appVersion, fp.platform, userAgent))
	headers.Set("Origin", aiStudioOrigin)
	headers.Set("Sec-Fetch-Dest", "empty")
	headers.Set("Sec-Fetch-Mode", "cors")
	return headers, public.Get("X-Goog-Api-Key"), nil
}

// uriComponent 按 JavaScript encodeURIComponent 编码
func uriComponent(value string) string {
	return strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(url.QueryEscape(value))
}

// StartDriveDiscoveryAsync 在后台启动账户首次 Drive discovery，不等它发出
func (t *MakerSuiteHTTPTransport) StartDriveDiscoveryAsync(ctx context.Context, account *Account) {
	if account == nil || !t.pool.isCurrentAccount(account) {
		return
	}
	t.driveMu.Lock()
	if t.driveDiscovered[account.ID] == account || t.driveStarting[account.ID] != nil {
		t.driveMu.Unlock()
		return
	}
	t.driveMu.Unlock()
	go func() {
		bgCtx, cancel := context.WithTimeout(contextWithFlightAccount(context.WithoutCancel(ctx), account), driveLookupFlightTimeout)
		defer cancel()
		client, err := t.clientForAccount(account)
		if err != nil {
			return
		}
		headers, apiKey, err := t.gapiHeaders(bgCtx, account)
		if err != nil {
			return
		}
		t.startDriveDiscovery(bgCtx, account, client, headers, apiKey)
	}()
}

// startDriveDiscovery 在账户首次 gapi 上传前后台读取 Drive v3 discovery 文档，已读过时返回 nil
// 返回通道在 GET 请求头写出后关闭；同账户并发去重，不随调用方取消，超时上限为 driveLookupFlightTimeout
func (t *MakerSuiteHTTPTransport) startDriveDiscovery(ctx context.Context, account *Account, client *http.Client, gapi http.Header, apiKey string) <-chan struct{} {
	t.driveMu.Lock()
	if t.driveDiscovered[account.ID] == account {
		t.driveMu.Unlock()
		return nil
	}
	if starting, inflight := t.driveStarting[account.ID]; inflight {
		t.driveMu.Unlock()
		return starting
	}
	if t.driveStarting == nil {
		t.driveStarting = make(map[string]chan struct{})
	}
	starting := make(chan struct{})
	t.driveStarting[account.ID] = starting
	t.driveMu.Unlock()

	headers := gapi.Clone()
	go func() {
		discCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), driveLookupFlightTimeout)
		defer cancel()
		var once sync.Once
		signalSent := func() { once.Do(func() { close(starting) }) }
		defer func() {
			signalSent()
			t.driveMu.Lock()
			if t.driveStarting[account.ID] == starting {
				delete(t.driveStarting, account.ID)
			}
			t.driveMu.Unlock()
		}()
		if _, isBrowser := client.Transport.(*browserRoundTripper); isBrowser {
			discCtx = withRequestWroteHeaders(discCtx, signalSent)
		} else {
			discCtx = httptrace.WithClientTrace(discCtx, &httptrace.ClientTrace{WroteHeaders: signalSent})
		}
		request, err := t.prepareDriveDiscovery(discCtx, account, headers, apiKey)
		if err != nil {
			slog.Warn("准备 Drive discovery 请求失败", "account", account.ID, "error", err)
			return
		}
		if err := sendDriveDiscovery(client, request); err != nil {
			slog.Warn("后台读取 Drive discovery 失败", "account", account.ID, "error", err)
			return
		}
		t.driveMu.Lock()
		if t.driveDiscovered == nil {
			t.driveDiscovered = make(map[string]*Account)
		}
		if t.pool.isCurrentAccount(account) {
			t.driveDiscovered[account.ID] = account
		}
		t.driveMu.Unlock()
	}()
	return starting
}

// prepareDriveDiscovery 构造页面 gapi 读取 Drive v3 discovery 文档的 HTTP 请求
func (t *MakerSuiteHTTPTransport) prepareDriveDiscovery(ctx context.Context, account *Account, gapi http.Header, apiKey string) (*http.Request, error) {
	address := fmt.Sprintf(driveDiscoveryURL, url.QueryEscape(apiKey))
	state, err := pageLoginState(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("读取账户登录状态: %w", err)
	}
	authorization, err := t.signer.Authorization(state)
	if err != nil {
		return nil, err
	}
	cookie, err := state.CookieHeader(address, t.now())
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header = gapi.Clone()
	request.Header.Set("X-Goog-AuthUser", strconv.Itoa(account.Config.AuthUser))
	request.Header.Set("Authorization", authorization)
	request.Header.Set("Cookie", cookie)
	request.Header.Set("Sec-Fetch-Site", "same-site")
	return request, nil
}

// sendDriveDiscovery 发送并校验 Drive v3 discovery 文档请求
func sendDriveDiscovery(client *http.Client, request *http.Request) error {
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("读取 Drive discovery: %w", err)
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		return errors.Join(readErr, closeErr)
	}
	if response.StatusCode != http.StatusOK {
		return driveUploadRPCError("DriveDiscovery", response.StatusCode, body)
	}
	return nil
}

// getDriveDiscovery 以页面 gapi 的请求形状、页面的登录凭据读取 Drive v3 discovery 文档
func (t *MakerSuiteHTTPTransport) getDriveDiscovery(ctx context.Context, account *Account, client *http.Client, gapi http.Header, apiKey string) error {
	request, err := t.prepareDriveDiscovery(ctx, account, gapi, apiKey)
	if err != nil {
		return err
	}
	return sendDriveDiscovery(client, request)
}

// DriveFileReader 负责像官网对话中显示附件一样读取 Drive 文件
type DriveFileReader interface {
	ReadDriveFile(ctx context.Context, accountID, token, fileID string)
}

// driveFileURL 是页面 gapi 读取对话附件的 ID、类型、名称与缩略图地址的 Drive v3 files.get 地址，参数依次为文件 ID 与 API key
const driveFileURL = "https://content.googleapis.com/drive/v3/files/%s?supportsAllDrives=true&fields=id%%2C%%20mimeType%%2C%%20name%%2C%%20thumbnailLink&key=%s&%%24unique=gc719"

// ReadDriveFile 经 gapi 读取 Drive discovery、文件元数据与去掉尺寸后缀的缩略图，失败仅记录告警日志
func (t *MakerSuiteHTTPTransport) ReadDriveFile(ctx context.Context, accountID, token, fileID string) {
	if err := t.getDriveFile(ctx, accountID, token, fileID); err != nil {
		slog.Warn("读取对话附件失败", "account", accountID, "error", err)
	}
}

// getDriveFile 像页面显示附件一样不占用账户读取一次对话附件的 discovery 文档、元数据与缩略图
func (t *MakerSuiteHTTPTransport) getDriveFile(ctx context.Context, accountID, token, fileID string) error {
	account, err := t.pool.Account(accountID)
	if err != nil {
		return err
	}
	client, err := t.clientForAccount(account)
	if err != nil {
		return err
	}
	headers, apiKey, err := t.gapiHeaders(ctx, account)
	if err != nil {
		return err
	}
	if err := t.getDriveDiscovery(ctx, account, client, headers, apiKey); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(driveFileURL, url.PathEscape(fileID), url.QueryEscape(apiKey)), nil)
	if err != nil {
		return err
	}
	request.Header = headers.Clone()
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Sec-Fetch-Storage-Access", "none")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("读取 Drive 文件: %w", err)
	}
	body, readErr := io.ReadAll(response.Body)
	if err := errors.Join(readErr, response.Body.Close()); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return driveUploadRPCError("DriveGet", response.StatusCode, body)
	}
	var file struct {
		Thumbnail string `json:"thumbnailLink"`
	}
	if json.Unmarshal(body, &file) != nil || file.Thumbnail == "" {
		return nil
	}
	thumbnail, _, _ := strings.Cut(file.Thumbnail, "=")
	image, err := http.NewRequestWithContext(ctx, http.MethodGet, thumbnail, nil)
	if err != nil {
		return err
	}
	image.Header.Set("User-Agent", headers.Get("User-Agent"))
	image.Header.Set("Accept", "image/avif,image/jxl,image/webp,image/png,image/svg+xml,image/*;q=0.8,*/*;q=0.5")
	image.Header.Set("Accept-Language", headers.Get("Accept-Language"))
	image.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	image.Header.Set("Referer", aiStudioOrigin+"/")
	image.Header.Set("Sec-Fetch-Storage-Access", "none")
	image.Header.Set("Sec-Fetch-Dest", "image")
	image.Header.Set("Sec-Fetch-Mode", "no-cors")
	image.Header.Set("Sec-Fetch-Site", "cross-site")
	image.Header.Set("Priority", "u=5, i")
	response, err = sendHTTP(client, image)
	if err != nil {
		return fmt.Errorf("载入附件缩略图: %w", err)
	}
	_, readErr = io.Copy(io.Discard, response.Body)
	return errors.Join(readErr, response.Body.Close())
}

// uploadDriveMultipart 按官网 gapi multipart/related 格式上传（元数据 JSON + Base64 正文）
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func uploadDriveMultipart(ctx context.Context, client *http.Client, address string, headers http.Header, request UploadRequest) (FileRef, error) {
	metadata, err := scriptJSON(struct {
		Name    string   `json:"name"`
		Parents []string `json:"parents"`
	}{request.Name, []string{request.Folder}})
	if err != nil {
		return FileRef{}, err
	}
	prefix := "\r\n\r\n--" + gapiBoundary + "\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n\r\n" + metadata +
		"\r\n\r\n\r\n--" + gapiBoundary + "\r\nContent-Type: " + request.MIME + "\r\nContent-Transfer-Encoding: base64\r\n\r\n\r\n"
	suffix := "\r\n--" + gapiBoundary + "--"
	expectedB64Len := base64.StdEncoding.EncodedLen(int(request.Size))
	var body io.Reader
	var pipeReader *io.PipeReader
	if len(request.RawBase64) > 0 && len(request.RawBase64) == expectedB64Len {
		body = io.MultiReader(strings.NewReader(prefix), bytes.NewReader(request.RawBase64), strings.NewReader(suffix))
	} else {
		var writer *io.PipeWriter
		pipeReader, writer = io.Pipe()
		go func() {
			buffered := bufio.NewWriterSize(writer, 64<<10)
			var rawBuf [24 * 1024]byte
			var encBuf [32 * 1024]byte
			var carry [3]byte
			carryLen := 0
			var err error
			for {
				n, readErr := request.Reader.Read(rawBuf[carryLen:])
				total := carryLen + n
				if total >= 3 {
					aligned := total - (total % 3)
					encLen := base64.StdEncoding.EncodedLen(aligned)
					base64simd.Encode(encBuf[:encLen], rawBuf[:aligned])
					if _, err = buffered.Write(encBuf[:encLen]); err != nil {
						break
					}
					carryLen = copy(carry[:], rawBuf[aligned:total])
					copy(rawBuf[:carryLen], carry[:carryLen])
				} else {
					carryLen = total
				}
				if readErr != nil {
					if readErr != io.EOF {
						err = readErr
					} else if carryLen > 0 {
						encLen := base64.StdEncoding.EncodedLen(carryLen)
						base64simd.Encode(encBuf[:encLen], rawBuf[:carryLen])
						_, err = buffered.Write(encBuf[:encLen])
					}
					break
				}
			}
			if err == nil {
				err = buffered.Flush()
			}
			writer.CloseWithError(err)
		}()
		body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(strings.NewReader(prefix), pipeReader, strings.NewReader(suffix)), pipeReader}
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, address, body)
	if err != nil {
		if pipeReader != nil {
			_ = pipeReader.Close()
		}
		return FileRef{}, err
	}
	httpRequest.ContentLength = int64(len(prefix)) + int64(expectedB64Len) + int64(len(suffix))
	httpRequest.Header = headers.Clone()
	httpRequest.Header.Set("Content-Type", `multipart/related; boundary="`+gapiBoundary+`"`)
	httpRequest.Header.Set("Sec-Fetch-Storage-Access", "none")
	httpRequest.Header.Set("Sec-Fetch-Site", "cross-site")
	response, err := sendHTTP(client, httpRequest)
	if err != nil {
		return FileRef{}, fmt.Errorf("上传 Drive 文件: %w", err)
	}
	return parseDriveUploadResponse(response, request)
}

func uploadDriveResumable(ctx context.Context, client *http.Client, token string, request UploadRequest) (FileRef, error) {
	metadata, err := json.Marshal(map[string]string{"mimeType": request.MIME, "name": request.Name})
	if err != nil {
		return FileRef{}, err
	}
	initRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, driveResumableUploadURL, bytes.NewReader(metadata))
	if err != nil {
		return FileRef{}, err
	}
	initRequest.Header.Set("Authorization", "Bearer "+token)
	initRequest.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initRequest.Header.Set("X-Upload-Content-Type", request.MIME)
	initResponse, err := sendHTTP(client, initRequest)
	if err != nil {
		return FileRef{}, fmt.Errorf("创建 Drive 上传会话: %w", err)
	}
	initBody, readErr := io.ReadAll(initResponse.Body)
	closeErr := initResponse.Body.Close()
	if readErr != nil || closeErr != nil {
		return FileRef{}, errors.Join(readErr, closeErr)
	}
	if initResponse.StatusCode < 200 || initResponse.StatusCode >= 300 {
		return FileRef{}, driveUploadRPCError("DriveUploadInit", initResponse.StatusCode, initBody)
	}
	sessionURL := strings.TrimSpace(initResponse.Header.Get("Location"))
	if sessionURL == "" {
		return FileRef{}, fmt.Errorf("Drive 上传会话缺少 Location")
	}
	source := request.Reader
	if request.MaxSize > 0 {
		source = &boundedUploadReader{reader: source, remaining: request.MaxSize, limit: request.MaxSize}
	}
	buffer := make([]byte, driveUploadChunkSize+1)
	buffered := 0
	offset := int64(0)
	for {
		count, readErr := io.ReadFull(source, buffer[buffered:])
		buffered += count
		switch {
		case readErr == nil:
			if err := putDriveUploadChunk(ctx, client, token, sessionURL, request.MIME, buffer[:driveUploadChunkSize], offset, -1); err != nil {
				return FileRef{}, err
			}
			offset += driveUploadChunkSize
			buffer[0] = buffer[driveUploadChunkSize]
			buffered = 1
		case errors.Is(readErr, io.EOF), errors.Is(readErr, io.ErrUnexpectedEOF):
			total := offset + int64(buffered)
			response, err := sendDriveUploadChunk(ctx, client, token, sessionURL, request.MIME, buffer[:buffered], offset, total)
			if err != nil {
				return FileRef{}, err
			}
			return parseDriveUploadResponse(response, request)
		default:
			return FileRef{}, readErr
		}
	}
}

func putDriveUploadChunk(
	ctx context.Context,
	client *http.Client,
	token string,
	sessionURL string,
	mimeType string,
	data []byte,
	offset int64,
	total int64,
) error {
	response, err := sendDriveUploadChunk(ctx, client, token, sessionURL, mimeType, data, offset, total)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusPermanentRedirect {
		return driveUploadRPCError("DriveUploadChunk", response.StatusCode, responseBody)
	}
	return nil
}

func sendDriveUploadChunk(
	ctx context.Context,
	client *http.Client,
	token string,
	sessionURL string,
	mimeType string,
	data []byte,
	offset int64,
	total int64,
) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	request.ContentLength = int64(len(data))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", mimeType)
	end := offset + int64(len(data)) - 1
	totalValue := "*"
	if total >= 0 {
		totalValue = fmt.Sprintf("%d", total)
	}
	request.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", offset, end, totalValue))
	response, err := sendHTTP(client, request)
	if err != nil {
		return nil, fmt.Errorf("上传 Drive 文件块: %w", err)
	}
	return response, nil
}

func parseDriveUploadResponse(response *http.Response, request UploadRequest) (FileRef, error) {
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return FileRef{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return FileRef{}, driveUploadRPCError("DriveUpload", response.StatusCode, responseBody)
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return FileRef{}, fmt.Errorf("解析 Drive 上传响应: %w", err)
	}
	if strings.TrimSpace(result.ID) == "" {
		return FileRef{}, fmt.Errorf("Drive 上传响应缺少文件 ID")
	}
	return FileRef{ID: result.ID, Name: request.Name, MIME: request.MIME}, nil
}

func driveUploadRPCError(method string, status int, body []byte) error {
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = http.StatusText(status)
	}
	return &RPCError{Method: method, StatusCode: status, Message: message}
}

// DownloadDrive 通过账户固定出口下载 Drive 文件，未传入租约时由返回的 MediaStream.Body.Close 释放槽位
func (t *MakerSuiteHTTPTransport) DownloadDrive(ctx context.Context, accountID string, token string, fileID string) (MediaStream, error) {
	lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return MediaStream{}, err
	}
	release := func(operationErr error) error {
		if !owned {
			return operationErr
		}
		return errors.Join(operationErr, lease.Release())
	}
	endpoint := driveAPIBase + "/" + url.PathEscape(fileID) + "?alt=media"
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return MediaStream{}, release(err)
	}
	httpRequest.Header.Set("Authorization", "Bearer "+token)
	client, err := t.clientForAccount(lease.Account())
	if err != nil {
		return MediaStream{}, release(err)
	}
	response, err := sendHTTP(client, httpRequest)
	if err != nil {
		return MediaStream{}, release(fmt.Errorf("下载 Drive 文件: %w", err))
	}
	if response.StatusCode != http.StatusOK {
		data, readErr := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil {
			return MediaStream{}, release(errors.Join(readErr, closeErr))
		}
		return MediaStream{}, release(driveUploadRPCError("DriveDownload", response.StatusCode, data))
	}
	body := io.ReadCloser(response.Body)
	if owned {
		body = &releaseReadCloser{body: response.Body, release: lease.Release}
	}
	return MediaStream{
		Body: body, MIME: response.Header.Get("Content-Type"),
		Name: driveFilename(response.Header.Get("Content-Disposition")), Size: response.ContentLength,
	}, nil
}

// DeleteDrive 通过当前账户固定出口删除 Drive 文件
func (t *MakerSuiteHTTPTransport) DeleteDrive(ctx context.Context, accountID string, token string, fileID string) (err error) {
	var account *Account
	if flightAccount, ok := flightAccountFromContext(ctx); ok && flightAccount.ID == accountID && t.pool.isCurrentAccount(flightAccount) {
		account = flightAccount
	} else {
		lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
		if err != nil {
			return err
		}
		if owned {
			defer func() { err = errors.Join(err, lease.Release()) }()
		}
		account = lease.Account()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, driveAPIBase+"/"+url.PathEscape(fileID), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client, err := t.clientForAccount(account)
	if err != nil {
		return err
	}
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("删除 Drive 文件: %w", err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return driveUploadRPCError("DriveDelete", response.StatusCode, responseBody)
	}
	return nil
}

// ShareDrive 通过账户固定出口以 Drive API 为文件添加“知道链接的任何人可查看”的权限
func (t *MakerSuiteHTTPTransport) ShareDrive(ctx context.Context, accountID string, token string, fileID string) (err error) {
	lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return err
	}
	if owned {
		defer func() { err = errors.Join(err, lease.Release()) }()
	}
	body := strings.NewReader(`{"role":"reader","type":"anyone"}`)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, driveAPIBase+"/"+url.PathEscape(fileID)+"/permissions", body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	client, err := t.clientForAccount(lease.Account())
	if err != nil {
		return err
	}
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("分享 Drive 文件: %w", err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return driveUploadRPCError("DriveShare", response.StatusCode, responseBody)
	}
	return nil
}

// DriveFileExists 通过当前账户固定出口按官网视频页的元数据请求查询 Drive 文件是否存在
func (t *MakerSuiteHTTPTransport) DriveFileExists(ctx context.Context, accountID string, token string, fileID string) (_ bool, err error) {
	lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return false, err
	}
	if owned {
		defer func() { err = errors.Join(err, lease.Release()) }()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, driveAPIBase+"/"+url.PathEscape(fileID), nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client, err := t.clientForAccount(lease.Account())
	if err != nil {
		return false, err
	}
	response, err := sendHTTP(client, request)
	if err != nil {
		return false, fmt.Errorf("查询 Drive 文件: %w", err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return false, err
	}
	switch {
	case response.StatusCode == http.StatusNotFound:
		return false, nil
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return false, driveUploadRPCError("DriveGet", response.StatusCode, responseBody)
	}
	return true, nil
}

func driveFilename(disposition string) string {
	_, parameters, err := mime.ParseMediaType(disposition)
	if err != nil {
		return ""
	}
	return parameters["filename"]
}

// ResourceIDForContents 校验全部文件引用并返回首个资源供生成账户选择
