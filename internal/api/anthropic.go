package api

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type anthropicRequest struct {
	Model         string             `json:"model"`
	Messages      []anthropicMessage `json:"messages"`
	System        json.RawMessage    `json:"system"`
	MaxTokens     *int64             `json:"max_tokens"`
	StopSequences []string           `json:"stop_sequences"`
	Stream        bool               `json:"stream"`
	Temperature   *float64           `json:"temperature"`
	TopP          *float64           `json:"top_p"`
	TopK          *int               `json:"top_k"`
	Tools         []anthropicTool    `json:"tools"`
	ToolChoice    json.RawMessage    `json:"tool_choice"`
	Thinking      *struct {
		Type         string `json:"type"`
		BudgetTokens *int64 `json:"budget_tokens"`
		Display      string `json:"display"`
	} `json:"thinking"`
	OutputConfig *struct {
		Effort string                 `json:"effort"`
		Format *anthropicOutputFormat `json:"format"`
	} `json:"output_config"`
	OutputFormat      *anthropicOutputFormat      `json:"output_format"`
	MCPServers        []anthropicMCPServer        `json:"mcp_servers"`
	ContextManagement *anthropicContextManagement `json:"context_management"`
}

// anthropicMCPServer 是 mcp_servers 中由服务端连接的 MCP 服务器
type anthropicMCPServer struct {
	Type               string `json:"type"`
	URL                string `json:"url"`
	Name               string `json:"name"`
	AuthorizationToken string `json:"authorization_token"`
	ToolConfiguration  *struct {
		Enabled      *bool    `json:"enabled"`
		AllowedTools []string `json:"allowed_tools"`
	} `json:"tool_configuration"`
}

// anthropicOutputFormat 为 output_config.format 与 beta output_format 的结构化输出格式
type anthropicOutputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

func (request anthropicRequest) thinkingOmitted() bool {
	return request.Thinking != nil && request.Thinking.Display == "omitted"
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// OutputConfig 是对话中途 system 消息改变的输出设置，effort 作用于之后的轮次
	OutputConfig *struct {
		Effort string `json:"effort"`
	} `json:"output_config"`
}

type anthropicTool struct {
	Type            string          `json:"type"`
	Name            string          `json:"name"`
	Description     string          `json:"description"`
	InputSchema     json.RawMessage `json:"input_schema"`
	UserLocation    json.RawMessage `json:"user_location"`
	AllowedDomains  json.RawMessage `json:"allowed_domains"`
	BlockedDomains  json.RawMessage `json:"blocked_domains"`
	Strict          json.RawMessage `json:"strict"`
	MCPServerName   json.RawMessage `json:"mcp_server_name"`
	DefaultConfig   json.RawMessage `json:"default_config"`
	Configs         json.RawMessage `json:"configs"`
	DisplayWidthPx  json.RawMessage `json:"display_width_px"`
	DisplayHeightPx json.RawMessage `json:"display_height_px"`
	EnableZoom      json.RawMessage `json:"enable_zoom"`
}

type anthropicContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
}

func (s *server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	var request anthropicRequest
	if err := decodeJSON(r, &request); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if request.Model == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	messageID := newID("msg")
	request.Messages = anthropicCompactedMessages(request.Messages)
	contextResult, err := s.applyAnthropicContextEdits(&request)
	if err == nil {
		err = s.decodeAnthropicSearchHistory(&request)
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	generateRequest, err := request.toGenerateRequest(messageID)
	request.Messages, request.System = nil, nil
	if err == nil {
		generateRequest, err = s.resolveMCPTools(r.Context(), generateRequest)
	}
	if err == nil {
		err = s.restoreAssistantImages(generateRequest.Contents)
	}
	if err == nil {
		err = inlineRemoteMedia(r.Context(), generateRequest.Contents)
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	declaredSearch := generateRequest.Tools.GoogleSearch != nil || slices.Contains(generateRequest.Tools.Google, "google_search")
	generateRequest = s.prepareSearch(generateRequest)
	generateRequest.Unary = !request.Stream || s.responseModes().FakeStream
	media := s.mediaOutputFor(r)
	if !request.Stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	if contextResult.compacting {
		if contextResult.compaction, err = s.compactAnthropic(r.Context(), request, &generateRequest); err != nil {
			if shouldWriteRequestError(r, err) {
				writeAnthropicRequestError(w, err)
			}
			return
		}
	}
	if contextResult.compaction != nil && contextResult.compaction.pause {
		s.writeAnthropicCompactionPause(w, request, messageID, contextResult)
		return
	}
	if request.MaxTokens != nil && *request.MaxTokens == 0 {
		s.writeAnthropicPrefill(w, r, request, messageID, generateRequest, contextResult)
		return
	}
	var estimate <-chan int64
	if request.Stream {
		estimate = aistudio.StartInputTokenEstimate(generateRequest)
	}
	events, err := s.generate(r.Context(), generateRequest)
	var startUsage *aistudio.Usage
	var stream eventStream
	if err == nil && request.Stream {
		stream, startUsage, err = awaitStreamStart(r.Context(), events)
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return
	}
	if request.Stream {
		out, err := openStream(w, anthropicHeartbeat)
		defer out.stop()
		if err != nil {
			return
		}
		if !stream.hasFirst && AccessLogModelGroup(r.Context()) != "" {
			var waitErr error
			stream, waitErr = waitFirstModelEvent(r.Context(), stream)
			if waitErr != nil {
				if shouldWriteRequestError(r, waitErr) {
					writer := &anthropicStreamWriter{send: sseSender(out), sseOut: out, id: messageID, model: request.Model}
					_ = writer.error(waitErr)
				}
				return
			}
			if startUsage == nil {
				startUsage = stream.first.FrameUsage
			}
		}
		streamModel := request.Model
		if stream.hasFirst {
			streamModel = responseModel(r.Context(), request.Model, stream.first.ProviderModel)
		}
		writer := &anthropicStreamWriter{
			send: sseSender(out), sseOut: out, id: messageID, model: streamModel,
			inputTokens: <-estimate, startUsage: startUsage,
			searchKey: s.config.APIKeys(), omitted: request.thinkingOmitted(),
			media: media, context: contextResult, search: declaredSearch, toolNames: anthropicServerToolNames(request.Tools),
		}
		if err := writer.start(); err != nil {
			return
		}
		s.streamAnthropic(r, writer, stream)
		return
	}
	result, err := consumeEvents(r.Context(), events)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return
	}
	if err := media.saveEvents(result.events); err != nil {
		writeAnthropicRequestError(w, err)
		return
	}
	response := buildAnthropicResponse(messageID, responseModel(r.Context(), request.Model, result.providerModel), result, s.config.APIKeys(), request.thinkingOmitted(), media, anthropicServerToolNames(request.Tools))
	contextResult.response(response, result.usage)
	writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
}

// writeAnthropicCompactionPause 在 pause_after_compaction 时只返回 compaction 块，停止原因为 compaction
func (s *server) writeAnthropicCompactionPause(w http.ResponseWriter, request anthropicRequest, id string, contextResult anthropicContextResult) {
	result := generationResult{finishReason: "compaction", usage: &aistudio.Usage{}}
	if !request.Stream {
		response := buildAnthropicResponse(id, request.Model, result, s.config.APIKeys(), false, mediaOutput{}, nil)
		contextResult.response(response, result.usage)
		writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
		return
	}
	if err := streamHeaders(w); err != nil {
		return
	}
	writer := &anthropicStreamWriter{send: sseSender(w), sseOut: w, id: id, model: request.Model, context: contextResult}
	if err := writer.start(); err != nil {
		return
	}
	_ = writer.finish(result)
}

// writeAnthropicPrefill 处理 max_tokens 为 0 的提示缓存预热请求
// 上游以 1 个输出 token 处理提示词，对外响应不含内容块，停止原因为 max_tokens
func (s *server) writeAnthropicPrefill(w http.ResponseWriter, r *http.Request, request anthropicRequest, id string, generateRequest aistudio.GenerateRequest, contextResult anthropicContextResult) {
	one := int64(1)
	generateRequest.Config.MaxOutputTokens = &one
	generateRequest.Unary = true
	events, err := s.generate(r.Context(), generateRequest)
	var generated generationResult
	if err == nil {
		generated, err = consumeEvents(r.Context(), events)
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return
	}
	result := generationResult{finishReason: "max_tokens", usage: generated.usage}
	if !request.Stream {
		response := buildAnthropicResponse(id, request.Model, result, s.config.APIKeys(), false, mediaOutput{}, nil)
		contextResult.response(response, result.usage)
		writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
		return
	}
	if err := streamHeaders(w); err != nil {
		return
	}
	writer := &anthropicStreamWriter{send: sseSender(w), sseOut: w, id: id, model: request.Model, context: contextResult}
	if result.usage != nil {
		writer.inputTokens = inputTokens(result.usage)
	}
	if err := writer.start(); err != nil {
		return
	}
	_ = writer.finish(result)
}

func (s *server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	var request anthropicRequest
	if err := decodeJSON(r, &request); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if request.Model == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	request.Messages = anthropicCompactedMessages(request.Messages)
	original := request
	contextResult, err := s.applyAnthropicContextEdits(&request)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	count, err := s.countAnthropicTokens(w, r, request)
	if err != nil {
		return
	}
	response := map[string]any{"input_tokens": count}
	if contextResult.requested {
		originalCount, err := s.countAnthropicTokens(w, r, original)
		if err != nil {
			return
		}
		response["context_management"] = map[string]int64{"original_input_tokens": originalCount}
	}
	writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
}

// countAnthropicTokens 以上游 countTokens 计数请求的输入 token，失败时写出错误响应
func (s *server) countAnthropicTokens(w http.ResponseWriter, r *http.Request, request anthropicRequest) (int64, error) {
	request.Messages = slices.Clone(request.Messages)
	err := s.decodeAnthropicSearchHistory(&request)
	var generateRequest aistudio.GenerateRequest
	if err == nil {
		generateRequest, err = request.toGenerateRequest(newID("count"))
		request.Messages, request.System = nil, nil
	}
	if err == nil {
		generateRequest, err = s.resolveMCPTools(r.Context(), generateRequest)
	}
	if err == nil {
		err = s.restoreAssistantImages(generateRequest.Contents)
	}
	if err == nil {
		err = inlineRemoteMedia(r.Context(), generateRequest.Contents)
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return 0, err
	}
	generateRequest = s.prepareSearch(generateRequest)
	count, err := s.service.CountTokens(r.Context(), aistudio.TokenCountRequest{
		Model: generateRequest.Model, System: generateRequest.System, Contents: generateRequest.Contents,
		Tools: generateRequest.Tools,
	})
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return 0, err
	}
	return count.InputTokens, nil
}
