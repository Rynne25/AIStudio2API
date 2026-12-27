package api

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// responsesOutput 按事件生成顺序累积 Responses 输出项：思考为 reasoning 项，正文为 message 项，代码执行、搜索、图片与函数调用为各自的调用项
type responsesOutput struct {
	ctx       context.Context
	id        string
	request   responsesRequest
	tools     []responsesTool
	items     []map[string]any
	reasoning map[string]any
	message   map[string]any
	code      map[string]any
	texts     map[string]*strings.Builder
	starts    map[string]int
	queries   map[string]struct{}
	// search 是最后一个 search 动作，请求 include 来源时写入其后到达的搜索来源
	search map[string]any
	// pages 是已写出 open_page 动作的网址
	pages     map[string]struct{}
	text      int
	codes     int
	images    int
	searches  int
	gifFrames []aistudio.Blob
	citations []aistudio.Citation
	// mcpCalls 是等待结果的上游 MCP 工具调用
	mcpCalls map[string]aistudio.ServerToolStep
}

// itemID 返回新输出项的 ID：同类首项为前缀加响应 ID，之后的项再加序号
func (o *responsesOutput) itemID(prefix string) string {
	if !slices.ContainsFunc(o.items, func(item map[string]any) bool { return item["id"] == prefix+o.id }) {
		return prefix + o.id
	}
	return fmt.Sprintf("%s%s_%d", prefix, o.id, len(o.items))
}

// add 处理一个事件并返回本次新增的输出项：reasoning 与正文紧接同类项时并入，否则开新项
// 搜索调用或搜索结果中出现新查询，或读取到新网址时，新增 web_search_call 项
// textMedia 把音频等没有 Responses 输出项的生成媒体按 Chat 的方式写入媒体目录并换成 output_text 中的媒体链接
func (o *responsesOutput) textMedia(event aistudio.Event) (aistudio.Event, error) {
	if event.Kind != aistudio.EventMedia || event.InlineData == nil || strings.HasPrefix(event.InlineData.MIME, "image/") {
		return event, nil
	}
	if err := o.request.media.save(*event.InlineData); err != nil {
		return event, err
	}
	return aistudio.Event{Kind: aistudio.EventText, Text: o.request.media.markdown(event.Part)}, nil
}

func (o *responsesOutput) add(event aistudio.Event) ([]map[string]any, error) {
	event, err := o.textMedia(event)
	if err != nil {
		return nil, err
	}
	var added []map[string]any
	push := func(item map[string]any) {
		o.items = append(o.items, item)
		added = append(added, item)
	}
	isLast := func(item map[string]any) bool {
		return item != nil && o.items[len(o.items)-1]["id"] == item["id"]
	}
	write := func(item map[string]any, part map[string]any, text string) {
		builder := o.texts[item["id"].(string)]
		builder.WriteString(text)
		part["text"] = builder.String()
	}
	switch event.Kind {
	case aistudio.EventReasoning:
		if event.Text == "" {
			break
		}
		if !isLast(o.reasoning) {
			o.reasoning = map[string]any{"id": o.itemID("rs_"), "type": "reasoning", "status": "completed", "summary": []any{map[string]any{"type": "summary_text", "text": ""}}}
			o.texts[o.reasoning["id"].(string)] = &strings.Builder{}
			push(o.reasoning)
		}
		write(o.reasoning, o.reasoning["summary"].([]any)[0].(map[string]any), event.Text)
	case aistudio.EventText:
		if !isLast(o.message) {
			o.message = map[string]any{"id": o.itemID("msg_"), "type": "message", "status": "completed", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "", "annotations": []any{}, "logprobs": []any{}}}}
			o.texts[o.message["id"].(string)] = &strings.Builder{}
			o.starts[o.message["id"].(string)] = o.text
			push(o.message)
		}
		write(o.message, o.message["content"].([]any)[0].(map[string]any), event.Text)
		o.text += len(event.Text)
	case aistudio.EventToolCall:
		call := *event.FunctionCall
		if len(call.Arguments) == 0 {
			call.Arguments = json.RawMessage(`{}`)
		}
		if call.ThoughtSignature != "" && slices.Contains(o.request.Include, "reasoning.encrypted_content") {
			if len(o.items) > 0 && o.items[len(o.items)-1]["type"] == "reasoning" && o.items[len(o.items)-1]["encrypted_content"] == nil {
				o.items[len(o.items)-1]["encrypted_content"] = call.ThoughtSignature
			} else {
				push(map[string]any{"id": "rs_" + call.ID, "type": "reasoning", "status": "completed", "summary": []any{}, "encrypted_content": call.ThoughtSignature})
			}
		}
		push(responseFunctionCall(call, o.tools))
	case aistudio.EventMedia:
		if event.InlineData == nil {
			break
		}
		media := *event.InlineData
		if tool := imageGenerationTool(o.request.Tools); tool != nil && strings.HasPrefix(media.MIME, "image/") {
			if strings.EqualFold(tool.OutputFormat, "svg") {
				if !strings.EqualFold(media.MIME, "image/svg+xml") {
					break
				}
			} else if strings.EqualFold(tool.OutputFormat, "gif") {
				o.gifFrames = append(o.gifFrames, media)
				break
			} else {
				size, _ := openAIImageSize(tool.Size)
				format, compression, _ := openAIImageEncoding(tool.OutputFormat, tool.OutputCompression)
				converted, _, err := fitImage(media, size, format, compression)
				if err != nil {
					return nil, err
				}
				media = converted
			}
		}
		item, err := responseImageGenerationItem(o.id, o.images, media)
		if err != nil {
			return nil, err
		}
		o.images++
		push(item)
	case aistudio.EventExecutableCode:
		o.code = map[string]any{
			"id": fmt.Sprintf("ci_%s_%d", o.id, o.codes), "type": "code_interpreter_call",
			"status": "incomplete", "code": event.ExecutableCode.Code, "container_id": "aistudio", "outputs": nil,
		}
		o.codes++
		push(o.code)
	case aistudio.EventCodeExecutionResult:
		if o.code == nil {
			break
		}
		result := event.CodeExecutionResult
		status, logs := "completed", result.Output
		if result.Outcome != "OUTCOME_OK" {
			status = "failed"
			if logs != "" {
				logs = "stderr:\n" + logs
			}
		}
		o.code["status"] = status
		if logs != "" {
			o.code["outputs"] = []any{map[string]any{"type": "logs", "logs": logs}}
		}
		o.code = nil
	case aistudio.EventServerToolCall:
		step := event.ToolCall
		switch {
		case step.Type == mcpToolType:
			o.mcpCalls[step.ID] = *step
		case groundingToolTypes[step.Type] == "google_search" && responsesUsesWebSearch(o.request.Tools):
			o.addSearch(searchStepQueries(*step), nil, push)
		}
	case aistudio.EventServerToolResponse:
		step := event.ToolResponse
		call, ok := o.mcpCalls[step.ID]
		if !ok {
			break
		}
		delete(o.mcpCalls, step.ID)
		server, name := mcpToolName(call.Name)
		arguments := "{}"
		if len(call.Data) > 0 {
			arguments = string(call.Data)
		}
		item := map[string]any{
			"id": o.itemID("mcp_"), "type": "mcp_call", "status": "completed", "server_label": server, "name": name,
			"arguments": arguments, "output": mcpOutputText(step.Data), "error": nil, "approval_request_id": nil,
		}
		if failure := mcpCallError(step.Data); failure != nil {
			item["status"], item["output"], item["error"] = "failed", nil, failure
		}
		push(item)
	case aistudio.EventCitation:
		o.citations = append(o.citations, *event.Citation)
	case aistudio.EventGrounding:
		o.citations = append(o.citations, groundingCitations(*event.Grounding)...)
		for _, page := range event.Grounding.URLContext {
			if _, exists := o.pages[page.RetrievedURL]; exists {
				continue
			}
			o.pages[page.RetrievedURL] = struct{}{}
			status := "completed"
			if page.Status != "URL_RETRIEVAL_STATUS_SUCCESS" {
				status = "failed"
			}
			push(map[string]any{"id": fmt.Sprintf("ws_%s_%d", o.id, o.searches), "type": "web_search_call", "status": status, "action": map[string]any{"type": "open_page", "url": page.RetrievedURL}})
			o.searches++
		}
		if responsesUsesWebSearch(o.request.Tools) {
			o.addSearch(slices.Concat(event.Grounding.WebSearchQueries, event.Grounding.ImageSearchQueries), event.Grounding, push)
		}
	}
	return added, nil
}

// addSearch 为未出现过的查询新增 search 动作的 web_search_call 项，工具调用无查询时仍记入不带 queries 的动作
// grounding 返回的来源按 URL 去重后并入最后一个 search 动作
func (o *responsesOutput) addSearch(queries []string, grounding *aistudio.GroundingMetadata, push func(map[string]any)) {
	var fresh []any
	for _, query := range queries {
		if _, exists := o.queries[query]; !exists {
			o.queries[query] = struct{}{}
			fresh = append(fresh, query)
		}
	}
	if len(fresh) > 0 || grounding == nil && len(queries) == 0 {
		o.search = map[string]any{"type": "search"}
		if len(fresh) > 0 {
			o.search["query"], o.search["queries"] = fresh[0], fresh
		}
		push(map[string]any{"id": fmt.Sprintf("ws_%s_%d", o.id, o.searches), "type": "web_search_call", "status": "completed", "action": o.search})
		o.searches++
	}
	if grounding == nil || o.search == nil {
		return
	}
	sources, _ := o.search["sources"].([]map[string]any)
	if sources == nil {
		sources = []map[string]any{}
	}
	for _, source := range responseWebSearchSources(*grounding) {
		if !slices.ContainsFunc(sources, func(known map[string]any) bool { return known["url"] == source["url"] }) {
			sources = append(sources, source)
		}
	}
	o.search["sources"] = sources
}

func searchStepQueries(step aistudio.ServerToolStep) []string {
	var args struct {
		Queries []string `json:"queries"`
	}
	json.Unmarshal(step.Data, &args)
	return args.Queries
}

// flushGIF 在 output_format 为 gif 时把累积的一帧或多帧图片合成为一个 image_generation_call 项
func (o *responsesOutput) flushGIF() (map[string]any, error) {
	if len(o.gifFrames) == 0 {
		return nil, nil
	}
	frames := o.gifFrames
	o.gifFrames = nil
	tool := imageGenerationTool(o.request.Tools)
	var size image.Point
	requestedFrames, delayCS := 9, 20
	if tool != nil {
		size, _ = openAIImageSize(tool.Size)
		requestedFrames, delayCS, _ = openAIGIFOptions("image/gif", tool.FrameCount, tool.FrameDurationMs)
	}
	if len(frames) < requestedFrames {
		recordShortGIFFrames(o.ctx, requestedFrames, len(frames))
	}
	anim, _, err := encodeAnimatedGIF(frames, size, delayCS)
	if err != nil {
		return nil, err
	}
	item, err := responseImageGenerationItem(o.id, o.images, anim)
	if err != nil {
		return nil, err
	}
	o.images++
	o.items = append(o.items, item)
	return item, nil
}

// appendUserText 把附加指令写到最后一个 user 轮次末尾，不存在 user 轮次时追加一个 user 轮次
func appendUserText(contents *[]aistudio.Content, text string) {
	for i := len(*contents) - 1; i >= 0; i-- {
		if (*contents)[i].Role == aistudio.RoleUser {
			(*contents)[i].Parts = append((*contents)[i].Parts, aistudio.Part{Text: text})
			return
		}
	}
	*contents = append(*contents, aistudio.Content{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: text}}})
}

// annotate 写入并返回 message 项正文的 url_citation 注释
// 有区间的引用按全文字节区间归属并换算为字符下标，无区间的引用仅写入最后结束的 message 项
func (o *responsesOutput) annotate(message map[string]any, final bool) []any {
	part := message["content"].([]any)[0].(map[string]any)
	text := part["text"].(string)
	spans := []textSpan{{source: o.starts[message["id"].(string)], length: len(text)}}
	annotations := []any{}
	for _, citation := range o.citations {
		start, end, ok := 0, 0, final && citation.End == 0
		if citation.End > 0 {
			start, end, ok = spanCitation(text, spans, citation)
		}
		if ok {
			annotations = append(annotations, map[string]any{
				"type": "url_citation", "start_index": start, "end_index": end, "title": citation.Title, "url": citation.URL,
			})
		}
	}
	part["annotations"] = annotations
	return annotations
}

// responsesStreamWriter 把规范事件写成 Responses 流；w 为 nil 时只累积输出项供非流式响应复用
// 约束：除 sequence 可由心跳协程在 progressFrame 中递增外，其余字段仅由单写出协程访问
// 经 streamKeepalive 写出时由其 mu 保证帧顺序与 sequence_number 一致
type responsesStreamWriter struct {
	w        http.ResponseWriter
	sequence atomic.Int64
	id       string
	created  int64
	request  responsesRequest
	output   *responsesOutput
	open     []map[string]any
	code     map[string]any
	// searches 是请求 include 来源、来源尚未到达的 search 动作 web_search_call 项，收到 grounding 或生成结束时完成
	searches []map[string]any
	// prefix 是生成前得到的 compaction 项与批准后执行的 mcp_call 项，排在输出首位
	prefix  []map[string]any
	scratch []byte
}

func outputPrefix(compaction map[string]any, prepared responsesPreparation) []map[string]any {
	if compaction == nil {
		return prepared.approved
	}
	return append([]map[string]any{compaction}, prepared.approved...)
}

func newResponsesWriter(w http.ResponseWriter, id string, created int64, request responsesRequest) *responsesStreamWriter {
	tools := request.effectiveTools
	if tools == nil {
		tools, _ = responsesInputConfig(request.Tools, request.inputItems())
	}
	return &responsesStreamWriter{
		w: w, id: id, created: created, request: request,
		output: &responsesOutput{
			id: id, request: request, tools: tools, texts: make(map[string]*strings.Builder),
			starts: make(map[string]int), queries: make(map[string]struct{}), pages: make(map[string]struct{}), mcpCalls: make(map[string]aistudio.ServerToolStep),
		},
	}
}

func (s *server) streamResponses(w http.ResponseWriter, r *http.Request, request responsesRequest, prepared responsesPreparation, id string, created int64, events eventStream, compaction map[string]any) {
	stream, err := openStream(w, sseHeartbeat)
	defer stream.stop()
	if err != nil {
		return
	}
	if !events.hasFirst && AccessLogModelGroup(r.Context()) != "" {
		var waitErr error
		events, waitErr = waitFirstModelEvent(r.Context(), events)
		if waitErr != nil {
			if shouldWriteRequestError(r, waitErr) {
				writer := newResponsesWriter(stream, id, created, request)
				_ = writer.failed(waitErr)
			}
			return
		}
	}
	if events.hasFirst {
		request.Model = responseModel(r.Context(), request.Model, events.first.ProviderModel)
	}
	writer := newResponsesWriter(stream, id, created, request)
	writer.output.ctx = r.Context()
	if err := writer.emit("response.created", map[string]any{"response": responseShell(id, created, "in_progress", request)}); err != nil {
		return
	}
	if err := writer.emit("response.in_progress", map[string]any{"response": responseShell(id, created, "in_progress", request)}); err != nil {
		return
	}
	stream.setFrame(writer.progressFrame)
	_ = s.streamOutput(r.Context(), writer, prepared, events, compaction, func(err error) bool { return shouldWriteRequestError(r, err) })
}

// streamOutput 写出输出项事件与终止事件并保存最终响应，report 决定生成出错时是否写出 response.failed；返回生成或写出的错误
func (s *server) streamOutput(ctx context.Context, writer *responsesStreamWriter, prepared responsesPreparation, events eventStream, compaction map[string]any, report func(error) bool) error {
	writer.prefix = outputPrefix(compaction, prepared)
	for index, item := range writer.prefix {
		if item["type"] == "mcp_call" {
			if err := writer.mcpCall(item, index); err != nil {
				return err
			}
			continue
		}
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": item}); err != nil {
			return err
		}
		if err := writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": item}); err != nil {
			return err
		}
	}
	result, err := collectStreamEvents(ctx, events, writer.live, false)
	if err != nil {
		if report(err) {
			_ = writer.failed(err)
		}
		return err
	}
	completeErr := writer.complete(true)
	response := writer.response(result)
	if writer.request.storesResponse() {
		s.storeResponse(writer.id, writer.request, prepared, result, response)
	}
	if completeErr != nil {
		_ = writer.failed(completeErr)
		return completeErr
	}
	if err := writer.terminal(response); err != nil {
		_ = writer.failed(err)
		return err
	}
	return nil
}

// progressFrame 返回流静默时重发的 response.in_progress 帧，序号与其他事件连续递增，外壳不回显请求字段
func (writer *responsesStreamWriter) progressFrame() string {
	shell := responseShell(writer.id, writer.created, "in_progress", responsesRequest{Model: writer.request.Model})
	frame, _ := officialOrder("responses", map[string]any{"type": "response.in_progress", "sequence_number": writer.sequence.Add(1) - 1, "response": shell}).appendSSE(nil, "response.in_progress")
	return string(frame)
}

func (writer *responsesStreamWriter) emit(eventType string, payload map[string]any) error {
	if item, ok := payload["item"].(map[string]any); ok {
		payload["item"] = responseIncludeView(item, writer.request.Include)
	}
	if response, ok := payload["response"].(map[string]any); ok {
		payload["response"] = responseView(response, writer.request.Include)
	}
	payload["type"] = eventType
	if writer.w == nil {
		payload["sequence_number"] = writer.sequence.Add(1) - 1
		return nil
	}
	return writer.write(func(sequence int64) ([]byte, error) {
		payload["sequence_number"] = sequence
		return officialOrder("responses", payload).appendSSE(nil, eventType)
	})
}

// write 取下一个序号交给 build 生成帧并写出；流式响应在与心跳互斥的写锁内取号，序号的先后与写出的先后一致
func (writer *responsesStreamWriter) write(build func(sequence int64) ([]byte, error)) error {
	next := func() ([]byte, error) { return build(writer.sequence.Add(1) - 1) }
	if stream, ok := writer.w.(*streamKeepalive); ok {
		return stream.writeFrame(next)
	}
	frame, err := next()
	if err != nil {
		return err
	}
	return writeSSEFrame(writer.w, frame)
}

func (writer *responsesStreamWriter) textDelta(text string) error {
	return writer.deltaEvent("response.output_text.delta", writer.output.message, `,"content_index":0,"delta":`, text, `,"logprobs":[]`)
}

func (writer *responsesStreamWriter) reasoningDelta(text string) error {
	return writer.deltaEvent("response.reasoning_summary_text.delta", writer.output.reasoning, `,"summary_index":0,"delta":`, text, "")
}

// buildDeltaFrame 在 writer.scratch 上就地拼出增量 SSE 帧，返回切片在下一次调用前有效
func (writer *responsesStreamWriter) buildDeltaFrame(eventType, itemID string, outputIndex int64, field, text, tail string, sequence int64) []byte {
	frame := writer.scratch[:0]
	frame = append(frame, "event: "...)
	frame = append(frame, eventType...)
	frame = append(frame, "\ndata: {\"type\":\""...)
	frame = append(frame, eventType...)
	frame = append(frame, `","item_id":`...)
	frame = appendJSONString(frame, itemID)
	frame = strconv.AppendInt(append(frame, `,"output_index":`...), outputIndex, 10)
	frame = appendJSONString(append(frame, field...), text)
	frame = strconv.AppendInt(append(frame, `,"sequence_number":`...), sequence, 10)
	frame = append(frame, tail...)
	frame = append(frame, "}\n\n"...)
	writer.scratch = frame
	return frame
}

// deltaEvent 写出 item 的文本增量事件，字节与按官方字段顺序编码的同一事件相同；field 为 sequence_number 之前的字段，tail 为其后的字段
func (writer *responsesStreamWriter) deltaEvent(eventType string, item map[string]any, field, text, tail string) error {
	if writer.w == nil {
		writer.sequence.Add(1)
		return nil
	}
	itemID := item["id"].(string)
	outputIndex := int64(writer.index(item))
	return writer.write(func(sequence int64) ([]byte, error) {
		return writer.buildDeltaFrame(eventType, itemID, outputIndex, field, text, tail, sequence), nil
	})
}

func (writer *responsesStreamWriter) index(item map[string]any) int {
	return len(writer.prefix) + slices.IndexFunc(writer.output.items, func(candidate map[string]any) bool { return candidate["id"] == item["id"] })
}

func (writer *responsesStreamWriter) items() []any {
	output := make([]any, 0, len(writer.prefix)+len(writer.output.items))
	for _, item := range writer.prefix {
		output = append(output, item)
	}
	for _, item := range writer.output.items {
		output = append(output, item)
	}
	return output
}

// live 写出一个事件，新输出项开始前先完成仍打开的项，reasoning 与 message 项保持打开到下一个输出项或结束
func (writer *responsesStreamWriter) live(event aistudio.Event) error {
	event, err := writer.output.textMedia(event)
	if err != nil {
		return err
	}
	added, err := writer.output.add(event)
	if err != nil {
		return err
	}
	for _, item := range added {
		if err := writer.added(item); err != nil {
			return err
		}
	}
	switch event.Kind {
	case aistudio.EventReasoning:
		if event.Text == "" {
			return nil
		}
		return writer.reasoningDelta(event.Text)
	case aistudio.EventText:
		return writer.textDelta(event.Text)
	case aistudio.EventGrounding:
		return writer.finishSearches()
	case aistudio.EventCodeExecutionResult:
		if writer.code == nil || writer.output.code != nil {
			return nil
		}
		code := writer.code
		writer.code = nil
		index := writer.index(code)
		if err := writer.emit("response.code_interpreter_call.completed", map[string]any{"item_id": code["id"], "output_index": index}); err != nil {
			return err
		}
		return writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": code})
	}
	return nil
}

// added 先关闭此前打开的项再写出新项的 added 事件
// 非流式调用项与仅带签名的 reasoning 项立即写完至 done，代码执行项与待补来源的搜索项保持打开
func (writer *responsesStreamWriter) added(item map[string]any) error {
	if err := writer.complete(false); err != nil {
		return err
	}
	index := writer.index(item)
	switch {
	case item["type"] == "reasoning" && len(item["summary"].([]any)) > 0:
		pending := map[string]any{"id": item["id"], "type": "reasoning", "status": "in_progress", "summary": []any{}}
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": pending}); err != nil {
			return err
		}
		writer.open = append(writer.open, item)
		return writer.emit("response.reasoning_summary_part.added", map[string]any{
			"item_id": item["id"], "output_index": index, "summary_index": 0,
			"part": map[string]any{"type": "summary_text", "text": ""},
		})
	case item["type"] == "message":
		pending := map[string]any{"id": item["id"], "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": pending}); err != nil {
			return err
		}
		writer.open = append(writer.open, item)
		return writer.emit("response.content_part.added", map[string]any{
			"item_id": item["id"], "output_index": index, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}, "logprobs": []any{}},
		})
	case item["type"] == "reasoning":
		pending := maps.Clone(item)
		pending["status"] = "in_progress"
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": pending}); err != nil {
			return err
		}
		return writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
	case item["type"] == "code_interpreter_call":
		pending := map[string]any{"id": item["id"], "type": "code_interpreter_call", "status": "in_progress", "code": "", "container_id": "aistudio", "outputs": nil}
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": pending}); err != nil {
			return err
		}
		if err := writer.emit("response.code_interpreter_call.in_progress", map[string]any{"item_id": item["id"], "output_index": index}); err != nil {
			return err
		}
		if code := item["code"].(string); code != "" {
			if err := writer.emit("response.code_interpreter_call_code.delta", map[string]any{"item_id": item["id"], "output_index": index, "delta": code}); err != nil {
				return err
			}
			if err := writer.emit("response.code_interpreter_call_code.done", map[string]any{"item_id": item["id"], "output_index": index, "code": code}); err != nil {
				return err
			}
		}
		writer.code = item
		return writer.emit("response.code_interpreter_call.interpreting", map[string]any{"item_id": item["id"], "output_index": index})
	case item["type"] == "web_search_call":
		pending := map[string]any{"id": item["id"], "type": "web_search_call", "status": "in_progress", "action": item["action"]}
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": pending}); err != nil {
			return err
		}
		for _, stage := range []string{"in_progress", "searching"} {
			if err := writer.emit("response.web_search_call."+stage, map[string]any{"item_id": item["id"], "output_index": index}); err != nil {
				return err
			}
		}
		action, _ := item["action"].(map[string]any)
		if _, sourced := action["sources"]; action["type"] == "search" && !sourced && slices.Contains(writer.request.Include, "web_search_call.action.sources") {
			writer.searches = append(writer.searches, item)
			return nil
		}
		return writer.finishSearch(item, index)
	case item["type"] == "mcp_call":
		return writer.mcpCall(item, index)
	case item["type"] == "mcp_approval_request":
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": item}); err != nil {
			return err
		}
		return writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
	case item["type"] == "image_generation_call":
		pending := map[string]any{"id": item["id"], "type": "image_generation_call", "status": "in_progress", "result": nil}
		if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": pending}); err != nil {
			return err
		}
		if err := writer.emit("response.image_generation_call.in_progress", map[string]any{"item_id": item["id"], "output_index": index}); err != nil {
			return err
		}
		if err := writer.emit("response.image_generation_call.completed", map[string]any{"item_id": item["id"], "output_index": index}); err != nil {
			return err
		}
		return writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
	}
	return writer.toolCall(item, index)
}

func (writer *responsesStreamWriter) mcpCall(item map[string]any, index int) error {
	pending := maps.Clone(item)
	pending["status"], pending["arguments"], pending["output"], pending["error"] = "in_progress", "", nil, nil
	if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": pending}); err != nil {
		return err
	}
	for _, event := range []map[string]any{
		{"type": "response.mcp_call_arguments.delta", "delta": item["arguments"]},
		{"type": "response.mcp_call_arguments.done", "arguments": item["arguments"]},
		{"type": "response.mcp_call.in_progress"},
		{"type": "response.mcp_call." + item["status"].(string)},
	} {
		eventType := event["type"].(string)
		delete(event, "type")
		event["item_id"], event["output_index"] = item["id"], index
		if err := writer.emit(eventType, event); err != nil {
			return err
		}
	}
	return writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
}

func (writer *responsesStreamWriter) toolCall(completed map[string]any, index int) error {
	id := completed["id"]
	item := maps.Clone(completed)
	item["status"] = "in_progress"
	switch completed["type"] {
	case "function_call":
		item["arguments"] = ""
	case "custom_tool_call":
		item["input"] = ""
	}
	if err := writer.emit("response.output_item.added", map[string]any{"output_index": index, "item": item}); err != nil {
		return err
	}
	switch completed["type"] {
	case "function_call":
		if err := writer.emit("response.function_call_arguments.delta", map[string]any{
			"item_id": id, "output_index": index, "delta": completed["arguments"],
		}); err != nil {
			return err
		}
		if err := writer.emit("response.function_call_arguments.done", map[string]any{
			"item_id": id, "output_index": index, "arguments": completed["arguments"], "name": completed["name"],
		}); err != nil {
			return err
		}
	case "custom_tool_call":
		if err := writer.emit("response.custom_tool_call_input.delta", map[string]any{
			"item_id": id, "output_index": index, "delta": completed["input"],
		}); err != nil {
			return err
		}
		if err := writer.emit("response.custom_tool_call_input.done", map[string]any{
			"item_id": id, "output_index": index, "input": completed["input"],
		}); err != nil {
			return err
		}
	}
	return writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": completed})
}

// complete 结束仍打开的 reasoning 与 message 项
// final 为真时同时合出缓存的 GIF 图片项、结束待补来源的搜索项与未收到结果的代码执行项
func (writer *responsesStreamWriter) complete(final bool) error {
	open := writer.open
	writer.open = nil
	for _, item := range open {
		index := writer.index(item)
		if item["type"] == "reasoning" {
			part := item["summary"].([]any)[0]
			if err := writer.emit("response.reasoning_summary_text.done", map[string]any{
				"item_id": item["id"], "output_index": index, "summary_index": 0, "text": part.(map[string]any)["text"],
			}); err != nil {
				return err
			}
			if err := writer.emit("response.reasoning_summary_part.done", map[string]any{
				"item_id": item["id"], "output_index": index, "summary_index": 0, "part": part,
			}); err != nil {
				return err
			}
		} else {
			for position, annotation := range writer.output.annotate(item, final) {
				if err := writer.emit("response.output_text.annotation.added", map[string]any{
					"item_id": item["id"], "output_index": index, "content_index": 0, "annotation_index": position, "annotation": annotation,
				}); err != nil {
					return err
				}
			}
			part := item["content"].([]any)[0]
			if err := writer.emit("response.output_text.done", map[string]any{
				"item_id": item["id"], "output_index": index, "content_index": 0, "text": part.(map[string]any)["text"], "logprobs": []any{},
			}); err != nil {
				return err
			}
			if err := writer.emit("response.content_part.done", map[string]any{
				"item_id": item["id"], "output_index": index, "content_index": 0, "part": part,
			}); err != nil {
				return err
			}
		}
		if err := writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": item}); err != nil {
			return err
		}
	}
	if !final {
		return nil
	}
	if item, err := writer.output.flushGIF(); err != nil {
		return err
	} else if item != nil {
		if err := writer.added(item); err != nil {
			return err
		}
	}
	if err := writer.finishSearches(); err != nil {
		return err
	}
	if writer.code != nil {
		code := writer.code
		writer.code = nil
		return writer.emit("response.output_item.done", map[string]any{"output_index": writer.index(code), "item": code})
	}
	return nil
}

func (writer *responsesStreamWriter) finishSearches() error {
	searches := writer.searches
	writer.searches = nil
	for _, item := range searches {
		if err := writer.finishSearch(item, writer.index(item)); err != nil {
			return err
		}
	}
	return nil
}

// finishSearch 写出搜索项的 completed 与 done 事件，失败的搜索项只写 done
func (writer *responsesStreamWriter) finishSearch(item map[string]any, index int) error {
	if item["status"] != "failed" {
		if err := writer.emit("response.web_search_call.completed", map[string]any{"item_id": item["id"], "output_index": index}); err != nil {
			return err
		}
	}
	return writer.emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
}

func (writer *responsesStreamWriter) response(result generationResult) map[string]any {
	status := "completed"
	incompleteReason := ""
	switch openAIFinishReason(result.finishReason, false) {
	case "length":
		status = "incomplete"
		incompleteReason = "max_output_tokens"
	case "content_filter":
		status = "incomplete"
		incompleteReason = "content_filter"
	}
	response := responseShell(writer.id, writer.created, status, writer.request)
	response["model"] = responseModel(writer.output.ctx, writer.request.Model, result.providerModel)
	response["service_tier"] = openAIResponseServiceTier(result.usage)
	if status == "completed" {
		response["completed_at"] = time.Now().Unix()
	}
	if status == "incomplete" {
		response["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	response["output"] = writer.items()
	var outputText strings.Builder
	for _, item := range writer.output.items {
		if item["type"] != "message" {
			continue
		}
		for _, part := range item["content"].([]any) {
			if part, ok := part.(map[string]any); ok && part["type"] == "output_text" {
				outputText.WriteString(part["text"].(string))
			}
		}
	}
	response["output_text"] = outputText.String()
	if result.providerModel != "" {
		response["provider_model"] = result.providerModel
	}
	if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
		response["provider_finish_reason"] = providerReason
	}
	if result.usage != nil {
		response["usage"] = responsesUsage(result.usage)
	}
	return response
}

func (writer *responsesStreamWriter) terminal(response map[string]any) error {
	eventType := "response.completed"
	if response["status"] == "incomplete" {
		eventType = "response.incomplete"
	}
	return writer.emit(eventType, map[string]any{"response": response})
}

func (writer *responsesStreamWriter) failed(err error) error {
	response := responseShell(writer.id, writer.created, "failed", writer.request)
	response["output"] = writer.items()
	response["error"] = responsesError(err)
	return writer.emit("response.failed", map[string]any{"response": response})
}

// responsesError 返回 Responses 失败对象的 error 字段：code 取 Responses 错误枚举，可重试时消息末尾写明重试时间
func responsesError(err error) map[string]any {
	return map[string]any{"code": responsesErrorCode(err), "message": retryMessage(publicErrorMessage(statusFromError(err), publicReason(err)), retryAfterSeconds(err))}
}

// responsesErrorCode 返回 Responses 错误对象的官方枚举 code，输入 token 超限时为 Codex 识别的 context_length_exceeded
func responsesErrorCode(err error) string {
	if contextOverflow(err) {
		return "context_length_exceeded"
	}
	switch statusFromError(err) {
	case http.StatusTooManyRequests:
		return "rate_limit_exceeded"
	case http.StatusBadRequest:
		return "invalid_prompt"
	}
	return "server_error"
}
