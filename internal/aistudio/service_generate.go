package aistudio

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

func (s *PooledService) CountTokens(ctx context.Context, request TokenCountRequest) (TokenCount, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return TokenCount{}, fmt.Errorf("%w: CountTokens model 不能为空", ErrInvalidArgument)
	}
	opts := s.requestOptions()
	request.System = clientSystem(request.System)
	request.Contents = dropUserRejected(request.Contents)
	if opts.YouTubeLinks {
		request.Contents = attachYouTubeLinks(request.Contents, opts.YouTubeLinksAgentic)
	}
	if opts.StripThoughtSignatures {
		request.Contents = stripThoughtSignatures(request.Contents)
	}
	var droppedMedia *assistantMediaCountMap
	request.Contents, droppedMedia = dropUnsupportedAssistantMedia(request.Contents, true)
	if err := validateMediaParts(request.Contents); err != nil {
		return TokenCount{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	systemOnly := len(request.Contents) == 0
	if systemOnly {
		if strings.TrimSpace(SystemText(request.System)) == "" {
			return TokenCount{}, fmt.Errorf("%w: 请求没有系统提示或对话内容", ErrInvalidArgument)
		}
		request.System, request.Contents = nil, []Content{{Role: RoleUser, Parts: []Part{{Text: SystemText(request.System)}}}}
	}
	request.Contents = s.pool.withFileMIME(ctx, request.Contents)
	modelAccessScope := ModelAccessKey("count-tokens", modelID)
	selection := AccountSelection{ModelID: modelID, ModelAccessScope: modelAccessScope, Method: "countTokens"}
	count, err := withAccountAttempts(ctx, s, selection, modelAccessScope, func(ctx context.Context, accountID string) (TokenCount, error) {
		return s.client.CountTokensForAccount(ctx, accountID, request)
	})
	if systemOnly && len(count.Contents) == 1 {
		count = systemOnlyCount(count)
	}
	if err == nil && droppedMedia != nil {
		count.Contents = droppedMedia.restore(count.Contents, count.System != nil)
	}
	return count, err
}

// withAccountAttempts 按 selection 取得账户租约并调用 call，遇可换号失败时切换其他账户重试
// - 成功清除 scope 冷却；认证失败确认会话；账户拒绝标为受限；其余可换号失败写冷却后换号
// - 尝试上限为初始可调度账户数，指定账户或沿用上下文租约时仅试一次
// - 全部候选冷却且超出排队上限时返回 AllCoolingError
func withAccountAttempts[T any](ctx context.Context, s *PooledService, selection AccountSelection, scope string, call func(context.Context, string) (T, error)) (T, error) {
	_, leased := AccountLeaseFromContext(ctx)
	pinned := leased || selection.AccountID != ""
	limit := accountAttemptLimit(s.pool, pinned)
	maxAttempts := limit
	if !leased {
		if pinned {
			maxAttempts = max(limit, pinnedTransientOverloadAttempts)
		} else {
			maxAttempts = min(max(limit*2, 6), maxUnpinnedOverloadAttempts)
		}
	}
	startedAt := time.Now()
	overloadRetries := 0
	var result T
	var requestErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lease, owned, err := acquireQueuedLease(ctx, s.pool, selection)
		if err != nil {
			if requestErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return result, requestErr
			}
			return result, err
		}
		accountID := lease.Account().ID
		result, requestErr = call(ContextWithAccountLease(ctx, lease), accountID)
		cooldownScope := lease.CooldownScope(scope)
		retryable := retryableAccountError(requestErr)
		overload := isTransientOverloadError(requestErr)
		var stateErr error
		if requestErr == nil {
			stateErr = errors.Join(
				lease.MarkAuthenticationValid(),
				s.pool.ClearCooldownIfGeneration(accountID, cooldownScope, lease.ModelAccessGeneration(), lease.CheckedAt()),
			)
		} else if DefinitiveAuthenticationFailure(requestErr) {
			stateErr = lease.ConfirmAuthenticationFailure(ctx, requestErr)
		} else if denial := RestrictionDenial(requestErr); denial != nil {
			stateErr = s.pool.MarkRestricted(accountID, denial)
		} else if retryable && !(pinned && overload) {
			stateErr = s.markRetryableFailure(ctx, lease, cooldownScope, requestErr)
		}
		var releaseErr error
		if owned {
			releaseErr = lease.Release()
		}
		if requestErr == nil || !retryable || !owned {
			return result, errors.Join(requestErr, stateErr, releaseErr)
		}
		requestErr = errors.Join(requestErr, stateErr, releaseErr)
		if stateErr != nil || releaseErr != nil {
			return result, requestErr
		}
		if !overload {
			if attempt+1 >= limit {
				return result, requestErr
			}
			continue
		}
		if attempt+1 >= maxAttempts || (!pinned && time.Since(startedAt) >= maxUnpinnedOverloadBudget) {
			return result, requestErr
		}
		delay := transientOverloadBackoff(overloadRetries, requestErr)
		overloadRetries++
		if err := sleepWithContext(ctx, delay); err != nil {
			return result, requestErr
		}
	}
	return result, requestErr
}

// systemOnlyCount 把只有系统指令的请求以 user 轮计数的结果还原为系统指令明细，与系统指令一样不计角色 token
func systemOnlyCount(count TokenCount) TokenCount {
	role := count.Contents[0].RoleTokens
	count.InputTokens -= role
	count.PromptTokensDetails = subtractTextTokens(count.PromptTokensDetails, role)
	count.System, count.Contents = &ContentTokens{PartTokens: count.Contents[0].PartTokens}, nil
	return count
}

// ValidateGenerateRequest 在选择账户前校验与上游通道无关的生成参数
func (s *PooledService) ValidateGenerateRequest(request GenerateRequest) error {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return fmt.Errorf("%w: GenerateContent model 不能为空", ErrInvalidArgument)
	}
	opts := s.requestOptions()
	request.System, request.Contents = normalizeTurns(request.System, request.Contents, shouldRewriteAssistantTail(modelID, opts.ContinuationRewrite), opts.ContinuationPrompt)
	if len(request.Contents) == 0 {
		return fmt.Errorf("%w: 请求没有系统提示或对话内容", ErrInvalidArgument)
	}
	request, _, err := prepareToolRequest(request, false)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	return s.client.validateGenerateRequest(request)
}

// generateTurns 返回 Generate 发往上游前改写的系统指令与对话轮
func (s *PooledService) generateTurns(request GenerateRequest) ([]string, []Content) {
	return s.generateTurnsWith(request, s.requestOptions())
}

// generateTurnsWith 按指定选项快照改写系统指令与对话轮
func (s *PooledService) generateTurnsWith(request GenerateRequest, opts RequestOptions) ([]string, []Content) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	system, contents := normalizeTurns(request.System, request.Contents, shouldRewriteAssistantTail(modelID, opts.ContinuationRewrite), opts.ContinuationPrompt)
	if opts.YouTubeLinks {
		contents = attachYouTubeLinks(contents, opts.YouTubeLinksAgentic)
	}
	if opts.StripThoughtSignatures {
		contents = stripThoughtSignatures(contents)
	}
	return system, contents
}

// Generate 占用支持目标模型的账户并发槽位生成事件流，事件流结束或取消时释放租约
func (s *PooledService) Generate(ctx context.Context, request GenerateRequest) (<-chan Event, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return nil, fmt.Errorf("%w: GenerateContent model 不能为空", ErrInvalidArgument)
	}
	opts := s.requestOptions()
	request.System, request.Contents = s.generateTurnsWith(request, opts)
	if len(request.Contents) == 0 {
		return nil, fmt.Errorf("%w: 请求没有系统提示或对话内容", ErrInvalidArgument)
	}
	request.restoreModelTurns = !opts.StripThoughtSignatures
	request.continuationStep = opts.ContinuationStep
	resourceID, err := s.pool.ResourceIDForContents(ctx, request.Contents)
	if err != nil {
		return nil, err
	}
	request.Contents = s.pool.withFileMIME(ctx, request.Contents)
	selection := AccountSelection{
		ModelID:    modelID,
		Method:     "generateContent",
		AccountID:  strings.TrimSpace(request.AccountID),
		ResourceID: resourceID,
	}
	if RequestNeedsBuild(request) || request.Unary && opts.BuildNativeNonstream {
		selection.PreferredChannel = ChannelBuild
	}
	_, leased := AccountLeaseFromContext(ctx)
	pinned := leased || selection.AccountID != "" || selection.ResourceID != ""
	limit := accountAttemptLimit(s.pool, pinned)
	maxAttempts := limit
	if !leased {
		if pinned {
			maxAttempts = max(limit, pinnedTransientOverloadAttempts)
		} else {
			maxAttempts = min(max(limit*2, 6), maxUnpinnedOverloadAttempts)
		}
	}
	startedAt := time.Now()
	overloadRetries := 0
	var requestErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if requestErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return nil, requestErr
			}
			return nil, err
		}
		accountID := lease.Account().ID
		request.AccountID = accountID
		events, err := s.client.Generate(ContextWithAccountLease(ctx, lease), request)
		if err == nil {
			if !owned {
				return events, nil
			}
			forwarded := make(chan Event, 8)
			go forwardEventsWithLease(ctx, events, forwarded, lease, s.pool, modelID)
			return forwarded, nil
		}
		requestErr = err
		retryable := retryableAccountError(err)
		overload := isTransientOverloadError(err)
		var stateErr error
		if owned && retryable && !(pinned && overload) {
			stateErr = s.markRetryableFailure(ctx, lease, lease.CooldownScope(modelID), err)
		}
		if owned {
			requestErr = errors.Join(requestErr, stateErr, lease.Release())
		}
		if !retryable || !owned || stateErr != nil {
			return nil, requestErr
		}
		if !overload {
			if attempt+1 >= limit {
				return nil, requestErr
			}
			continue
		}
		if attempt+1 >= maxAttempts || (!pinned && time.Since(startedAt) >= maxUnpinnedOverloadBudget) {
			return nil, requestErr
		}
		delay := transientOverloadBackoff(overloadRetries, requestErr)
		overloadRetries++
		if err := sleepWithContext(ctx, delay); err != nil {
			return nil, requestErr
		}
	}
	return nil, requestErr
}

func accountAttemptLimit(pool *AccountPool, pinned bool) int {
	if pinned {
		return 1
	}
	eligible := 0
	for _, status := range pool.Status() {
		if status.Enabled && (status.State == AccountReady || status.State == AccountBusy) {
			eligible++
		}
	}
	return max(eligible, 1)
}

func retryableAccountError(err error) bool {
	if driveAuthorizationMissing(err) {
		return false
	}
	if errors.Is(err, ErrAccountCoolingDown) || errors.Is(err, ErrRenewalUnfinished) {
		return true
	}
	var readError *ResponseReadError
	if errors.As(err, &readError) {
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}
	var rpcError *RPCError
	if !errors.As(err, &rpcError) {
		return false
	}
	return rpcError.StatusCode == http.StatusUnauthorized || rpcError.StatusCode == http.StatusForbidden ||
		rpcError.StatusCode == http.StatusTooManyRequests || rpcError.StatusCode >= http.StatusInternalServerError
}

// forwardEventsWithLease 转发事件并在结束或取消时释放账户租约
func forwardEventsWithLease(
	ctx context.Context,
	source <-chan Event,
	destination chan<- Event,
	lease *AccountLease,
	pool *AccountPool,
	modelID string,
) {
	defer close(destination)
	defer func() {
		if err := lease.Release(); err != nil {
			select {
			case destination <- Event{Kind: EventError, Err: err}:
			case <-ctx.Done():
			}
		}
	}()
	terminal := false
	accountID := lease.Account().ID
	accessGeneration := lease.ModelAccessGeneration()
	checkedAt := lease.CheckedAt()
	for {
		var event Event
		select {
		case next, ok := <-source:
			if !ok {
				return
			}
			event = next
		case <-ctx.Done():
			return
		}
		if terminal {
			continue
		}
		if event.Kind == EventError {
			terminal = true
			if DefinitiveAuthenticationFailure(event.Err) {
				if err := lease.ConfirmAuthenticationFailure(ctx, event.Err); err != nil {
					event.Err = errors.Join(event.Err, err)
				}
			} else if cooldown, ok := QuotaCooldownForError(event.Err, time.Now()); ok {
				scope := lease.CooldownScope(modelID)
				if cooldown.SearchOnly {
					scope = SearchCooldownScope
				} else if cooldown.Global {
					scope = ""
				}
				if _, _, err := pool.MarkQuotaCooldownIfGeneration(accountID, scope, accessGeneration, time.Now(), cooldown); err != nil {
					event.Err = errors.Join(event.Err, err)
				}
			}
		}
		select {
		case destination <- event:
		case <-ctx.Done():
			return
		}
		if event.Kind == EventFinish {
			terminal = true
			if err := lease.MarkAuthenticationValid(); err != nil {
				slog.Error("账户认证状态保存失败", "account", accountID, "error", err)
			}
			go func() {
				if _, err := pool.MarkModelAccessVerifiedIfGeneration(
					accountID, lease.CooldownScope(modelID), accessGeneration, checkedAt,
				); err != nil {
					slog.Error("账户模型资格保存失败", "account", accountID, "model", modelID, "error", err)
				}
			}()
		}
	}
}

// mergeModels 依次合并多个目录，同一 ID 的模型合并方法、能力与选项，顺序按各目录的上游顺序，每个模型只复制一次
func mergeModels(lists ...[]Model) []Model {
	merged := make(map[string]Model)
	for _, models := range lists {
		for _, model := range models {
			current, exists := merged[model.ID]
			if !exists {
				merged[model.ID] = cloneModel(model)
				continue
			}
			current.Methods = unionOrdered(current.Methods, model.Methods)
			if current.Name == "" {
				current.Name = model.Name
			}
			if current.Description == "" {
				current.Description = model.Description
			}
			current.InputTokenLimit = minimumPositive(current.InputTokenLimit, model.InputTokenLimit)
			current.OutputTokenLimit = minimumPositive(current.OutputTokenLimit, model.OutputTokenLimit)
			if current.Capabilities == nil && len(model.Capabilities) > 0 {
				current.Capabilities = make(map[string]bool, len(model.Capabilities))
			}
			for name, enabled := range model.Capabilities {
				current.Capabilities[name] = current.Capabilities[name] || enabled
			}
			if current.CapabilityOptions == nil && len(model.CapabilityOptions) > 0 {
				current.CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
			}
			for name, values := range model.CapabilityOptions {
				current.CapabilityOptions[name] = unionOrdered(current.CapabilityOptions[name], values)
			}
			if len(current.VoiceDetails) == 0 {
				current.VoiceDetails = model.VoiceDetails
			}
			if current.DefaultVoice == "" {
				current.DefaultVoice = model.DefaultVoice
			}
			if len(current.Languages) == 0 {
				current.Languages = model.Languages
			}
			current.AccessModes = unionInt64(current.AccessModes, model.AccessModes)
			current.Paid = current.Paid || model.Paid
			merged[model.ID] = current
		}
	}
	result := make([]Model, 0, len(merged))
	for _, id := range upstreamModelOrder(lists...) {
		model := merged[id]
		model.Methods = unionOrdered(nil, model.Methods)
		result = append(result, model)
	}
	return result
}

// upstreamModelOrder 按各目录的上游顺序合并模型 ID
func upstreamModelOrder(lists ...[]Model) []string {
	var order []string
	for _, models := range lists {
		previous := len(order) - 1
		if index := slices.IndexFunc(models, func(model Model) bool { return slices.Contains(order, model.ID) }); index >= 0 {
			previous = slices.Index(order, models[index].ID) - 1
		}
		for _, model := range models {
			if index := slices.Index(order, model.ID); index >= 0 {
				previous = index
				continue
			}
			previous++
			order = slices.Insert(order, previous, model.ID)
		}
	}
	return order
}

func unionInt64(left []int64, right []int64) []int64 {
	values := make(map[int64]struct{}, len(left)+len(right))
	for _, value := range left {
		values[value] = struct{}{}
	}
	for _, value := range right {
		values[value] = struct{}{}
	}
	result := make([]int64, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Slice(result, func(left int, right int) bool { return result[left] < result[right] })
	return result
}

// unionOrdered 按首次出现的顺序合并两组取值并去重
func unionOrdered(left []string, right []string) []string {
	result := left
	for _, value := range right {
		if !slices.Contains(result, value) {
			if len(result) == len(left) {
				result = slices.Clone(left)
			}
			result = append(result, value)
		}
	}
	return result
}

func minimumPositive(left int64, right int64) int64 {
	if left <= 0 {
		return right
	}
	if right <= 0 || left < right {
		return left
	}
	return right
}
