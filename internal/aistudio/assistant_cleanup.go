package aistudio

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var assistantSearches = &assistantSearchHistory{entries: map[assistantSearchKey][]string{}}

// assistantSearchKey 是请求所用 API key、该轮之前对话的摘要与模型回复正文
type assistantSearchKey struct {
	apiKey  string
	history string
	answer  string
}

// writeAssistantHistoryContent 把单轮对话的角色与各非思考 Part 写入摘要器，内联数据以其 SHA-256 计入，思考签名不计入
func writeAssistantHistoryContent(digest hash.Hash, content Content) {
	digest.Write([]byte(content.Role))
	digest.Write([]byte{0})
	for _, part := range content.Parts {
		if part.Thought {
			continue
		}
		part.ThoughtSignature = ""
		if part.InlineData != nil {
			sum := part.InlineData.SHA256()
			part.InlineData = &Blob{MIME: part.InlineData.MIME, Data: sum[:]}
		}
		encoded, _ := json.Marshal(part)
		digest.Write(encoded)
		digest.Write([]byte{0})
	}
	digest.Write([]byte{1})
}

// assistantHistoryDigest 返回对话轮角色与各非思考 Part 的 SHA-256 摘要，内联数据以其 SHA-256 计入，思考签名不计入
func assistantHistoryDigest(contents []Content) string {
	digest := sha256.New()
	for _, content := range contents {
		writeAssistantHistoryContent(digest, content)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// assistantSearchHistory 按 API key、前序对话摘要与回复正文缓存 search_web 结果
// 采用 FIFO 淘汰（上限 assistantSearchHistoryLimit），mu 保护 entries 与 order，并发安全
// 同一 key 回传同一对话与回复时补回历史
type assistantSearchHistory struct {
	mu      sync.Mutex
	entries map[assistantSearchKey][]string
	order   []assistantSearchKey
}

// store 保存 API key、之前的对话与回复正文对应的 search_web 结果，超过上限时丢弃最早的回复
func (history *assistantSearchHistory) store(apiKey string, digest string, answer string, searches []string) {
	key := assistantSearchKey{apiKey: apiKey, history: digest, answer: strings.TrimSpace(answer)}
	if key.answer == "" || len(searches) == 0 {
		return
	}
	history.mu.Lock()
	defer history.mu.Unlock()
	if _, exists := history.entries[key]; !exists {
		history.order = append(history.order, key)
	}
	history.entries[key] = searches
	if len(history.order) > assistantSearchHistoryLimit {
		delete(history.entries, history.order[0])
		history.order = history.order[1:]
	}
}

// restore 在同一 API key 下之前的对话与正文都和保存的回复相同的模型轮开头补回该轮的 search_web 结果
func (history *assistantSearchHistory) restore(apiKey string, contents []Content) []Content {
	history.mu.Lock()
	empty := len(history.entries) == 0
	history.mu.Unlock()
	if empty {
		return contents
	}
	var restored []Content
	digest := sha256.New()
	var sum [sha256.Size]byte
	for index, content := range contents {
		if content.Role == RoleAssistant {
			var answer strings.Builder
			for _, part := range content.Parts {
				if !part.Thought {
					answer.WriteString(part.Text)
				}
			}
			if trimmed := strings.TrimSpace(answer.String()); trimmed != "" {
				key := assistantSearchKey{
					apiKey:  apiKey,
					history: hex.EncodeToString(digest.Sum(sum[:0])),
					answer:  trimmed,
				}
				history.mu.Lock()
				searches := history.entries[key]
				history.mu.Unlock()
				if len(searches) > 0 {
					if restored == nil {
						restored = slices.Clone(contents)
					}
					parts := make([]Part, 0, len(searches)+len(content.Parts))
					for _, search := range searches {
						parts = append(parts, Part{Text: search})
					}
					restored[index].Parts = append(parts, content.Parts...)
				}
			}
		}
		writeAssistantHistoryContent(digest, content)
	}
	if restored == nil {
		return contents
	}
	return restored
}

// assistantAttachmentExtensions 是写代码助手附件文件名按 MIME 取的扩展名，官网上传时保留文件的扩展名
var assistantAttachmentExtensions = map[string]string{
	"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif", "image/heic": ".heic", "image/heif": ".heif",
	"application/pdf": ".pdf", "application/json": ".json", "text/plain": ".txt", "text/markdown": ".md", "text/csv": ".csv", "text/html": ".html",
	"audio/mpeg": ".mp3", "audio/wav": ".wav", "audio/ogg": ".ogg", "audio/flac": ".flac", "audio/aac": ".aac",
	"video/mp4": ".mp4", "video/webm": ".webm", "video/quicktime": ".mov",
}

// uploadAssistantAttachments 把对话轮中的内联附件上传为写代码助手的附件引用
func (c *Client) uploadAssistantAttachments(ctx context.Context, accountID string, contents []Content) ([]Content, error) {
	rewritten := make([]Content, len(contents))
	count := 0
	for index, content := range contents {
		parts := slices.Clone(content.Parts)
		for partIndex := range parts {
			blob := parts[partIndex].InlineData
			if blob == nil {
				continue
			}
			uploader, ok := c.transport.(AssistantUploader)
			if !ok {
				return nil, fmt.Errorf("AI Studio transport 不支持写代码助手附件上传")
			}
			count++
			rawBlob := *blob
			rawBlob.Data = blob.Bytes()
			path, err := uploader.UploadAssistantFile(ctx, accountID, rawBlob)
			if err != nil {
				return nil, fmt.Errorf("上传写代码助手附件 %d: %w", count, err)
			}
			parts[partIndex].InlineData = nil
			parts[partIndex].Upload = &UploadRef{MIME: blob.MIME, Path: path, Name: fmt.Sprintf("attachment-%d%s", count, assistantAttachmentExtensions[blob.MIME]), Size: int64(len(rawBlob.Data))}
		}
		rewritten[index] = Content{Role: content.Role, Parts: parts}
	}
	return rewritten, nil
}

// assistantCleanup 在任务流关闭后收尾：保存或放弃 trajectory 续接点，后台取消未完成任务、发 Log 与后置伴随请求，最终归还租约
// once 保证收尾只执行一次；completed/record/history 使用原子字段供流读取协程与收尾协程无锁交接
type assistantCleanup struct {
	client *Client
	// ctx 是不随请求取消、带有账户租约的请求上下文
	ctx       context.Context
	lease     *AccountLease
	agency    bool
	startedAt time.Time
	turn      assistantTurn
	// runMu 保护本轮任务的运行标识、legacy 任务 ID、trajectory、游标、取消步骤号与首字/错误记录
	runMu         sync.Mutex
	started       bool
	runID         string
	legacyTask    string
	trajectory    string
	cursor        int64
	interactionID string
	cancelStep    *int64
	firstEvent    time.Duration
	errMsg        string
	completed     atomic.Bool
	// record 是本轮回复完整结束后 trajectory 的续接位置
	record atomic.Pointer[assistantTrajectory]
	// history 是本轮回复完整结束后包含回复的对话
	history atomic.Pointer[[]Content]
	release func() error
	once    sync.Once
}

// beginRun 记录最新一次 agency StreamRunAgentTask 调用的标识与初始目标
func (cleanup *assistantCleanup) beginRun(runID string, target assistantTarget) {
	cleanup.runMu.Lock()
	defer cleanup.runMu.Unlock()
	cleanup.started = true
	cleanup.runID = runID
	cleanup.legacyTask = ""
	if target.trajectory != "" {
		cleanup.trajectory = target.trajectory
	}
	if !target.fresh && target.cursor > cleanup.cursor {
		cleanup.cursor = target.cursor
	}
	if !target.fresh && target.interactionID != "" {
		cleanup.interactionID = target.interactionID
	}
	cleanup.cancelStep = nil
}

// beginLegacyRun 记录最新一次 legacy CodeAssistantOffline 调用的标识、任务 ID 与 trajectory
func (cleanup *assistantCleanup) beginLegacyRun(runID string, gen assistantGeneration) {
	cleanup.runMu.Lock()
	defer cleanup.runMu.Unlock()
	cleanup.started = gen.task != ""
	cleanup.runID = runID
	cleanup.legacyTask = gen.task
	if gen.trajectory != "" {
		cleanup.trajectory = gen.trajectory
	}
	cleanup.cancelStep = nil
}

// markFirstEvent 记录本轮首个解码事件到达的耗时（仅记录第一次）
func (cleanup *assistantCleanup) markFirstEvent() {
	cleanup.runMu.Lock()
	if cleanup.firstEvent == 0 {
		cleanup.firstEvent = max(time.Since(cleanup.startedAt), time.Millisecond)
	}
	cleanup.runMu.Unlock()
}

// setError 记录本轮失败原因，供 MakerSuiteService/Log 闭环上报
func (cleanup *assistantCleanup) setError(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	var failure *RPCError
	if errors.As(err, &failure) && failure.Message != "" {
		msg = failure.Message
	}
	cleanup.runMu.Lock()
	cleanup.errMsg = msg
	cleanup.runMu.Unlock()
}

// updateMeta 在流解码收到 trajectory、游标、交互 ID 或取消步骤号时同步更新运行态
func (cleanup *assistantCleanup) updateMeta(trajectory string, cursor int64, interactionID string, cancelStep *int64) {
	cleanup.runMu.Lock()
	defer cleanup.runMu.Unlock()
	if trajectory != "" {
		cleanup.trajectory = trajectory
	}
	if cursor > cleanup.cursor {
		cleanup.cursor = cursor
	}
	if interactionID != "" {
		cleanup.interactionID = interactionID
	}
	if cancelStep != nil {
		step := *cancelStep
		cleanup.cancelStep = &step
	}
}

// snapshotResume 返回重连或续接所需的 runID、trajectory、游标与交互 ID
func (cleanup *assistantCleanup) snapshotResume() (string, string, int64, string) {
	cleanup.runMu.Lock()
	defer cleanup.runMu.Unlock()
	return cleanup.runID, cleanup.trajectory, cleanup.cursor, cleanup.interactionID
}

// assistantRunSnapshot 是一轮运行在某一时刻的状态
type assistantRunSnapshot struct {
	// started 表示任务已启动
	started    bool
	runID      string
	legacyTask string
	trajectory string
	// cancelStep 是取消时回滚到的步骤号
	cancelStep *int64
	firstEvent time.Duration
	errMsg     string
}

// snapshotCancel 返回取消与结束上报所需的运行状态
func (cleanup *assistantCleanup) snapshotCancel() assistantRunSnapshot {
	cleanup.runMu.Lock()
	defer cleanup.runMu.Unlock()
	var step *int64
	if cleanup.cancelStep != nil {
		value := *cleanup.cancelStep
		step = &value
	}
	return assistantRunSnapshot{
		started: cleanup.started, runID: cleanup.runID, legacyTask: cleanup.legacyTask, trajectory: cleanup.trajectory,
		cancelStep: step, firstEvent: cleanup.firstEvent, errMsg: cleanup.errMsg,
	}
}

// cancel 按 docs/build.md「取消」取消运行中的任务：agency 发 CancelAgentTask + ListAppletSecrets，
// legacy 发 CancelCodeAssistantOfflineGeneration；上游返回 FAILED_PRECONDITION(9) 或 NOT_FOUND(5) 视为已停止
func (cleanup *assistantCleanup) cancel(ctx context.Context) error {
	run := cleanup.snapshotCancel()
	accountID := cleanup.lease.Account().ID
	if !cleanup.agency {
		if run.legacyTask == "" {
			return nil
		}
		body, _ := json.Marshal([]any{run.legacyTask, cleanup.turn.target.applet})
		response, err := cleanup.client.do(ctx, assistantLegacyCancelMethod, accountID, "", body, false)
		if err == nil {
			_, err = io.Copy(io.Discard, response.Body)
			err = errors.Join(err, response.Body.Close())
		}
		if failure := (*RPCError)(nil); errors.As(err, &failure) && failure.Code == 9 {
			return nil
		}
		return err
	}
	if run.trajectory == "" {
		return nil
	}
	payload := []any{cleanup.turn.target.applet, run.trajectory}
	if run.cancelStep != nil {
		payload = append(payload, *run.cancelStep)
	}
	body, _ := json.Marshal(payload)
	rpc := newRPCRequest(assistantCancelMethod, accountID, "", body, false)
	rpc.URL = appletGenerationRPCBase + assistantCancelMethod
	rpc.Header.Set("Priority", "u=0")
	cleanup.client.applyAssistantBenefitTier(accountID, rpc.Header)
	response, err := cleanup.client.send(ctx, rpc)
	if err == nil {
		_, err = io.Copy(io.Discard, response.Body)
		err = errors.Join(err, response.Body.Close())
	}
	cleanup.client.listAssistantSecrets(ctx, accountID, cleanup.turn.target.applet)
	if failure := (*RPCError)(nil); errors.As(err, &failure) && (failure.Code == 9 || failure.Code == 5) {
		return nil
	}
	return err
}

// run 执行一次性清理：先更新续接点，再以独立期限（assistantCleanupTimeout）在后台执行取消、Log 与伴随请求并归还租约
// 仅剩后置伴随请求时立即释放账户 -build 占用，允许接下一轮请求
func (cleanup *assistantCleanup) run() {
	cleanup.once.Do(func() {
		accountID := cleanup.lease.Account().ID
		run := cleanup.snapshotCancel()
		started, runID, firstEvent, errMsg := run.started, run.runID, run.firstEvent, run.errMsg
		total := time.Since(cleanup.startedAt)
		record := cleanup.record.Load()
		var err error
		switch {
		case record != nil:
			err = cleanup.lease.storeAssistantTrajectory(cleanup.turn.target.applet, *record)
		case started && cleanup.turn.previous != "":
			err = cleanup.lease.dropAssistantTrajectory(cleanup.turn.previous)
		}
		if err != nil {
			slog.Warn("保存 Build 写代码助手续接位置失败", "account", accountID, "error", err)
		}
		hasCancelTarget := run.trajectory != ""
		if !cleanup.agency {
			hasCancelTarget = run.legacyTask != ""
		}
		cancel := started && hasCancelTarget && !cleanup.completed.Load()
		shouldLog := runID != "" && cleanup.turn.target.applet != ""
		if record == nil && !cancel && !shouldLog {
			cleanup.finish()
			return
		}
		ctx, stop := context.WithTimeout(cleanup.ctx, assistantCleanupTimeout)
		var prevPost, thisPost *assistantPostTurn
		if !cancel {
			prevPost, thisPost = cleanup.client.assistants.startPostTurn(accountID, stop)
			cleanup.lease.finishAssistantGeneration()
		}
		go func() {
			defer cleanup.finish()
			defer stop()
			if thisPost != nil {
				defer cleanup.client.assistants.finishPostTurn(accountID, thisPost)
				if prevPost != nil {
					<-prevPost.done
				}
			}
			if !cancel {
				defer afterServiceStop(ctx, stop)()
				if shouldLog {
					cleanup.client.logAssistantTurn(ctx, accountID, cleanup.turn.target, runID, cleanup.turn.request.Contents, firstEvent, total, errMsg)
				}
				if record != nil {
					cleanup.client.afterAssistantTurn(ctx, accountID, cleanup.turn.request.Model, cleanup.turn.target, *cleanup.history.Load())
				}
				return
			}
			if err := cleanup.cancel(ctx); err != nil {
				method := assistantCancelMethod
				if !cleanup.agency {
					method = assistantLegacyCancelMethod
				}
				slog.Warn("Build 写代码助手取消任务失败", "account", accountID, "method", method, "applet", cleanup.turn.target.applet, "error", err)
			}
			if shouldLog {
				cleanup.client.logAssistantTurn(ctx, accountID, cleanup.turn.target, runID, cleanup.turn.request.Contents, firstEvent, total, "")
			}
		}()
	})
}

// finish 归还请求开始时保留的账户租约
func (cleanup *assistantCleanup) finish() {
	if err := cleanup.release(); err != nil {
		slog.Warn("账户租约释放失败", "account", cleanup.lease.Account().ID, "error", err)
	}
}

// assistantStreamBody 在任务流关闭时触发清理
type assistantStreamBody struct {
	io.ReadCloser
	cleanup *assistantCleanup
}

func (body *assistantStreamBody) Close() error {
	err := body.ReadCloser.Close()
	body.cleanup.run()
	return err
}
