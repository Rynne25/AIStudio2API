package aistudio

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// buildProxyStreamedMethod 表示 Build 应用流式代理 RPC
type buildResponse struct {
	Candidates []struct {
		Content *struct {
			Parts []buildResponsePart `json:"parts"`
		} `json:"content"`
		FinishReason     string         `json:"finishReason"`
		FinishMessage    string         `json:"finishMessage"`
		SafetyRatings    []SafetyRating `json:"safetyRatings"`
		CitationMetadata *struct {
			CitationSources []struct {
				URI        string `json:"uri"`
				Title      string `json:"title"`
				License    string `json:"license"`
				StartIndex int    `json:"startIndex"`
				EndIndex   int    `json:"endIndex"`
			} `json:"citationSources"`
		} `json:"citationMetadata"`
		GroundingMetadata  *buildGrounding `json:"groundingMetadata"`
		URLContextMetadata *struct {
			URLMetadata []struct {
				RetrievedURL       string `json:"retrievedUrl"`
				URLRetrievalStatus string `json:"urlRetrievalStatus"`
			} `json:"urlMetadata"`
		} `json:"urlContextMetadata"`
		DetailedFinishReason json.RawMessage `json:"detailedFinishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason        string         `json:"blockReason"`
		BlockReasonMessage string         `json:"blockReasonMessage"`
		SafetyRatings      []SafetyRating `json:"safetyRatings"`
	} `json:"promptFeedback"`
	UsageMetadata *struct {
		PromptTokenCount        int64  `json:"promptTokenCount"`
		CandidatesTokenCount    *int64 `json:"candidatesTokenCount"`
		TotalTokenCount         int64  `json:"totalTokenCount"`
		CachedContentTokenCount int64  `json:"cachedContentTokenCount"`
		ThoughtsTokenCount      int64  `json:"thoughtsTokenCount"`
		ToolUsePromptTokenCount int64  `json:"toolUsePromptTokenCount"`
		UsageDetails
	} `json:"usageMetadata"`
	ModelVersion string          `json:"modelVersion"`
	ResponseID   string          `json:"responseId"`
	TurnToken    string          `json:"turnToken"`
	DebugInfo    json.RawMessage `json:"debugInfo"`
}

type buildResponsePart struct {
	Text             *string `json:"text"`
	Thought          bool    `json:"thought"`
	ThoughtSignature string  `json:"thoughtSignature"`
	InlineData       *struct {
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"inlineData"`
	FileData *struct {
		MIMEType string `json:"mimeType"`
		FileURI  string `json:"fileUri"`
	} `json:"fileData"`
	ExecutableCode      *ExecutableCode      `json:"executableCode"`
	CodeExecutionResult *CodeExecutionResult `json:"codeExecutionResult"`
	FunctionCall        *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	ToolCall           *buildToolStep `json:"toolCall"`
	ToolResponse       *buildToolStep `json:"toolResponse"`
	AudioTranscription *struct {
		Text         string `json:"text"`
		SpeakerLabel string `json:"speakerLabel"`
		Words        []struct {
			Word        string `json:"word"`
			StartOffset string `json:"startOffset"`
			EndOffset   string `json:"endOffset"`
		} `json:"words"`
	} `json:"audioTranscription"`
}

// buildToolStep 表示 Gemini API 服务端工具的 toolCall 或 toolResponse
type buildToolStep struct {
	ID       string          `json:"id"`
	ToolType string          `json:"toolType"`
	ToolName string          `json:"toolName"`
	Args     json.RawMessage `json:"args"`
	Response json.RawMessage `json:"response"`
}

type buildGrounding struct {
	WebSearchQueries   []string `json:"webSearchQueries"`
	ImageSearchQueries []string `json:"imageSearchQueries"`
	SearchEntryPoint   *struct {
		RenderedContent string `json:"renderedContent"`
		SDKBlob         string `json:"sdkBlob"`
	} `json:"searchEntryPoint"`
	GroundingChunks   []map[string]json.RawMessage `json:"groundingChunks"`
	GroundingSupports []struct {
		Segment struct {
			PartIndex  int    `json:"partIndex"`
			StartIndex int    `json:"startIndex"`
			EndIndex   int    `json:"endIndex"`
			Text       string `json:"text"`
		} `json:"segment"`
		GroundingChunkIndices []int     `json:"groundingChunkIndices"`
		ConfidenceScores      []float64 `json:"confidenceScores"`
		RenderedParts         []int     `json:"renderedParts"`
		Origin                string    `json:"origin"`
	} `json:"groundingSupports"`
	GoogleMapsWidgetContextToken string `json:"googleMapsWidgetContextToken"`
}

// buildChunkSources 把 Gemini API grounding chunk 字段映射为规范来源
var buildChunkSources = map[string]string{"web": "web", "image": "image", "retrievedContext": "retrieved_context", "maps": "maps"}

// BuildStreamDecoder 将 Build 代理返回的 Gemini API 响应块转为规范事件，见 docs/build.md「9.5 响应、终止与 usage」
// 非并发安全，每个响应流独占一个实例
type BuildStreamDecoder struct {
	usage    *Usage
	finished bool
	frames   int
	// safetyRatings 是最近一个候选的安全评级
	safetyRatings []SafetyRating
}

// Decode 解码一个 Gemini API GenerateContentResponse JSON
func (d *BuildStreamDecoder) Decode(raw []byte) ([]Event, error) {
	d.frames++
	var response buildResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$chunk", Detail: err.Error(), Raw: cloneRaw(raw)}
	}
	var frameUsage *Usage
	if response.UsageMetadata != nil && response.UsageMetadata.TotalTokenCount > 0 {
		metadata := response.UsageMetadata
		usage := Usage{
			InputTokens: metadata.PromptTokenCount, CachedTokens: metadata.CachedContentTokenCount, ReasoningTokens: metadata.ThoughtsTokenCount,
			ToolTokens: metadata.ToolUsePromptTokenCount, TotalTokens: metadata.TotalTokenCount,
		}
		if details := metadata.UsageDetails; details.present() {
			usage.Details = &details
		}
		if metadata.CandidatesTokenCount != nil {
			usage.OutputTokens = *metadata.CandidatesTokenCount
		} else {
			usage.OutputTokens = max(0, usage.TotalTokens-usage.InputTokens-usage.ReasoningTokens-usage.ToolTokens)
		}
		d.usage = &usage
		frameUsage = &usage
	}
	if len(response.Candidates) == 0 {
		if response.PromptFeedback != nil && response.PromptFeedback.BlockReason != "" {
			feedback := response.PromptFeedback
			return nil, &PromptFeedbackError{Reason: buildEnumName(feedback.BlockReason, "BLOCK_REASON_"), Message: feedback.BlockReasonMessage, SafetyRatings: feedback.SafetyRatings, Usage: frameUsage, Raw: cloneRaw(raw)}
		}
		return nil, nil
	}
	if len(response.Candidates) != 1 {
		return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$chunk.candidates", Detail: "候选数量不是 1", Raw: cloneRaw(raw)}
	}
	candidate := response.Candidates[0]
	if len(candidate.SafetyRatings) > 0 {
		d.safetyRatings = candidate.SafetyRatings
	}
	var events []Event
	if candidate.Content != nil {
		for index, part := range candidate.Content.Parts {
			partEvents, err := decodeBuildPart(part, index, raw)
			if err != nil {
				return nil, err
			}
			events = append(events, partEvents...)
		}
	}
	if candidate.CitationMetadata != nil {
		for _, source := range candidate.CitationMetadata.CitationSources {
			if source.URI == "" {
				continue
			}
			citation := Citation{URL: source.URI, Title: source.Title, Start: source.StartIndex, End: source.EndIndex, License: source.License}
			events = append(events, Event{Kind: EventCitation, Citation: &citation})
		}
	}
	if candidate.GroundingMetadata != nil || candidate.URLContextMetadata != nil {
		grounding := &GroundingMetadata{}
		if candidate.GroundingMetadata != nil {
			grounding = decodeBuildGrounding(*candidate.GroundingMetadata)
		}
		if candidate.URLContextMetadata != nil {
			for _, item := range candidate.URLContextMetadata.URLMetadata {
				grounding.URLContext = append(grounding.URLContext, URLMetadata{RetrievedURL: item.RetrievedURL, Status: item.URLRetrievalStatus})
			}
		}
		events = append(events, Event{Kind: EventGrounding, Grounding: grounding})
	}
	if candidate.FinishReason != "" && !d.finished {
		for index := range events {
			events[index].FinishFrame = true
		}
		if d.usage != nil {
			usage := *d.usage
			events = append(events, Event{Kind: EventUsage, Usage: &usage})
		}
		events = append(events, Event{
			Kind: EventFinish, FinishReason: buildFinishReason(candidate.FinishReason), FinishMessage: candidate.FinishMessage, SafetyRatings: d.safetyRatings,
			DetailedFinishReason: candidate.DetailedFinishReason,
		})
		d.finished = true
	}
	for index := range events {
		events[index].ProviderModel = response.ModelVersion
		events[index].TurnToken = response.TurnToken
		events[index].DebugInfo = response.DebugInfo
		events[index].ResponseID = response.ResponseID
		events[index].FrameUsage = frameUsage
	}
	return events, nil
}

// End 校验流已经出现 finishReason
func (d *BuildStreamDecoder) End() error {
	if d.finished {
		return nil
	}
	return &StreamInterruptedError{Method: buildProxyStreamedMethod, Frames: d.frames, Err: errMissingFinishFrame}
}

// buildEnumName 把 Gemini API 枚举名转换为规范小写名称
func buildEnumName(value string, prefix string) string {
	value = strings.TrimPrefix(value, prefix)
	if value == "UNSPECIFIED" {
		return "unspecified"
	}
	return strings.ToLower(value)
}

// buildFinishReason 把 Gemini API finishReason 枚举名转为规范结束原因，Playground 枚举没有的名称加 provider_ 前缀
func buildFinishReason(value string) string {
	name := buildEnumName(value, "FINISH_REASON_")
	for code := int64(0); code <= buildFinishReasonCodes; code++ {
		if decodeFinishReason(code) == name {
			return name
		}
	}
	return "provider_" + name
}

// buildFinishReasonCodes 是 Playground FinishReason 的最大编号
const buildFinishReasonCodes = 22

func decodeBuildPart(part buildResponsePart, index int, raw []byte) ([]Event, error) {
	signature := part.ThoughtSignature
	var events []Event
	if part.Text != nil && *part.Text != "" {
		kind := EventText
		if part.Thought {
			kind = EventReasoning
		}
		events = append(events, Event{Kind: kind, Text: *part.Text, Thought: part.Thought, ThoughtSignature: signature})
	}
	if transcription := part.AudioTranscription; transcription != nil {
		transcript := TranscriptMetadata{Text: transcription.Text, Speaker: transcription.SpeakerLabel}
		for _, word := range transcription.Words {
			transcript.Words = append(transcript.Words, TranscriptWord{Word: word.Word, Start: parseTranscriptDuration(word.StartOffset), End: parseTranscriptDuration(word.EndOffset)})
		}
		if len(events) > 0 && events[0].Kind == EventText {
			events[0].Transcript = &transcript
		} else {
			events = append(events, Event{Kind: EventText, Text: transcript.Text, Transcript: &transcript, ThoughtSignature: signature})
		}
	}
	if part.InlineData != nil {
		data, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
		if err != nil {
			return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: fmt.Sprintf("$chunk.parts[%d].inlineData", index), Detail: "inline data 不是 Base64", Raw: cloneRaw(raw)}
		}
		events = append(events, mediaEvent(Part{InlineData: &Blob{MIME: part.InlineData.MIMEType, Data: data}, Thought: part.Thought, ThoughtSignature: signature}))
	}
	if part.FileData != nil {
		events = append(events, mediaEvent(Part{ExternalMedia: &ExternalMedia{MIME: part.FileData.MIMEType, URL: part.FileData.FileURI}, Thought: part.Thought, ThoughtSignature: signature}))
	}
	if part.ExecutableCode != nil {
		code := *part.ExecutableCode
		events = append(events, Event{Kind: EventExecutableCode, ExecutableCode: &code, ThoughtSignature: signature})
	}
	if part.CodeExecutionResult != nil {
		result := *part.CodeExecutionResult
		events = append(events, Event{Kind: EventCodeExecutionResult, CodeExecutionResult: &result, ThoughtSignature: signature})
	}
	if part.FunctionCall != nil {
		arguments := part.FunctionCall.Args
		if len(bytes.TrimSpace(arguments)) == 0 {
			arguments = json.RawMessage(`{}`)
		}
		call := FunctionCall{ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Arguments: arguments, ThoughtSignature: signature}
		events = append(events, Event{Kind: EventToolCall, FunctionCall: &call, ThoughtSignature: signature})
	}
	if step := part.ToolCall; step != nil {
		events = append(events, Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: step.ID, Type: step.ToolType, Name: step.ToolName, Data: step.Args}, ThoughtSignature: signature})
	}
	if step := part.ToolResponse; step != nil {
		events = append(events, Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: step.ID, Type: step.ToolType, Name: step.ToolName, Data: step.Response}, ThoughtSignature: signature})
	}
	if len(events) == 0 && signature != "" {
		events = append(events, Event{Kind: EventThoughtSignature, ThoughtSignature: signature})
	}
	return events, nil
}

func decodeBuildGrounding(value buildGrounding) *GroundingMetadata {
	metadata := &GroundingMetadata{
		WebSearchQueries: value.WebSearchQueries, ImageSearchQueries: value.ImageSearchQueries, MapsWidgetContextToken: value.GoogleMapsWidgetContextToken,
	}
	if value.SearchEntryPoint != nil {
		metadata.SearchEntryPoint = &SearchEntryPoint{RenderedContent: value.SearchEntryPoint.RenderedContent, SDKBlob: value.SearchEntryPoint.SDKBlob}
	}
	for _, chunk := range value.GroundingChunks {
		var origin, referenceID string
		_ = json.Unmarshal(chunk["origin"], &origin)
		_ = json.Unmarshal(chunk["referenceId"], &referenceID)
		for _, key := range []string{"web", "image", "retrievedContext", "maps"} {
			raw, exists := chunk[key]
			if !exists {
				continue
			}
			var fields struct {
				URI                 string          `json:"uri"`
				SourceURI           string          `json:"sourceUri"`
				ImageURI            string          `json:"imageUri"`
				Domain              string          `json:"domain"`
				Title               string          `json:"title"`
				Text                string          `json:"text"`
				PlaceID             string          `json:"placeId"`
				PlaceAnswerSources  json.RawMessage `json:"placeAnswerSources"`
				SiteName            string          `json:"siteName"`
				SearchResultMapping json.RawMessage `json:"searchResultMapping"`
			}
			if json.Unmarshal(raw, &fields) != nil {
				continue
			}
			metadata.Chunks = append(metadata.Chunks, GroundingChunk{
				Source: buildChunkSources[key], URI: cmp.Or(fields.URI, fields.SourceURI), ImageURI: fields.ImageURI, Domain: fields.Domain,
				Title: fields.Title, Text: fields.Text, PlaceID: fields.PlaceID, PlaceAnswerSources: fields.PlaceAnswerSources,
				SiteName: fields.SiteName, SearchResultMapping: fields.SearchResultMapping, Origin: origin, ReferenceID: referenceID,
			})
		}
	}
	for _, support := range value.GroundingSupports {
		metadata.Supports = append(metadata.Supports, GroundingSupport{
			Segment: GroundingSegment{
				PartIndex: support.Segment.PartIndex, StartIndex: support.Segment.StartIndex,
				EndIndex: support.Segment.EndIndex, Text: support.Segment.Text,
			},
			ChunkIndices: support.GroundingChunkIndices, ConfidenceScores: support.ConfidenceScores, RenderedParts: support.RenderedParts,
			Origin: support.Origin,
		})
	}
	return metadata
}

// DecodeBuildStream 解码 ProxyStreamedCall 响应：field 1 为 [["<JSON>"]...]，其后可带 google.rpc 状态
func DecodeBuildStream(source io.Reader, decoder *BuildStreamDecoder, emit func(Event) error) error {
	reader := &streamReadRecorder{source: source}
	stream := json.NewDecoder(newSparseJSONReader(reader))
	stream.UseNumber()
	index := 0
	fail := func(path string, detail string) error {
		return reader.failure(buildProxyStreamedMethod, index, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: path, Detail: detail})
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return fail("$", "根值不是数组")
	}
	if !stream.More() {
		return fail("$", "根数组缺少响应列表")
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return fail("$[0]", "响应列表不是数组")
	}
	for ; stream.More(); index++ {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			return fail(fmt.Sprintf("$[0][%d]", index), err.Error())
		}
		chunk, err := buildProxyResponseBody(raw, fmt.Sprintf("$[0][%d]", index))
		if err != nil {
			return err
		}
		events, err := decoder.Decode(chunk)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := emit(event); err != nil {
				return err
			}
		}
	}
	if token, err := stream.Token(); err != nil || token != json.Delim(']') {
		return fail("$[0]", "响应列表没有正常结束")
	}
	for stream.More() {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			return fail("$", err.Error())
		}
		if err := trailerError(buildProxyStreamedMethod, raw); err != nil {
			return err
		}
	}
	if err := reader.failure(buildProxyStreamedMethod, index, nil); err != nil {
		return err
	}
	return decoder.End()
}

// DecodeBuildUnary 解码 ProxyUnaryCall 响应：field 1 为一个 Gemini API GenerateContentResponse JSON
func DecodeBuildUnary(source io.Reader, decoder *BuildStreamDecoder, emit func(Event) error) error {
	raw, err := io.ReadAll(source)
	if err != nil {
		return &StreamInterruptedError{Method: buildProxyUnaryMethod, Err: err}
	}
	decoded, err := decodeJSONValue(raw)
	if err != nil {
		return &ProtocolEvidenceError{Method: buildProxyUnaryMethod, Path: "$", Detail: err.Error(), Raw: cloneRaw(raw)}
	}
	content, err := buildProxyResponseBody(decoded, "$")
	if err != nil {
		return err
	}
	events, err := decoder.Decode(content)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return decoder.End()
}

// buildProxyResponseBody 读取 ProxyResponse oneof：field 1 为 JSON 字符串，field 3 为 Base64 字节
func buildProxyResponseBody(raw json.RawMessage, path string) ([]byte, error) {
	values, err := rawArray(raw, path, raw)
	if err != nil {
		return nil, withMethod(err, buildProxyStreamedMethod)
	}
	if text := rawAt(values, 0); !isJSONNull(text) {
		value, err := rawString(text, path+"[0]", raw)
		if err != nil {
			return nil, withMethod(err, buildProxyStreamedMethod)
		}
		return []byte(value), nil
	}
	if encoded := rawAt(values, 2); !isJSONNull(encoded) {
		value, err := rawString(encoded, path+"[2]", raw)
		if err != nil {
			return nil, withMethod(err, buildProxyStreamedMethod)
		}
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: path + "[2]", Detail: "响应字节不是 Base64", Raw: cloneRaw(raw)}
		}
		return data, nil
	}
	return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: path, Detail: "代理响应缺少正文", Raw: cloneRaw(raw)}
}

// sendBuild 编码并发送 Build 代理请求，返回响应与含 finishReason 校验的解码函数
// 非强制单次模型遇上游不支持原生 unary（405/501/code 12）时切回流式代理重试一次
