package aistudio

import (
	"encoding/json"
	"fmt"
	"strings"
)

// AssistantStreamDecoder 按 docs/build.md「任务流」把写代码助手的步骤快照流解码为增量事件
// 单流独占，非并发安全
func (d *AssistantStreamDecoder) decodeQuestion(action []json.RawMessage, path string, evidence json.RawMessage) ([]Event, bool, error) {
	toolRaw := rawAt(action, 21)
	if isJSONNull(toolRaw) || d.called {
		return nil, false, nil
	}
	tool, err := rawArray(toolRaw, path+"[21]", evidence)
	if err != nil {
		return nil, false, withMethod(err, d.streamMethod())
	}
	pairs, err := rawArray(rawAt(tool, 3), path+"[21][3]", evidence)
	if err != nil {
		return nil, false, withMethod(err, d.streamMethod())
	}
	arguments := map[string]string{}
	for index, pairRaw := range pairs {
		pairPath := fmt.Sprintf("%s[21][3][%d]", path, index)
		pair, err := rawArray(pairRaw, pairPath, evidence)
		if err != nil {
			return nil, false, withMethod(err, d.streamMethod())
		}
		name, err := rawString(rawAt(pair, 0), pairPath+"[0]", evidence)
		if err != nil {
			return nil, false, withMethod(err, d.streamMethod())
		}
		if arguments[name], err = rawString(rawAt(pair, 1), pairPath+"[1]", evidence); err != nil {
			return nil, false, withMethod(err, d.streamMethod())
		}
	}
	if arguments["tag"] != assistantQuestionTool {
		return nil, false, nil
	}
	var questions []struct {
		Question string   `json:"question"`
		Options  []string `json:"options"`
	}
	if err := json.Unmarshal([]byte(arguments["questions"]), &questions); err != nil {
		return nil, true, &ProtocolEvidenceError{Method: d.streamMethod(), Path: path + "[21][3]", Detail: "ask_question 的 questions 不是问题列表: " + err.Error(), Raw: cloneRaw(evidence)}
	}
	var text strings.Builder
	for _, question := range questions {
		if question.Question == assistantCallQuestion {
			continue
		}
		if d.wroteText || text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(question.Question)
		for _, option := range question.Options {
			text.WriteString("\n- " + option)
		}
	}
	if text.Len() == 0 {
		return nil, true, nil
	}
	d.wroteText = true
	return []Event{{Kind: EventText, Text: text.String()}}, true, nil
}

// decodeSearch 把完成的 search_web 工具动作（field 19：查询、域名、摘要、[标题, 链接] 列表）并入搜索来源，查询与摘要记入 searches
func (d *AssistantStreamDecoder) decodeSearch(action []json.RawMessage, path string, evidence json.RawMessage) error {
	searchRaw := rawAt(action, 18)
	if isJSONNull(searchRaw) {
		return nil
	}
	search, err := rawArray(searchRaw, path+"[18]", evidence)
	if err != nil {
		return withMethod(err, d.streamMethod())
	}
	query, err := rawString(rawAt(search, 0), path+"[18][0]", evidence)
	if err != nil {
		return withMethod(err, d.streamMethod())
	}
	if d.grounding == nil {
		d.grounding = &GroundingMetadata{}
	}
	d.grounding.WebSearchQueries = append(d.grounding.WebSearchQueries, query)
	if summaryRaw := rawAt(search, 2); !isJSONNull(summaryRaw) {
		summary, err := rawString(summaryRaw, path+"[18][2]", evidence)
		if err != nil {
			return withMethod(err, d.streamMethod())
		}
		d.searches = append(d.searches, fmt.Sprintf(assistantSearchTranscript, query, summary))
	}
	if resultsRaw := rawAt(search, 3); !isJSONNull(resultsRaw) {
		results, err := rawArray(resultsRaw, path+"[18][3]", evidence)
		if err != nil {
			return withMethod(err, d.streamMethod())
		}
		for index, resultRaw := range results {
			resultPath := fmt.Sprintf("%s[18][3][%d]", path, index)
			result, err := rawArray(resultRaw, resultPath, evidence)
			if err != nil {
				return withMethod(err, d.streamMethod())
			}
			title, err := rawString(rawAt(result, 0), resultPath+"[0]", evidence)
			if err != nil {
				return withMethod(err, d.streamMethod())
			}
			uri, err := rawString(rawAt(result, 1), resultPath+"[1]", evidence)
			if err != nil {
				return withMethod(err, d.streamMethod())
			}
			d.grounding.Chunks = append(d.grounding.Chunks, GroundingChunk{Source: "web", URI: uri, Title: title})
		}
	}
	return nil
}

// recorded 返回记录的搜索来源与各步骤用量之和
func (d *AssistantStreamDecoder) recorded() []Event {
	var events []Event
	if d.grounding != nil {
		events = append(events, Event{Kind: EventGrounding, Grounding: d.grounding})
	}
	if len(d.usage) > 0 {
		var total Usage
		for _, usage := range d.usage {
			total.InputTokens += usage.InputTokens
			total.CachedTokens += usage.CachedTokens
			total.OutputTokens += usage.OutputTokens
			total.TotalTokens += usage.TotalTokens
		}
		events = append(events, Event{Kind: EventUsage, Usage: &total})
	}
	return events
}

// End 在本轮回复结束、函数调用之后模型继续输出正文或流结束时返回扣下的正文或函数调用、搜索来源、各步骤用量之和与完成事件
func (d *AssistantStreamDecoder) End() ([]Event, error) {
	if d.pendingErr != nil {
		return nil, d.pendingErr
	}
	if !d.finished && !d.stopped && !d.called && !d.wroteText {
		return nil, &ProtocolEvidenceError{Method: d.streamMethod(), Path: "$", Detail: "流结束前没有完成的模型回复"}
	}
	var events []Event
	switch {
	case d.block && d.called:
		opening := strings.IndexByte(d.held, '\n')
		info := strings.TrimSpace(d.held[len(assistantFence):opening])
		if calls, ok := assistantCalls(d.held[opening+1:], info == "function_calls", d.Functions); ok {
			events = calls
		} else {
			d.stopped = true
		}
	case d.block:
		events = d.callBlock(d.held + "\n" + assistantFence)
	case !d.called && d.held != "" && (!(d.malformed || d.invalidTool) || strings.TrimSpace(d.held) != ""):
		events = []Event{{Kind: EventText, Text: d.held}}
	}
	events = append(events, d.recorded()...)
	// 1 为 stop，10 为 malformed_function_call
	finish := decodeFinishReason(1)
	if !d.called && (d.malformed || d.invalidTool) {
		finish = decodeFinishReason(10)
	}
	return append(events, Event{Kind: EventFinish, FinishReason: finish}), nil
}

// decodeAssistantUsage 解码步骤用量 [未命中缓存的输入, 输出, 缓存命中]
func decodeAssistantUsage(method string, raw json.RawMessage, path string, evidence json.RawMessage) (Usage, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return Usage{}, withMethod(err, method)
	}
	numbers := make([]int64, 3)
	for index := range numbers {
		if value := rawAt(values, index); !isJSONNull(value) {
			numbers[index], err = rawInt64(value, fmt.Sprintf("%s[%d]", path, index), evidence)
			if err != nil {
				return Usage{}, withMethod(err, method)
			}
		}
	}
	input := numbers[0] + numbers[2]
	return Usage{InputTokens: input, CachedTokens: numbers[2], OutputTokens: numbers[1], TotalTokens: input + numbers[1]}, nil
}
