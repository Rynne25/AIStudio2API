package aistudio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

func (s *PooledService) uploadAndBindInlineMedia(
	opCtx context.Context,
	targetID string,
	targetAccount *Account,
	targetAuthGen uint64,
	state *driveUploadState,
	pending []inlineMediaUploadJob,
	summary *uploadFailureSummary,
	background bool,
) (map[inlineMediaKey]FileRef, []string, int, error) {
	type uploadResult struct {
		index int
		file  FileRef
		err   error
	}
	drive := s.client.transport.(DriveTransport)
	uploadCtx, cancelUploads := context.WithCancel(opCtx)
	resultChannel := make(chan uploadResult, len(pending))
	sem := make(chan struct{}, min(len(pending), inlineMediaUploadConcurrency))
	for index, job := range pending {
		go func(index int, job inlineMediaUploadJob) {
			select {
			case sem <- struct{}{}:
			case <-uploadCtx.Done():
				resultChannel <- uploadResult{index: index, err: uploadCtx.Err()}
				return
			}
			defer func() { <-sem }()
			file, err := s.client.doInlineUpload(uploadCtx, targetID, targetAccount, job.key, func(flightCtx context.Context) (FileRef, error) {
				if existing, ok := s.pool.lookupBoundInlineMedia(targetAccount, job.key, skippedInlineMedia(opCtx)); ok {
					return existing, nil
				}
				if background {
					s.client.checkImage(flightCtx, targetID, job.blob)
				} else {
					cancelCheck := s.client.checkImageAsync(flightCtx, targetID, job.blob)
					defer cancelCheck()
				}
				useToken, useFolder := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
				rawB64 := job.blob.RawBase64()
				req := UploadRequest{
					AccountID: targetID,
					Name:      job.name,
					MIME:      job.blob.MIME,
					Size:      int64(job.blob.Size()),
					Reader:    job.blob.NewReader(),
					RawBase64: rawB64,
					Folder:    useFolder,
				}
				uploaded, err := drive.UploadDrive(flightCtx, targetID, useToken, req)
				usedToken := useToken
				if err != nil {
					retryToken, retryFolder, retry, refreshErr := s.client.refreshForRetry(flightCtx, targetID, targetAccount, targetAuthGen, state, err, useToken, useFolder)
					if refreshErr != nil {
						return FileRef{}, refreshErr
					}
					if retry {
						req.Reader, req.Folder, usedToken = job.blob.NewReader(), retryFolder, retryToken
						uploaded, err = drive.UploadDrive(flightCtx, targetID, retryToken, req)
					}
				}
				if err != nil {
					return FileRef{}, err
				}
				cleanupOrphan := func() {
					if uploaded.ID == "" {
						return
					}
					cleanupCtx, cancel := context.WithTimeout(contextWithFlightAccount(context.WithoutCancel(flightCtx), targetAccount), driveCleanupTimeout)
					defer cancel()
					if delErr := s.client.deleteDriveFile(cleanupCtx, targetID, usedToken, uploaded.ID); delErr != nil && !driveFileNotFound(delErr, "DriveDelete") {
						slog.Warn("回收未绑定内联附件失败", "account", targetID, "file", uploaded.ID, "error", delErr)
					}
				}
				if flightCtx.Err() != nil {
					cleanupOrphan()
					return FileRef{}, flightCtx.Err()
				}
				return uploaded, nil
			})
			resultChannel <- uploadResult{index: index, file: file, err: err}
		}(index, job)
	}
	results := make([]uploadResult, len(pending))
	for range pending {
		result := <-resultChannel
		results[result.index] = result
		if result.err != nil {
			cancelUploads()
		}
	}
	cancelUploads()
	var failures GroupedErrors
	var canceledErr error
	callerCanceled := opCtx.Err() != nil
	bindings := make([]inlineMediaBinding, 0, len(pending))
	boundIndices := make([]int, 0, len(pending))
	for index, result := range results {
		if result.err != nil {
			summary.add(result.err, callerCanceled)
			if !callerCanceled && errors.Is(result.err, context.Canceled) {
				if canceledErr == nil {
					canceledErr = result.err
				}
				continue
			}
			failures.Add("", result.err)
			continue
		}
		job := pending[index]
		bindings = append(bindings, inlineMediaBinding{file: result.file, key: job.key, size: int64(job.blob.Size())})
		boundIndices = append(boundIndices, index)
	}
	uploadedFiles := make(map[inlineMediaKey]FileRef, len(boundIndices))
	boundIDs := make([]string, 0, len(boundIndices))
	uploadedCount := 0
	if len(bindings) > 0 {
		if bindErr := s.pool.bindInlineMediaBatchAccount(context.WithoutCancel(opCtx), targetAccount, bindings); bindErr != nil {
			orphanToken, _ := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
			var orphanWG sync.WaitGroup
			orphanSem := make(chan struct{}, min(len(bindings), inlineMediaUploadConcurrency))
			for _, item := range bindings {
				if item.file.ID == "" {
					continue
				}
				orphanWG.Go(func() {
					orphanSem <- struct{}{}
					defer func() { <-orphanSem }()
					cleanupCtx, cancel := context.WithTimeout(contextWithFlightAccount(context.WithoutCancel(opCtx), targetAccount), driveCleanupTimeout)
					defer cancel()
					if delErr := s.client.deleteDriveFile(cleanupCtx, targetID, orphanToken, item.file.ID); delErr != nil && !driveFileNotFound(delErr, "DriveDelete") {
						slog.Warn("回收未绑定内联附件失败", "account", targetID, "file", item.file.ID, "error", delErr)
					}
				})
			}
			orphanWG.Wait()
			failures.Add("", bindErr)
			summary.add(bindErr, callerCanceled)
		} else {
			for _, index := range boundIndices {
				job := pending[index]
				file := results[index].file
				uploadedFiles[job.key] = file
				boundIDs = append(boundIDs, file.ID)
				uploadedCount++
			}
			s.pool.recordDriveUpload(targetAccount)
		}
	}
	if len(failures) == 0 && canceledErr != nil {
		failures.Add("", canceledErr)
	}
	return uploadedFiles, boundIDs, uploadedCount, failures.Join(nil)
}

// startBackgroundInlineMediaUpload 等待 gate 放行后，在不持有请求租约的后台协程中上传小附件并登记缓存
// 按官网顺序执行 GetAppFolder/GenerateAccessToken -> CheckImage -> Drive discovery/上传
// 缓存未命中时的前两步经页面 SendPageRPC 发出，整轮受 inlineAsyncUploadTimeout 约束
func (s *PooledService) startBackgroundInlineMediaUpload(
	gate *AsyncUploadGate,
	targetAccount *Account,
	targetAuthGen uint64,
	pageToken string,
	pageTokenAt time.Time,
	pending []inlineMediaUploadJob,
	skipped []string,
) {
	if _, ok := s.client.transport.(DriveTransport); !ok || len(pending) == 0 {
		return
	}
	jobs := slices.Clone(pending)
	targetID := targetAccount.ID
	s.asyncInlineUploads.Add(1)
	go func() {
		defer s.asyncInlineUploads.Done()
		if !gate.wait() || !s.pool.isCurrentAccount(targetAccount) {
			return
		}
		bgCtx, cancel := context.WithTimeout(contextWithFlightAccount(ContextWithoutInlineMedia(context.Background(), skipped), targetAccount), inlineAsyncUploadTimeout)
		defer cancel()
		token := pageToken
		if token != "" {
			s.client.storeDriveTokenFor(targetID, targetAccount, targetAuthGen, token, pageTokenAt)
		} else {
			token = s.client.cachedDriveTokenFor(targetID, targetAccount, targetAuthGen)
		}
		tokenFromCache := token != ""
		folder := s.client.cachedAppFolderFor(targetID, targetAccount, targetAuthGen)
		folderFromCache := folder != ""
		s.client.prewarmDriveUpload(bgCtx, targetID)
		var err, folderErr error
		if folder == "" || token == "" {
			lookupCtx, cancelLookup := context.WithCancel(bgCtx)
			var lookup sync.WaitGroup
			if folder == "" {
				lookup.Go(func() {
					folder, folderErr = s.client.fetchAppFolderFor(lookupCtx, targetID, targetAccount, targetAuthGen, nil)
					if folderErr != nil {
						cancelLookup()
					}
				})
			}
			if token == "" {
				token, err = s.client.fetchDriveTokenFor(lookupCtx, targetID, targetAccount, targetAuthGen)
				if err != nil {
					cancelLookup()
				}
			}
			lookup.Wait()
			cancelLookup()
			if err != nil || folderErr != nil {
				joined := errors.Join(err, folderErr)
				var lookupSummary uploadFailureSummary
				lookupSummary.add(err, bgCtx.Err() != nil)
				lookupSummary.add(folderErr, bgCtx.Err() != nil)
				if lookupSummary.allAuthMissing() {
					s.pool.recordDriveAccess(targetAccount, DriveDenied)
				} else if DefinitiveAuthenticationFailure(joined) {
					s.client.InvalidateDriveCache(targetID)
				}
				slog.Debug("内联附件处理失败", "account", targetID, "background", true, "error", joined)
				return
			}
		}
		state := &driveUploadState{token: token, folder: folder, tokenFromCache: tokenFromCache, folderFromCache: folderFromCache}
		var summary uploadFailureSummary
		_, _, _, uploadErr := s.uploadAndBindInlineMedia(bgCtx, targetID, targetAccount, targetAuthGen, state, jobs, &summary, true)
		if uploadErr != nil {
			if summary.allAuthMissing() {
				s.pool.recordDriveAccess(targetAccount, DriveDenied)
			} else if summary.allQuotaExceeded() {
				s.pool.markDriveFull(targetAccount)
			} else if summary.authErr != nil {
				s.client.InvalidateDriveCache(targetID)
			}
			slog.Debug("内联附件处理失败", "account", targetID, "background", true, "error", uploadErr)
		}
	}()
}

// UploadInlineMediaToLease 把内联附件改写为目标账户 Drive 文件的引用
// keepImages 为真时 CreateInteractionStream 可内联的图片保持内联
// 同一账户已上传过的相同内容直接引用；闲置超过 inlineMediaIdle 的旧文件在本次请求结束时删除
// 未命中缓存且满足小附件阈值时首轮保持内联发出并在后台上传登记缓存，后续轮次命中缓存引用 Drive
// Drive 存储空间已满或缺少授权时附件保持内联，超过上限或 keepImages 为真且含上游不接受内联的类型时返回 InlineMediaDriveRequiredError
func (s *PooledService) UploadInlineMediaToLease(
	ctx context.Context,
	target *AccountLease,
	contents []Content,
	temporary *TemporaryFileCopies,
	keepImages bool,
) ([]Content, *TemporaryFileCopies, error) {
	if target.Channel() == ChannelBuild || target.Channel() == ChannelAssistant {
		// Build 代理的 Gemini API 请求直接携带 inlineData，写代码助手在发送时把内联数据上传为附件引用
		return contents, temporary, nil
	}
	if temporary == nil {
		temporary = &TemporaryFileCopies{
			client: s.client, lease: target, sources: make(map[string]struct{}),
		}
	}
	rewritten := cloneContentsForFileCopies(contents)
	targetID := target.Account().ID
	targetCtx := ContextWithAccountLease(ctx, target)
	type partIndex struct {
		content int
		part    int
	}
	parts := make(map[inlineMediaKey][]partIndex)
	jobs := make([]inlineMediaUploadJob, 0)
	mediaIndex := 0
	for contentIndex := range rewritten {
		for index := range rewritten[contentIndex].Parts {
			part := &rewritten[contentIndex].Parts[index]
			if part.InlineData == nil || keepImages && interactionInline(rewritten[contentIndex].Role, part.InlineData.MIME) {
				continue
			}
			if part.InlineData.MIME == "" || part.InlineData.Empty() {
				return nil, nil, errors.Join(fmt.Errorf("%w: inline data 缺少 MIME 或数据", ErrInvalidArgument), temporary.Cleanup())
			}
			mediaIndex++
			key := inlineMediaKeyOf(*part)
			if _, seen := parts[key]; !seen {
				jobs = append(jobs, inlineMediaUploadJob{key: key, name: cmp.Or(key.name, fmt.Sprintf("inline-media-%d", mediaIndex)), blob: part.InlineData})
			}
			parts[key] = append(parts[key], partIndex{content: contentIndex, part: index})
		}
	}
	keys := make([]inlineMediaKey, len(jobs))
	for index, job := range jobs {
		keys[index] = job.key
	}
	files, expired, err := target.claimInlineMedia(targetCtx, keys, s.inlineMediaBusy)
	if err != nil {
		return nil, nil, errors.Join(err, temporary.Cleanup())
	}
	used := make([]string, 0, len(jobs))
	for _, file := range files {
		used = append(used, file.ID)
		temporary.reused = append(temporary.reused, file)
	}
	pending := slices.DeleteFunc(slices.Clone(jobs), func(job inlineMediaUploadJob) bool {
		_, claimed := files[job.key]
		return claimed
	})
	timing := inlineMediaTimingFrom(ctx)
	if timing != nil {
		timing.Reused = len(files)
	}
	replaceUploaded := func() {
		for key, indexes := range parts {
			file, uploaded := files[key]
			if !uploaded {
				continue
			}
			for _, index := range indexes {
				part := &rewritten[index.content].Parts[index.part]
				inlineFile := file
				if part.InlineData != nil {
					inlineFile.inlineSHA256 = part.InlineData.SHA256()
					inlineFile.inlineMIME = part.InlineData.MIME
				}
				part.InlineData = nil
				part.File = &inlineFile
			}
		}
	}
	if len(pending) == 0 {
		for _, id := range expired {
			temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, bound: true})
		}
		if worker := pageWorker(targetID); worker != nil {
			worker.ensurePage(targetCtx)
		}
		temporary.release = s.useInlineMedia(used)
		replaceUploaded()
		return rewritten, temporary, nil
	}
	var pendingBytes int64
	driveOnly := ""
	for _, job := range pending {
		pendingBytes += int64(job.blob.Size())
		if _, _, _, ok := interactionMediaType(job.blob.MIME); keepImages && !ok {
			driveOnly = cmp.Or(driveOnly, job.blob.MIME)
		}
	}
	driveRequired := driveRequirement(pendingBytes, driveOnly)
	allowInlineFallback := driveRequired == nil
	driveRequiredErr := func(quotaExceeded bool) error {
		driveRequired.QuotaExceeded = quotaExceeded
		return driveRequired
	}
	var token, folder string
	var tokenAt time.Time
	var folderErr error
	last := len(rewritten) - 1
	staged := slices.DeleteFunc(slices.Clone(pending), func(job inlineMediaUploadJob) bool {
		return rewritten[last].Role != RoleUser || !slices.ContainsFunc(parts[job.key], func(index partIndex) bool { return index.content == last })
	})
	runs, _ := s.client.protected.(PageRunsProtectedTransport)
	rerun := runs != nil && runs.RanBefore(targetID, contents)
	worker := pageWorker(targetID)
	var uploader pageUploader
	var pageRuntime *goWAARuntime
	deferredPage := false
	if worker != nil {
		if tab, ok := worker.tryUsePage(targetCtx); ok {
			page := worker.tabPage(tab)
			uploader, _ = page.(pageUploader)
			pageRuntime, _ = page.(*goWAARuntime)
		} else {
			deferredPage = true
		}
	}
	makeInlineFiles := func() []inlineFile {
		inline := make([]inlineFile, 0, len(staged))
		for _, job := range staged {
			inline = append(inline, inlineFile{name: job.name, blob: job.blob})
		}
		return inline
	}
	countTokens := func(ctx context.Context, body []byte) ([]byte, error) {
		return s.client.readRPC(issuedByPage(ctx), "CountTokens", targetID, body)
	}
	countTokensParts := func(ctx context.Context, bodyParts [][]byte) ([]byte, error) {
		return s.client.readRPCParts(issuedByPage(ctx), "CountTokens", targetID, bodyParts)
	}
	// inlineOnPage 在附件内联时由页面发出 inlined 的伴随 CountTokens：已占用页面时立即发，账户页面全忙时在租约取得页面后发
	inlineOnPage := func() {
		switch {
		case pageRuntime != nil:
			pageRuntime.inlinedWith(targetCtx, rerun, makeInlineFiles(), countTokens, countTokensParts)
		case uploader != nil:
			uploader.inlined(targetCtx, rerun, makeInlineFiles(), countTokens)
		case deferredPage && len(staged) > 0:
			inline := makeInlineFiles()
			worker.deferOnPage(targetCtx, target, func(pageCtx context.Context, page workerRuntime) {
				if rt, ok := page.(*goWAARuntime); ok {
					rt.beforeUploadNonBlocking(pageCtx, rerun)
					rt.inlinedWith(pageCtx, rerun, inline, countTokens, countTokensParts)
				} else if up, ok := page.(pageUploader); ok {
					up.beforeUpload(pageCtx, rerun)
					up.inlined(pageCtx, rerun, inline, countTokens)
				}
			})
		}
	}
	switch {
	case uploader != nil && pageRuntime == nil:
		if len(staged) > 0 {
			token = uploader.beforeUpload(targetCtx, rerun)
		}
		if uploader.driveDenied(targetCtx) {
			if !allowInlineFallback {
				return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
			}
			temporary.release = s.useInlineMedia(used)
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
	case pageRuntime != nil:
		if len(staged) > 0 {
			pageRuntime.beforeUploadNonBlocking(targetCtx, rerun)
		}
		access := pageRuntime.driveAccessFast()
		if access == "" {
			if current, ok := worker.current().(*goWAARuntime); ok {
				access = current.driveAccessFast()
			}
		}
		if access == DriveDenied {
			if !allowInlineFallback {
				return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
			}
			temporary.release = s.useInlineMedia(used)
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
		token, tokenAt = pageRuntime.pageTokenEntry()
		if token == "" {
			if current, ok := worker.current().(*goWAARuntime); ok {
				token, tokenAt = current.pageTokenEntry()
			}
		}
	case deferredPage:
		if current, ok := worker.current().(*goWAARuntime); ok {
			if current.driveAccessFast() == DriveDenied {
				if !allowInlineFallback {
					return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
				}
				temporary.release = s.useInlineMedia(used)
				replaceUploaded()
				inlineOnPage()
				return rewritten, temporary, nil
			}
			token, tokenAt = current.pageTokenEntry()
		}
	}
	targetAccount := target.Account()
	targetAuthGen := target.AuthGeneration()
	if unavailable, quotaExceeded := s.pool.driveUnavailableState(targetID, targetAccount, time.Now()); unavailable {
		if !allowInlineFallback {
			return nil, nil, errors.Join(driveRequiredErr(quotaExceeded), temporary.Cleanup())
		}
		for _, id := range expired {
			temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, bound: true})
		}
		temporary.release = s.useInlineMedia(used)
		replaceUploaded()
		inlineOnPage()
		return rewritten, temporary, nil
	}
	if !keepImages && canAsyncInlineDriveUpload(pending, pendingBytes) {
		for _, id := range expired {
			temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, bound: true})
		}
		temporary.release = s.useInlineMedia(used)
		replaceUploaded()
		inlineOnPage()
		s.startBackgroundInlineMediaUpload(asyncUploadGateFrom(ctx), targetAccount, targetAuthGen, token, tokenAt, pending, skippedInlineMedia(ctx))
		return rewritten, temporary, nil
	}
	if token != "" {
		s.client.storeDriveTokenFor(targetID, targetAccount, targetAuthGen, token, tokenAt)
	} else {
		token = s.client.cachedDriveTokenFor(targetID, targetAccount, targetAuthGen)
	}
	tokenFromCache := token != ""
	folder = s.client.cachedAppFolderFor(targetID, targetAccount, targetAuthGen)
	folderFromCache := folder != ""
	s.client.prewarmDriveUpload(targetCtx, targetID)
	lookupStart := time.Now()
	startDiscovery := func() { s.client.startDriveDiscoveryAsync(targetCtx, targetAccount) }
	if folderFromCache {
		if pageRuntime != nil {
			pageRuntime.refreshAppFolderAsync(targetCtx, func(fresh string) {
				s.client.storeAppFolderFor(targetID, targetAccount, targetAuthGen, fresh)
			})
		}
		startDiscovery()
	}
	if folder == "" || token == "" {
		lookupCtx, cancelLookup := context.WithCancel(targetCtx)
		var lookup sync.WaitGroup
		if folder == "" {
			lookup.Go(func() {
				folder, folderErr = s.client.fetchAppFolderFor(lookupCtx, targetID, targetAccount, targetAuthGen, startDiscovery)
				if folderErr != nil {
					cancelLookup()
				}
			})
		}
		if token == "" {
			token, err = s.client.fetchDriveTokenFor(lookupCtx, targetID, targetAccount, targetAuthGen)
			if err != nil {
				cancelLookup()
			}
		}
		lookup.Wait()
		cancelLookup()
		if timing != nil {
			timing.TokenFolder = time.Since(lookupStart)
		}
		var lookupSummary uploadFailureSummary
		callerCanceled := targetCtx.Err() != nil
		lookupSummary.add(err, callerCanceled)
		lookupSummary.add(folderErr, callerCanceled)
		if lookupSummary.allAuthMissing() {
			s.pool.recordDriveAccess(targetAccount, DriveDenied)
			if allowInlineFallback {
				temporary.release = s.useInlineMedia(used)
				replaceUploaded()
				if token == "" {
					inlineOnPage()
				}
				return rewritten, temporary, nil
			}
			temporary.release = s.useInlineMedia(used)
			return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
		}
		isInternalCancel := func(cause error) bool {
			return errors.Is(cause, context.Canceled) && !callerCanceled
		}
		if err != nil && isInternalCancel(err) && folderErr != nil {
			err = nil
		}
		if folderErr != nil && isInternalCancel(folderErr) && err != nil {
			folderErr = nil
		}
		if err != nil {
			if folderErr != nil {
				err = errors.Join(err, folderErr)
			}
			temporary.release = s.useInlineMedia(used)
			if DefinitiveAuthenticationFailure(err) {
				s.client.InvalidateDriveCache(targetID)
				err = errors.Join(err, target.ConfirmAuthenticationFailure(targetCtx, err))
			}
			return nil, nil, errors.Join(err, temporary.Cleanup())
		}
	} else if timing != nil {
		timing.TokenFolder = time.Since(lookupStart)
	}
	uploadErr := folderErr
	var summary uploadFailureSummary
	summary.add(folderErr, targetCtx.Err() != nil)
	state := &driveUploadState{token: token, folder: folder, tokenFromCache: tokenFromCache, folderFromCache: folderFromCache}
	uploadStart := time.Now()
	uploadedCount := 0
	if len(pending) > 0 && folderErr == nil {
		var uploadedFiles map[inlineMediaKey]FileRef
		var boundIDs []string
		uploadedFiles, boundIDs, uploadedCount, uploadErr = s.uploadAndBindInlineMedia(targetCtx, targetID, targetAccount, targetAuthGen, state, pending, &summary, false)
		for key, file := range uploadedFiles {
			files[key] = file
		}
		used = append(used, boundIDs...)
	}
	if timing != nil {
		timing.Upload = time.Since(uploadStart)
		timing.Uploaded = uploadedCount
	}
	finalToken, _ := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
	for _, id := range expired {
		temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, token: finalToken, bound: true})
	}
	temporary.release = s.useInlineMedia(used)
	if summary.allAuthMissing() {
		s.pool.recordDriveAccess(targetAccount, DriveDenied)
		if allowInlineFallback {
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
		return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
	}
	if summary.allQuotaExceeded() {
		s.pool.markDriveFull(targetAccount)
		if allowInlineFallback {
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
		return nil, nil, errors.Join(driveRequiredErr(true), temporary.Cleanup())
	}
	if uploadErr != nil && (!allowInlineFallback || !summary.allQuotaExceeded()) {
		if summary.authErr != nil {
			s.client.InvalidateDriveCache(targetID)
			uploadErr = errors.Join(uploadErr, target.ConfirmAuthenticationFailure(targetCtx, summary.authErr))
		}
		return nil, nil, errors.Join(uploadErr, temporary.Cleanup())
	}
	replaceUploaded()
	var stagedRefs []FileRef
	if len(staged) > 0 {
		stagedRefs = make([]FileRef, 0, len(staged))
		for _, job := range staged {
			if file, ok := files[job.key]; ok {
				stagedRefs = append(stagedRefs, file)
			}
		}
	}
	if uploader != nil && len(staged) > 0 {
		if reader, ok := s.client.transport.(DriveFileReader); ok {
			uploader.uploaded(targetCtx, stagedRefs, pageDrive{
				count: countTokens,
				read: func(ctx context.Context, fileID string) {
					reader.ReadDriveFile(ctx, targetID, finalToken, fileID)
				},
			})
		}
	} else if deferredPage && (len(staged) > 0 || folderFromCache) {
		reader, hasReader := s.client.transport.(DriveFileReader)
		worker.deferOnPage(targetCtx, target, func(pageCtx context.Context, page workerRuntime) {
			if rt, ok := page.(*goWAARuntime); ok {
				if len(staged) > 0 {
					rt.beforeUploadNonBlocking(pageCtx, rerun)
				}
				if folderFromCache {
					rt.refreshAppFolderAsync(pageCtx, func(fresh string) {
						s.client.storeAppFolderFor(targetID, targetAccount, targetAuthGen, fresh)
					})
				}
				if len(stagedRefs) > 0 && hasReader {
					rt.uploaded(pageCtx, stagedRefs, pageDrive{
						count: countTokens,
						read: func(ctx context.Context, fileID string) {
							reader.ReadDriveFile(ctx, targetID, finalToken, fileID)
						},
					})
				}
			} else if up, ok := page.(pageUploader); ok {
				if len(staged) > 0 {
					up.beforeUpload(pageCtx, rerun)
				}
				if len(stagedRefs) > 0 && hasReader {
					up.uploaded(pageCtx, stagedRefs, pageDrive{
						count: countTokens,
						read: func(ctx context.Context, fileID string) {
							reader.ReadDriveFile(ctx, targetID, finalToken, fileID)
						},
					})
				}
			}
		})
	}
	if len(pending) > 0 {
		stateErr := errors.Join(
			target.MarkAuthenticationValid(),
			s.pool.ClearCooldownIfGeneration(targetID, "", target.ModelAccessGeneration(), target.CheckedAt()),
		)
		if stateErr != nil {
			return nil, nil, errors.Join(stateErr, temporary.Cleanup())
		}
	}
	return rewritten, temporary, nil
}
