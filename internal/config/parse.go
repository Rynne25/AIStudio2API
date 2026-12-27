package config

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ParseFirstEventHedge 解析 FIRST_EVENT_HEDGE，返回是否按近期 p95 自适应与自定义的等待时长，off 时都为零值
func ParseFirstEventHedge(value string) (bool, time.Duration, error) {
	switch value {
	case FirstEventHedgeOff:
		return false, 0, nil
	case FirstEventHedgeAuto:
		return true, 0, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return false, 0, fmt.Errorf("FIRST_EVENT_HEDGE 必须是 off、auto 或正整数秒")
	}
	return false, time.Duration(seconds) * time.Second, nil
}

// ParseFirstEventTimeout 解析 FIRST_EVENT_TIMEOUT，返回单次尝试等待首个事件的最长时间，off 时为零值
func ParseFirstEventTimeout(value string) (time.Duration, error) {
	if value == FirstEventTimeoutOff {
		return 0, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("FIRST_EVENT_TIMEOUT 必须是 off 或正整数秒")
	}
	return time.Duration(seconds) * time.Second, nil
}

// ParseAccountSwitchInterval 解析 ACCOUNT_SWITCH_INTERVAL，返回同一请求内换号前的最短等待间隔，off 时为零值
func ParseAccountSwitchInterval(value string) (time.Duration, error) {
	if value == AccountSwitchIntervalOff {
		return 0, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("ACCOUNT_SWITCH_INTERVAL 必须是 off 或正整数秒")
	}
	return time.Duration(seconds) * time.Second, nil
}

// ParseMaxQuotaSwitches 解析 MAX_QUOTA_SWITCHES，返回额度失败时的换号次数上限与是否启用上限，off 时不限制
func ParseMaxQuotaSwitches(value string) (int, bool, error) {
	if value == MaxQuotaSwitchesOff {
		return 0, false, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 0 {
		return 0, false, fmt.Errorf("MAX_QUOTA_SWITCHES 必须是 off、0 或正整数")
	}
	return limit, true, nil
}

// ParseMaxHighDemandSwitches 解析 MAX_HIGH_DEMAND_SWITCHES，返回上游 503 后的换号次数上限与是否单独计数，shared 时与其他失败共用
func ParseMaxHighDemandSwitches(value string) (int, bool, error) {
	if value == MaxHighDemandSwitchesShared {
		return 0, false, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 0 {
		return 0, false, fmt.Errorf("MAX_HIGH_DEMAND_SWITCHES 必须是 shared、0 或正整数")
	}
	return limit, true, nil
}

// ModelList 解析逗号分隔的模型 ID 列表
func ModelList(value string) []string {
	var models []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimPrefix(strings.TrimSpace(item), "models/"); item != "" && !slices.Contains(models, item) {
			models = append(models, item)
		}
	}
	return models
}

// ModelAlias 表示客户端模型名到目录模型 ID 的一项映射
type ModelAlias struct {
	Alias string
	Model string
}

// ParseAPIKeyAccounts 解析逗号分隔的 API key:账户|账户，以最后一个冒号分隔，跳过不在 apiKeys 中的 key
func ParseAPIKeyAccounts(value string, apiKeys string) (map[string][]string, error) {
	keys := APIKeys(apiKeys)
	accounts := make(map[string][]string)
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		key := strings.TrimSpace(item[:max(index, 0)])
		ids := accountIDs(item[index+1:])
		if index < 0 || key == "" || len(ids) == 0 {
			return nil, fmt.Errorf("API_KEY_ACCOUNTS 的每一项写成 API key:账户|账户")
		}
		if !slices.Contains(keys, key) {
			continue
		}
		if _, exists := accounts[key]; exists {
			return nil, fmt.Errorf("API_KEY_ACCOUNTS 中同一 key 重复")
		}
		accounts[key] = ids
	}
	return accounts, nil
}

// ParseModelAccounts 解析逗号分隔的 模型 ID:账户|账户，以最后一个冒号分隔，返回每个模型可用的账户 ID
func ParseModelAccounts(value string) (map[string][]string, error) {
	accounts := make(map[string][]string)
	for item := range strings.SplitSeq(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		model := strings.TrimPrefix(strings.TrimSpace(item[:max(index, 0)]), "models/")
		ids := accountIDs(item[index+1:])
		if index < 0 || model == "" || len(ids) == 0 {
			return nil, fmt.Errorf("MODEL_ACCOUNTS 的每一项写成 模型 ID:账户|账户，%q 不符合", item)
		}
		if _, exists := accounts[model]; exists {
			return nil, fmt.Errorf("MODEL_ACCOUNTS 中模型 %s 重复", model)
		}
		accounts[model] = ids
	}
	return accounts, nil
}

func accountIDs(value string) []string {
	var ids []string
	for id := range strings.SplitSeq(value, "|") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// APIKeys 返回 PROXY_API_KEY 中逗号分隔、去掉空白的各个 key
func APIKeys(value string) []string {
	var keys []string
	for key := range strings.SplitSeq(value, ",") {
		if key = strings.TrimSpace(key); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// ScopedAPIKeys 返回 value 中逗号分隔、出现在 apiKeys 里的 key
func ScopedAPIKeys(value string, apiKeys string) []string {
	keys := APIKeys(apiKeys)
	return slices.DeleteFunc(APIKeys(value), func(key string) bool { return !slices.Contains(keys, key) })
}

func commaUniqueList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" && !slices.Contains(items, item) {
			items = append(items, item)
		}
	}
	return items
}

// AccountList 返回逗号分隔、去掉空白与重复的账户 ID
func AccountList(value string) []string {
	return commaUniqueList(value)
}

// ParseModelMapping 解析逗号分隔的 别名:模型 ID，别名可含冒号，以最后一个冒号分隔
func ParseModelMapping(value string) ([]ModelAlias, error) {
	var mapping []ModelAlias
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		alias, model := strings.TrimSpace(item[:max(index, 0)]), strings.TrimSpace(item[index+1:])
		if index < 0 || alias == "" || model == "" {
			return nil, fmt.Errorf("MODEL_MAPPING 的每一项写成 别名:模型 ID，%q 不符合", item)
		}
		mapping = append(mapping, ModelAlias{Alias: alias, Model: strings.TrimPrefix(model, "models/")})
	}
	return mapping, nil
}

// ModelGroup 表示按顺序回退的一组模型
type ModelGroup struct {
	Name   string
	Models []string
}

// ParseModelGroups 解析逗号分隔的 组名:模型1|模型2，以最后一个冒号分隔，组内模型去掉 models/ 前缀并按首次出现顺序去重
func ParseModelGroups(value string) ([]ModelGroup, error) {
	var groups []ModelGroup
	seen := make(map[string]struct{})
	for item := range strings.SplitSeq(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		name := strings.TrimSpace(item[:max(index, 0)])
		rawModels := item[index+1:]
		var models []string
		for model := range strings.SplitSeq(rawModels, "|") {
			model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
			if model != "" && !slices.Contains(models, model) {
				models = append(models, model)
			}
		}
		if index < 0 || name == "" || len(models) == 0 {
			return nil, fmt.Errorf("MODEL_GROUPS 的每一项写成 组名:模型1|模型2，%q 不符合", item)
		}
		if _, exists := seen[name]; exists {
			return nil, fmt.Errorf("MODEL_GROUPS 中组名 %s 重复", name)
		}
		seen[name] = struct{}{}
		groups = append(groups, ModelGroup{Name: name, Models: models})
	}
	return groups, nil
}

// ParseModelChannels 解析逗号分隔的 模型 ID:通道，返回每个模型限定使用的通道
func ParseModelChannels(value string) (map[string]string, error) {
	channels := make(map[string]string)
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		model := strings.TrimPrefix(strings.TrimSpace(item[:max(index, 0)]), "models/")
		channel := strings.ToLower(strings.TrimSpace(item[index+1:]))
		if index < 0 || model == "" || !slices.Contains(upstreamChannels, channel) {
			return nil, fmt.Errorf("MODEL_CHANNELS 的每一项写成 模型 ID:playground 或 模型 ID:build，%q 不符合", item)
		}
		if _, exists := channels[model]; exists {
			return nil, fmt.Errorf("MODEL_CHANNELS 中模型 %s 重复", model)
		}
		channels[model] = channel
	}
	return channels, nil
}

func parseUpstreamChannels(value string) []string {
	var channels []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
			channels = append(channels, item)
		}
	}
	return channels
}

func validateUpstreamChannels(channels []string) error {
	if len(channels) == 0 {
		return fmt.Errorf("UPSTREAM_CHANNELS 至少包含 playground 或 build")
	}
	for index, channel := range channels {
		if !slices.Contains(upstreamChannels, channel) {
			return fmt.Errorf("UPSTREAM_CHANNELS 只能包含 playground 与 build")
		}
		if slices.Contains(channels[:index], channel) {
			return fmt.Errorf("UPSTREAM_CHANNELS 通道 %s 重复", channel)
		}
	}
	return nil
}

// ProxyList 返回 PROXY 中以逗号分隔的代理 URL
func ProxyList(value string) []string {
	return commaUniqueList(value)
}

// ValidateProxy 校验账户或全局代理 URL
func ValidateProxy(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return fmt.Errorf("PROXY 必须是 http、https 或 socks5 URL")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5":
	default:
		return fmt.Errorf("PROXY 必须是 http、https 或 socks5 URL")
	}
	if parsed.User != nil && parsed.User.Username() == "" {
		return fmt.Errorf("PROXY 认证信息缺少用户名")
	}
	if parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("PROXY 不能包含路径、查询参数或片段")
	}
	return nil
}

func readEnvFile(path string) (map[string]string, error) {
	values := make(map[string]string)
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return values, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取配置文件: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d 缺少等号", path, lineNumber)
		}
		key = strings.TrimSpace(key)
		if _, ok := configFieldByKey[key]; !ok {
			continue
		}
		value, err := parseEnvValue(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, lineNumber, err)
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("读取配置文件: %w", err)
	}
	return values, nil
}

func parseEnvValue(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if value[0] == '\'' {
		if len(value) < 2 || value[len(value)-1] != '\'' {
			return "", fmt.Errorf("单引号未闭合")
		}
		return value[1 : len(value)-1], nil
	}
	if value[0] == '"' {
		parsed, err := strconv.Unquote(value)
		if err != nil {
			return "", fmt.Errorf("双引号值无效")
		}
		return parsed, nil
	}
	if index := strings.Index(value, " #"); index >= 0 {
		value = strings.TrimSpace(value[:index])
	}
	return value, nil
}

func formatEnvValue(value string) string {
	if strings.ContainsAny(value, " \t\r\n#\"'") {
		return strconv.Quote(value)
	}
	return value
}

func parsePositiveDuration(key string, value string) (time.Duration, error) {
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s 必须是正数时长，例如 30s 或 5m", key)
	}
	return duration, nil
}

func parsePositiveInt(key string, value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s 必须是正整数", key)
	}
	return parsed, nil
}

func validateListenAddr(key, value string) error {
	_, port, err := net.SplitHostPort(strings.TrimSpace(value))
	if err != nil || port == "" {
		return fmt.Errorf("%s 必须是 host:port", key)
	}
	if parsed, err := strconv.ParseUint(port, 10, 16); err != nil || parsed == 0 {
		return fmt.Errorf("%s 端口必须是 1 到 65535", key)
	}
	return nil
}

func listenPort(value string) string {
	_, port, _ := net.SplitHostPort(strings.TrimSpace(value))
	return port
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".env-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时配置: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)

	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return fmt.Errorf("设置配置权限: %w", err)
	}
	if _, err := bytes.NewReader(data).WriteTo(temporary); err != nil {
		temporary.Close()
		return fmt.Errorf("写入配置: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("同步配置: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭配置: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("替换配置: %w", err)
	}
	return nil
}
