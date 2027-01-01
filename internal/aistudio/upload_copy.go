package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

func (s *PooledService) CopyFileReferencesToLease(
	ctx context.Context,
	target *AccountLease,
	contents []Content,
) ([]Content, *TemporaryFileCopies, error) {
	rewritten := cloneContentsForFileCopies(contents)
	copies := &TemporaryFileCopies{
		client: s.client, lease: target, sources: make(map[string]struct{}),
	}
	targetID := target.Account().ID
	type partIndex struct {
		content int
		part    int
	}
	type copyJob struct {
		fileID   string
		owner    string
		metadata FileMetadata
		parts    []partIndex
	}
	jobIndex := make(map[string]int)
	ownerFirstFile := make(map[string]string)
	jobs := make([]copyJob, 0)
	for contentIndex := range rewritten {
		for partIndexVal := range rewritten[contentIndex].Parts {
			part := &rewritten[contentIndex].Parts[partIndexVal]
			if part.File == nil {
				continue
			}
			fileID := strings.TrimSpace(part.File.ID)
			if existing, ok := jobIndex[fileID]; ok {
				jobs[existing].parts = append(jobs[existing].parts, partIndex{content: contentIndex, part: partIndexVal})
				continue
			}
			owner, metadata, err := s.pool.fileReferenceMetadata(ctx, fileID, targetID)
			if err != nil {
				return nil, nil, errors.Join(err, copies.Cleanup())
			}
			if owner == targetID {
				continue
			}
			copies.sources[owner] = struct{}{}
			if _, ok := ownerFirstFile[owner]; !ok {
				ownerFirstFile[owner] = fileID
			}
			jobIndex[fileID] = len(jobs)
			jobs = append(jobs, copyJob{
				fileID:   fileID,
				owner:    owner,
				metadata: metadata,
				parts:    []partIndex{{content: contentIndex, part: partIndexVal}},
			})
		}
	}
	if len(jobs) == 0 {
		return rewritten, copies, nil
	}

	sourceOwners := make([]string, 0, len(copies.sources))
	for owner := range copies.sources {
		sourceOwners = append(sourceOwners, owner)
	}
	sort.Strings(sourceOwners)
	type sourceState struct {
		lease          *AccountLease
		account        *Account
		authGen        uint64
		tokenMu        sync.Mutex
		token          string
		tokenFromCache bool
		authFailed     bool
		succeeded      bool
	}
	sources := make(map[string]*sourceState, len(sourceOwners))
	releaseSources := func() error {
		var releaseErr error
		for _, owner := range sourceOwners {
			if st := sources[owner]; st != nil && st.lease != nil {
				releaseErr = errors.Join(releaseErr, st.lease.Release())
				st.lease = nil
			}
		}
		return releaseErr
	}
	sourceBaseCtx := contextWithoutAccountLease{Context: ctx}
	for _, owner := range sourceOwners {
		lease, err := s.pool.AcquireFor(sourceBaseCtx, AccountSelection{ResourceID: ownerFirstFile[owner]})
		if err != nil {
			return nil, nil, errors.Join(err, releaseSources(), copies.Cleanup())
		}
		sources[owner] = &sourceState{
			lease:   lease,
			account: lease.Account(),
			authGen: lease.AuthGeneration(),
		}
	}

	targetCtx := ContextWithAccountLease(ctx, target)
	targetAccount := target.Account()
	targetAuthGen := target.AuthGeneration()
	s.client.prewarmDriveUpload(targetCtx, targetID)
	startDiscovery := func() { s.client.startDriveDiscoveryAsync(targetCtx, targetAccount) }

	targetToken := s.client.cachedDriveTokenFor(targetID, targetAccount, targetAuthGen)
	if targetToken == "" {
		if tok, at := pageCachedDriveToken(targetID); tok != "" {
			s.client.storeDriveTokenFor(targetID, targetAccount, targetAuthGen, tok, at)
			targetToken = tok
		}
	}
	targetTokenFromCache := targetToken != ""
	targetFolder := s.client.cachedAppFolderFor(targetID, targetAccount, targetAuthGen)
	targetFolderFromCache := targetFolder != ""
	if targetFolderFromCache {
		startDiscovery()
	}

	lookupCtx, cancelLookup := context.WithCancel(ctx)
	var lookupErrMu sync.Mutex
	var targetLookupErr error
	var sourceLookupErr error
	var lookupWG sync.WaitGroup
	recordTargetLookupErr := func(err error) {
		lookupErrMu.Lock()
		if targetLookupErr == nil || errors.Is(targetLookupErr, context.Canceled) && ctx.Err() == nil ||
			!DefinitiveAuthenticationFailure(targetLookupErr) && DefinitiveAuthenticationFailure(err) {
			targetLookupErr = err
		}
		lookupErrMu.Unlock()
	}
	if targetToken == "" {
		lookupWG.Go(func() {
			tok, err := s.client.fetchDriveTokenFor(ContextWithAccountLease(lookupCtx, target), targetID, targetAccount, targetAuthGen)
			if err != nil {
				recordTargetLookupErr(err)
				cancelLookup()
				return
			}
			targetToken = tok
		})
	}
	if targetFolder == "" {
		lookupWG.Go(func() {
			folder, err := s.client.fetchAppFolderFor(ContextWithAccountLease(lookupCtx, target), targetID, targetAccount, targetAuthGen, startDiscovery)
			if err != nil {
				recordTargetLookupErr(err)
				cancelLookup()
				return
			}
			targetFolder = folder
		})
	}
	for _, owner := range sourceOwners {
		st := sources[owner]
		tok := s.client.cachedDriveTokenFor(owner, st.account, st.authGen)
		if tok == "" {
			if pageTok, at := pageCachedDriveToken(owner); pageTok != "" {
				s.client.storeDriveTokenFor(owner, st.account, st.authGen, pageTok, at)
				tok = pageTok
			}
		}
		if tok != "" {
			st.token = tok
			st.tokenFromCache = true
			continue
		}
		lookupWG.Go(func() {
			srcCtx := ContextWithAccountLease(lookupCtx, st.lease)
			fetched, err := s.client.fetchDriveTokenFor(srcCtx, owner, st.account, st.authGen)
			if err != nil {
				if DefinitiveAuthenticationFailure(err) {
					s.client.InvalidateDriveCache(owner)
					err = errors.Join(err, st.lease.ConfirmAuthenticationFailure(ctx, err))
				}
				lookupErrMu.Lock()
				if sourceLookupErr == nil || errors.Is(sourceLookupErr, context.Canceled) && ctx.Err() == nil {
					sourceLookupErr = err
				}
				lookupErrMu.Unlock()
				cancelLookup()
				return
			}
			st.token = fetched
		})
	}
	lookupWG.Wait()
	cancelLookup()

	if sourceLookupErr != nil && errors.Is(targetLookupErr, context.Canceled) && ctx.Err() == nil {
		targetLookupErr = nil
	}
	if targetLookupErr != nil {
		if DefinitiveAuthenticationFailure(targetLookupErr) {
			s.client.InvalidateDriveCache(targetID)
			targetLookupErr = errors.Join(targetLookupErr, target.ConfirmAuthenticationFailure(targetCtx, targetLookupErr))
		}
		return nil, nil, errors.Join(targetLookupErr, releaseSources(), copies.Cleanup())
	}
	if sourceLookupErr != nil {
		return nil, nil, errors.Join(sourceLookupErr, releaseSources(), copies.Cleanup())
	}

	state := &driveUploadState{token: targetToken, folder: targetFolder, tokenFromCache: targetTokenFromCache, folderFromCache: targetFolderFromCache}
	drive := s.client.transport.(DriveTransport)

	type copyResult struct {
		index    int
		file     FileRef
		token    string
		err      error
		targetOp bool
	}
	copyCtx, cancelCopies := context.WithCancel(ctx)
	results := make([]copyResult, len(jobs))
	resultCh := make(chan copyResult, len(jobs))
	sem := make(chan struct{}, min(len(jobs), inlineMediaUploadConcurrency))

	openSource := func(opCtx context.Context, st *sourceState, fileID string) (MediaStream, error) {
		st.tokenMu.Lock()
		tok := st.token
		fromCache := st.tokenFromCache
		st.tokenMu.Unlock()
		if fresh := s.client.cachedDriveTokenFor(st.account.ID, st.account, st.authGen); fresh != "" {
			tok = fresh
		}
		srcCtx := ContextWithAccountLease(opCtx, st.lease)
		media, err := drive.DownloadDrive(srcCtx, st.account.ID, tok, fileID)
		if err != nil && fromCache {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) && rpcErr.Method == "DriveDownload" && rpcErr.StatusCode == http.StatusUnauthorized {
				s.client.invalidateDriveToken(st.account.ID, tok)
				refreshed, refreshErr := s.client.fetchDriveTokenFor(srcCtx, st.account.ID, st.account, st.authGen)
				if refreshErr != nil {
					err = refreshErr
				} else if refreshed != "" {
					st.tokenMu.Lock()
					st.token = refreshed
					st.tokenMu.Unlock()
					media, err = drive.DownloadDrive(srcCtx, st.account.ID, refreshed, fileID)
				}
			}
		}
		if err != nil {
			if driveFileNotFound(err, "DriveDownload") {
				unbindErr := s.pool.unbindResourceContext(ctx, fileID)
				if errors.Is(unbindErr, ErrResourceNotFound) {
					unbindErr = nil
				}
				return MediaStream{}, errors.Join(&fileReferenceNotFoundError{fileID: fileID}, unbindErr)
			}
			if DefinitiveAuthenticationFailure(err) {
				s.client.InvalidateDriveCache(st.account.ID)
				st.tokenMu.Lock()
				already := st.authFailed
				st.authFailed = true
				st.tokenMu.Unlock()
				if !already {
					err = errors.Join(err, st.lease.ConfirmAuthenticationFailure(ctx, err))
				}
			}
			return MediaStream{}, err
		}
		st.tokenMu.Lock()
		st.succeeded = true
		st.tokenMu.Unlock()
		return media, nil
	}

	for index, job := range jobs {
		go func(index int, job copyJob) {
			select {
			case sem <- struct{}{}:
			case <-copyCtx.Done():
				resultCh <- copyResult{index: index, err: copyCtx.Err()}
				return
			}
			defer func() { <-sem }()
			st := sources[job.owner]
			media, err := openSource(copyCtx, st, job.fileID)
			if err != nil {
				resultCh <- copyResult{index: index, err: err}
				return
			}
			targetOpCtx := ContextWithAccountLease(copyCtx, target)
			useToken, useFolder := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
			req := UploadRequest{
				AccountID: targetID,
				Name:      job.metadata.Name,
				MIME:      job.metadata.MIME,
				Size:      job.metadata.Size,
				Reader:    media.Body,
				Folder:    useFolder,
			}
			copied, uploadErr := drive.UploadDrive(targetOpCtx, targetID, useToken, req)
			closeErr := media.Body.Close()
			usedToken := useToken
			if uploadErr != nil {
				retryToken, retryFolder, retry, refreshErr := s.client.refreshForRetry(targetOpCtx, targetID, targetAccount, targetAuthGen, state, uploadErr, useToken, useFolder)
				switch {
				case refreshErr != nil:
					uploadErr = refreshErr
				case retry:
					retryMedia, retryErr := openSource(copyCtx, st, job.fileID)
					if retryErr != nil {
						resultCh <- copyResult{index: index, err: retryErr}
						return
					}
					req.Reader, req.Folder, usedToken = retryMedia.Body, retryFolder, retryToken
					copied, uploadErr = drive.UploadDrive(targetOpCtx, targetID, retryToken, req)
					closeErr = retryMedia.Body.Close()
				}
			}
			resultCh <- copyResult{index: index, file: copied, token: usedToken, err: errors.Join(uploadErr, closeErr), targetOp: true}
		}(index, job)
	}
	cause := -1
	for range jobs {
		res := <-resultCh
		results[res.index] = res
		if res.err != nil {
			if cause < 0 {
				cause = res.index
			}
			cancelCopies()
		}
	}
	cancelCopies()

	var sourceStateErr error
	for _, owner := range sourceOwners {
		st := sources[owner]
		if st.succeeded && !st.authFailed {
			sourceStateErr = errors.Join(
				sourceStateErr,
				st.lease.MarkAuthenticationValid(),
				s.pool.ClearCooldownIfGeneration(owner, "", st.lease.ModelAccessGeneration(), st.lease.CheckedAt()),
			)
		}
	}
	sourceStateErr = errors.Join(sourceStateErr, releaseSources())

	var firstErr error
	var targetAuthErr error
	for index, res := range results {
		copyIdx := -1
		if res.file.ID != "" {
			copyIdx = len(copies.copies)
			copies.copies = append(copies.copies, temporaryDriveCopy{id: res.file.ID, token: res.token})
		}
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			if res.targetOp && targetAuthErr == nil && DefinitiveAuthenticationFailure(res.err) {
				targetAuthErr = res.err
			}
			continue
		}
		if firstErr != nil {
			continue
		}
		job := jobs[index]
		createdAt := time.Now().UTC()
		if bindErr := target.BindFileResource(targetCtx, res.file, FileMetadata{
			Size: job.metadata.Size, Purpose: job.metadata.Purpose, CreatedAt: createdAt, ExpiresAt: createdAt.Add(temporaryFileRetention),
		}); bindErr != nil {
			firstErr = bindErr
			if targetAuthErr == nil && DefinitiveAuthenticationFailure(bindErr) {
				targetAuthErr = bindErr
			}
			continue
		}
		if copyIdx >= 0 {
			copies.copies[copyIdx].bound = true
		}
		for _, pos := range job.parts {
			part := &rewritten[pos.content].Parts[pos.part]
			relocatedFile := FileRef{ID: res.file.ID, Name: part.File.Name, MIME: part.File.MIME}
			if strings.TrimSpace(relocatedFile.Name) == "" {
				relocatedFile.Name = job.metadata.Name
			}
			if strings.TrimSpace(relocatedFile.MIME) == "" {
				relocatedFile.MIME = job.metadata.MIME
			}
			part.File = &relocatedFile
		}
	}
	if cause >= 0 {
		firstErr = results[cause].err
	}
	if firstErr != nil {
		if targetAuthErr != nil {
			s.client.InvalidateDriveCache(targetID)
			if firstErr != targetAuthErr {
				firstErr = errors.Join(firstErr, targetAuthErr)
			}
			firstErr = errors.Join(firstErr, target.ConfirmAuthenticationFailure(targetCtx, targetAuthErr))
		}
		return nil, nil, errors.Join(firstErr, sourceStateErr, copies.Cleanup())
	}
	if stateErr := errors.Join(
		sourceStateErr,
		target.MarkAuthenticationValid(),
		s.pool.ClearCooldownIfGeneration(targetID, "", target.ModelAccessGeneration(), target.CheckedAt()),
	); stateErr != nil {
		return nil, nil, errors.Join(stateErr, copies.Cleanup())
	}
	return rewritten, copies, nil
}

// inlineMediaIdle 是内联附件的 Drive 文件闲置后被删除的时长

func cloneContentsForFileCopies(contents []Content) []Content {
	cloned := make([]Content, len(contents))
	for index, content := range contents {
		cloned[index] = content
		cloned[index].Parts = append([]Part(nil), content.Parts...)
	}
	return cloned
}

func (p *AccountPool) fileReferenceMetadata(ctx context.Context, fileID, targetID string) (string, FileMetadata, error) {
	bound, allowed := p.apiKeyScope(ctx)
	if err := p.refreshScopedResource(ctx, fileID, bound, allowed); err != nil {
		if errors.Is(err, ErrResourceNotFound) {
			return "", FileMetadata{}, &fileReferenceNotFoundError{fileID: fileID}
		}
		return "", FileMetadata{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, exists := p.resources[fileID]
	if !exists || bound && !accountAllowed(allowed, owner) {
		return "", FileMetadata{}, &fileReferenceNotFoundError{fileID: fileID}
	}
	binding, exists := p.byID[owner].runtime.Resources[fileID]
	if exists && owner == targetID && binding.Kind == "video-file" {
		return owner, FileMetadata{}, nil
	}
	if !exists || binding.Kind != "drive-file" ||
		binding.Name == "" || binding.MIME == "" || binding.Size <= 0 || binding.Purpose == "" {
		return "", FileMetadata{}, &fileReferenceNotFoundError{fileID: fileID}
	}
	return owner, FileMetadata{
		ID: fileID, Name: binding.Name, MIME: binding.MIME, Purpose: binding.Purpose,
		Size: binding.Size, CreatedAt: binding.CreatedAt, ExpiresAt: binding.ExpiresAt,
	}, nil
}

// withFileMIME 返回为没有写 MIME 的文件引用补上上传时 MIME 的 contents
// 补写的引用是副本：显式缓存与续接历史的 FileRef 由多个请求共用
func (p *AccountPool) withFileMIME(ctx context.Context, contents []Content) []Content {
	missing := func(part Part) bool { return part.File != nil && part.File.MIME == "" }
	contents = slices.Clone(contents)
	for index := range contents {
		if !slices.ContainsFunc(contents[index].Parts, missing) {
			continue
		}
		parts := slices.Clone(contents[index].Parts)
		for number, part := range parts {
			if !missing(part) {
				continue
			}
			if _, metadata, err := p.fileReferenceMetadata(ctx, strings.TrimSpace(part.File.ID), ""); err == nil {
				file := *part.File
				file.MIME = metadata.MIME
				parts[number].File = &file
			}
		}
		contents[index].Parts = parts
	}
	return contents
}

// UploadDrive 通过账户固定出口上传 Drive 文件：Size < 0 走 resumable 分块，其余走 gapi multipart
// 上下文已带 flightAccount 时免取租约直发，否则经 resolveAccountLease 取得并发槽位

func (pool *AccountPool) ResourceIDForContents(ctx context.Context, contents []Content) (string, error) {
	bound, allowed := pool.apiKeyScope(ctx)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.File == nil {
				continue
			}
			id := strings.TrimSpace(part.File.ID)
			if id == "" {
				return "", fmt.Errorf("%w: 文件引用缺少 ID", ErrInvalidArgument)
			}
			if err := pool.refreshScopedResource(ctx, id, bound, allowed); err != nil {
				if errors.Is(err, ErrResourceNotFound) {
					return "", &fileReferenceNotFoundError{fileID: id}
				}
				return "", err
			}
		}
	}
	resourceID := ""
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.File == nil {
				continue
			}
			id := strings.TrimSpace(part.File.ID)
			accountID, exists := pool.resources[id]
			if !exists || bound && !accountAllowed(allowed, accountID) {
				return "", &fileReferenceNotFoundError{fileID: id}
			}
			account := pool.byID[accountID]
			binding, bound := account.runtime.Resources[id]
			if !bound || binding.Kind != "drive-file" && binding.Kind != "video-file" && binding.Kind != "inline-media" {
				return "", fmt.Errorf("%w: 资源 %s 不能作为文件引用", ErrInvalidArgument, id)
			}
			if resourceID == "" {
				resourceID = id
			}
		}
	}
	return resourceID, nil
}

func encodeFilePart(file *FileRef) ([]any, error) {
	if file.ID == "" {
		return nil, fmt.Errorf("文件引用缺少 ID")
	}
	wire := make([]any, 6)
	wire[5] = []any{file.ID}
	return wire, nil
}

// scriptJSON 按页面脚本 JSON.stringify 的形式编码，保留 HTML 字符原样、不带结尾换行
func scriptJSON(value any) (string, error) {
	var buffer strings.Builder
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buffer.String(), "\n"), nil
}
