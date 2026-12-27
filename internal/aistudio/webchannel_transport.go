package aistudio

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func (s *BidiSession) awaitSetup(ctx context.Context) error {
	pending := make([]BidiEvent, 0, 4)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-s.wireEvents:
			if !ok {
				return errBidiWebChannelClosed
			}
			pending = append(pending, event)
			switch event.Kind {
			case BidiEventSetupComplete:
				go s.forwardEvents(pending)
				s.forwarding <- true
				return nil
			case BidiEventError:
				return event.Err
			case BidiEventClosed:
				return errBidiWebChannelClosed
			}
		}
	}
}

func (s *BidiSession) forwardEvents(pending []BidiEvent) {
	defer close(s.forwardDone)
	defer close(s.events)
	for _, event := range pending {
		if !s.forwardEvent(event) {
			return
		}
	}
	if s.interaction {
		s.forwardInteractionEvents()
		return
	}
	for event := range s.wireEvents {
		if !s.forwardEvent(event) {
			return
		}
	}
}

func (s *BidiSession) disableEventForwarding() {
	select {
	case s.forwarding <- false:
	default:
	}
}

func (s *BidiSession) forwardEvent(event BidiEvent) bool {
	if event.ToolCall != nil {
		s.stateMu.Lock()
		orig, ok := s.functionNamesToOrig[event.ToolCall.Name]
		s.stateMu.Unlock()
		if ok {
			call := *event.ToolCall
			call.Name = orig
			event.ToolCall = &call
		}
	}
	select {
	case s.events <- event:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// post 向 WebChannel 发送一次表单请求并合并响应 Cookie，返回响应头与正文，stage 是错误说明中的步骤名
func (s *BidiSession) post(ctx context.Context, stage string, query url.Values, form string) (http.Header, []byte, error) {
	requestURL := s.webChannelURL() + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, strings.NewReader(form))
	if err != nil {
		return nil, nil, fmt.Errorf("创建 bidi WebChannel %s: %w", stage, err)
	}
	request.Header = s.cloneHeaders()
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := sendHTTP(s.client, request)
	if err != nil {
		return nil, nil, fmt.Errorf("执行 bidi WebChannel %s: %w", stage, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("读取 bidi WebChannel %s: %w", stage, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, nil, DecodeRPCError("BidiGenerateContent", response.StatusCode, body)
	}
	return response.Header, body, s.mergeCookies(response, requestURL)
}

// handshake 执行 WebChannel 初始化握手（POST count=0），获取 gsessionid 与 SID 并递增 rid
func (s *BidiSession) handshake(ctx context.Context, protocolHeaders http.Header) error {
	query := url.Values{
		"VER":               []string{"8"},
		"RID":               []string{strconv.FormatInt(s.rid, 10)},
		"CVER":              []string{"22"},
		"X-HTTP-Session-Id": []string{"gsessionid"},
		"$httpHeaders":      []string{webChannelAuthHeaders(protocolHeaders)},
		"zx":                []string{newWebChannelZX()},
		"t":                 []string{"1"},
	}
	header, body, err := s.post(ctx, "handshake", query, "count=0")
	if err != nil {
		return err
	}
	s.gsessionID = strings.TrimSpace(header.Get("X-HTTP-Session-Id"))
	if s.gsessionID == "" {
		return fmt.Errorf("bidi WebChannel handshake 缺少 gsessionid")
	}
	sid, err := parseWebChannelHandshake(bytes.NewReader(body))
	if err != nil {
		return err
	}
	s.sid = sid
	s.rid++
	return nil
}

// sendProtected 为客户端消息在 proofAt 处写入 fresh proof 后排入前向通道
// 页面提示词在 Playground 通道为 binding，在 Build 通道为消息用户文本 text
func (s *BidiSession) sendProtected(ctx context.Context, body []byte, proofAt int, binding string, text string, qualifies bool, wait bool) error {
	page := binding
	if s.buildPath != "" {
		page = text
	}
	return s.sendProtectedPage(ctx, body, proofAt, binding, page, qualifies, wait)
}

func (s *BidiSession) sendProtectedPage(ctx context.Context, body []byte, proofAt int, binding string, page string, qualifies bool, wait bool) error {
	requestCtx, cancel := context.WithCancel(ctx)
	stopSession := context.AfterFunc(s.ctx, cancel)
	defer func() {
		stopSession()
		cancel()
	}()
	prepared, err := s.worker.Prepare(requestCtx, ProtectedRequest{
		URL: s.webChannelURL(), Headers: http.Header{"Content-Type": []string{JSONProtobufContentType}},
		Body: body, ProofAt: proofAt, Prompt: binding, PagePrompt: page,
	})
	if err != nil {
		return fmt.Errorf("准备 bidi fresh WAA proof: %w", err)
	}
	return s.enqueueMessage(requestCtx, prepared.Payload(), qualifies, wait)
}

// enqueueMessages 按顺序排入不带 proof 的多条消息并等待全部送达，qualifies 记在最后一条
func (s *BidiSession) enqueueMessages(ctx context.Context, messages [][]byte, qualifies bool) error {
	for index, message := range messages {
		if err := s.enqueueMessage(ctx, message, qualifies && index == len(messages)-1, true); err != nil {
			return err
		}
	}
	return nil
}

// enqueueMessage 按调用顺序把消息交给前向通道，wait 为 true 时等待该消息的 ACK
func (s *BidiSession) enqueueMessage(ctx context.Context, payload []byte, qualifies bool, wait bool) error {
	s.outboxOnce.Do(func() {
		s.outboxWake = make(chan struct{}, 1)
		go s.runForwardChannel()
	})
	entry := bidiOutgoing{payload: payload, qualifies: qualifies}
	if wait {
		entry.done = make(chan error, 1)
	}
	s.outboxMu.Lock()
	if s.outboxErr != nil {
		err := s.outboxErr
		s.outboxMu.Unlock()
		return err
	}
	s.outbox = append(s.outbox, entry)
	s.outboxMu.Unlock()
	select {
	case s.outboxWake <- struct{}{}:
	default:
	}
	if !wait {
		return nil
	}
	select {
	case err := <-entry.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runForwardChannel 像官网 WebChannel 一样把排队消息合并为多条 req 的 POST 发送
func (s *BidiSession) runForwardChannel() {
	for {
		select {
		case <-s.ctx.Done():
			s.failOutbox(s.ctx.Err())
			return
		case <-s.outboxWake:
		}
		for {
			s.outboxMu.Lock()
			count := min(len(s.outbox), bidiForwardBatchLimit)
			batch := append([]bidiOutgoing(nil), s.outbox[:count]...)
			s.outbox = s.outbox[count:]
			s.outboxMu.Unlock()
			if count == 0 {
				break
			}
			err := s.postBatch(s.ctx, batch)
			for _, entry := range batch {
				if entry.done != nil {
					entry.done <- err
				}
			}
			if err != nil {
				s.failOutbox(err)
				return
			}
		}
	}
}

// failOutbox 让尚未发送与后续排队的消息返回前向通道错误
func (s *BidiSession) failOutbox(err error) {
	s.outboxMu.Lock()
	pending := s.outbox
	s.outbox = nil
	if s.outboxErr == nil {
		s.outboxErr = err
	}
	s.outboxMu.Unlock()
	for _, entry := range pending {
		if entry.done != nil {
			entry.done <- err
		}
	}
}

// postBatch 在 sendMu 下串行发送一批前向消息（req0..reqN），ACK 成功后递增 rid 与 offset
// 若任一步骤失败，回滚本批登记的资格计数，不推进 rid 与 offset
func (s *BidiSession) postBatch(ctx context.Context, batch []bidiOutgoing) (resultErr error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	qualifying := 0
	for _, entry := range batch {
		if entry.qualifies {
			s.beginQualificationAttempt()
			qualifying++
		}
	}
	defer func() {
		if resultErr != nil {
			for range qualifying {
				s.rollbackQualificationAttempt()
			}
		}
	}()
	requestCtx, cancel := context.WithCancel(ctx)
	stopSession := context.AfterFunc(s.ctx, cancel)
	defer func() {
		stopSession()
		cancel()
	}()
	s.stateMu.Lock()
	aid := s.aid
	rid := s.rid
	offset := s.offset
	s.stateMu.Unlock()
	query := url.Values{
		"VER":        []string{"8"},
		"gsessionid": []string{s.gsessionID},
		"SID":        []string{s.sid},
		"RID":        []string{strconv.FormatInt(rid, 10)},
		"AID":        []string{strconv.FormatInt(aid, 10)},
		"zx":         []string{newWebChannelZX()},
		"t":          []string{"1"},
	}
	var form strings.Builder
	form.WriteString("count=" + strconv.Itoa(len(batch)) + "&ofs=" + strconv.FormatInt(offset, 10))
	for index, entry := range batch {
		form.WriteString("&req" + strconv.Itoa(index) + "___data__=" + url.QueryEscape(string(entry.payload)))
	}
	_, body, err := s.post(requestCtx, "message", query, form.String())
	if err != nil {
		return err
	}
	if err := parseWebChannelACK(bytes.NewReader(body)); err != nil {
		return err
	}
	s.stateMu.Lock()
	s.rid++
	s.offset += int64(len(batch))
	s.stateMu.Unlock()
	return nil
}

// runBackchannel 持续维持下行长轮询，建连后遇网络错误退避 250ms 以最新 aid 续连
// 退出时按序关闭 wireEvents、等待转发结束、取消会话上下文、释放账户租约并关闭 done
func (s *BidiSession) runBackchannel(ready chan<- error) {
	established := false
	readyOnce := sync.Once{}
	reportReady := func(err error) {
		readyOnce.Do(func() {
			if err == nil {
				established = true
			}
			ready <- err
			close(ready)
		})
	}
	var streamErr error
	terminalEvent := false
	defer func() {
		readyErr := streamErr
		if readyErr == nil && s.ctx.Err() != nil {
			readyErr = s.ctx.Err()
		}
		reportReady(readyErr)
		if streamErr != nil && s.ctx.Err() == nil {
			s.emit(BidiEvent{Kind: BidiEventError, Err: streamErr})
		}
		if s.ctx.Err() == nil && !terminalEvent {
			s.emit(BidiEvent{Kind: BidiEventClosed})
		}
		close(s.wireEvents)
		if <-s.forwarding {
			<-s.forwardDone
		} else {
			close(s.events)
			close(s.forwardDone)
		}
		s.cancel()
		if s.release != nil {
			s.releaseMu.Lock()
			s.releaseErr = s.release()
			s.releaseMu.Unlock()
		}
		close(s.done)
	}()
	first := true
	for s.ctx.Err() == nil {
		_, err := s.readBackchannel(first, reportReady)
		first = false
		if err != nil {
			if errors.Is(err, errBidiWebChannelClosed) {
				terminalEvent = true
				return
			}
			if s.ctx.Err() != nil {
				return
			}
			var networkErr *bidiBackchannelNetworkError
			if established && errors.As(err, &networkErr) {
				timer := time.NewTimer(250 * time.Millisecond)
				select {
				case <-timer.C:
				case <-s.ctx.Done():
					timer.Stop()
					return
				}
				timer.Stop()
				continue
			}
			streamErr = err
			return
		}
	}
}

func (s *BidiSession) readBackchannel(first bool, ready func(error)) (int, error) {
	s.stateMu.Lock()
	aid := s.aid
	s.stateMu.Unlock()
	query := url.Values{
		"gsessionid": []string{s.gsessionID},
		"VER":        []string{"8"},
		"RID":        []string{"rpc"},
		"SID":        []string{s.sid},
		"AID":        []string{strconv.FormatInt(aid, 10)},
		"CI":         []string{"0"},
		"TYPE":       []string{"xmlhttp"},
		"zx":         []string{newWebChannelZX()},
		"t":          []string{"1"},
	}
	requestURL := s.webChannelURL() + "?" + query.Encode()
	request, err := http.NewRequestWithContext(s.ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return 0, fmt.Errorf("创建 bidi WebChannel backchannel: %w", err)
	}
	request.Header = s.cloneHeaders()
	response, err := sendHTTP(s.client, request)
	if err != nil {
		if first {
			ready(err)
		}
		return 0, &bidiBackchannelNetworkError{err: fmt.Errorf("执行 bidi WebChannel backchannel: %w", err)}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(response.Body)
		if readErr != nil {
			return 0, readErr
		}
		return 0, DecodeRPCError("BidiGenerateContent", response.StatusCode, body)
	}
	if err := s.mergeCookies(response, requestURL); err != nil {
		return 0, err
	}
	if first {
		ready(nil)
	}
	parsed := 0
	err = readWebChannelFrames(bidiBackchannelReader{source: response.Body}, func(frame json.RawMessage) error {
		count, frameErr := s.consumeBackchannelFrame(frame)
		parsed += count
		return frameErr
	})
	if errors.Is(err, io.EOF) {
		err = nil
	} else if errors.Is(err, io.ErrUnexpectedEOF) {
		err = &bidiBackchannelNetworkError{err: err}
	}
	return parsed, err
}

// bidiBackchannelReader 把 backchannel 响应体的非 EOF 读取错误标为可重连网络错误，帧格式与协议解析错误保持原样
type bidiBackchannelReader struct {
	source io.Reader
}

func (reader bidiBackchannelReader) Read(buffer []byte) (int, error) {
	count, err := reader.source.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return count, &bidiBackchannelNetworkError{err: err}
	}
	return count, err
}

// consumeBackchannelFrame 按序消费下行包 [[aid, payload], ...]
// 丢弃 aid <= s.aid 的重复包，仅在 payload 解码成功后推进 s.aid 以便重连重收未处理帧
func (s *BidiSession) consumeBackchannelFrame(raw json.RawMessage) (int, error) {
	envelopes, err := rawArray(raw, "$webchannel", raw)
	if err != nil {
		return 0, withBidiMethod(err)
	}
	parsed := 0
	for index, envelopeRaw := range envelopes {
		envelope, err := rawArray(envelopeRaw, fmt.Sprintf("$webchannel[%d]", index), raw)
		if err != nil {
			return parsed, withBidiMethod(err)
		}
		if len(envelope) < 2 {
			return parsed, &ProtocolEvidenceError{
				Method: "BidiGenerateContent", Path: fmt.Sprintf("$webchannel[%d]", index),
				Detail: "WebChannel envelope 字段不足", Raw: cloneRaw(envelopeRaw),
			}
		}
		aid, err := rawInt64(envelope[0], fmt.Sprintf("$webchannel[%d][0]", index), raw)
		if err != nil {
			return parsed, withBidiMethod(err)
		}
		s.stateMu.Lock()
		duplicate := aid <= s.aid
		s.stateMu.Unlock()
		if duplicate {
			continue
		}
		events, err := s.parsePayload(envelope[1])
		if err != nil {
			return parsed, err
		}
		s.stateMu.Lock()
		if aid > s.aid {
			s.aid = aid
		}
		s.stateMu.Unlock()
		parsed++
		for _, event := range events {
			s.recordScopedModelAccess(&event)
			if event.Kind == BidiEventSessionResumption {
				token := strings.TrimSpace(event.SessionToken)
				if token != "" {
					s.stateMu.Lock()
					previous := s.latestResumptionToken
					s.stateMu.Unlock()
					if token != previous {
						if err := s.lease.ReplaceResource(previous, token, "bidi-session"); err != nil {
							return parsed, fmt.Errorf("绑定 bidi 恢复令牌: %w", err)
						}
						s.stateMu.Lock()
						s.latestResumptionToken = token
						s.stateMu.Unlock()
					}
				}
			}
			if !s.emit(event) {
				return parsed, s.ctx.Err()
			}
			if event.Kind == BidiEventClosed || event.Kind == BidiEventError || event.Kind == BidiEventGoAway && event.TimeLeft == "0s" {
				return parsed, errBidiWebChannelClosed
			}
		}
	}
	return parsed, nil
}

func (s *BidiSession) recordScopedModelAccess(event *BidiEvent) {
	if event.Kind == BidiEventError {
		if cooldown, ok := QuotaCooldownForError(event.Err, time.Now()); ok {
			scope := s.modelAccessScope
			if scope == "" {
				scope = s.model
			}
			scope = s.lease.CooldownScope(scope)
			if cooldown.Global {
				scope = ""
			}
			checkedAt := s.finishQualificationAttempt(true)
			if _, _, err := s.lease.pool.MarkQuotaCooldownIfGeneration(s.accountID, scope, s.lease.ModelAccessGeneration(), checkedAt, cooldown); err != nil {
				event.Err = errors.Join(event.Err, err)
			} else {
				s.notifyModelAccessChanged()
			}
			return
		}
	}
	if s.modelAccessScope == "" {
		return
	}
	if event.Kind == BidiEventError && DefinitiveAuthenticationFailure(event.Err) {
		checkedAt := s.finishQualificationAttempt(true)
		if err := s.lease.confirmAuthenticationFailureAt(s.ctx, event.Err, checkedAt); err != nil {
			event.Err = errors.Join(event.Err, err)
		}
		return
	}
	if event.Kind != BidiEventTurnComplete {
		return
	}
	checkedAt := s.finishQualificationAttempt(false)
	if checkedAt.IsZero() {
		return
	}
	if err := s.lease.markAuthenticationValidAt(checkedAt); err != nil {
		slog.Error("Bidi 账户认证状态保存失败", "account", s.accountID, "error", err)
	}
	accountID := s.accountID
	accessScope := s.lease.CooldownScope(s.modelAccessScope)
	generation := s.lease.ModelAccessGeneration()
	go func() {
		changed, err := s.lease.pool.MarkModelAccessVerifiedIfGeneration(
			accountID, accessScope, generation, checkedAt,
		)
		if err != nil {
			slog.Error("Bidi 媒体资格保存失败", "account", accountID, "model", s.model, "error", err)
			return
		}
		if changed {
			s.notifyModelAccessChanged()
		}
	}()
}

// beginQualificationAttempt 登记当前双向轮次中的资格请求
func (s *BidiSession) beginQualificationAttempt() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.qualificationPending == 0 {
		s.qualificationCheckedAt = s.nextQualificationCheckedAtLocked()
	}
	s.qualificationPending++
}

// rollbackQualificationAttempt 撤销发送失败的资格请求
func (s *BidiSession) rollbackQualificationAttempt() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.qualificationPending == 0 {
		return
	}
	s.qualificationPending--
	if s.qualificationPending == 0 {
		s.qualificationCheckedAt = time.Time{}
	}
}

// finishQualificationAttempt 结束当前资格轮次并返回其顺序时间
func (s *BidiSession) finishQualificationAttempt(allowUnbound bool) time.Time {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.qualificationPending > 0 {
		checkedAt := s.qualificationCheckedAt
		s.qualificationPending = 0
		s.qualificationCheckedAt = time.Time{}
		return checkedAt
	}
	if allowUnbound {
		last := s.qualificationLastAt
		if leaseCheckedAt := s.lease.CheckedAt(); last.Before(leaseCheckedAt) {
			last = leaseCheckedAt
		}
		checkedAt := last.Add(time.Nanosecond)
		s.qualificationLastAt = checkedAt
		return checkedAt
	}
	return time.Time{}
}

// nextQualificationCheckedAtLocked 返回会话内严格递增的资格顺序时间，调用方持有 s.stateMu
func (s *BidiSession) nextQualificationCheckedAtLocked() time.Time {
	last := s.qualificationLastAt
	if leaseCheckedAt := s.lease.CheckedAt(); last.Before(leaseCheckedAt) {
		last = leaseCheckedAt
	}
	checkedAt := time.Now().UTC()
	if !checkedAt.After(last) {
		checkedAt = last.Add(time.Nanosecond)
	}
	s.qualificationLastAt = checkedAt
	return checkedAt
}

func (s *BidiSession) terminate() error {
	s.stateMu.Lock()
	rid := s.rid
	s.stateMu.Unlock()
	query := url.Values{
		"VER":        []string{"8"},
		"gsessionid": []string{s.gsessionID},
		"SID":        []string{s.sid},
		"RID":        []string{strconv.FormatInt(rid, 10)},
		"TYPE":       []string{"terminate"},
		"zx":         []string{newWebChannelZX()},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webChannelURL()+"?"+query.Encode(), nil)
	if err != nil {
		return fmt.Errorf("创建 bidi WebChannel terminate: %w", err)
	}
	request.Header = s.cloneHeaders()
	request.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	response, err := sendHTTP(s.client, request)
	if err != nil {
		return fmt.Errorf("执行 bidi WebChannel terminate: %w", err)
	}
	defer response.Body.Close()
	_, readErr := io.Copy(io.Discard, response.Body)
	return readErr
}

func (s *BidiSession) emit(event BidiEvent) bool {
	select {
	case s.wireEvents <- event:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *BidiSession) mergeCookies(response *http.Response, requestURL string) error {
	setCookies := response.Header.Values("Set-Cookie")
	if len(setCookies) == 0 {
		return nil
	}
	if err := s.lease.MergeSetCookieHeaders(setCookies, requestURL, time.Now()); err != nil {
		return fmt.Errorf("合并 bidi WebChannel Cookie: %w", err)
	}
	state, err := s.lease.ReloadStorageState()
	if err != nil {
		return fmt.Errorf("读取 bidi WebChannel Cookie: %w", err)
	}
	cookie, err := state.CookieHeader(s.webChannelURL(), time.Now())
	if err != nil {
		return fmt.Errorf("构造 bidi WebChannel Cookie: %w", err)
	}
	s.headerMu.Lock()
	s.headers.Set("Cookie", cookie)
	s.headerMu.Unlock()
	return nil
}

func (s *BidiSession) cloneHeaders() http.Header {
	s.headerMu.RLock()
	defer s.headerMu.RUnlock()
	return s.headers.Clone()
}

func webChannelHeaders(protocolHeaders http.Header) http.Header {
	headers := make(http.Header)
	for _, name := range []string{
		"Accept", "Accept-Language", "User-Agent", "Origin", "Referer", "Sec-Fetch-Dest", "Sec-Fetch-Mode", "Sec-Fetch-Site", "Cookie",
	} {
		for _, value := range protocolHeaders.Values(name) {
			headers.Add(name, value)
		}
	}
	return headers
}

func webChannelAuthHeaders(headers http.Header) string {
	return strings.Join([]string{
		"Authorization:" + headers.Get("Authorization"),
		"X-Goog-Api-Key:" + headers.Get("X-Goog-Api-Key"),
		"X-Goog-AuthUser:" + headers.Get("X-Goog-Authuser"),
		"X-WebChannel-Content-Type:" + JSONProtobufContentType,
	}, "\r\n") + "\r\n"
}

func parseWebChannelHandshake(source io.Reader) (string, error) {
	var frame json.RawMessage
	if err := readWebChannelFrames(source, func(raw json.RawMessage) error {
		if frame == nil {
			frame = cloneRaw(raw)
		}
		return nil
	}); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	root, err := rawArray(frame, "$handshake", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	if len(root) != 1 {
		return "", &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$handshake", Detail: "握手 envelope 数量无效", Raw: frame}
	}
	envelope, err := rawArray(root[0], "$handshake[0]", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	control, err := rawArray(rawAt(envelope, 1), "$handshake[0][1]", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	marker, err := rawString(rawAt(control, 0), "$handshake[0][1][0]", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	if marker != "c" {
		return "", &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$handshake[0][1][0]", Detail: "握手类型不是 c", Raw: frame}
	}
	sid, err := rawString(rawAt(control, 1), "$handshake[0][1][1]", frame)
	if err != nil || sid == "" {
		if err != nil {
			return "", withBidiMethod(err)
		}
		return "", &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$handshake[0][1][1]", Detail: "握手 SID 为空", Raw: frame}
	}
	return sid, nil
}

func parseWebChannelACK(source io.Reader) error {
	var frame json.RawMessage
	if err := readWebChannelFrames(source, func(raw json.RawMessage) error {
		if frame == nil {
			frame = cloneRaw(raw)
		}
		return nil
	}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	ack, err := rawArray(frame, "$ack", frame)
	if err != nil {
		return withBidiMethod(err)
	}
	if len(ack) != 3 {
		return &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$ack", Detail: "WebChannel ACK 字段数量无效", Raw: frame}
	}
	if _, err := rawInt64(ack[0], "$ack[0]", frame); err != nil {
		return withBidiMethod(err)
	}
	if _, err := rawInt64(ack[1], "$ack[1]", frame); err != nil {
		return withBidiMethod(err)
	}
	if _, err := rawInt64(ack[2], "$ack[2]", frame); err != nil {
		return withBidiMethod(err)
	}
	return nil
}

// readWebChannelFrames 解析 WebChannel 分帧流：每帧为 "<UTF-16 码元长度>\n<JSON>"
func readWebChannelFrames(source io.Reader, emit func(json.RawMessage) error) error {
	reader := bufio.NewReader(source)
	for {
		lengthLine, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		length, err := strconv.Atoi(strings.TrimSpace(lengthLine))
		if err != nil || length < 0 {
			return fmt.Errorf("bidi WebChannel frame 长度无效: %q", strings.TrimSpace(lengthLine))
		}
		frame, err := readUTF16Units(reader, length)
		if err != nil {
			return fmt.Errorf("读取 bidi WebChannel frame: %w", err)
		}
		if !json.Valid(frame) {
			return &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$webchannel", Detail: "frame 不是有效 JSON", Raw: cloneRaw(frame)}
		}
		if err := emit(frame); err != nil {
			return err
		}
	}
}

// readUTF16Units 读取 WebChannel 长度前缀所计的 UTF-16 码元数对应的 UTF-8 文本
func readUTF16Units(reader *bufio.Reader, units int) ([]byte, error) {
	frame := make([]byte, 0, units)
	for units > 0 {
		value, size, err := reader.ReadRune()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if value == utf8.RuneError && size == 1 {
			return nil, fmt.Errorf("bidi WebChannel frame 含无效 UTF-8")
		}
		frame = utf8.AppendRune(frame, value)
		units -= utf16.RuneLen(value)
	}
	if units < 0 {
		return nil, fmt.Errorf("bidi WebChannel frame 长度截断代理对")
	}
	return frame, nil
}

// newWebChannelRID 生成 [10000, 99999] 范围内的随机初始 RID
func newWebChannelRID() int64 {
	var raw [4]byte
	rand.Read(raw[:])
	return int64(binary.BigEndian.Uint32(raw[:])%90000) + 10000
}

func newWebChannelZX() string {
	var raw [8]byte
	rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
