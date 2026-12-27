package aistudio

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

func closedBefore(ctx context.Context, ready chan struct{}) bool {
	select {
	case <-ready:
		return true
	case <-ctx.Done():
		return false
	}
}

// driveDenied 判断页面载入时的 GenerateAccessToken 没有取得 Drive access token（账户未授权 Drive）
func (runtime *goWAARuntime) driveDenied(ctx context.Context) bool {
	return closedBefore(ctx, runtime.tokenReady) && runtime.accessToken == ""
}

// acknowledgedMedia 判断 GetUserPreferences 响应中是否已确认首次上传素材提示（0-based 下标 1 非空）
func acknowledgedMedia(preferences []byte) bool {
	var fields []json.RawMessage
	return json.Unmarshal(preferences, &fields) == nil && len(fields) > mediaDisclaimer.index && !isJSONNull(fields[mediaDisclaimer.index])
}

// beforeUpload 在上传附件前记录官网插入文件的界面操作，返回页面载入时取得的 access token
// 整组操作排入此前空闲区间，放不下时跳过并将步数计入 skippedInserts
// rerun 为真且本页面点过 Run 时跳过界面操作；需等待 GenerateAccessToken（及记录操作时的 GetUserPreferences）返回
// ctx 先结束、无令牌或令牌超过 pageTokenLifetime 时返回空串
func (runtime *goWAARuntime) beforeUpload(ctx context.Context, rerun bool) string {
	if !closedBefore(ctx, runtime.tokenReady) {
		return ""
	}
	if rerun && !runtime.pointer.Clicked().IsZero() {
		return runtime.pageToken()
	}
	if !closedBefore(ctx, runtime.preferencesReady) {
		return ""
	}
	runtime.recordInsert(ctx)
	return runtime.pageToken()
}

// recordInsert 把插入文件的界面操作排入此前空闲区间，放不下时跳过并将步数计入 skippedInserts；调用前 GetUserPreferences 已返回
func (runtime *goWAARuntime) recordInsert(ctx context.Context) {
	dialog := !runtime.mediaAcknowledged.Load() && !acknowledgedMedia(runtime.preferences)
	menu, picker := insertPause(), insertPause()
	var reading time.Duration
	steps := 2
	if dialog {
		reading, steps = insertPause(), 3
	}
	finished := time.Now()
	opened := finished.Add(-menu - picker - reading)
	if opened.Before(runtime.elements.lastRecorded()) {
		runtime.skippedInserts.Add(int64(steps))
		return
	}
	runtime.elements.insertClicked(opened)
	runtime.elements.insertClicked(opened.Add(menu))
	if dialog {
		runtime.mediaAcknowledged.Store(true)
		runtime.elements.disclaimer(opened.Add(menu+picker), finished)
		runtime.acknowledgeMedia(ctx, finished)
	}
}

// pageToken 返回页面载入时取得、仍在 pageTokenLifetime 内的 access token，没有时为空
func (runtime *goWAARuntime) pageToken() string {
	if time.Since(runtime.tokenAt) > pageTokenLifetime {
		return ""
	}
	return runtime.accessToken
}

// acknowledgeMedia 在后台以 Priority u=0 发出确认时刻为 confirmed 的 UpdateUserPreferences
func (runtime *goWAARuntime) acknowledgeMedia(ctx context.Context, confirmed time.Time) {
	headers, err := runtime.rpcHeaders(runtime.headers.Get("x-goog-api-key"))
	if err != nil {
		return
	}
	headers.Set("X-AIStudio-Visit-Id", runtime.headers.Get("x-aistudio-visit-id"))
	if extension := runtime.headers.Get("x-goog-ext-519733851-bin"); extension != "" {
		headers.Set("X-Goog-Ext-519733851-Bin", extension)
	}
	headers.Set("Priority", "u=0")
	body, _ := json.Marshal(disclaimerBody(mediaDisclaimer, confirmed))
	runtime.startBackground(ctx, func(bg context.Context) {
		runtime.drain(runtime.do(bg, http.MethodPost, makerSuiteRPCURL+"UpdateUserPreferences", body, headers))
	})
}

// uploaded 在附件上传后立即经 drive.count 为各附件并发发出单文件 CountTokens
// 仅对非 image/* Drive 文件登记到 attachedFiles 供发送后读缩略图；图片文件登记到 elements 供回答占位曝光 VE
func (runtime *goWAARuntime) uploaded(ctx context.Context, files []FileRef, drive pageDrive) {
	model := runtime.elements.pageModel()
	for _, file := range files {
		body, _ := json.Marshal([]any{model, nil, []any{model, []any{[]any{[]any{[]any{nil, nil, nil, nil, nil, []string{file.ID}}}, "user"}}}})
		runtime.countChip(ctx, body, drive.count)
		if strings.HasPrefix(strings.ToLower(file.MIME), "image/") {
			runtime.elements.recordImageFile(file.ID)
		} else {
			runtime.attachedFiles.Store(file.ID, drive)
		}
	}
}

// marshalInlineCountBody 单次预分配构造内联附件伴随 CountTokens 的请求正文，与 json.Marshal 逐字节一致
func marshalInlineCountBody(model string, file inlineFile) []byte {
	modelJSON, _ := json.Marshal(model)
	mimeJSON, _ := json.Marshal(file.blob.MIME)
	nameJSON, _ := json.Marshal(file.name)
	rawB64 := file.blob.RawBase64()
	var rawData []byte
	b64Len := len(rawB64)
	if b64Len == 0 {
		rawData = file.blob.Bytes()
		b64Len = base64.StdEncoding.EncodedLen(len(rawData))
	}
	// [model,null,[model,[[[[null,null,[mime,"<b64>",null,null,null,name]]],"user"]]]]
	buf := make([]byte, 0, 2*len(modelJSON)+len(mimeJSON)+len(nameJSON)+b64Len+48)
	buf = append(buf, '[')
	buf = append(buf, modelJSON...)
	buf = append(buf, `,null,[`...)
	buf = append(buf, modelJSON...)
	buf = append(buf, `,[[[[null,null,[`...)
	buf = append(buf, mimeJSON...)
	buf = append(buf, `,"`...)
	if len(rawB64) > 0 {
		buf = append(buf, rawB64...)
	} else if len(rawData) > 0 {
		start := len(buf)
		buf = buf[:start+b64Len]
		base64simd.Encode(buf[start:], rawData)
	}
	buf = append(buf, `",null,null,null,`...)
	buf = append(buf, nameJSON...)
	buf = append(buf, `]]],"user"]]]]`...)
	return buf
}

// marshalInlineCountParts 返回内联附件 CountTokens 的零拷贝分段正文；已编码 Base64 不足 4096 字节时返回 nil
func marshalInlineCountParts(model string, file inlineFile) [][]byte {
	rawB64 := file.blob.RawBase64()
	if len(rawB64) < 4096 {
		return nil
	}
	modelJSON, _ := json.Marshal(model)
	mimeJSON, _ := json.Marshal(file.blob.MIME)
	nameJSON, _ := json.Marshal(file.name)
	prefix := make([]byte, 0, 2*len(modelJSON)+len(mimeJSON)+32)
	prefix = append(prefix, '[')
	prefix = append(prefix, modelJSON...)
	prefix = append(prefix, `,null,[`...)
	prefix = append(prefix, modelJSON...)
	prefix = append(prefix, `,[[[[null,null,[`...)
	prefix = append(prefix, mimeJSON...)
	prefix = append(prefix, `,"`...)
	suffix := make([]byte, 0, len(nameJSON)+32)
	suffix = append(suffix, `",null,null,null,`...)
	suffix = append(suffix, nameJSON...)
	suffix = append(suffix, `]]],"user"]]]]`...)
	return [][]byte{prefix, rawB64, suffix}
}

// inlined 在附件内联时经 count 为每个附件并发发出只含该文件内联数据的 CountTokens
// rerun 为真且本页面点过 Run 时附件已在对话中，跳过发送
func (runtime *goWAARuntime) inlined(ctx context.Context, rerun bool, files []inlineFile, count func(context.Context, []byte) ([]byte, error)) {
	runtime.inlinedWith(ctx, rerun, files, count, nil)
}

// inlinedWith 与 inlined 相同；提供 countParts 且附件达分段阈值（4096 字节）时按分段零拷贝发送
func (runtime *goWAARuntime) inlinedWith(ctx context.Context, rerun bool, files []inlineFile, count func(context.Context, []byte) ([]byte, error), countParts func(context.Context, [][]byte) ([]byte, error)) {
	if rerun && !runtime.pointer.Clicked().IsZero() {
		return
	}
	model := runtime.elements.pageModel()
	for _, file := range files {
		file := file
		counted := runtime.elements.chipCounting()
		started := runtime.startBackground(ctx, func(bg context.Context) {
			tokens := 0
			var response []byte
			var err error
			if countParts != nil {
				if parts := marshalInlineCountParts(model, file); len(parts) > 0 {
					response, err = countParts(bg, parts)
				} else {
					response, err = count(bg, marshalInlineCountBody(model, file))
				}
			} else {
				response, err = count(bg, marshalInlineCountBody(model, file))
			}
			if err == nil {
				usage, _ := ParseTokenCount(bytes.NewReader(response))
				tokens = int(usage.InputTokens)
			}
			counted(tokens)
		})
		if !started {
			counted(0)
		}
	}
}

// countChip 在后台经 count 发出输入框单个附件的 CountTokens，仅随页面关闭取消
// 统计出的 token 数回填至 pageElements，计入带该附件的回答结束事件
func (runtime *goWAARuntime) countChip(ctx context.Context, body []byte, count func(context.Context, []byte) ([]byte, error)) {
	counted := runtime.elements.chipCounting()
	started := runtime.startBackground(ctx, func(bg context.Context) {
		tokens := 0
		if response, err := count(bg, body); err == nil {
			usage, _ := ParseTokenCount(bytes.NewReader(response))
			tokens = int(usage.InputTokens)
		}
		counted(tokens)
	})
	if !started {
		counted(0)
	}
}

// readAttachedMeta 在发出 GenerateContent 后 [700, 900) ms 经上传时登记的 pageDrive 读取末个 user 轮的非图片 Drive 附件
func (runtime *goWAARuntime) readAttachedMeta(ctx context.Context, body []byte, meta *GenerateBodyMeta) {
	var ids []string
	if meta != nil {
		ids = meta.LastUserFileIDs
	} else {
		ids = camoufoxnative.GenerateFiles(body)
	}
	for _, id := range ids {
		if drive, ok := runtime.attachedFiles.LoadAndDelete(id); ok {
			fileID := id
			target := drive.(pageDrive)
			runtime.afterBackground(ctx, 700*time.Millisecond+rand.N(200*time.Millisecond), func(bg context.Context) {
				target.read(bg, fileID)
			})
		}
	}
}

// welcomeSeen 判断 GetUserPreferences 响应 0-based 下标 11（field 12，欢迎对话框已看标记）是否为 1 或 true
