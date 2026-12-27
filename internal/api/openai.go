package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type chatRequest struct {
	Model               string            `json:"model"`
	Messages            []chatMessage     `json:"messages"`
	Stream              bool              `json:"stream"`
	StreamOptions       chatStreamOptions `json:"stream_options"`
	Tools               []openAITool      `json:"tools"`
	ToolChoice          json.RawMessage   `json:"tool_choice"`
	Temperature         *float64          `json:"temperature"`
	TopP                *float64          `json:"top_p"`
	TopK                *int              `json:"top_k"`
	MaxTokens           *int64            `json:"max_tokens"`
	MaxCompletionTokens *int64            `json:"max_completion_tokens"`
	N                   *int64            `json:"n"`
	ParallelToolCalls   *bool             `json:"parallel_tool_calls"`
	Stop                json.RawMessage   `json:"stop"`
	ResponseFormat      json.RawMessage   `json:"response_format"`
	ReasoningEffort     string            `json:"reasoning_effort"`
	Reasoning           json.RawMessage   `json:"reasoning"`
	Seed                *int64            `json:"seed"`
	WebSearchOptions    json.RawMessage   `json:"web_search_options"`
	Functions           []json.RawMessage `json:"functions"`
	FunctionCall        json.RawMessage   `json:"function_call"`
	ExtraBody           chatExtraBody     `json:"extra_body"`
	Modalities          []string          `json:"modalities"`
	Audio               *chatAudioConfig  `json:"audio"`
	ServiceTier         string            `json:"service_tier"`
}

// chatExtraBody 是 Gemini OpenAI 兼容层的 extra_body 扩展
type chatExtraBody struct {
	Google struct {
		ThinkingConfig *struct {
			IncludeThoughts *bool  `json:"include_thoughts"`
			ThinkingLevel   string `json:"thinking_level"`
			ThinkingBudget  *int64 `json:"thinking_budget"`
		} `json:"thinking_config"`
	} `json:"google"`
}

type chatStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role         string           `json:"role"`
	Content      json.RawMessage  `json:"content"`
	Refusal      string           `json:"refusal"`
	Name         string           `json:"name"`
	ToolCallID   string           `json:"tool_call_id"`
	ToolCalls    []openAIToolCall `json:"tool_calls"`
	FunctionCall *struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function_call"`
	Audio *struct {
		ID string `json:"id"`
	} `json:"audio"`
	// audioReply 是 audio.id 引用的已保存音频回复
	audioReply []aistudio.Part
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	Custom struct {
		Name  string `json:"name"`
		Input string `json:"input"`
	} `json:"custom"`
	ExtraContent struct {
		Google struct {
			ThoughtSignature string `json:"thought_signature"`
		} `json:"google"`
	} `json:"extra_content"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      *bool           `json:"strict"`
	} `json:"function"`
	Custom struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Format      json.RawMessage `json:"format"`
	} `json:"custom"`
	legacy bool
}

// UnmarshalJSON 读取工具，没有 type 而只有一个键的工具（如 {"googleSearch":{}}）以键名为类型
func (tool *openAITool) UnmarshalJSON(data []byte) error {
	type plain openAITool
	if err := json.Unmarshal(data, (*plain)(tool)); err != nil || tool.Type != "" {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	if len(keys) == 1 {
		for key := range keys {
			tool.Type = key
		}
	}
	return nil
}

func openAIModelObject(model aistudio.Model) map[string]any {
	item := map[string]any{
		"id": model.ID, "object": "model", "created": 0, "owned_by": "google",
		"name": model.Name, "description": model.Description,
		"supported_generation_methods": model.Methods,
		"input_token_limit":            model.InputTokenLimit, "output_token_limit": model.OutputTokenLimit,
	}
	if len(model.Capabilities) > 0 {
		item["capabilities"] = model.Capabilities
	}
	if len(model.CapabilityOptions) > 0 {
		item["capability_options"] = model.CapabilityOptions
	}
	if len(model.AccessModes) > 0 {
		item["access_modes"] = model.AccessModes
	}
	if len(model.Channels) > 0 {
		item["channels"] = model.Channels
	}
	if len(model.ThinkingLevels) > 0 {
		levels := make([]string, len(model.ThinkingLevels))
		for index, level := range model.ThinkingLevels {
			levels[index] = strings.ToLower(level)
		}
		item["thinking_levels"] = levels
		item["default_thinking_level"] = strings.ToLower(model.DefaultThinkingLevel)
	}
	if model.Paid {
		item["paid"] = true
	}
	return item
}

// LookupPublicModel 按正式 ID 优先于别名解析同一实时目录
func LookupPublicModel(models []aistudio.Model, id string) (aistudio.Model, bool) {
	id = strings.TrimPrefix(strings.TrimSpace(id), "models/")
	if id == "" {
		return aistudio.Model{}, false
	}
	for _, model := range models {
		if model.ID == id {
			return model, true
		}
	}
	for _, model := range models {
		for _, alias := range model.CapabilityOptions["aliases"] {
			if strings.TrimPrefix(strings.TrimSpace(alias), "models/") == id {
				return model, true
			}
		}
	}
	return aistudio.Model{}, false
}

// publicModels 返回按搜索设置投影的实时目录，读取失败时按 Anthropic-Version 写出对应协议的错误
func (s *server) publicModels(w http.ResponseWriter, r *http.Request) ([]aistudio.Model, bool) {
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			if r.Header.Get("Anthropic-Version") != "" {
				writeAnthropicRequestError(w, err)
			} else {
				writeOpenAIRequestError(w, err)
			}
		}
		return nil, false
	}
	return s.searchModels(models), true
}

func (s *server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	models, ok := s.publicModels(w, r)
	if !ok {
		return
	}
	if r.Header.Get("Anthropic-Version") != "" {
		writeAnthropicModels(w, r, models)
		return
	}
	data := make([]map[string]any, 0, len(models))
	for _, model := range models {
		data = append(data, openAIModelObject(model))
	}
	writeJSON(w, http.StatusOK, officialOrder("openai", map[string]any{"object": "list", "data": data}))
}

func (s *server) handleOpenAIModel(w http.ResponseWriter, r *http.Request) {
	models, ok := s.publicModels(w, r)
	if !ok {
		return
	}
	model, ok := LookupPublicModel(models, r.PathValue("model"))
	if !ok {
		message := fmt.Sprintf("model %q is unavailable", r.PathValue("model"))
		if r.Header.Get("Anthropic-Version") != "" {
			writeAnthropicError(w, http.StatusNotFound, "not_found_error", message)
		} else {
			writeOpenAIError(w, http.StatusNotFound, "model_not_found", message)
		}
		return
	}
	if r.Header.Get("Anthropic-Version") != "" {
		writeJSON(w, http.StatusOK, officialOrder("anthropic", anthropicModelObject(model)))
	} else {
		writeJSON(w, http.StatusOK, officialOrder("openai", openAIModelObject(model)))
	}
}

func (s *server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var request chatRequest
	if err := decodeJSON(r, &request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	if err := request.mergeLegacyFunctions(); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	requestID := newID("chatcmpl")
	s.resolveChatAudio(request.Messages)
	generateRequest, err := request.toGenerateRequest(requestID)
	request.Messages = nil
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := s.restoreAssistantImages(generateRequest.Contents); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "assistant message content: "+err.Error())
		return
	}
	if err := inlineRemoteMedia(r.Context(), generateRequest.Contents); err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	generateRequest = s.prepareSearch(generateRequest)
	generateRequest.Unary = !request.Stream || s.responseModes().FakeStream
	media := s.mediaOutputFor(r)
	if !request.Stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	s.thoughtSignatures.Restore(generateRequest.Contents)
	count := 1
	if request.N != nil {
		count = int(*request.N)
	}
	choices := s.startChatChoices(r.Context(), generateRequest, count, request.Stream)
	defer choices.cancel()
	if err := choices.err; err != nil {
		choices.settle(r.Context())
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	created := time.Now().Unix()
	if request.Stream {
		s.streamChatCompletion(w, r, request, requestID, created, choices, media)
		return
	}
	results, err := choices.run(func(_ int, stream eventStream) (generationResult, error) {
		return collectStreamEvents(choices.ctx, stream, nil, false)
	})
	if err != nil {
		choices.settle(r.Context())
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	for index := range results {
		s.thoughtSignatures.Remember(results[index].toolCalls)
	}
	choices.record(r.Context(), results)
	format, _, _ := request.audioOutput()
	audio := make([]map[string]any, len(results))
	for index := range results {
		if format == "" {
			continue
		}
		if audio[index], err = s.takeChatAudio(&results[index], format); err != nil {
			writeOpenAIFailure(w, http.StatusBadGateway, "upstream_error", err)
			return
		}
	}
	for index := range results {
		if err := media.saveEvents(results[index].events); err != nil {
			writeOpenAIRequestError(w, err)
			return
		}
	}
	response := buildChatCompletion(requestID, created, responseModel(r.Context(), request.Model, firstProviderModel(results)), results, request.Tools, media)
	for index, value := range audio {
		if value == nil {
			continue
		}
		message := response["choices"].([]any)[index].(map[string]any)["message"].(map[string]any)
		message["audio"] = value
		message["content"] = nil
	}
	writeJSON(w, http.StatusOK, officialOrder("chat", response))
}
