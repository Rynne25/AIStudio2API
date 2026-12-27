package aistudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	appconfig "github.com/Mag1cFall/AIStudio2API/internal/config"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

func DefaultAccountConfig(label string) AccountConfig {
	return AccountConfig{
		Label:   strings.TrimSpace(label),
		Enabled: true,
	}
}

// NewAccountStore 创建账户目录存储，paths 支持根目录、单账户目录或 storage-state.json 路径
func NewAccountStore(paths ...string) *AccountStore {
	cleaned := make([]string, 0, len(paths))
	for _, value := range paths {
		value = strings.TrimSpace(value)
		if value != "" {
			cleaned = append(cleaned, value)
		}
	}
	return &AccountStore{paths: cleaned}
}

// Load 扫描账户目录并恢复冷却与资源粘性，无法载入的账户目录跳过并记入 Failures
func (s *AccountStore) Load() ([]*Account, error) {
	if len(s.paths) == 0 {
		return nil, fmt.Errorf("账户路径为空")
	}
	directories := make([]string, 0)
	for _, source := range s.paths {
		absolute, err := filepath.Abs(source)
		if err != nil {
			return nil, fmt.Errorf("解析账户路径 %q: %w", source, err)
		}
		info, err := os.Stat(absolute)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("读取账户路径 %q: %w", source, err)
		}
		if !info.IsDir() {
			if filepath.Base(absolute) != StorageStateName {
				return nil, fmt.Errorf("账户文件必须命名为 %s", StorageStateName)
			}
			directories = append(directories, filepath.Dir(absolute))
			continue
		}
		if fileExists(filepath.Join(absolute, StorageStateName)) || fileExists(filepath.Join(absolute, accountConfigName)) {
			directories = append(directories, absolute)
			continue
		}
		entries, err := os.ReadDir(absolute)
		if err != nil {
			return nil, fmt.Errorf("扫描账户目录 %q: %w", source, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if strings.HasPrefix(entry.Name(), ".account-") && strings.HasSuffix(entry.Name(), ".tmp") {
				continue
			}
			directory := filepath.Join(absolute, entry.Name())
			if fileExists(filepath.Join(directory, StorageStateName)) || fileExists(filepath.Join(directory, accountConfigName)) {
				directories = append(directories, directory)
			}
		}
	}
	sort.Strings(directories)

	type loaded struct {
		account *Account
		err     error
	}
	results := make([]loaded, len(directories))
	catalogs := newCatalogParses()
	var next atomic.Int64
	var group sync.WaitGroup
	for range min(len(directories), max(runtime.GOMAXPROCS(0), 8)) {
		group.Go(func() {
			for {
				index := int(next.Add(1)) - 1
				if index >= len(directories) {
					return
				}
				account, err := loadAccount(directories[index], catalogs)
				results[index] = loaded{account, err}
			}
		})
	}
	group.Wait()

	accounts := make([]*Account, 0, len(directories))
	ids := make(map[string]struct{}, len(directories))
	resources := make(map[string]string)
	var failures []AccountLoadFailure
	for index, directory := range directories {
		account, err := results[index].account, results[index].err
		if err != nil {
			failures = append(failures, AccountLoadFailure{ID: filepath.Base(directory), Directory: directory, Err: err})
			continue
		}
		if _, exists := ids[account.ID]; exists {
			return nil, fmt.Errorf("账户 ID 重复: %s", account.ID)
		}
		ids[account.ID] = struct{}{}
		for resourceID := range account.runtime.Resources {
			if owner, exists := resources[resourceID]; exists {
				return nil, fmt.Errorf("资源 %s 同时绑定账户 %s 和 %s", resourceID, owner, account.ID)
			}
			resources[resourceID] = account.ID
		}
		accounts = append(accounts, account)
	}
	s.failuresMu.Lock()
	s.failures = failures
	s.failuresMu.Unlock()
	return accounts, nil
}

// Create 创建并锁定以认证邮箱命名的账户目录
func (s *AccountStore) Create(accountConfig AccountConfig, state StorageState) (*Account, *AccountPublishLease, error) {
	if len(s.paths) != 1 {
		return nil, nil, fmt.Errorf("创建账户需要一个账户根目录")
	}
	if err := accountConfig.Validate(); err != nil {
		return nil, nil, err
	}
	if err := state.Validate(); err != nil {
		return nil, nil, err
	}
	root, err := filepath.Abs(s.paths[0])
	if err != nil {
		return nil, nil, fmt.Errorf("解析账户根目录: %w", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, nil, fmt.Errorf("创建账户根目录: %w", err)
	}
	id, err := accountEmailID(accountConfig, state)
	if err != nil {
		return nil, nil, err
	}
	accountConfig.Label = id
	if accountConfig.AddedAt.IsZero() {
		accountConfig.AddedAt = time.Now().UTC()
	}
	directory := filepath.Join(root, id)
	if _, err := os.Stat(directory); err == nil {
		if !isStalePageCacheDirectory(directory) {
			return nil, nil, fmt.Errorf("%w: %s", ErrAccountExists, id)
		}
		if err := os.RemoveAll(directory); err != nil {
			return nil, nil, fmt.Errorf("删除账户目录: %w", err)
		}
	}
	temporary, err := os.MkdirTemp(root, ".account-*.tmp")
	if err != nil {
		return nil, nil, fmt.Errorf("创建临时账户目录: %w", err)
	}
	defer os.RemoveAll(temporary)
	if err := writeAccountConfig(filepath.Join(temporary, accountConfigName), accountConfig); err != nil {
		return nil, nil, err
	}
	if err := WriteStorageState(filepath.Join(temporary, StorageStateName), state); err != nil {
		return nil, nil, err
	}
	account, err := loadAccount(temporary, nil)
	if err != nil {
		return nil, nil, err
	}
	account.ID = id
	account.Directory = directory
	account.ConfigPath = filepath.Join(directory, accountConfigName)
	account.StoragePath = filepath.Join(directory, StorageStateName)
	account.RuntimePath = filepath.Join(directory, runtimeStateName)
	publishLease, err := acquireAccountPublishLease(account, false)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Rename(temporary, directory); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("保存账户目录: %w", err), publishLease.Release())
	}
	if err := validatePersistentAccountFiles(account); err != nil {
		return nil, nil, errors.Join(err, os.RemoveAll(directory), publishLease.Release())
	}
	if info, statErr := os.Stat(account.StoragePath); statErr == nil {
		account.storageStatInfo = info
	}
	return account, publishLease, nil
}

// isStalePageCacheDirectory 判断目录是否仅包含 SpiderMonkey 页面缓存或存储残留文件且不含账户数据与子目录
func isStalePageCacheDirectory(directory string) bool {
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !isPageCacheArtifactName(entry.Name()) {
			return false
		}
	}
	return true
}

// isPageCacheArtifactName 判断文件名是否为 SpiderMonkey 页面缓存或存储文件及其原子写临时文件
func isPageCacheArtifactName(name string) bool {
	switch name {
	case pageCacheFile, pageStorageFile:
		return true
	}
	return strings.HasSuffix(name, ".tmp") && (strings.HasPrefix(name, "."+pageCacheFile+"-") || strings.HasPrefix(name, "."+pageStorageFile+"-"))
}

// Delete 删除账户目录；未持有持久化锁时先获取文件租约与 runtime 锁，账户在用时返回 ErrAccountLeased
func (s *AccountStore) Delete(account *Account) error {
	directory := account.Directory
	if _, err := os.Stat(directory); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取账户目录: %w", err)
	}
	if account.persistenceLocked.Load() {
		if err := os.RemoveAll(directory); err != nil {
			return fmt.Errorf("删除账户目录: %w", err)
		}
		return nil
	}
	leaseLock, err := acquireAccountFileLease(account.StoragePath)
	if errors.Is(err, ErrAccountLeased) {
		return fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
	}
	if err != nil {
		return err
	}
	account.runtimeMu.Lock()
	runtimeLock, runtimeErr := lockRuntimeState(context.Background(), account)
	if runtimeErr != nil {
		account.runtimeMu.Unlock()
		if leaseLock != nil {
			_ = leaseLock.Unlock()
		}
		return runtimeErr
	}
	deleteErr := os.RemoveAll(directory)
	if runtimeLock != nil {
		deleteErr = errors.Join(deleteErr, runtimeLock.Unlock())
	}
	account.runtimeMu.Unlock()
	if leaseLock != nil {
		deleteErr = errors.Join(deleteErr, leaseLock.Unlock())
	}
	if deleteErr != nil {
		return fmt.Errorf("删除账户目录: %w", deleteErr)
	}
	return nil
}

// Validate 校验账户固定配置
func (c AccountConfig) Validate() error {
	if _, err := normalizeAccountEmail(c.Label); err != nil {
		return err
	}
	if strings.TrimSpace(c.Locale) == "" {
		return fmt.Errorf("账户 locale 不能为空")
	}
	if strings.TrimSpace(c.Timezone) == "" {
		return fmt.Errorf("账户 timezone 不能为空")
	}
	if c.AuthUser < 0 || c.AuthUser > 9 {
		return fmt.Errorf("账户 auth_user 无效: %d", c.AuthUser)
	}
	if utf8.RuneCountInString(strings.TrimSpace(c.Note)) > MaxAccountNoteLength {
		return fmt.Errorf("账户备注不能超过 %d 个字符", MaxAccountNoteLength)
	}
	if err := appconfig.ValidateProxy(c.Proxy); err != nil {
		return fmt.Errorf("账户 proxy 无效: %w", err)
	}
	return nil
}

// EffectiveProxy 返回账户固定代理、代理池绑定或全局代理
func (a *Account) EffectiveProxy(globalProxy string) string {
	if strings.TrimSpace(a.Config.Proxy) != "" {
		return strings.TrimSpace(a.Config.Proxy)
	}
	return a.PoolProxy(globalProxy)
}

// SetPoolProxy 设置账户加入账户池前使用的代理池绑定
func (a *Account) SetPoolProxy(proxy string) {
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		a.boundProxy.Store(&proxy)
	}
}

// PoolProxy 返回账户的代理池绑定，未绑定时返回全局代理
func (a *Account) PoolProxy(globalProxy string) string {
	if bound := a.boundProxy.Load(); bound != nil {
		return *bound
	}
	return strings.TrimSpace(globalProxy)
}

// AcceptLanguage 返回账户 locale 对应的请求语言头，非英语账户按 Firefox 规则带 en-US 与 en 回退
func (a *Account) AcceptLanguage() string {
	locale := strings.TrimSpace(a.Config.Locale)
	if locale == "" {
		return ""
	}
	return camoufoxnative.AcceptLanguageHeader(locale)
}

// SupportsModel 判断账户实时目录是否包含模型
func (a *Account) SupportsModel(modelID string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return true
	}
	for _, model := range a.Models {
		if modelMatchesID(model, modelID) && modelAllowedByTier(model, a.BenefitTier) {
			return true
		}
	}
	return false
}

// SupportsMethod 判断账户模型是否声明目标方法
func (a *Account) SupportsMethod(modelID string, method string) bool {
	if strings.TrimSpace(method) == "" {
		return a.SupportsModel(modelID)
	}
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	for _, model := range a.Models {
		if !modelMatchesID(model, modelID) {
			continue
		}
		if !modelAllowedByTier(model, a.BenefitTier) {
			return false
		}
		for _, candidate := range model.Methods {
			if candidate == method {
				return true
			}
		}
	}
	return false
}

func accountSupportsSelection(account *Account, selection AccountSelection) bool {
	model := selection.accountModel
	if model == nil {
		modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
		if modelID == "" {
			return true
		}
		for index := range account.Models {
			if modelMatchesID(account.Models[index], modelID) {
				model = &account.Models[index]
				break
			}
		}
	}
	return model != nil && (selection.anyTier || modelAllowedByTier(*model, account.BenefitTier)) &&
		(strings.TrimSpace(selection.Method) == "" || hasMethod(*model, selection.Method)) &&
		(strings.TrimSpace(selection.Capability) == "" || model.Capabilities[selection.Capability])
}

// CatalogModels 返回完整目录，每项带有启用账户可以调用的通道，本服务调用不了的模型标明原因且没有通道，按 callableFirst 排列
func (p *AccountPool) CatalogModels(models []Model) []Model {
	p.mu.Lock()
	defer p.mu.Unlock()
	catalog := make([]Model, len(models))
	for index, model := range models {
		model.Channels = nil
		if model.Unavailable = modelUnavailableReason(model); model.Unavailable == "" {
			model.Channels = p.modelChannelsLocked(model, false)
		}
		catalog[index] = model
	}
	return callableFirst(catalog)
}

// PublicModels 返回已启用通道可以提供的目录项，只因账户订阅权益不足而无法调用的模型同样列出且通道为空，本服务调用不了的模型不列出，按 callableFirst 排列
func (p *AccountPool) PublicModels(models []Model) []Model {
	p.mu.Lock()
	defer p.mu.Unlock()
	public := make([]Model, 0, len(models))
	for _, model := range models {
		if modelUnavailableReason(model) != "" {
			continue
		}
		model.Channels = p.modelChannelsLocked(model, false)
		if len(model.Channels) == 0 && len(p.modelChannelsLocked(model, true)) == 0 {
			continue
		}
		public = append(public, model)
	}
	return callableFirst(public)
}

// callableFirst 保持原顺序依次排列有通道的普通模型、agent、没有通道的普通模型与本服务调用不了的模型，没有方法的模型 Methods 为空切片而不是 nil，各出口输出 []
func callableFirst(models []Model) []Model {
	ordered := make([]Model, 0, len(models))
	var agents, restricted, unavailable []Model
	for _, model := range models {
		if model.Methods == nil {
			model.Methods = []string{}
		}
		switch {
		case model.Unavailable != "":
			unavailable = append(unavailable, model)
		case interactionRouting(model, GenerationDefaults{}, ChannelPlayground).IsAgent():
			agents = append(agents, model)
		case len(model.Channels) == 0:
			restricted = append(restricted, model)
		default:
			ordered = append(ordered, model)
		}
	}
	return append(append(append(ordered, agents...), restricted...), unavailable...)
}

// MissingModel 判断已载入的实时目录中没有该模型，请求会以 ErrModelNotFound 失败
func (p *AccountPool) MissingModel(modelID string) bool {
	trimmed := strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if trimmed == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hasModelCatalogLocked() && !p.hasModelLocked(trimmed)
}

// CanonicalModelID 把实时目录中的模型别名换成上游接受的正式模型 ID
func (p *AccountPool) CanonicalModelID(modelID string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if trimmed == "" {
		return modelID
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	canonical := ""
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if model.ID == trimmed {
				return modelID
			}
			if canonical == "" && modelMatchesID(model, trimmed) {
				canonical = model.ID
			}
		}
	}
	if canonical == "" {
		return modelID
	}
	return canonical
}

func modelMatchesID(model Model, modelID string) bool {
	if model.ID == modelID {
		return true
	}
	for _, alias := range model.CapabilityOptions["aliases"] {
		if alias == modelID {
			return true
		}
	}
	return false
}

// NewAccountPool 创建账户调度池，单账户并发槽位上限为 perAccountConcurrency（须 >= 1），默认策略为 round-robin

func loadAccount(directory string, catalogs *catalogParses) (*Account, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, fmt.Errorf("解析账户目录: %w", err)
	}
	id := filepath.Base(directory)
	configPath := filepath.Join(directory, accountConfigName)
	storagePath := filepath.Join(directory, StorageStateName)
	accountConfig, err := readAccountConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	storageStatInfo, _ := os.Stat(storagePath)
	state, err := LoadStorageState(storagePath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	runtimePath := filepath.Join(directory, runtimeStateName)
	runtimeState, err := readRuntime(runtimePath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	catalog, cache := readCatalogCache(filepath.Join(directory, catalogCacheName), runtimeState, catalogs)
	addedAt := accountConfig.AddedAt
	if addedAt.IsZero() {
		addedAt = accountAddedAtFallback(directory, configPath)
	}
	return &Account{
		ID:               id,
		Directory:        directory,
		ConfigPath:       configPath,
		StoragePath:      storagePath,
		RuntimePath:      runtimePath,
		Config:           accountConfig,
		StorageState:     state,
		storageStatInfo:  storageStatInfo,
		Models:           catalog.models,
		BenefitTier:      runtimeState.BenefitTier,
		State:            initialAccountState(accountConfig, state, runtimeState),
		AddedAt:          addedAt,
		stateMessage:     runtimeState.Restricted,
		runtime:          runtimeState,
		buildModels:      cache.BuildModels,
		cachedCatalog:    catalog,
		catalogSyncedAt:  cache.SyncedAt,
		hiddenModels:     cache.HiddenModels,
		hiddenDiscovered: cache.HiddenDiscovered,
		defaultModel:     strings.TrimPrefix(strings.TrimSpace(cache.DefaultModel), "models/"),
	}, nil
}

// accountCatalogCache 是 catalog.json 保存的账户最近一次同步的 ListModels 响应与 Build 模型目录
type accountCatalogCache struct {
	ListModels  json.RawMessage `json:"list_models"`
	BuildModels []Model         `json:"build_models,omitempty"`
	// SyncedAt 是最近一次成功同步目录的时刻
	SyncedAt time.Time `json:"synced_at"`
	// HiddenModels 是目录中官网隐藏模型 ID 到依据模型 ID 的映射，HiddenDiscovered 表示同步时探测过官网隐藏模型
	HiddenModels     map[string]string `json:"hidden_models,omitempty"`
	HiddenDiscovered bool              `json:"hidden_discovered,omitempty"`
	// DefaultModel 是页面默认模型开关 45863024 的短模型名
	DefaultModel string `json:"default_model,omitempty"`
}

// catalogCacheKey 是目录缓存的权益等级与 ListModels 响应原文的摘要
type catalogCacheKey struct {
	tier BenefitTier
	sum  [sha256.Size]byte
}

// catalogCacheParse 是一份目录缓存的解析结果与目录指纹，once 保证同一键在一次载入中只解析一次
type catalogCacheParse struct {
	once        sync.Once
	catalog     modelCatalog
	fingerprint string
	ok          bool
}

// catalogParses 是一次载入中各账户共用的目录缓存解析结果
type catalogParses struct {
	mu      sync.Mutex
	entries map[catalogCacheKey]*catalogCacheParse
}

func newCatalogParses() *catalogParses {
	return &catalogParses{entries: make(map[catalogCacheKey]*catalogCacheParse)}
}

// parse 返回键对应的解析结果，同一键并发调用时只有一个调用解析 listModels
func (c *catalogParses) parse(key catalogCacheKey, listModels json.RawMessage) *catalogCacheParse {
	c.mu.Lock()
	parsed := c.entries[key]
	if parsed == nil {
		parsed = &catalogCacheParse{}
		c.entries[key] = parsed
	}
	c.mu.Unlock()
	parsed.once.Do(func() {
		raw, err := io.ReadAll(newSparseJSONReader(bytes.NewReader(listModels)))
		if err != nil {
			return
		}
		catalog, err := parseModelCatalogBytes(raw, false)
		if err != nil {
			return
		}
		fingerprint, err := accountCatalogFingerprint(key.tier, catalog.models)
		if err != nil {
			return
		}
		parsed.catalog, parsed.fingerprint, parsed.ok = catalog, fingerprint, true
	})
	return parsed
}

// readCatalogCache 读取 catalog.json 并并入隐藏模型，无法读取或与 runtime-state 目录指纹不一致时返回零值
// catalogs 非 nil 时按权益等级与原文摘要去重，使同内容目录在单次载入中只解析一次
func readCatalogCache(filePath string, runtimeState accountRuntimeState, catalogs *catalogParses) (modelCatalog, accountCatalogCache) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return modelCatalog{}, accountCatalogCache{}
	}
	var cache accountCatalogCache
	if err := json.Unmarshal(data, &cache); err != nil || len(cache.ListModels) == 0 {
		return modelCatalog{}, accountCatalogCache{}
	}
	if catalogs == nil {
		catalogs = newCatalogParses()
	}
	parsed := catalogs.parse(catalogCacheKey{tier: runtimeState.BenefitTier, sum: sha256.Sum256(cache.ListModels)}, cache.ListModels)
	if !parsed.ok || parsed.fingerprint != runtimeState.CatalogFingerprint {
		return modelCatalog{}, accountCatalogCache{}
	}
	return parsed.catalog.withHidden(cache.HiddenModels), cache
}

// takeCachedCatalogs 取出各账户载入时从 catalog.json 恢复的 ListModels 目录
func (p *AccountPool) takeCachedCatalogs() map[string]modelCatalog {
	p.mu.Lock()
	defer p.mu.Unlock()
	catalogs := make(map[string]modelCatalog)
	for _, account := range p.accounts {
		if len(account.cachedCatalog.models) > 0 {
			catalogs[account.ID] = account.cachedCatalog
			account.cachedCatalog = modelCatalog{}
		}
	}
	return catalogs
}

// SetHiddenModels 记下账户目录中的官网隐藏模型与本次同步是否探测过官网隐藏模型，随下一次 SaveCatalogCache 写入
func (p *AccountPool) SetHiddenModels(accountID string, hidden map[string]string, discovered bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return ErrAccountNotFound
	}
	account.hiddenModels, account.hiddenDiscovered = hidden, discovered
	return nil
}

// SetDefaultModel 记下账户页面下发的默认对话模型开关 45863024 的值，随下一次 SaveCatalogCache 写入
func (p *AccountPool) SetDefaultModel(accountID string, modelID string) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return
	}
	p.mu.Lock()
	if account := p.byID[strings.TrimSpace(accountID)]; account != nil {
		account.defaultModel = modelID
	}
	p.mu.Unlock()
}

// SaveCatalogCache 把账户的 ListModels 响应、官网隐藏模型、当前 Build 模型目录与同步时刻写入账户目录的 catalog.json
func (p *AccountPool) SaveCatalogCache(accountID string, source json.RawMessage) error {
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		p.mu.Unlock()
		return ErrAccountNotFound
	}
	syncedAt := time.Now().UTC()
	account.catalogSyncedAt = syncedAt
	if account.Directory == "" {
		p.mu.Unlock()
		return nil
	}
	filePath := filepath.Join(account.Directory, catalogCacheName)
	buildModels := account.buildModels
	hiddenModels := account.hiddenModels
	hiddenDiscovered := account.hiddenDiscovered
	defaultModel := account.defaultModel
	p.mu.Unlock()
	if len(source) == 0 {
		existing, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}
		var disk accountCatalogCache
		if json.Unmarshal(existing, &disk) != nil || len(disk.ListModels) == 0 {
			return nil
		}
		source = disk.ListModels
	}
	data, err := json.Marshal(accountCatalogCache{
		ListModels: source, BuildModels: buildModels, SyncedAt: syncedAt,
		HiddenModels: hiddenModels, HiddenDiscovered: hiddenDiscovered,
		DefaultModel: defaultModel,
	})
	if err != nil {
		return fmt.Errorf("编码 %s: %w", catalogCacheName, err)
	}
	return atomicWriteExistingDirFile(filePath, data, 0o600)
}

// cachedBenefitTiers 返回已载入模型目录的账户的权益等级
func (p *AccountPool) cachedBenefitTiers() map[string]BenefitTier {
	p.mu.Lock()
	defer p.mu.Unlock()
	tiers := make(map[string]BenefitTier)
	for _, account := range p.accounts {
		if len(account.Models) > 0 {
			tiers[account.ID] = account.BenefitTier
		}
	}
	return tiers
}

// hasValidSigningCookies 判断 storage state 在 now 时刻是否包含全部有效的 AI Studio 签名 Cookie
func hasValidSigningCookies(state StorageState, now time.Time) bool {
	for _, item := range signatureCookies {
		if _, ok := state.CookieValue(item.name, aiStudioOrigin+"/", now); !ok {
			return false
		}
	}
	return true
}

func initialAccountState(accountConfig AccountConfig, state StorageState, runtimeState accountRuntimeState) AccountState {
	if !accountConfig.Enabled {
		return AccountDisabled
	}
	if runtimeState.Restricted != "" {
		return AccountRestricted
	}
	if !hasValidSigningCookies(state, time.Now()) {
		return AccountAuthRequired
	}
	return AccountReady
}
