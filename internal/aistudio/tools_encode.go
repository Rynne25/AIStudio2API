package aistudio

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// encodeRequestedToolsWithNames 按 names 把函数声明名换成 Playground 函数名后编码 Tool 数组，names 中没有的名称按 wireFunctionName 改写，见 docs/protocol.md「函数与 Google 工具」
// Tool 槽位（索引 = field-1）：0 codeExecution、1 functionDeclarations、3 googleSearch、
// 5 computerUse、7 urlContext、8 mcpServers、10 googleMaps
func encodeRequestedToolsWithNames(tools Tools, names map[string]string) ([]any, bool, error) {
	switch tools.ToolConfig.Mode {
	case "none":
		return nil, true, nil
	case "", "auto", "required", "validated":
	default:
		return nil, false, fmt.Errorf("未知 tool choice %q", tools.ToolConfig.Mode)
	}
	if len(tools.Functions) == 0 && len(tools.Google) == 0 && tools.GoogleSearch == nil && tools.ComputerUse == nil && len(tools.MCPServers) == 0 {
		return nil, false, nil
	}
	wire := make([]any, 0, len(tools.Google)+2)
	if len(tools.Functions) > 0 {
		declarations := make([]any, 0, len(tools.Functions))
		for index, declaration := range tools.Functions {
			declaration.Name = mapWireFunctionName(names, declaration.Name)
			encoded, err := encodeFunctionDeclaration(declaration)
			if err != nil {
				return nil, false, fmt.Errorf("编码 function declaration %d: %w", index, err)
			}
			declarations = append(declarations, encoded)
		}
		wire = append(wire, []any{nil, declarations})
	}
	search := GoogleSearchOptions{}
	searchRequested := tools.GoogleSearch != nil
	if tools.GoogleSearch != nil {
		search = *tools.GoogleSearch
	}
	for _, name := range tools.Google {
		search.WebSearch = search.WebSearch || name == "google_search"
		search.ImageSearch = search.ImageSearch || name == "image_search"
		searchRequested = searchRequested || name == "google_search" || name == "image_search"
	}
	if searchRequested && !search.WebSearch && !search.ImageSearch {
		search.WebSearch = true
	}
	searchEncoded := false
	for _, name := range tools.Google {
		switch name {
		case "code_execution":
			wire = append(wire, []any{[]any{}})
		case "google_search", "image_search":
			if !searchEncoded {
				wire = append(wire, encodeSearchTool(search))
				searchEncoded = true
			}
		case "url_context":
			tool := make([]any, 8)
			tool[7] = []any{}
			wire = append(wire, tool)
		case "google_maps":
			tool := make([]any, 11)
			tool[10] = []any{}
			if tools.MapsWidget {
				tool[10] = []any{true}
			}
			wire = append(wire, tool)
		default:
			return nil, false, fmt.Errorf("未知 Google tool %q", name)
		}
	}
	if searchRequested && !searchEncoded {
		wire = append(wire, encodeSearchTool(search))
	}
	if computer := tools.ComputerUse; computer != nil {
		environment, ok := computerEnvironments[computer.Environment]
		if !ok {
			return nil, false, fmt.Errorf("computer use environment %q 不受支持", computer.Environment)
		}
		options := []any{nil, nil, environment}
		if len(computer.ExcludedPredefinedFunctions) > 0 {
			options = append(options, nil, computer.ExcludedPredefinedFunctions)
		}
		tool := make([]any, 6)
		tool[5] = options
		wire = append(wire, tool)
	}
	if len(tools.MCPServers) > 0 {
		servers := make([]any, 0, len(tools.MCPServers))
		for _, server := range tools.MCPServers {
			encoded, err := encodeMCPServer(server)
			if err != nil {
				return nil, false, err
			}
			servers = append(servers, encoded)
		}
		tool := make([]any, 9)
		tool[8] = servers
		wire = append(wire, tool)
	}
	return wire, true, nil
}

// computerEnvironments 是 Tool.ComputerUse.Environment 的取值
var computerEnvironments = map[string]int64{"": 1, "ENVIRONMENT_UNSPECIFIED": 1, "ENVIRONMENT_BROWSER": 1}

// encodeMCPServer 编码 Tool.McpServer：名称、Streamable HTTP 连接与允许调用的工具
func encodeMCPServer(server MCPServer) ([]any, error) {
	transport := []any{server.URL, nil, nil, nil, nil}
	if len(server.Headers) > 0 {
		names := make([]string, 0, len(server.Headers))
		for name := range server.Headers {
			names = append(names, name)
		}
		sort.Strings(names)
		headers := make([]any, 0, len(names))
		for _, name := range names {
			headers = append(headers, []any{name, server.Headers[name]})
		}
		transport[1] = headers
	}
	for index, value := range []string{server.Timeout, server.SSEReadTimeout} {
		if value == "" {
			continue
		}
		duration, err := time.ParseDuration(value)
		if err != nil {
			return nil, fmt.Errorf("MCP server %s timeout: %w", server.Name, err)
		}
		transport[2+index] = []any{int64(duration / time.Second), int64(duration % time.Second)}
	}
	if server.TerminateOnClose != nil {
		transport[4] = *server.TerminateOnClose
	}
	encoded := []any{server.Name, transport}
	if len(server.AllowedTools) > 0 {
		encoded = append(encoded, []any{[]any{server.AllowedTools}})
	}
	return encoded, nil
}

// encodeSearchTool 编码 Tool field 4 GoogleSearch：[timeRange, [webSearch, imageSearch]]
func encodeSearchTool(options GoogleSearchOptions) []any {
	length := 1
	if options.ImageSearch {
		length = 2
	}
	searchTypes := make([]any, length)
	if options.WebSearch {
		searchTypes[0] = []any{}
	}
	if options.ImageSearch {
		searchTypes[1] = []any{}
	}
	searchConfig := []any{nil, searchTypes}
	if options.TimeRange != nil {
		searchConfig[0] = encodeGoogleSearchTimeRange(*options.TimeRange)
	}
	return []any{nil, nil, nil, searchConfig}
}

func encodeGoogleSearchTimeRange(value GoogleSearchTimeRange) []any {
	wire := make([]any, 2)
	if !value.StartTime.IsZero() {
		wire[0] = encodeGoogleTimestamp(value.StartTime)
	}
	if !value.EndTime.IsZero() {
		wire[1] = encodeGoogleTimestamp(value.EndTime)
	}
	return wire
}

func encodeGoogleTimestamp(value time.Time) []any {
	return []any{strconv.FormatInt(value.Unix(), 10)}
}

// functionBehaviors 是 FunctionDeclaration field 5 的取值
var functionBehaviors = map[string]int64{"BLOCKING": 1, "NON_BLOCKING": 2}

// functionBehavior 返回函数调用方式的规范名称与 wire 取值，未设置或为 UNSPECIFIED 时返回空名称
func functionBehavior(declaration FunctionDeclaration) (string, int64, error) {
	name := strings.ToUpper(declaration.Behavior)
	if name == "" || name == "UNSPECIFIED" {
		return "", 0, nil
	}
	value, ok := functionBehaviors[name]
	if !ok {
		return "", 0, fmt.Errorf("behavior %q 无效，可用 BLOCKING 或 NON_BLOCKING", declaration.Behavior)
	}
	return name, value, nil
}

// maxWireFunctionNameLength 是 Playground GenerateContent 与 CountTokens 接受的最长函数名
const maxWireFunctionNameLength = 63
