package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// preparedMember 保存单个模型（或模型组成员）按直接调用同样规则适配与校验后的请求与调度属性
type preparedMember struct {
	request            aistudio.GenerateRequest
	modelID            string
	googleSearch       bool
	continuationRounds int
	assistant          bool
	keepImages         bool
	buildOnly          bool
	hedgeable          bool
}

func (service *trackedService) prepareMember(ctx context.Context, base aistudio.GenerateRequest, rawTarget string, isGroup bool) (preparedMember, error) {
	model, config, suffixErr := aistudio.ApplyModelSuffix(rawTarget, base.Config)
	if suffixErr != nil {
		return preparedMember{}, suffixErr
	}
	req := base
	req.Model, req.Config = model, config
	if isGroup {
		req.Model = service.pool.CanonicalModelID(req.Model)
	} else {
		req.Model = service.catalogModelID(ctx, req.Model)
	}
	if err := service.modelUnavailable(req.Model); err != nil {
		return preparedMember{}, err
	}
	buildOnly := aistudio.RequestBuildOnly(req)
	if buildOnly && !service.pool.BuildEnabled() {
		return preparedMember{}, fmt.Errorf("%w: File Search 只能经 Build 通道发送，UPSTREAM_CHANNELS 没有启用 build", aistudio.ErrInvalidArgument)
	}
	if validator, ok := service.service.(interface {
		ValidateGenerateRequest(aistudio.GenerateRequest) error
	}); ok {
		if err := validator.ValidateGenerateRequest(req); err != nil {
			return preparedMember{}, err
		}
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
	assistant := service.pool.AssistantModel(modelID)
	return preparedMember{
		request:            req,
		modelID:            modelID,
		googleSearch:       requestUsesGoogleSearch(req),
		continuationRounds: service.pool.OutputContinuationRounds(modelID, req.Config.MaxOutputTokens, service.continuationStep.Load()),
		assistant:          assistant,
		keepImages:         service.pool.InteractionModel(modelID),
		buildOnly:          buildOnly,
		hedgeable:          service.canHedge(req, assistant, modelID),
	}, nil
}

// findMember 返回租约模型对应的成员与下标
// 约束：生成租约的模型取自 members 构造的账户选择，必定在 members 中
func findMember(members []preparedMember, modelID string) (preparedMember, int) {
	index := slices.IndexFunc(members, func(member preparedMember) bool { return member.modelID == modelID })
	return members[index], index
}

// Generate 获取唯一账户并转发规范事件流
func (service *trackedService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	generationStartedAt := time.Now()
	groupName, groupModels, groupSuffix, isGroup := service.modelGroupModels(request.Model)
	request.Contents = aistudio.DropUnsupportedAssistantMedia(request.Contents)
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	var members []preparedMember
	if err == nil {
		if isGroup {
			api.SetAccessLogModelGroup(ctx, groupName)
			var firstErr error
			for _, raw := range groupModels {
				member, prepErr := service.prepareMember(ctx, request, raw+groupSuffix, true)
				if prepErr != nil {
					if firstErr == nil {
						firstErr = prepErr
					}
					continue
				}
				members = append(members, member)
			}
			if len(members) == 0 {
				if firstErr == nil {
					firstErr = fmt.Errorf("%w: %s", aistudio.ErrModelNotFound, groupName)
				}
				err = firstErr
				cancel()
			}
		} else {
			member, prepErr := service.prepareMember(ctx, request, service.mappedModel(request.Model), false)
			if prepErr != nil {
				err = prepErr
				cancel()
			} else {
				members = []preparedMember{member}
			}
		}
	}
	logReq := request
	if len(members) > 0 {
		logReq = members[0].request
	}
	api.SetAccessLogTarget(ctx, logReq.Model, "")
	api.SetAccessLogGenerationConfig(ctx, logReq.Config)
	api.SetAccessLogGenerationInput(ctx, logReq)
	api.StartAccessLog(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		service.requests.start(logReq, func() {})
		service.requests.finish(logReq.ID, "failed")
		return nil, err
	}
	service.requests.start(logReq, cancel)
	resourceID, err := service.pool.ResourceIDForContents(requestCtx, logReq.Contents)
	if err != nil {
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(requestCtx, err)
		cancel()
		service.requests.finish(logReq.ID, finalRequestState(err))
		return nil, err
	}
	events := make(chan aistudio.Event, 8)
	go service.generatePrepared(ctx, requestCtx, cancel, generationStartedAt, members, isGroup, resourceID, events)
	return events, nil
}

// generateAttempt 是一次上游尝试的账户租约、准备与发送、等待首事件的结果，done 关闭后结果字段可读
type generateAttempt struct {
	lease            *aistudio.AccountLease
	selection        aistudio.AccountSelection
	hedge            bool
	unbound          bool
	accountLabel     string
	proxy            string
	workerGeneration uint64
	startedAt        time.Time
	copies           *aistudio.TemporaryFileCopies
	activity         *upstreamActivity
	source           <-chan aistudio.Event
	first            aistudio.Event
	firstAt          time.Time
	speed            *streamSpeedTracker
	err              error
	cancel           context.CancelFunc
	stopFirstEvent   func()
	done             chan struct{}
	// serving 是正在生成回答的账户租约，续写轮换账户后为新账户的租约
	serving atomic.Pointer[aistudio.AccountLease]
	// failures 是请求已用掉的非额度换号次数，续写轮换号在此基础上计数
	failures int
	// quotaFailures 是请求已用掉的额度失败换号次数，续写轮换号在此基础上计数
	quotaFailures int
	// highDemandFailures 是请求已用掉的上游 503 单独计数换号次数，续写轮换号在此基础上计数
	highDemandFailures int
	// interaction 是租约账户与通道对该模型的 Interaction 选路
	interaction aistudio.InteractionRouting
	// replyTool 表示本次尝试在租约账户与通道上实际是否启用回复工具
	replyTool bool
	// headerWait 是请求开始联网后等待上游响应头的时长
	headerWait time.Duration
	// media 是请求发往上游时引用的 Drive 文件，没有引用时为空
	media atomic.Pointer[attemptMedia]
	// quota 是续写轮额度失败时本次请求撞限的账户中最早恢复的一个，由生成的 goroutine 写入，收到其额度错误事件后才读取
	quota *quotaCooldownError
}

// generateRetry 是生成请求跨尝试的换号与恢复状态
type generateRetry struct {
	maxAttempts       int
	attempted         map[string]struct{}
	recoveredWorker   map[string]struct{}
	recoveryAccountID string
	// sameAccountID 固定模型组在当前账户遇到模型级额度 429 后继续尝试该账户其余成员（不跳过 MODEL_ACCOUNTS 限制）
	sameAccountID       string
	sameAccountQuotaErr error
	buildRejection      *rejectedBuildAttempt
	// buildOnly 表示请求只能经 Build 通道发送，Build 拒绝参数时不改用 Playground
	buildOnly bool
	// continuesInteraction 表示请求续接上游 interaction，上游 404 指 interaction 不存在而非模型下架
	continuesInteraction bool
	// attemptFailure 是最近一次既非额度冷却也非 Build 参数拒绝的尝试错误
	attemptFailure error
	// missingInlineMedia 表示已因复用的内联附件文件不存在而在同一账户重试过
	missingInlineMedia bool
	// cooled 是本次请求排队等冷却恢复累计的时长
	cooled time.Duration
	// rejectionUntil 是本次请求中因上游 403、协议错误码 7 而冷却的账户最早的恢复时刻
	rejectionUntil time.Time
	// fallbackAccountID 是本次请求中第一个被上游 403、协议错误码 7 拒绝且没有冷却，或等待响应头满 protectedReplayLimit 后断开的账户，没有其他账户可换时在它上面重试一次
	fallbackAccountID string
	// fallbackAccountLabel 是 fallbackAccountID 的账户标签
	fallbackAccountLabel string
	// fallbackRetried 表示已在 fallbackAccountID 上重试过
	fallbackRetried bool
	// failures 是本次请求中换号重试的非额度失败次数
	failures int
	// quotaFailures 是本次请求中因额度用尽换号重试的次数
	quotaFailures int
	// highDemandFailures 是本次请求中上游返回 503 后单独计数的换号次数
	highDemandFailures int
	// lastSwitchFailureAt 是上次准备换号时的失败时刻，用于满足最短换号间隔
	lastSwitchFailureAt time.Time
	// mediaNote 是最近一次尝试没有收到响应头就超时、且引用了 Drive 文件时附在错误后的说明
	mediaNote string
}

// attemptOutcome 是失败尝试处理后的错误与换号决定
type attemptOutcome struct {
	err       error
	retryable bool
	// exhausted 表示错误可以换号重试而换号次数已用完
	exhausted     bool
	recoverWorker bool
	sameAccount   bool
	failedAt      time.Time
	accountID     string
	accountLabel  string
}

func (service *trackedService) buildMemberSelection(
	requestCtx context.Context,
	member preparedMember,
	resourceID string,
	selectionResourceID string,
	selectionAccountID string,
	allowedAccountIDs []string,
	buildRejected bool,
	buildNativeNonstream bool,
) (aistudio.AccountSelection, string, *aistudio.InlineMediaDriveRequiredError) {
	selection := aistudio.AccountSelection{
		ModelID: member.modelID, GoogleSearch: member.googleSearch, Method: "generateContent",
		AccountID: selectionAccountID, ResourceID: selectionResourceID,
		AllowedAccountIDs: allowedAccountIDs,
		RequestSize:       requestInputBytes(member.request),
	}
	if member.assistant {
		selection.PreferredAccountID = service.service.(aistudio.AssistantService).AssistantAccount(requestCtx, member.request)
	}
	if resourceID != "" || member.request.Config.SpeechConfig != nil && member.request.Config.SpeechConfig.Mode != "" {
		selection.PlaygroundOnly = true
	}
	if member.continuationRounds > 1 && (member.request.Config.MaxOutputTokens != nil || !aistudio.RequestNeedsBuild(member.request)) {
		selection.PlaygroundOnly = true
	}
	if !member.assistant && !selection.PlaygroundOnly && service.pool.BuildEnabled() && aistudio.RequestNeedsBuild(member.request) {
		selection.Channel = aistudio.ChannelBuild
	}
	fallbackReason := ""
	if member.request.Unary {
		switch {
		case member.assistant:
		case selection.PlaygroundOnly:
			fallbackReason = "请求包含 Playground 专用能力或文件引用"
		case selection.Channel != "":
		case !service.pool.BuildEnabled():
		case !buildNativeNonstream:
			fallbackReason = "Build 非流式优先选项已关闭"
		default:
			selection.PreferredChannel = aistudio.ChannelBuild
		}
	}
	if buildRejected {
		selection.PlaygroundOnly = true
		selection.PreferredChannel = ""
		fallbackReason = "Build 拒绝请求参数"
	}
	if !member.assistant && selection.Channel != aistudio.ChannelBuild &&
		service.pool.RoutingStrategy() != "round-robin" &&
		aistudio.RequestNeedsSyncDriveUpload(member.request.Contents, member.keepImages) {
		if preferred := service.pool.InlineMediaAccounts(member.request.Contents, selection.AllowedAccountIDs); len(preferred) > 0 {
			selection.PreferredAccountIDs = preferred
			selection.PreferIdlePage = true
		}
	}
	var driveRequired *aistudio.InlineMediaDriveRequiredError
	if !member.assistant && selection.Channel != aistudio.ChannelBuild && selectionAccountID == "" && resourceID == "" {
		selection.PreferDrive = aistudio.RequestPrefersDrive(member.request.Contents, member.keepImages)
		driveRequired = aistudio.RequestDriveRequirement(member.request.Contents, false)
		selection.RequireDrive = driveRequired != nil
		if member.keepImages && driveRequired == nil {
			driveRequired = aistudio.RequestDriveRequirement(member.request.Contents, true)
			selection.RequireInteractionDrive = driveRequired != nil
		}
	}
	if selectionResourceID == "" {
		selection.CopyResourceID = resourceID
	}
	return selection, fallbackReason, driveRequired
}

func (service *trackedService) generatePrepared(
	clientCtx context.Context,
	requestCtx context.Context,
	cancel context.CancelFunc,
	generationStartedAt time.Time,
	members []preparedMember,
	isGroup bool,
	resourceID string,
	destination chan<- aistudio.Event,
) {
	base := members[0]
	request := base.request
	requestedAccountID := strings.TrimSpace(request.AccountID)
	modelID := base.modelID
	unbound := requestedAccountID == "" && resourceID == ""
	fileBound := requestedAccountID == "" && resourceID != ""
	retry := &generateRetry{maxAttempts: 1, recoveredWorker: make(map[string]struct{}), buildOnly: base.buildOnly, continuesInteraction: request.PreviousInteractionID != ""}
	if unbound || fileBound {
		retry.maxAttempts = max(len(service.pool.EnabledAccounts()), 1)
	}
	retry.attempted = make(map[string]struct{}, retry.maxAttempts)
	quotaHits := cmp.Or(request.QuotaHits, new(sync.Map))
	requestSize := requestInputBytes(request)
	fePolicy := service.currentFirstEventPolicy()
	buildNativeNonstream := service.buildNativeNonstream.Load()
	hedged := false
	var winner *generateAttempt
	var activity *upstreamActivity
	var err error
	copyFiles := false
	// bursting 是请求开始时成片断连的通道，settled 是请求非备用尝试用过的账户，broken 是其中前两个账户里首次尝试在这些通道上以连接断开失败的账户
	bursting := service.disconnects.bursting(modelID, generationStartedAt)
	var lastChannel aistudio.Channel
	settled, broken := make(map[string]struct{}), make(map[string]struct{})
	for attempt := 0; attempt < retry.maxAttempts; attempt++ {
		selectionAccountID := requestedAccountID
		recoveryID := retry.recoveryAccountID
		recoveringAccount := recoveryID != ""
		retry.recoveryAccountID = ""
		sameAccountID := retry.sameAccountID
		sameAccountQuotaErr := retry.sameAccountQuotaErr
		retry.sameAccountID = ""
		retry.sameAccountQuotaErr = nil
		selectionResourceID, copyResourceID := resourceID, ""
		if copyFiles {
			selectionResourceID, copyResourceID = "", resourceID
		}
		var allowedAccountIDs []string
		if sameAccountID != "" {
			allowedAccountIDs = []string{sameAccountID}
		} else if recoveringAccount && requestedAccountID == "" {
			// 内部 Worker 恢复用 AllowedAccountIDs 固定账户，避免写入 AccountID 跳过 MODEL_ACCOUNTS 限定
			allowedAccountIDs = []string{recoveryID}
		} else if (unbound || fileBound) && len(retry.attempted) > 0 {
			allowedAccountIDs = []string{}
			for _, accountID := range service.pool.EnabledAccounts() {
				if _, exists := retry.attempted[accountID]; !exists {
					allowedAccountIDs = append(allowedAccountIDs, accountID)
				}
			}
		}
		var selection aistudio.AccountSelection
		fallbackReason := ""
		var driveRequired *aistudio.InlineMediaDriveRequiredError
		var memberFallbacks []string
		if isGroup {
			memberOpts := make([]aistudio.AccountSelection, len(members))
			memberFallbacks = make([]string, len(members))
			for i, member := range members {
				opt, fb, dr := service.buildMemberSelection(requestCtx, member, resourceID, selectionResourceID, selectionAccountID, allowedAccountIDs, retry.buildRejection != nil, buildNativeNonstream)
				memberOpts[i] = opt
				memberFallbacks[i] = fb
				if driveRequired == nil && dr != nil {
					driveRequired = dr
				}
			}
			selection = aistudio.AccountSelection{
				Models:            memberOpts,
				Method:            "generateContent",
				AccountID:         selectionAccountID,
				ResourceID:        selectionResourceID,
				AllowedAccountIDs: allowedAccountIDs,
				RequestSize:       requestSize,
				CopyResourceID:    copyResourceID,
				PlaygroundOnly:    retry.buildRejection != nil,
			}
		} else {
			selection, fallbackReason, driveRequired = service.buildMemberSelection(requestCtx, base, resourceID, selectionResourceID, selectionAccountID, allowedAccountIDs, retry.buildRejection != nil, buildNativeNonstream)
		}
		selection.QuotaHits = quotaHits
		if len(retry.attempted) > 0 {
			service.requests.markQueued(request.ID, request.AccountID)
		}
		if !retry.lastSwitchFailureAt.IsZero() {
			hasCandidate := (!unbound && !fileBound) || len(selection.AllowedAccountIDs) > 0
			if hasCandidate {
				if _, checkErr := service.pool.ClassifyCandidates(requestCtx, selection, nil); checkErr != nil {
					hasCandidate = false
				}
			}
			if hasCandidate {
				waitErr := service.waitSwitchInterval(requestCtx, request.ID, retry.lastSwitchFailureAt)
				retry.lastSwitchFailureAt = time.Time{}
				if waitErr != nil {
					err = waitErr
					break
				}
			} else {
				retry.lastSwitchFailureAt = time.Time{}
			}
		}
		queueStartedAt := time.Now()
		queueWait := startWaitReporter(func(waited time.Duration) {
			service.requests.logRequestProgress(request.ID, "request", "WARN", "排队等待", "waited", waited, "model", modelID)
		})
		quotaFallback := selection.ResourceID == ""
		leaseCtx := requestCtx
		if mediaCount, _ := inlineMediaInput(request.Contents); resourceID != "" || mediaCount > 0 {
			leaseCtx = context.WithValue(requestCtx, pageReadyLeaseKey{}, true)
		}
		cooled := &retry.cooled
		if fileBound && !copyFiles {
			// 文件所属账户冷却时不等它恢复，改在包括它在内的全部账户中选择
			limit := cooldownQueueLimit
			cooled = &limit
		}
		lease, acquireErr := service.acquireWarmLease(leaseCtx, selection, quotaFallback, &retry.failures, cooled)
		var buildCooling *aistudio.AllCoolingError
		if acquireErr != nil && selection.Channel == aistudio.ChannelBuild && requestCtx.Err() == nil && !base.buildOnly &&
			(errors.Is(acquireErr, aistudio.ErrNoEligibleAccount) || errors.As(acquireErr, &buildCooling)) {
			// 没有账户能经 Build 服务时改用 Playground，Playground 无法表达的设置按其最接近的形式发送
			selection.Channel = ""
			fallbackReason = "Build 通道没有可用账户"
			lease, acquireErr = service.acquireWarmLease(leaseCtx, selection, quotaFallback, &retry.failures, &retry.cooled)
		}
		queueDelayed := queueWait.finish()
		if acquireErr == nil && selection.PreferredChannel == aistudio.ChannelBuild && lease.Channel() != aistudio.ChannelBuild {
			fallbackReason = "账户 Build 通道冷却或不支持此模型"
		}
		if acquireErr != nil {
			if sameAccountID != "" && unbound && requestCtx.Err() == nil {
				retry.attempted[sameAccountID] = struct{}{}
				if !service.countSwitchFailure(&retry.failures, &retry.quotaFailures, &retry.highDemandFailures, sameAccountQuotaErr) {
					err = sameAccountQuotaErr
					break
				}
				continue
			}
			if errors.Is(acquireErr, aistudio.ErrNoEligibleAccount) && service.awaitCatalogSync(requestCtx) {
				retry.maxAttempts++
				continue
			}
			var ownerCooling *aistudio.AllCoolingError
			if fileBound && !copyFiles && (errors.Is(acquireErr, aistudio.ErrNoEligibleAccount) || errors.As(acquireErr, &ownerCooling)) && requestCtx.Err() == nil {
				copyFiles = true
				retry.maxAttempts++
				continue
			}
			var cooling *aistudio.AllCoolingError
			limited := earliestQuotaHit(quotaHits)
			switch {
			case err != nil && !errors.Is(err, aistudio.ErrAccountCoolingDown) && aistudio.NoMoreEligibleAccounts(acquireErr):
			case driveRequired != nil && errors.Is(acquireErr, aistudio.ErrNoDriveAccount):
				driveRequired.QuotaExceeded = service.pool.DriveFull()
				err = driveRequired
			case retry.attemptFailure != nil && errors.As(acquireErr, &cooling):
				err = retry.attemptFailure
			case limited != nil && errors.As(acquireErr, &cooling):
				err = limited.allCooling(cooling)
			case limited != nil && aistudio.NoMoreEligibleAccounts(acquireErr):
				err = limited
			default:
				err = acquireErr
			}
			if recoveringAccount && unbound && requestCtx.Err() == nil {
				retry.attempted[recoveryID] = struct{}{}
				continue
			}
			if requestCtx.Err() == nil && service.retryFallbackAccount(request.ID, modelID, retry, err) {
				continue
			}
			break
		}
		err = nil
		pm, pmIndex := findMember(members, lease.ModelID())
		if isGroup {
			fallbackReason = memberFallbacks[pmIndex]
		}
		attemptModel := pm.modelID
		attemptRequest := pm.request
		attemptSelection := selection
		attemptSelection.GoogleSearch = pm.googleSearch
		accountLabel := lease.Account().Config.Label
		retry.attempted[lease.Account().ID] = struct{}{}
		service.markAttemptAccount(requestCtx, request.ID, attemptModel, lease)
		api.MarkAccessLogScheduled(requestCtx)
		if queueDelayed {
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "排队结束", "waited", time.Since(queueStartedAt))
		}
		service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "等待上游响应")
		primary := service.startAttempt(requestCtx, attemptRequest, resourceID, attemptModel, fallbackReason, lease, attemptSelection, false, retry.failures, retry.quotaFailures, retry.highDemandFailures, fePolicy.firstEventTimeout)
		var plan *hedgePlan
		if pm.hedgeable && !primary.interaction.IsAgent() && !primary.replyTool && !hedged {
			if delay, ok := service.hedgeDelay(attemptModel, string(lease.Channel())); ok {
				fixed := resourceID != "" || requestedAccountID != ""
				plan = &hedgePlan{delay: delay, selections: service.hedgeSelections(selection, lease.Account().ID, fixed, retry.attempted)}
				plan.start = func(hedgeLease *aistudio.AccountLease, hedgeSelection aistudio.AccountSelection) *generateAttempt {
					hedged = true
					retry.attempted[hedgeLease.Account().ID] = struct{}{}
					hm, hmIdx := findMember(members, hedgeLease.ModelID())
					if isGroup {
						fallbackReason = memberFallbacks[hmIdx]
					}
					hedgeSelection.GoogleSearch = hm.googleSearch
					hedgeCtx := requestCtx
					if media, _ := primary.unansweredMedia(time.Now()); media != nil && hedgeLease.Account().ID == primary.lease.Account().ID {
						hedgeCtx = aistudio.ContextWithoutInlineMedia(requestCtx, media.files)
					}
					return service.startAttempt(hedgeCtx, hm.request, resourceID, hm.modelID, fallbackReason, hedgeLease, hedgeSelection, true, retry.failures, retry.quotaFailures, retry.highDemandFailures, fePolicy.firstEventTimeout)
				}
			}
		}
		var last attemptOutcome
		winner = service.awaitFirstEvent(requestCtx, request, attemptModel, primary, plan, func(failed *generateAttempt, sameAccountPending bool) {
			activity = failed.activity
			failedModel := attemptModel
			if chosen := failed.serving.Load().ModelID(); chosen != "" {
				failedModel = chosen
			}
			outcome := service.settleAttempt(requestCtx, request.ID, failedModel, failed, retry, !sameAccountPending)
			// 原请求以可重试的错误失败后，备用请求被拒不结束整个请求，换号次数用完时照常结束
			if !failed.hedge || !last.retryable || outcome.retryable || outcome.exhausted {
				last = outcome
			}
			lastChannel = failed.serving.Load().Channel()
			if _, seen := settled[last.accountID]; !failed.hedge && !seen {
				settled[last.accountID] = struct{}{}
				if len(settled) <= 2 && bursting[lastChannel] && disconnected(last.err) {
					broken[last.accountID] = struct{}{}
				}
			}
		})
		var speed *streamSpeedTracker
		if winner != nil {
			winnerModel := attemptModel
			if chosen := winner.serving.Load().ModelID(); chosen != "" {
				winnerModel = chosen
			}
			activity = winner.activity
			if winner.hedge {
				service.markAttemptAccount(requestCtx, request.ID, winnerModel, winner.serving.Load())
			}
			var firstOutput int64
			if usage := winner.first.FrameUsage; usage != nil {
				firstOutput = usage.OutputTokens + usage.ReasoningTokens
			}
			api.SetAccessLogFirstEvent(requestCtx, winner.firstAt.Sub(generationStartedAt), firstOutput)
			speed = &streamSpeedTracker{startedAt: generationStartedAt}
			speed.observe(winner.first, winner.firstAt)
			api.SetAccessLogTarget(requestCtx, cmp.Or(winner.first.ProviderModel, winnerModel), winner.serving.Load().Account().Config.Label)
			if request.Unary {
				service.requests.markData(request.ID, winner.firstAt)
				collected, collectErr := collectGenerateEventsTracked(requestCtx, winner.source, speed, func(at time.Time) {
					service.requests.markData(request.ID, at)
				}, func(waited time.Duration, events []aistudio.Event) {
					reasoning, content := 0, 0
					for _, event := range events {
						switch event.Kind {
						case aistudio.EventReasoning:
							reasoning++
						case aistudio.EventText:
							content++
						}
					}
					service.requests.logRequestProgress(request.ID, winner.accountLabel, "INFO", "收集完整响应",
						append([]any{"waited", waited, "reasoning_events", reasoning, "text_events", content, "model", winnerModel}, winner.activity.logFields(time.Now())...)...)
				})
				if collectErr == nil {
					var checked <-chan aistudio.Event
					checked, collectErr = checkBufferedEmptyStream(winner.first, collected)
					if collectErr == nil {
						collected = checked
					}
				}
				if collectErr != nil {
					winner.cancel()
					winner.err = collectErr
					last = service.settleAttempt(requestCtx, request.ID, winnerModel, winner, retry, true)
					winner = nil
					speed = nil
				} else {
					speed.sealed = true
					winner.source = collected
				}
			} else {
				peeked, peekErr := peekStreamForContent(requestCtx, winner.first, winner.source, speed, emptyPeekDeadline)
				if peekErr != nil {
					winner.cancel()
					winner.err = peekErr
					last = service.settleAttempt(requestCtx, request.ID, winnerModel, winner, retry, true)
					winner = nil
					speed = nil
				} else {
					winner.source = peeked
				}
			}
		}
		if winner != nil {
			winner.speed = speed
			winnerModel := attemptModel
			if chosen := winner.serving.Load().ModelID(); chosen != "" {
				winnerModel = chosen
			}
			service.proxies.ReportSuccess(winner.proxy)
			service.disconnects.record(winnerModel, winner.serving.Load().Channel(), false, time.Now())
			if retry.buildRejection != nil {
				service.coolRejectedBuild(request.ID, retry.buildRejection, winnerModel, winner.accountLabel)
			}
			break
		}
		err = last.err
		if !last.retryable {
			break
		}
		if len(broken) == 2 {
			service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "同模型同通道最近两个请求都因连接断开失败，本请求也连续两次连接断开，停止重试", attemptFields(modelID, err)...)
			break
		}
		if last.recoverWorker {
			retry.recoveryAccountID = last.accountID
			delete(retry.attempted, last.accountID)
			retry.maxAttempts++
		}
		if attempt+1 == retry.maxAttempts {
			if service.retryFallbackAccount(request.ID, modelID, retry, err) {
				continue
			}
			break
		}
		if last.recoverWorker && errors.Is(err, aistudio.ErrProtectedTransport) {
			service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "受保护请求网络错误，同账户重放当前请求", attemptFields(modelID, err)...)
			continue
		}
		if last.recoverWorker {
			service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "WAA Worker 重建，重放当前请求", attemptFields(modelID, err)...)
			continue
		}
		if !last.sameAccount {
			retry.lastSwitchFailureAt = last.failedAt
		}
		service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "账号切换", attemptFields(modelID, err)...)
	}
	if winner == nil {
		if disconnected(err) {
			service.disconnects.record(modelID, lastChannel, true, time.Now())
		}
		if activity != nil {
			api.SetAccessLogUpstreamBytes(requestCtx, activity.bytes.Load())
		}
		var quota *quotaCooldownError
		if errors.As(err, &quota) {
			err = earliestQuotaHit(quotaHits)
		}
		err = accountsUnavailable(endedRequestError(requestCtx, err), retry.rejectionUntil)
		if retry.mediaNote != "" && errors.Is(err, context.DeadlineExceeded) {
			err = &unansweredMediaError{err: err, note: retry.mediaNote}
		}
		api.SetAccessLogError(requestCtx, err)
		service.requests.finish(request.ID, finalRequestState(err))
		select {
		case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
		case <-clientCtx.Done():
		}
		cancel()
		close(destination)
		return
	}
	winnerModel := modelID
	if chosen := winner.serving.Load().ModelID(); chosen != "" {
		winnerModel = chosen
	}
	if isGroup && winner.first.ProviderModel == "" {
		winner.first.ProviderModel = winnerModel
	}
	service.forwardEvents(
		clientCtx, requestCtx, func() { winner.cancel(); cancel() }, request.ID,
		winner, destination, winnerModel,
	)
}

// markAttemptAccount 把访问日志与活动请求的执行账户与通道记为该租约
func (service *trackedService) markAttemptAccount(requestCtx context.Context, requestID, modelID string, lease *aistudio.AccountLease) {
	label := lease.Account().Config.Label
	api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
	api.SetAccessLogTarget(requestCtx, modelID, label)
	service.requests.markRunning(requestID, lease.Account().ID, label)
	service.requests.markChannel(requestID, string(lease.Channel()))
}

// accountLabel 返回账户的显示标签，账户已不在账户池时返回账户 ID
func (service *trackedService) accountLabel(accountID string) string {
	for _, status := range service.pool.Status() {
		if status.ID == accountID {
			return status.Label
		}
	}
	return accountID
}

// startAttempt 在租约账户上准备并发送请求，后台等待首事件，结束时关闭 done；failures、quotaFailures 与 highDemandFailures 是发起这次尝试前请求已用掉的换号次数
func (service *trackedService) startAttempt(
	requestCtx context.Context,
	request aistudio.GenerateRequest,
	resourceID string,
	modelID string,
	fallbackReason string,
	lease *aistudio.AccountLease,
	selection aistudio.AccountSelection,
	hedge bool,
	failures int,
	quotaFailures int,
	highDemandFailures int,
	firstEventTimeout time.Duration,
) *generateAttempt {
	unbound := strings.TrimSpace(request.AccountID) == "" && resourceID == ""
	request.AccountID = lease.Account().ID
	interaction := lease.InteractionRoute(modelID)
	replyTool := lease.ReplyToolActive(request, modelID)
	attempt := &generateAttempt{
		lease: lease, selection: selection, hedge: hedge, unbound: unbound, accountLabel: lease.Account().Config.Label,
		proxy: service.proxies.Binding(request.AccountID), workerGeneration: service.workers.WorkerGeneration(request.AccountID),
		startedAt: time.Now(), activity: &upstreamActivity{}, done: make(chan struct{}), failures: failures, quotaFailures: quotaFailures,
		highDemandFailures: highDemandFailures, interaction: interaction, replyTool: replyTool,
	}
	attempt.serving.Store(lease)
	attemptCtx, cancel := context.WithCancelCause(requestCtx)
	attempt.cancel = func() { cancel(context.Canceled) }
	if firstEventTimeout > 0 && !request.Background && !attempt.interaction.IsAgent() {
		timeout := firstEventTimeout
		var mu sync.Mutex
		stopped := false
		timer := time.AfterFunc(timeout, func() {
			mu.Lock()
			defer mu.Unlock()
			if !stopped {
				cancel(&firstEventTimeoutError{timeout: timeout})
			}
		})
		attempt.stopFirstEvent = func() {
			mu.Lock()
			stopped = true
			timer.Stop()
			mu.Unlock()
		}
	}
	go func() {
		defer close(attempt.done)
		service.runAttempt(attemptCtx, request, resourceID, modelID, fallbackReason, attempt)
	}()
	return attempt
}

// runAttempt 复制文件引用、上传内联附件、发送请求并等待首事件，结果写入 attempt
func (service *trackedService) runAttempt(
	ctx context.Context,
	request aistudio.GenerateRequest,
	resourceID string,
	modelID string,
	fallbackReason string,
	attempt *generateAttempt,
) {
	if attempt.stopFirstEvent != nil {
		defer attempt.stopFirstEvent()
	}
	lease, accountLabel := attempt.lease, attempt.accountLabel
	if attempt.interaction.IsAgent() {
		// agent 后台任务只发送 AgentInput 选出的内容，其余轮次的文件不复制、附件不上传
		request.Contents = aistudio.AgentInput(request.Contents, request.PreviousInteractionID != "")
	}
	originalContents := request.Contents
	ctx = aistudio.ContextWithAccountLease(ctx, lease)
	ctx = aistudio.ContextWithPageModel(ctx, modelID)
	ctx = aistudio.ContextWithUpstreamModeObserver(ctx, service.upstreamModeObserver(request.ID, lease, fallbackReason))
	var err error
	copiedFileCount := 0
	if resourceID != "" {
		request.Contents, attempt.copies, err = service.service.(interface {
			CopyFileReferencesToLease(context.Context, *aistudio.AccountLease, []aistudio.Content) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error)
		}).CopyFileReferencesToLease(ctx, lease, originalContents)
		if err == nil {
			copiedFileCount = attempt.copies.Count()
		}
	}
	mediaCount, mediaBytes := inlineMediaInput(request.Contents)
	if attempt.unbound && mediaCount == 0 {
		failed := make(map[string]struct{})
		ctx = aistudio.ContextWithContinuationAccounts(ctx, func(roundCtx context.Context, err error) (context.Context, error) {
			return service.continuationAccount(roundCtx, request.ID, modelID, attempt, failed, err)
		})
	}
	var asyncUploadGate *aistudio.AsyncUploadGate
	if err == nil && mediaCount > 0 {
		asyncUploadGate = aistudio.NewAsyncUploadGate()
		defer asyncUploadGate.Abort()
		ctx = aistudio.ContextWithAsyncUploadGate(ctx, asyncUploadGate)
		uploadStartedAt := time.Now()
		var mediaTiming aistudio.InlineMediaTiming
		uploadCtx := aistudio.ContextWithInlineMediaTiming(ctx, &mediaTiming)
		request.Contents, attempt.copies, err = service.service.(interface {
			UploadInlineMediaToLease(context.Context, *aistudio.AccountLease, []aistudio.Content, *aistudio.TemporaryFileCopies, bool) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error)
		}).UploadInlineMediaToLease(uploadCtx, lease, request.Contents, attempt.copies, attempt.interaction.IsInteraction())
		mediaFields := []any{
			"attachments", mediaCount,
			"bytes", fmt.Sprintf("%d B", mediaBytes),
			"duration", time.Since(uploadStartedAt),
			"token_folder", mediaTiming.TokenFolder,
			"media_upload", mediaTiming.Upload,
			"reused", mediaTiming.Reused,
			"uploaded", mediaTiming.Uploaded,
		}
		if err == nil {
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "内联附件处理完成", mediaFields...)
		} else {
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "内联附件处理失败", append(mediaFields, "error", err)...)
		}
	}
	if err == nil {
		err = service.workers.awaitStartup(ctx, lease)
	}
	prepareStartedAt := time.Now()
	prepareTiming := newRequestPreparationTiming(prepareStartedAt)
	prepareWait := startWaitReporter(func(waited time.Duration) {
		current, _, _ := prepareTiming.snapshot(time.Now())
		service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "请求准备等待", "waited", waited, "current_step", current, "model", modelID)
	})
	ctx = aistudio.ContextWithStreamActivityObserver(ctx, attempt.activity.observe)
	ctx = aistudio.ContextWithRegenerationObserver(ctx, func(regenerated int, reason string) {
		service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "重新生成", "attempt", regenerated, "model", modelID, "reason", reason)
	})
	ctx = aistudio.ContextWithReplyToolBypassObserver(ctx, func() {
		service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "模型没有使用回复工具", "model", modelID)
	})
	ctx = aistudio.ContextWithReplyToolObserver(ctx, aistudio.ReplyToolObserver{
		OnActive: func(enabled bool) {
			api.SetAccessLogReplyTool(ctx, enabled)
		},
		OnCall: func() {
			api.AddAccessLogReplyToolCall(ctx)
		},
		OnContinuation: func() {
			api.AddAccessLogReplyToolContinuation(ctx)
		},
	})
	ctx = aistudio.ContextWithRequestPhaseObserver(ctx, prepareTiming.observe)
	if files, userFiles := aistudio.InlineMediaFiles(request.Contents); len(files) > 0 || userFiles {
		attempt.media.Store(&attemptMedia{files: files, userFiles: userFiles, timing: prepareTiming})
	}
	if err == nil {
		attempt.source, err = service.service.Generate(ctx, request)
	}
	if err == nil && copiedFileCount > 0 {
		sourceLabels := make([]string, 0, len(attempt.copies.SourceAccountIDs()))
		for _, sourceID := range attempt.copies.SourceAccountIDs() {
			sourceLabels = append(sourceLabels, service.accountLabel(sourceID))
		}
		service.requests.log(accountLabel, "INFO", "文件引用复制", "from_accounts", strings.Join(sourceLabels, ","), "files", copiedFileCount)
	}
	prepareElapsed := time.Since(prepareStartedAt)
	if prepareWait.finish() {
		_, waa, responseHeader := prepareTiming.snapshot(time.Now())
		service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "请求准备结束",
			"waited", prepareElapsed, "waa", waa, "response_headers", responseHeader, "model", modelID)
	}
	if err == nil {
		upstreamStartedAt := time.Now()
		firstEventDelayed := false
		attempt.first, err = firstGenerateEvent(ctx, attempt.source, func(waited time.Duration) {
			firstEventDelayed = true
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "上游首事件等待",
				append([]any{"waited", waited, "model", modelID}, attempt.activity.logFields(time.Now())...)...)
		})
		attempt.firstAt = time.Now()
		if firstEventDelayed && err == nil {
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "上游首事件到达",
				"waited", time.Since(upstreamStartedAt), "first_event", attempt.first.Kind, "model", modelID)
		}
	}
	if attempt.stopFirstEvent != nil {
		attempt.stopFirstEvent()
	}
	var timedOut *firstEventTimeoutError
	if errors.As(context.Cause(ctx), &timedOut) {
		var rpcErr *aistudio.RPCError
		if err == nil || !errors.As(err, &rpcErr) {
			if err == nil && attempt.source != nil {
				for range attempt.source {
				}
				attempt.source = nil
			}
			err = timedOut
		}
	}
	if asyncUploadGate != nil && err == nil {
		asyncUploadGate.Release()
	}
	_, _, attempt.headerWait = prepareTiming.snapshot(time.Now())
	if media := attempt.media.Load(); err == nil && media != nil {
		service.mediaWaits.clear(media.files)
	}
	attempt.err = err
}

// upstreamModeObserver 返回把租约账户的上游调用方式记入请求日志的观察函数，回退流式时附上 fallbackReason
func (service *trackedService) upstreamModeObserver(requestID string, lease *aistudio.AccountLease, fallbackReason string) func(string, string, int, string) {
	accountLabel := lease.Account().Config.Label
	return func(method, mode string, round int, reason string) {
		level, message := "INFO", "上游调用"
		attrs := []any{"channel", lease.Channel(), "mode", mode, "rpc", method}
		if round > 0 {
			attrs = append(attrs, "continuation", round)
		}
		if reason != "" && service.pool.BuildEnabled() {
			level, message = "WARN", "上游调用回退流式"
			if fallbackReason != "" {
				reason = fallbackReason + "; " + reason
			}
			attrs = append(attrs, "reason", reason)
		}
		service.requests.logRequestProgress(requestID, accountLabel, level, message, attrs...)
	}
}
