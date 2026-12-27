package api

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type responsesRequest struct {
	Model              string            `json:"model"`
	Input              json.RawMessage   `json:"input"`
	Instructions       string            `json:"instructions"`
	Stream             bool              `json:"stream"`
	Tools              []responsesTool   `json:"tools"`
	ToolChoice         json.RawMessage   `json:"tool_choice"`
	Temperature        *float64          `json:"temperature"`
	TopP               *float64          `json:"top_p"`
	MaxOutputTokens    *int64            `json:"max_output_tokens"`
	Reasoning          json.RawMessage   `json:"reasoning"`
	Text               json.RawMessage   `json:"text"`
	PreviousResponseID string            `json:"previous_response_id"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls"`
	Truncation         string            `json:"truncation"`
	Metadata           map[string]string `json:"metadata"`
	Store              *bool             `json:"store"`
	Background         bool              `json:"background"`
	Conversation       json.RawMessage   `json:"conversation"`
	Prompt             json.RawMessage   `json:"prompt"`
	Include            []string          `json:"include"`
	ServiceTier        string            `json:"service_tier"`
	// MaxToolCalls 是本响应内置工具调用总次数的上限
	MaxToolCalls      *int64 `json:"max_tool_calls"`
	ContextManagement []struct {
		Type             string `json:"type"`
		CompactThreshold *int64 `json:"compact_threshold"`
	} `json:"context_management"`
	// split 是 prepareResponses 对 Input 的切分结果
	split splitInput
	// effectiveTools 是合并输入项配置后的工具列表，生成后不再需要保留原始 Input
	effectiveTools []responsesTool
	// hasHistory 表示该请求经 previous_response_id 续接已有对话轮次，输入中的 system 与 developer 消息按对话中途提醒处理
	hasHistory bool
	// media 是图片以外的生成媒体写入 output_text 时的引用方式
	media mediaOutput
}

// inputItems 返回 Input 的切分结果，prepareResponses 已切分同一输入时直接沿用
func (request responsesRequest) inputItems() splitInput {
	if request.split.array && request.Input == nil || bytes.Equal(request.split.raw, request.Input) {
		return request.split
	}
	return splitResponsesInput(request.Input)
}

// compactThreshold 返回 context_management 中 compaction 的触发 token 数，没有时为 0
func (request responsesRequest) compactThreshold() int64 {
	for _, entry := range request.ContextManagement {
		if entry.Type == "compaction" && entry.CompactThreshold != nil {
			return *entry.CompactThreshold
		}
	}
	return 0
}

type responsesTool struct {
	Type              string          `json:"type"`
	Name              string          `json:"name,omitempty"`
	Description       string          `json:"description,omitempty"`
	Parameters        json.RawMessage `json:"parameters,omitempty"`
	SearchContextSize string          `json:"search_context_size,omitempty"`
	UserLocation      json.RawMessage `json:"user_location,omitempty"`
	Filters           json.RawMessage `json:"filters,omitempty"`
	Container         json.RawMessage `json:"container,omitempty"`
	Format            json.RawMessage `json:"format,omitempty"`
	Strict            *bool           `json:"strict,omitempty"`
	Tools             []responsesTool `json:"tools,omitempty"`
	// 以下字段为 image_generation 工具的参数
	Size              string              `json:"size,omitempty"`
	Quality           string              `json:"quality,omitempty"`
	Background        string              `json:"background,omitempty"`
	Complexity        string              `json:"complexity,omitempty"`
	OutputFormat      string              `json:"output_format,omitempty"`
	OutputCompression *int                `json:"output_compression,omitempty"`
	FrameCount        *int                `json:"frame_count,omitempty"`
	FrameDurationMs   *int                `json:"frame_duration_ms,omitempty"`
	InputImageMask    *responsesImageMask `json:"input_image_mask,omitempty"`
	// DisplayWidth、DisplayHeight 与 Environment 为 computer_use_preview 的屏幕尺寸与运行环境
	// Environment 在 shell 工具中为对象，因此保留为 json.RawMessage
	DisplayWidth  int64           `json:"display_width,omitempty"`
	DisplayHeight int64           `json:"display_height,omitempty"`
	Environment   json.RawMessage `json:"environment,omitempty"`
	// SearchContentTypes 是 web_search 工具检索的内容类型 text 与 image
	SearchContentTypes []string `json:"search_content_types,omitempty"`
	// ServerLabel 至 ServerDescription 是 mcp 工具的远程 MCP 服务器设置
	ServerLabel       string            `json:"server_label,omitempty"`
	ServerURL         string            `json:"server_url,omitempty"`
	ConnectorID       string            `json:"connector_id,omitempty"`
	Authorization     string            `json:"authorization,omitempty"`
	Headers           map[string]string `json:"headers,omitempty"`
	AllowedTools      json.RawMessage   `json:"allowed_tools,omitempty"`
	RequireApproval   json.RawMessage   `json:"require_approval,omitempty"`
	ServerDescription string            `json:"server_description,omitempty"`
	// Execution 是 tool_search 与 video_read 工具的执行方，client 时由客户端执行
	Execution string `json:"execution,omitempty"`
}

// clientToolSearch 是客户端执行的 tool_search 在上游声明的函数名、默认说明与默认参数
const (
	clientToolSearch            = "tool_search"
	clientToolSearchDescription = "Search for deferred tools by query and load the matching tools."
	clientToolSearchParameters  = `{"type":"object","properties":{"query":{"type":"string","description":"Search query for deferred tools."},"limit":{"type":"number","description":"Maximum number of tools to return."}},"required":["query"],"additionalProperties":false}`
)

func imageGenerationTool(tools []responsesTool) *responsesTool {
	index := slices.IndexFunc(tools, func(tool responsesTool) bool { return tool.Type == "image_generation" })
	if index < 0 {
		return nil
	}
	return &tools[index]
}

type responsesInputItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Role             string          `json:"role"`
	Content          jsonSlice       `json:"content"`
	CallID           string          `json:"call_id"`
	Name             string          `json:"name"`
	Namespace        string          `json:"namespace"`
	Arguments        string          `json:"arguments"`
	Input            string          `json:"input"`
	Action           json.RawMessage `json:"action"`
	Actions          json.RawMessage `json:"actions"`
	Operation        json.RawMessage `json:"operation"`
	Status           string          `json:"status"`
	Output           json.RawMessage `json:"output"`
	EncryptedContent string          `json:"encrypted_content"`
}

type responseState struct {
	ParentID           string
	Contents           []aistudio.Content
	InlineInstructions []string
	// ToolSteps 是本节点输入中带工具增删的 Interactions system_input 步骤
	ToolSteps   []json.RawMessage
	Record      *responseRecord
	Interaction *interactionRecord
}

// responseRecord 是 Responses 接口保存的响应对象、输入项与输出项
type responseRecord struct {
	Model      string
	Shell      json.RawMessage
	Input      []storedItem
	Output     []storedItem
	Background bool
	// Stream 为后台流式响应的事件记录
	Stream *streamLog `json:"-"`
	// Include 是创建请求的 include，查询时与查询参数的 include 一起决定输出项的可选字段
	Include []string
}

// storedItem 是带 ID 的 Responses 输入或输出项
type storedItem struct {
	ID  string
	Raw json.RawMessage
}

const (
	responseStateCapacity = 256
	// responseStateCacheItemLimit 与 responseStateCacheBytes 限制 persist 启用时已落盘节点正文在内存中的保留体积
	// 超出上限时仅保留索引，访问时按需从持久层读取
	responseStateCacheItemLimit = 256 << 10
	responseStateCacheBytes     = 8 << 20
)

// responseHistory 是续接起点的响应 ID 及其按顺序展开的完整上下文
type responseHistory struct {
	ID                 string
	Model              string
	Interaction        bool
	Contents           []aistudio.Content
	InlineInstructions []string
	// ToolSteps 是续接链上按先后排列的 Interactions system_input 工具增删步骤
	ToolSteps []json.RawMessage
	Items     []storedItem
	// Upstream、AccountID 与 Agent 是续接起点为 agent 后台任务时的上游 interaction ID、所属账户与 agent
	Upstream  string
	AccountID string
	Agent     string
}

// StateStore 持久保存续接节点：Index 按保存顺序返回服务启动前保存的节点，Read 在访问时读出节点正文，Save 排队写入并立即返回
// 约束：Save 按调用顺序提交，提交后在另一个 goroutine 中调用 done
type StateStore interface {
	Index() []StateNode
	Read(id string) ([]byte, bool)
	Save(saved []SavedState, removed []string, done func(error))
}

// StateNode 是已保存续接节点的 ID 与续接起点
type StateNode struct {
	ID       string
	ParentID string
}

type SavedState struct {
	ID       string
	ParentID string
	Data     []byte
}

// responseStateStore 管理 Responses 与 Interactions 的续接节点索引、内存缓存与持久化提交
// 约束：persist 初始化后只读；mu 保护其余全部字段；持久化写入在锁内排队，提交时不持锁
type responseStateStore struct {
	mu sync.Mutex
	// states 是正文已载入内存的节点
	states map[string]responseState
	// parents 是全部节点的续接起点，正文还在 persist 中的节点也在其中
	parents map[string]string
	order   []string
	// streams 独立保留后台流式响应与交互的事件记录，节点正文落盘释放后仍可续传
	streams map[string]*streamLog
	// sizes 与 cachedBytes 记录 persist 启用时留在 states 中的已落盘节点估算字节数
	sizes       map[string]int
	cachedBytes int
	// versions 标记每个节点的内存版本，落盘提交后只处理版本未变的节点
	versions    map[string]uint64
	nextVersion uint64
	persist     StateStore
}

// newResponseStateStore 创建续接节点存储，persist 非空时读回其中保存的节点索引，正文在访问时载入，之后的变化写入 persist
func newResponseStateStore(persist StateStore) *responseStateStore {
	store := &responseStateStore{
		states:   make(map[string]responseState),
		parents:  make(map[string]string),
		streams:  make(map[string]*streamLog),
		sizes:    make(map[string]int),
		versions: make(map[string]uint64),
		persist:  persist,
	}
	if persist == nil {
		return store
	}
	index := persist.Index()
	if len(index) > 0 {
		store.parents = make(map[string]string, len(index))
		store.order = make([]string, 0, len(index))
	}
	for _, node := range index {
		store.parents[node.ID] = node.ParentID
		store.order = append(store.order, node.ID)
	}
	return store
}

// recordStreamLocked 在持锁下将后台流式事件记录独立记入 store.streams，防止正文被 cacheLocked 淘汰后丢失流状态
func (store *responseStateStore) recordStreamLocked(id string, state responseState) {
	switch {
	case state.Record != nil && state.Record.Stream != nil:
		store.streams[id] = state.Record.Stream
	case state.Interaction != nil && state.Interaction.stream != nil:
		store.streams[id] = state.Interaction.stream
	}
}

func (store *responseStateStore) attachStreamLocked(id string, state *responseState) {
	stream := store.streams[id]
	if stream == nil {
		return
	}
	if state.Record != nil && state.Record.Stream == nil {
		state.Record.Stream = stream
	}
	if state.Interaction != nil && state.Interaction.stream == nil {
		state.Interaction.stream = stream
	}
}

// cacheLocked 在预算内把已落盘节点正文保留在 states 中，超出总预算时按写入顺序释放最旧的已落盘正文
func (store *responseStateStore) cacheLocked(id string, state responseState, size int) {
	if old, exists := store.sizes[id]; exists {
		store.cachedBytes -= old
		delete(store.sizes, id)
	}
	if size > responseStateCacheItemLimit {
		delete(store.states, id)
		return
	}
	store.states[id] = state
	store.sizes[id] = size
	store.cachedBytes += size
	for _, candidate := range store.order {
		if store.cachedBytes <= responseStateCacheBytes {
			break
		}
		if candidate == id {
			continue
		}
		if old, exists := store.sizes[candidate]; exists {
			delete(store.states, candidate)
			delete(store.sizes, candidate)
			store.cachedBytes -= old
		}
	}
}

// stateLocked 返回节点，正文还在 persist 中时读出并在预算内保留于内存
func (store *responseStateStore) stateLocked(id string) (responseState, bool) {
	if state, exists := store.states[id]; exists {
		return state, true
	}
	if _, exists := store.parents[id]; !exists {
		return responseState{}, false
	}
	data, ok := store.persist.Read(id)
	var state responseState
	if !ok || json.Unmarshal(data, &state) != nil {
		return responseState{}, false
	}
	store.attachStreamLocked(id, &state)
	if len(data) <= responseStateCacheItemLimit {
		store.cacheLocked(id, state, len(data))
	}
	return state, true
}

// putLocked 写入内存节点、递增版本并移出已落盘缓存计数
func (store *responseStateStore) putLocked(id string, state responseState) {
	store.nextVersion++
	store.versions[id] = store.nextVersion
	if old, exists := store.sizes[id]; exists {
		store.cachedBytes -= old
		delete(store.sizes, id)
	}
	store.states[id] = state
	store.parents[id] = state.ParentID
	store.recordStreamLocked(id, state)
}

// persistLocked 编码已结束节点并排队本次持久化写入
// 进行中的后台响应与交互无法跨重启续跑，仅落盘终态；落盘成功后按内存预算回收节点正文
func (store *responseStateStore) persistLocked(saved, removed []string) {
	if store.persist == nil {
		return
	}
	type savedVersion struct {
		id      string
		version uint64
		size    int
	}
	states := make([]SavedState, 0, len(saved))
	tracked := make([]savedVersion, 0, len(saved))
	for _, id := range saved {
		if state, exists := store.states[id]; exists && state.finished() {
			data, _ := json.Marshal(state)
			states = append(states, SavedState{ID: id, ParentID: state.ParentID, Data: data})
			tracked = append(tracked, savedVersion{id: id, version: store.versions[id], size: len(data)})
		}
	}
	store.persist.Save(states, removed, func(err error) {
		if err != nil {
			return
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		for _, item := range tracked {
			if state, exists := store.states[item.id]; exists && store.versions[item.id] == item.version {
				store.cacheLocked(item.id, state, item.size)
			}
		}
	})
}

func (state responseState) finished() bool {
	var object json.RawMessage
	switch {
	case state.Record != nil:
		object = state.Record.Shell
	case state.Interaction != nil:
		object = state.Interaction.object
	}
	var status struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(object, &status)
	return status.Status != "queued" && status.Status != "in_progress"
}

func (store *responseStateStore) Load(id string) (responseHistory, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	history := responseHistory{ID: id, Contents: make([]aistudio.Content, 0), InlineInstructions: make([]string, 0)}
	chain := make([]responseState, 0)
	for cursor := id; cursor != ""; {
		state, exists := store.stateLocked(cursor)
		if !exists {
			return responseHistory{}, false
		}
		chain = append(chain, state)
		cursor = state.ParentID
	}
	if len(chain) > 0 {
		head := chain[0]
		history.Interaction = head.Interaction != nil
		if head.Interaction != nil {
			history.Upstream, history.AccountID, history.Agent = head.Interaction.upstream, head.Interaction.account, head.Interaction.agent
		}
		if head.Record != nil {
			history.Model = head.Record.Model
		}
	}
	for index := len(chain) - 1; index >= 0; index-- {
		history.Contents = append(history.Contents, cloneResponseContents(chain[index].Contents)...)
		history.InlineInstructions = append(history.InlineInstructions, chain[index].InlineInstructions...)
		history.ToolSteps = append(history.ToolSteps, chain[index].ToolSteps...)
		if record := chain[index].Record; record != nil {
			history.Items = append(append(history.Items, record.Input...), record.Output...)
		}
	}
	return history, true
}

// Store 保存本次输入与生成输出组成的续接节点；续接起点在生成期间已被淘汰时，把请求开始时读取的完整上下文并入该节点
func (store *responseStateStore) Store(id string, previous responseHistory, result generationResult, state responseState) {
	state.ParentID = previous.ID
	state.Contents = cloneResponseContents(state.Contents)
	if output := responseHistoryOutput(result); len(output.Parts) > 0 {
		state.Contents = append(state.Contents, output)
	}
	state.InlineInstructions = append([]string(nil), state.InlineInstructions...)
	store.mu.Lock()
	if _, exists := store.parents[previous.ID]; previous.ID != "" && !exists {
		state.ParentID = ""
		state.Contents = append(cloneResponseContents(previous.Contents), state.Contents...)
		state.InlineInstructions = append(append([]string(nil), previous.InlineInstructions...), state.InlineInstructions...)
		state.ToolSteps = slices.Concat(previous.ToolSteps, state.ToolSteps)
		if state.Record != nil {
			state.Record.Input = append(append([]storedItem(nil), previous.Items...), state.Record.Input...)
		}
	}
	if _, exists := store.parents[id]; !exists {
		store.order = append(store.order, id)
	}
	store.putLocked(id, state)
	saved, removed := []string{id}, []string(nil)
	for len(store.order) > responseStateCapacity {
		evicted := store.order[0]
		store.order[0] = ""
		store.order = store.order[1:]
		saved = append(saved, store.removeLocked(evicted)...)
		removed = append(removed, evicted)
	}
	if cap(store.order) > responseStateCapacity*2 && len(store.order) <= responseStateCapacity {
		compacted := make([]string, len(store.order), responseStateCapacity+1)
		copy(compacted, store.order)
		store.order = compacted
	}
	store.persistLocked(saved, removed)
	store.mu.Unlock()
}

// removeLocked 删除一个节点，并把它的上下文并入以它为续接起点的子节点，返回这些子节点的 ID
func (store *responseStateStore) removeLocked(id string) []string {
	parent, _ := store.stateLocked(id)
	var children []string
	for childID, parentID := range store.parents {
		if parentID == id {
			children = append(children, childID)
		}
	}
	singleChild := len(children) == 1
	for _, childID := range children {
		child, _ := store.stateLocked(childID)
		child.ParentID = parent.ParentID
		if singleChild {
			child.Contents = append(parent.Contents, child.Contents...)
			child.InlineInstructions = append(parent.InlineInstructions, child.InlineInstructions...)
		} else {
			child.Contents = append(cloneResponseContents(parent.Contents), child.Contents...)
			child.InlineInstructions = append(append([]string(nil), parent.InlineInstructions...), child.InlineInstructions...)
		}
		child.ToolSteps = slices.Concat(parent.ToolSteps, child.ToolSteps)
		if child.Record != nil && parent.Record != nil {
			merged := *child.Record
			if singleChild {
				merged.Input = append(append(parent.Record.Input, parent.Record.Output...), child.Record.Input...)
			} else {
				merged.Input = append(append(append([]storedItem(nil), parent.Record.Input...), parent.Record.Output...), child.Record.Input...)
			}
			child.Record = &merged
		}
		store.putLocked(childID, child)
	}
	delete(store.states, id)
	delete(store.parents, id)
	delete(store.streams, id)
	delete(store.versions, id)
	if old, exists := store.sizes[id]; exists {
		store.cachedBytes -= old
		delete(store.sizes, id)
	}
	return children
}

// Response 返回保存的 Responses 响应对象、是否后台创建以及是否存在
func (store *responseStateStore) Response(id string, include []string) (json.RawMessage, bool, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	state, exists := store.stateLocked(id)
	if !exists || state.Record == nil {
		return nil, false, false
	}
	var shell map[string]json.RawMessage
	_ = json.Unmarshal(state.Record.Shell, &shell)
	include = slices.Concat(state.Record.Include, include)
	output := make([]any, 0, len(state.Record.Output))
	for _, item := range state.Record.Output {
		var object map[string]any
		_ = json.Unmarshal(item.Raw, &object)
		output = append(output, responseIncludeView(object, include))
	}
	shell["output"], _ = json.Marshal(output)
	encoded, _ := officialOrder("responses", shell).MarshalJSON()
	return encoded, state.Record.Background, true
}

// Stream 返回以 background 与 stream 创建的响应的事件记录
func (store *responseStateStore) Stream(id string) (*streamLog, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	state, exists := store.stateLocked(id)
	if !exists || state.Record == nil || state.Record.Stream == nil {
		return nil, false
	}
	return state.Record.Stream, true
}

func (store *responseStateStore) Interaction(id string) (*interactionRecord, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	state, _ := store.stateLocked(id)
	return state.Interaction, state.Interaction != nil
}

// InputItems 返回生成该响应时的全部输入项：续接链上各前序响应的输入与输出，以及本次输入
func (store *responseStateStore) InputItems(id string) ([]storedItem, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	state, exists := store.stateLocked(id)
	if !exists || state.Record == nil {
		return nil, false
	}
	items := append([]storedItem(nil), state.Record.Input...)
	for parentID := state.ParentID; parentID != ""; {
		parent, _ := store.stateLocked(parentID)
		if parent.Record != nil {
			items = append(append(append([]storedItem(nil), parent.Record.Input...), parent.Record.Output...), items...)
		}
		parentID = parent.ParentID
	}
	return items, true
}

// Delete 删除 Responses 接口保存的响应，interaction 为 true 时删除 Interactions 接口保存的交互，以它为起点的续接保留完整上下文
func (store *responseStateStore) Delete(id string, interaction bool) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	if state, exists := store.stateLocked(id); !exists || (state.Interaction != nil) != interaction {
		return false
	}
	store.persistLocked(store.removeLocked(id), []string{id})
	store.order = slices.DeleteFunc(store.order, func(value string) bool { return value == id })
	return true
}

// ResolveItems 将输入中的 item_reference 替换为已保存的同 ID 输入或输出项
func (store *responseStateStore) ResolveItems(input splitInput) (splitInput, error) {
	if !slices.ContainsFunc(input.heads, responsesItemHead.reference) {
		return input, nil
	}
	items := slices.Clone(input.items)
	store.mu.Lock()
	defer store.mu.Unlock()
	for index, head := range input.heads {
		if !head.reference() {
			continue
		}
		found := false
		for stateID := range store.parents {
			state, _ := store.stateLocked(stateID)
			if state.Record == nil {
				continue
			}
			for _, stored := range slices.Concat(state.Record.Input, state.Record.Output) {
				if stored.ID == head.ID {
					items[index], found = stored.Raw, true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			return splitInput{}, fmt.Errorf("item %q was not found", head.ID)
		}
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return splitInput{}, err
	}
	return splitResponsesInput(encoded), nil
}

type responsesItemHead struct {
	Type string `json:"type"`
	Role string `json:"role"`
	ID   string `json:"id"`
	// invalid 表示该项不能完整解析为类型、角色与 ID
	invalid bool
}

// reference 返回输入项是否引用已保存的项：item_reference 或只带 ID 的项
func (head responsesItemHead) reference() bool {
	return !head.invalid && (head.Type == "item_reference" || head.Type == "" && head.Role == "" && head.ID != "")
}

// splitInput 是切分一次的 Responses 输入：array 表示原文是数组，items、heads、parsed 与 parsedOK 按位置对应
type splitInput struct {
	raw      json.RawMessage
	array    bool
	items    []json.RawMessage
	heads    []responsesItemHead
	parsed   []responsesInputItem
	parsedOK []bool
}

// splitResponsesInput 零拷贝按字节偏移把 Responses 输入数组切分为各输入项原文与类型、角色和 ID
func splitResponsesInput(raw json.RawMessage) splitInput {
	input := splitInput{raw: raw}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return input
	}
	decoder := jsontext.NewDecoder(bytes.NewBuffer(raw))
	token, err := decoder.ReadToken()
	if err != nil || token.Kind() != '[' {
		return input
	}
	var items []json.RawMessage
	for decoder.PeekKind() != ']' {
		start := decoder.InputOffset()
		if err := decoder.SkipValue(); err != nil {
			return input
		}
		end := decoder.InputOffset()
		elem := bytes.TrimSpace(raw[start:end])
		if len(elem) > 0 && elem[0] == ',' {
			elem = bytes.TrimSpace(elem[1:])
		}
		items = append(items, json.RawMessage(elem))
	}
	if _, err := decoder.ReadToken(); err != nil {
		return input
	}
	if _, err := decoder.ReadToken(); err != io.EOF {
		return input
	}
	input.array = true
	input.items = items
	input.heads, input.parsed, input.parsedOK = parseResponsesInputItems(items)
	return input
}

func parseResponsesInputItems(items []json.RawMessage) ([]responsesItemHead, []responsesInputItem, []bool) {
	heads := make([]responsesItemHead, len(items))
	parsed := make([]responsesInputItem, len(items))
	parsedOK := make([]bool, len(items))
	for index, item := range items {
		if json.Unmarshal(item, &parsed[index]) == nil {
			heads[index] = responsesItemHead{Type: parsed[index].Type, Role: parsed[index].Role, ID: parsed[index].ID}
			parsedOK[index] = true
			continue
		}
		heads[index].invalid = json.Unmarshal(item, &heads[index]) != nil
	}
	return heads, parsed, parsedOK
}

func (input splitInput) hasType(kinds ...string) bool {
	return slices.ContainsFunc(input.heads, func(head responsesItemHead) bool { return slices.Contains(kinds, head.Type) })
}

func cloneResponseContents(contents []aistudio.Content) []aistudio.Content {
	cloned := append([]aistudio.Content(nil), contents...)
	for index := range cloned {
		cloned[index].Parts = append([]aistudio.Part(nil), contents[index].Parts...)
	}
	return cloned
}
