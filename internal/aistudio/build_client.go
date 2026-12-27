package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// buildProxyStreamedMethod 表示 Build 应用流式代理 RPC
func (c *Client) sendBuild(ctx context.Context, request GenerateRequest, entry modelEntry) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	unary := request.Unary || buildUsesUnary(entry.model)
	response, decoder, err := c.sendBuildMode(ctx, request, entry, unary, "")
	var rpcErr *RPCError
	if err != nil && request.Unary && !buildUsesUnary(entry.model) && ctx.Err() == nil && errors.As(err, &rpcErr) {
		message := strings.ToLower(rpcErr.Message)
		unsupported := rpcErr.StatusCode == http.StatusMethodNotAllowed || rpcErr.StatusCode == http.StatusNotImplemented ||
			rpcErr.Code == 12 || rpcErr.StatusCode == http.StatusBadRequest && strings.Contains(message, "support") && (strings.Contains(message, "stream") || strings.Contains(message, "unary"))
		if unsupported {
			return c.sendBuildMode(ctx, request, entry, false, "Build 原生单次调用不可用: "+rpcErr.Error())
		}
	}
	return response, decoder, err
}

// sendBuildMode 按选定模式发送 Build 请求
func (c *Client) sendBuildMode(ctx context.Context, request GenerateRequest, entry modelEntry, unary bool, reason string) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	path, body, err := EncodeBuildGenerateRequest(request, entry.defaults, request.ImageRoute, unary)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	proxy, proofAt, err := EncodeBuildProxyRequest(path, body, unary)
	if err != nil {
		return nil, nil, fmt.Errorf("编码 Build 代理请求: %w", err)
	}
	method := buildProxyStreamedMethod
	if unary {
		method = buildProxyUnaryMethod
	}
	mode := "stream"
	if unary {
		mode = "native"
	}
	reportUpstreamMode(ctx, method, mode, 0, reason)
	rpc := newRPCRequest(method, request.AccountID, request.ID, proxy, !unary)
	rpc.ProofAt = proofAt
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	response, err := c.protected.DoProtected(ctx, request, rpc)
	if err != nil {
		return nil, nil, fmt.Errorf("发送 AI Studio %s: %w", method, err)
	}
	response, err = validateRPCResponse(method, response)
	if err != nil {
		return nil, nil, err
	}
	decoder := &BuildStreamDecoder{}
	if unary {
		return response, func(source io.Reader, emit func(Event) error) error {
			return DecodeBuildUnary(source, decoder, emit)
		}, nil
	}
	return response, func(source io.Reader, emit func(Event) error) error {
		return DecodeBuildStream(source, decoder, emit)
	}, nil
}

// buildModelEntry 返回 Build 请求使用的目录条目：Playground 目录模型复用官网默认值，Build 独有模型按 Build 目录推导
func (c *Client) buildModelEntry(ctx context.Context, request GenerateRequest, lease *AccountLease) (modelEntry, error) {
	entry, err := c.modelEntry(ctx, request.AccountID, request.Model)
	if err == nil || !errors.Is(err, ErrModelNotFound) {
		return entry, err
	}
	model, ok := lease.buildModel(request.Model)
	if !ok {
		return modelEntry{}, err
	}
	return modelEntry{model: model, defaults: buildModelDefaults(model)}, nil
}

// buildModel 返回租约账户 Build 目录中的模型
func (l *AccountLease) buildModel(modelID string) (Model, bool) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	for _, model := range l.account.buildModels {
		if model.ID == modelID {
			return cloneModel(model), true
		}
	}
	return Model{}, false
}

// buildListedModel 表示 Gemini API models.list 的模型条目
type buildListedModel struct {
	Name                       string   `json:"name"`
	Version                    string   `json:"version"`
	DisplayName                string   `json:"displayName"`
	Description                string   `json:"description"`
	InputTokenLimit            int64    `json:"inputTokenLimit"`
	OutputTokenLimit           int64    `json:"outputTokenLimit"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	Temperature                *float64 `json:"temperature"`
	MaxTemperature             *float64 `json:"maxTemperature"`
	TopP                       *float64 `json:"topP"`
	TopK                       *int     `json:"topK"`
	Thinking                   bool     `json:"thinking"`
	ModelStage                 string   `json:"modelStage"`
}

// ParseBuildModels 解析 Gemini API models.list 响应
func ParseBuildModels(raw []byte) ([]Model, string, error) {
	var response struct {
		Models        []buildListedModel `json:"models"`
		NextPageToken string             `json:"nextPageToken"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, "", &ProtocolEvidenceError{Method: buildProxyUnaryMethod, Path: "$models", Detail: err.Error(), Raw: cloneRaw(raw)}
	}
	models := make([]Model, 0, len(response.Models))
	for _, listed := range response.Models {
		id := strings.TrimPrefix(listed.Name, "models/")
		if id == "" {
			continue
		}
		capabilities := map[string]bool{}
		if slices.Contains(listed.SupportedGenerationMethods, "generateContent") {
			capabilities["chat_model"] = true
		}
		if listed.Thinking {
			capabilities["thinking"] = true
		}
		models = append(models, Model{
			ID: id, Name: listed.DisplayName, Description: listed.Description, Version: listed.Version, Stage: listed.ModelStage,
			Methods:         append([]string(nil), listed.SupportedGenerationMethods...),
			InputTokenLimit: listed.InputTokenLimit, OutputTokenLimit: listed.OutputTokenLimit,
			Temperature: listed.Temperature, MaxTemperature: listed.MaxTemperature, TopP: listed.TopP, TopK: listed.TopK,
			Capabilities: capabilities,
		})
	}
	return models, response.NextPageToken, nil
}

// BuildModelsForAccount 经 ProxyUnaryCall 读取账户 Build 代理的 Gemini API 模型目录
func (c *Client) BuildModelsForAccount(ctx context.Context, accountID string) ([]Model, error) {
	var models []Model
	pageToken := ""
	for page := 0; page < 10; page++ {
		query := map[string]string{"pageSize": "200"}
		if pageToken != "" {
			query["pageToken"] = pageToken
		}
		encodedQuery, err := json.Marshal(query)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal([]any{"/v1beta/models", string(encodedQuery), nil, "GET"})
		if err != nil {
			return nil, err
		}
		response, err := c.do(ctx, buildProxyUnaryMethod, accountID, "", body, false)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("读取 AI Studio %s: %w", buildProxyUnaryMethod, err)
		}
		decoded, err := decodeJSONValue(raw)
		if err != nil {
			return nil, &ProtocolEvidenceError{Method: buildProxyUnaryMethod, Path: "$", Detail: err.Error(), Raw: cloneRaw(raw)}
		}
		content, err := buildProxyResponseBody(decoded, "$")
		if err != nil {
			return nil, err
		}
		listed, next, err := ParseBuildModels(content)
		if err != nil {
			return nil, err
		}
		models = append(models, listed...)
		if next == "" {
			return models, nil
		}
		pageToken = next
	}
	return nil, fmt.Errorf("Build 模型目录分页超过 10 页")
}
