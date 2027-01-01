package aistudio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type RequestOptions struct {
	BuildNativeNonstream   bool
	BuildChatProtocol      string
	YouTubeLinks           bool
	YouTubeLinksAgentic    bool
	DiscoverHiddenModels   bool
	StripThoughtSignatures bool
	ContinuationRewrite    bool
	ContinuationPrompt     string
	// ContinuationStep 是自动续写每轮的输出 token 数，0 表示按官网每轮 32768
	ContinuationStep int64
	// FileSharing 表示允许把上传的文件与生成的视频设为知道链接的任何人可查看
	FileSharing bool
	// FileSharingUploads 表示允许分享时，没有指定 share 的上传也分享
	FileSharingUploads bool
	// FileSharingVideos 表示允许分享时，没有指定 share 的视频任务也分享结果视频
	FileSharingVideos bool
}

// PooledService 在账户池并发槽位租约内调用协议客户端，可跨 goroutine 并发使用
// options 经 atomic.Pointer 无锁读写；inlineMediaMu 保护 inlineMediaUses；omniVideos 为 sync.Map
type PooledService struct {
	pool   *AccountPool
	client *Client
	// options 为运行时热替换的原子请求行为快照
	options atomic.Pointer[RequestOptions]
	// omniVideos 记录本进程中尚无结果文件的 Omni 视频任务：值为 nil 时仍在生成，为 error 时生成失败
	omniVideos sync.Map
	// inlineMediaMu 保护 inlineMediaUses
	inlineMediaMu sync.Mutex
	// inlineMediaUses 是本进程进行中的请求引用的内联附件文件 ID 与引用数
	inlineMediaUses map[string]int
	// asyncInlineUploads 追踪后台异步上传到 Drive 的小附件协程
	asyncInlineUploads sync.WaitGroup
}

// SetRequestOptions 原子替换后续请求与目录同步使用的行为选项，不中断进行中的请求
func (s *PooledService) SetRequestOptions(opts RequestOptions) {
	copyOpts := opts
	s.options.Store(&copyOpts)
	if s.client != nil {
		s.client.SetBuildChatProtocol(opts.BuildChatProtocol)
	}
}

// requestOptions 返回当前生效的行为选项快照，未设置时为零值
func (s *PooledService) requestOptions() RequestOptions {
	if opts := s.options.Load(); opts != nil {
		return *opts
	}
	return RequestOptions{}
}

// ClearHiddenModels 从内存目录与磁盘目录缓存中移除全部官网隐藏模型，返回发生变化的账户数
func (s *PooledService) ClearHiddenModels() int {
	changed := s.pool.ClearHiddenModels()
	for _, accountID := range changed {
		s.client.ClearHiddenModels(accountID)
		if err := s.pool.SaveCatalogCache(accountID, s.client.modelCatalogSource(accountID)); err != nil {
			slog.Warn("账户模型目录缓存保存失败", "account", accountID, "error", err)
		}
	}
	return len(changed)
}

// RefreshBuildCatalog 为单个账户拉取并保存 Build 通道模型目录
func (s *PooledService) RefreshBuildCatalog(ctx context.Context, accountID string) (bool, error) {
	lease, owned, err := resolveAccountLease(ctx, s.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return false, err
	}
	if owned {
		defer func() { _ = lease.Release() }()
	}
	models, err := s.client.BuildModelsForAccount(ContextWithAccountLease(ctx, lease), accountID)
	if err != nil {
		return false, err
	}
	if err := s.pool.SetBuildCatalog(accountID, models); err != nil {
		return false, err
	}
	if err := s.pool.SaveCatalogCache(accountID, s.client.modelCatalogSource(accountID)); err != nil {
		slog.Warn("账户模型目录缓存保存失败", "account", accountID, "error", err)
	}
	return len(models) > 0, nil
}

// PoolRequestContextProvider 从租约账户读取协议上下文
type PoolRequestContextProvider struct {
	pool *AccountPool
}

// ProtectedPreparer 为一次请求写入 fresh WAA proof 并以账户固定指纹发送
type ProtectedPreparer interface {
	Prepare(context.Context, ProtectedRequest) (PreparedProtectedRequest, error)
	BrowserStorageState(context.Context) (StorageState, error)
	SendProtected(context.Context, ProtectedRequest) (*RPCResponse, error)
}

// ProtectedPreparerProvider 按账户返回 lazy WAA preparer
type ProtectedPreparerProvider interface {
	Worker(context.Context, string, string) (ProtectedPreparer, error)
}

// WorkerProtectedTransportOptions 定义受保护请求的 proof 与 HTTP 依赖
type WorkerProtectedTransportOptions struct {
	Transport    *MakerSuiteHTTPTransport
	Workers      ProtectedPreparerProvider
	SetupTimeout time.Duration
}

// WorkerProtectedTransport 为受保护请求取得 fresh WAA proof 后经账户运行时发送
// setupTimeout 经 atomic.Int64 保存实时会话建连超时（纳秒），供热更新无锁读取
type WorkerProtectedTransport struct {
	transport    *MakerSuiteHTTPTransport
	workers      ProtectedPreparerProvider
	setupTimeout atomic.Int64
	runs         *pageRuns
}

// SetSetupTimeout 更新后续实时会话建连使用的初始化超时
func (t *WorkerProtectedTransport) SetSetupTimeout(timeout time.Duration) {
	t.setupTimeout.Store(int64(timeout))
}

var _ Service = (*PooledService)(nil)
var _ RequestContextProvider = (*PoolRequestContextProvider)(nil)
var _ ProtectedTransport = (*WorkerProtectedTransport)(nil)
var _ TitleProtectedTransport = (*WorkerProtectedTransport)(nil)

// NewPooledService 创建多账户协议服务，并将账户池已恢复的权益与模型目录缓存同步到 client
func NewPooledService(pool *AccountPool, client *Client) *PooledService {
	for accountID, tier := range pool.cachedBenefitTiers() {
		client.setBenefitTier(accountID, tier)
	}
	for accountID, catalog := range pool.takeCachedCatalogs() {
		client.setModelCatalog(accountID, catalog)
	}
	return &PooledService{pool: pool, client: client}
}

func NewPoolRequestContextProvider(pool *AccountPool) *PoolRequestContextProvider {
	return &PoolRequestContextProvider{pool: pool}
}

// NewWorkerProtectedTransport 创建受保护传输，初始化同对话 Rerun 追踪器与初始建连超时
func NewWorkerProtectedTransport(options WorkerProtectedTransportOptions) *WorkerProtectedTransport {
	transport := &WorkerProtectedTransport{
		transport: options.Transport, workers: options.Workers, runs: newPageRuns(),
	}
	transport.setupTimeout.Store(int64(options.SetupTimeout))
	return transport
}

// DoProtected 写入 fresh proof 后经账户 WAA 运行时发送受保护生成请求（Playground/Build/写代码助手）
// - binding 与页面提示词均取自关联函数结果后的 contents，页面提示词为最后一轮文本
// - 同一账户页面重跑同一对话的 GenerateContent 时按官网 Rerun 流程不写入提示词
func (t *WorkerProtectedTransport) DoProtected(ctx context.Context, request GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	contents, err := linkedContents(request.Contents)
	if err != nil {
		return nil, err
	}
	var prompt, digest string
	switch rpc.Method {
	case buildProxyStreamedMethod, buildProxyUnaryMethod:
		prompt, err = buildBindingPrompt(rpc.Body)
	default:
		digest, err = bindingDigest(contents)
	}
	if err != nil {
		return nil, err
	}
	page := contentsText(contents[max(len(contents)-1, 0):])
	if lease, ok := AccountLeaseFromContext(ctx); ok && rpc.Method == "GenerateContent" && t.runs.rerun(lease.Account().ID, request.turnChain.tipOf(request.Contents)) {
		page = ""
		rounds := 0
		for _, content := range request.Contents {
			if content.Role == RoleUser {
				rounds++
			}
		}
		ctx = context.WithValue(ctx, pageRerunKey{}, rounds)
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if rpc.Method == "GenerateContent" {
		ctx = context.WithValue(ctx, pageModelKey{}, modelID)
	}
	return t.doPreparedDigest(ctx, prompt, digest, page, request.continuationProof, AccountSelection{
		ModelID: modelID, Method: "generateContent", AccountID: strings.TrimSpace(request.AccountID),
	}, rpc)
}

func (t *WorkerProtectedTransport) doPrepared(
	ctx context.Context,
	prompt string,
	page string,
	proof string,
	selection AccountSelection,
	rpc RPCRequest,
) (*RPCResponse, error) {
	return t.doPreparedDigest(ctx, prompt, "", page, proof, selection, rpc)
}

// doPreparedDigest 取得或沿用 proof，经账户 WAA 运行时发送请求并在后台写回浏览器 Cookie
// - proof 非空时直接写入 rpc.ProofAt；否则由页面应用在界面运行中生成 proof 并构造头（不签 Authorization）
// - 准备结果不含 proof 时，由运行时在页面发出请求后报告 RequestPhaseSendingUpstream
func (t *WorkerProtectedTransport) doPreparedDigest(
	ctx context.Context,
	prompt string,
	digest string,
	page string,
	proof string,
	selection AccountSelection,
	rpc RPCRequest,
) (*RPCResponse, error) {
	if rpc.Meta == nil && rpc.Method == "GenerateContent" && len(rpc.Body) > 0 {
		rpc.Meta = parseGenerateBodyMeta(rpc.Body)
	}
	var (
		lease    *AccountLease
		worker   ProtectedPreparer
		response *RPCResponse
	)
	for retried := false; ; retried = true {
		attemptCtx := ctx
		if retried {
			attemptCtx = context.WithValue(ctx, skipFunctionTabKey{}, true)
		}
		var (
			preparedRPC RPCRequest
			prepared    PreparedProtectedRequest
			err         error
		)
		lease, worker, preparedRPC, prepared, err = t.prepareProtectedRequest(attemptCtx, prompt, digest, page, proof, selection, rpc)
		if err != nil {
			return nil, err
		}
		headers := preparedRPC.Header
		if prepared.Proof != "" {
			browserState, err := worker.BrowserStorageState(ctx)
			if err != nil {
				return nil, fmt.Errorf("读取浏览器 Cookie: %w", err)
			}
			authorization, err := t.transport.signer.Authorization(browserState)
			if err != nil {
				return nil, err
			}
			headers = preparedRPC.Header.Clone()
			headers.Set("Authorization", authorization)
		}
		if lease.CoolingDown(selectionAccessScope(selection)) {
			return nil, ErrAccountCoolingDown
		}
		if prepared.Proof != "" {
			reportRequestPhase(ctx, RequestPhaseSendingUpstream)
		}
		var (
			callMu   sync.Mutex
			settle   func(string, bool)
			sendDone bool
		)
		counted := countedUpstreamMethod(rpc.Method) && selection.Method != "countTokens"
		markSent := func() {
			if !counted {
				return
			}
			callMu.Lock()
			if sendDone || settle != nil {
				callMu.Unlock()
				return
			}
			callModel := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
			if chosen := lease.ModelID(); chosen != "" {
				callModel = chosen
			}
			settle = beginUpstreamCall(ctx, lease, callModel)
			callMu.Unlock()
		}
		if counted {
			attemptCtx = camoufoxnative.WithProtectedSent(attemptCtx, markSent)
			attemptCtx = httptrace.WithClientTrace(attemptCtx, &httptrace.ClientTrace{WroteHeaders: markSent})
		}
		response, err = worker.SendProtected(attemptCtx, ProtectedRequest{
			URL: preparedRPC.URL, Headers: headers, Body: preparedRPC.Body, BodyParts: preparedRPC.BodyParts, ProofAt: preparedRPC.ProofAt, ProofPart: preparedRPC.ProofPart, Prompt: prompt, Digest: digest, PagePrompt: prepared.PagePrompt, Proof: prepared.Proof, Meta: preparedRPC.Meta,
		})
		if err != nil && !retried && prepared.Proof == "" && errors.Is(err, camoufoxnative.ErrFunctionTabUnavailable) {
			callMu.Lock()
			sendDone = true
			callMu.Unlock()
			continue
		}
		callMu.Lock()
		if err == nil && counted && settle == nil {
			callModel := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
			if chosen := lease.ModelID(); chosen != "" {
				callModel = chosen
			}
			settle = beginUpstreamCall(ctx, lease, callModel)
		}
		sendDone = true
		callSettle := settle
		callMu.Unlock()
		if err != nil {
			settleUpstreamCall(callSettle, err)
			return nil, err
		}
		if response.StatusCode != http.StatusOK && callSettle != nil {
			callSettle("failed", response.StatusCode == http.StatusTooManyRequests)
		} else if callSettle != nil {
			var finishOnce sync.Once
			response.finishCall = func(callErr error) {
				finishOnce.Do(func() { settleUpstreamCall(callSettle, callErr) })
			}
		}
		break
	}
	if response.StatusCode != http.StatusUnauthorized {
		saveCtx := context.WithoutCancel(ctx)
		lease.SaveCookies(func() (StorageState, error) { return worker.BrowserStorageState(saveCtx) })
	}
	if response.finishCall != nil {
		response.Body = &settlingBody{ReadCloser: response.Body, ctx: ctx, finish: response.finishCall}
	}
	reportRequestPhase(ctx, RequestPhaseStreaming)
	return response, nil
}

// settlingBody 是关闭时结算上游调用终态的上游正文
type settlingBody struct {
	io.ReadCloser
	ctx    context.Context
	finish func(error)
}

// Close 关闭上游正文，请求已取消时以取消原因结算
func (body *settlingBody) Close() error {
	err := body.ReadCloser.Close()
	body.finish(cmp.Or(body.ctx.Err(), err))
	return err
}

func (t *WorkerProtectedTransport) prepareProtectedRequest(
	ctx context.Context,
	prompt string,
	digest string,
	page string,
	proof string,
	selection AccountSelection,
	rpc RPCRequest,
) (*AccountLease, ProtectedPreparer, RPCRequest, PreparedProtectedRequest, error) {
	lease, ok := AccountLeaseFromContext(ctx)
	if !ok {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("受保护请求缺少账户租约")
	}
	if err := validateLeaseSelection(lease, selection); err != nil {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, err
	}
	worker, err := t.workers.Worker(ctx, lease.Account().ID, selection.ModelID)
	if err != nil {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("获取账户 WAA preparer: %w", err)
	}
	reportRequestPhase(ctx, RequestPhasePreparingWAA)
	prepared, err := worker.Prepare(ctx, ProtectedRequest{
		URL: rpc.URL, Headers: rpc.Header.Clone(), Body: rpc.Body, BodyParts: rpc.BodyParts, ProofAt: rpc.ProofAt, ProofPart: rpc.ProofPart,
		Prompt: prompt, Digest: digest, PagePrompt: page, Proof: proof, Meta: rpc.Meta,
	})
	if err != nil {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("准备 fresh WAA proof: %w", err)
	}
	if prepared.Headers == nil || (len(prepared.Body) == 0 && len(prepared.BodyParts) == 0) {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("WAA preparer 返回空请求")
	}
	requestHeaders := rpc.Header
	rpc.AccountID = lease.Account().ID
	rpc.Header = prepared.Headers.Clone()
	for name, values := range requestHeaders {
		rpc.Header.Del(name)
		for _, value := range values {
			rpc.Header.Add(name, value)
		}
	}
	rpc.Header.Set("Content-Type", JSONProtobufContentType)
	return lease, worker, rpc, prepared, nil
}

// DoProtectedTerms 写入 AcceptTerms fresh proof 后经 Worker 页面发送请求，binding 为条款同意原文，页面输入框为空
func (t *WorkerProtectedTransport) DoProtectedTerms(ctx context.Context, binding string, rpc RPCRequest) (*RPCResponse, error) {
	return t.doPrepared(ctx, binding, "", "", AccountSelection{AccountID: rpc.AccountID}, rpc)
}

// DoProtectedTitle 写入 GenerateTitle fresh proof 后经 Worker 页面发送请求，binding 为提示词与回答以空格连接，页面输入框为空
func (t *WorkerProtectedTransport) DoProtectedTitle(ctx context.Context, request TitleRequest, rpc RPCRequest) (*RPCResponse, error) {
	return t.doPrepared(ctx, request.Prompt+" "+request.Answer, "", "", AccountSelection{ModelID: request.Model}, rpc)
}

// contentsText 返回各 Part 的文本以空格连接，作为写入页面输入框的提示词
func contentsText(contents []Content) string {
	values := make([]string, 0)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.Text != "" {
				values = append(values, part.Text)
			}
		}
	}
	return strings.Join(values, " ")
}

// RequestContext 返回账户时区
func (p *PoolRequestContextProvider) RequestContext(_ context.Context, accountID string) (RequestContext, error) {
	p.pool.mu.Lock()
	defer p.pool.mu.Unlock()
	account := p.pool.byID[accountID]
	if account == nil {
		return RequestContext{}, fmt.Errorf("账户不存在: %s", accountID)
	}
	return RequestContext{Timezone: account.Config.Timezone}, nil
}

// Models 刷新可用账户并返回实时模型并集
