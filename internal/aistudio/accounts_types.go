package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gofrs/flock"
	"golang.org/x/sync/singleflight"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	accountConfigName = "account.json"
	StorageStateName  = "storage-state.json"
	runtimeStateName  = "runtime-state.json"
	catalogCacheName  = "catalog.json"
	globalCooldownKey = "*"
	externalLeasePoll = 100 * time.Millisecond
	runtimeLockPoll   = 25 * time.Millisecond
)

// AccountState 表示账户当前是否可调度
type AccountState string

const (
	// AccountReady 表示账户可以接收请求
	AccountReady AccountState = "ready"
	// AccountBusy 表示账户存在活动请求
	AccountBusy AccountState = "busy"
	// AccountCooldown 表示账户或模型处于冷却期
	AccountCooldown AccountState = "cooldown"
	// AccountAuthRequired 表示账户需要重新登录
	AccountAuthRequired AccountState = "auth_required"
	// AccountRestricted 表示 Google 拒绝该账户使用 AI Studio
	AccountRestricted AccountState = "restricted"
	// AccountUnavailable 表示账户初始化或运行失败
	AccountUnavailable AccountState = "unavailable"
	// AccountDisabled 表示账户已停用
	AccountDisabled AccountState = "disabled"
)

var (
	// ErrInvalidArgument 表示请求参数在发送前已确定无效
	ErrInvalidArgument = errors.New("AI Studio 请求参数无效")
	// ErrModelNotFound 表示实时目录中不存在请求模型
	ErrModelNotFound = errors.New("AI Studio 实时目录中没有请求模型")
	// ErrNoEligibleAccount 表示没有账户具备请求所需能力
	ErrNoEligibleAccount = errors.New("没有符合条件的 AI Studio 账户")
	// errNoAccounts 表示账户池中没有任何账户
	errNoAccounts = fmt.Errorf("%w：在管理页面账户页添加账户", ErrNoEligibleAccount)
	// ErrAccountNotFound 表示稳定账户 ID 不存在
	ErrAccountNotFound = errors.New("账户不存在")
	// ErrAccountExists 表示同一邮箱的账户目录已存在
	ErrAccountExists = errors.New("账户已存在")
	// ErrAccountLeased 表示账户当前存在进程内或跨进程租约
	ErrAccountLeased = errors.New("账户正在使用")
	// ErrAccountCoolingDown 表示租约账户在请求发出前进入冷却
	ErrAccountCoolingDown = errors.New("账户已进入冷却")
	// ErrResourceNotFound 表示资源没有创建账户映射
	ErrResourceNotFound = errors.New("资源账户映射不存在")
)

// modelMethodError 表示实时目录中有该模型，但它没有提供请求的方法，按 ErrModelNotFound 处理
type modelMethodError struct {
	Model  string
	Method string
}

func (e *modelMethodError) Error() string {
	return fmt.Sprintf("模型 %s 不支持 %s 方法，可调用 ListModels 查看各模型支持的方法", e.Model, e.Method)
}

// Is 让 modelMethodError 与 ErrModelNotFound 等价
func (e *modelMethodError) Is(target error) bool {
	return target == ErrModelNotFound
}

// AllCoolingError 表示请求的全部候选账户都在冷却且不会很快恢复
type AllCoolingError struct {
	ModelID string
	Until   time.Time
	Reason  string
}

func (e *AllCoolingError) Error() string {
	message := fmt.Sprintf("模型 %s 的可用账户均在冷却，最早恢复时间 %s", e.ModelID, e.Until.Local().Format(time.RFC3339))
	if e.Reason == "" {
		return message
	}
	parts := []string{message}
	if strings.HasPrefix(e.Reason, SearchLimitKind) {
		parts = append(parts, "每日搜索额度只限制带 Google 搜索的请求，关闭 GOOGLE_SEARCH 或改用不带 -search 的型号后仍可使用")
	}
	return strings.Join(append(parts, e.Reason), "；")
}

// RetryAt 返回最早恢复的时刻，最早恢复的是权限拒绝冷却且在一分钟之后时返回零值
func (e *AllCoolingError) RetryAt(now time.Time) time.Time {
	if e.accountRejection() && e.Until.Sub(now) > time.Minute {
		return time.Time{}
	}
	return e.Until
}

// HTTPStatus 返回额度耗尽对应的 429，最早恢复的是权限拒绝冷却时返回账户暂时不可用的 503，是地区不支持冷却时返回 403
func (e *AllCoolingError) HTTPStatus() int {
	switch {
	case e.accountRejection():
		return http.StatusServiceUnavailable
	case strings.HasPrefix(e.Reason, RegionRejectionKind):
		return http.StatusForbidden
	}
	return http.StatusTooManyRequests
}

// ErrorCode 返回 OpenAI 兼容的额度错误代码，最早恢复的是权限拒绝冷却时为账户暂时不可用，是地区不支持冷却时为空
func (e *AllCoolingError) ErrorCode() string {
	switch {
	case e.accountRejection():
		return "account_unavailable"
	case strings.HasPrefix(e.Reason, RegionRejectionKind):
		return ""
	}
	return "rate_limit_exceeded"
}

// accountRejection 判断最早恢复的冷却是否为上游 403、协议错误码 7 的权限拒绝冷却
func (e *AllCoolingError) accountRejection() bool {
	return strings.HasPrefix(e.Reason, AccountRejectionKind)
}

// AccountsNotReadyError 表示支持请求的账户都处于不可调度状态
type AccountsNotReadyError struct {
	Reasons []string
	// States 是各不可调度账户的状态，与 Reasons 一一对应，停用的账户为 AccountDisabled
	States []AccountState
}

func (e *AccountsNotReadyError) Error() string {
	return ErrNoEligibleAccount.Error() + "：" + strings.Join(e.Reasons, "；")
}

func (e *AccountsNotReadyError) Unwrap() error {
	return ErrNoEligibleAccount
}

// accountStateReason 返回不可调度账户的状态说明，账户记录了失败原因时附在其后
func accountStateReason(account *Account) string {
	var reason string
	switch {
	case !account.Config.Enabled:
		reason = fmt.Sprintf("%s 已停用", account.ID)
	case account.State == AccountAuthRequired:
		reason = fmt.Sprintf("%s 需要重新登录", account.ID)
	case account.State == AccountRestricted:
		reason = fmt.Sprintf("%s 服务受限", account.ID)
	case account.State == AccountUnavailable:
		reason = fmt.Sprintf("%s 不可用", account.ID)
	default:
		reason = fmt.Sprintf("%s 状态为 %s", account.ID, account.State)
	}
	if message := strings.TrimSpace(account.stateMessage); message != "" {
		reason = fmt.Sprintf("%s（原因：%s）", reason, message)
	}
	return reason
}

// MaxAccountNoteLength 是账户备注允许的最大 Unicode 字符数
const MaxAccountNoteLength = 120

// TruncateAccountNote 规范化账户备注：去掉首尾空白、折叠换行并在超过长度上限时按字符截断
func TruncateAccountNote(note string) string {
	cleaned := strings.Join(strings.FieldsFunc(strings.TrimSpace(note), func(r rune) bool {
		return r == '\r' || r == '\n'
	}), " ")
	if utf8.RuneCountInString(cleaned) <= MaxAccountNoteLength {
		return cleaned
	}
	return strings.TrimSpace(string([]rune(cleaned)[:MaxAccountNoteLength]))
}

// AccountConfig 表示账户目录中 account.json 的固定配置
// 约束：Label 为合法 Google 邮箱，AuthUser 取值 [0, 9]，Note 不超过 MaxAccountNoteLength 个字符
type AccountConfig struct {
	Label    string    `json:"label"`
	Note     string    `json:"note,omitempty"`
	Enabled  bool      `json:"enabled"`
	Proxy    string    `json:"proxy"`
	Locale   string    `json:"locale"`
	Timezone string    `json:"timezone"`
	AuthUser int       `json:"auth_user,omitempty"`
	AddedAt  time.Time `json:"added_at,omitzero"`
}

// ResourceBinding 记录上游资源的创建账户
type ResourceBinding struct {
	Kind      string                 `json:"kind,omitempty"`
	Name      string                 `json:"name,omitempty"`
	MIME      string                 `json:"mime,omitempty"`
	Size      int64                  `json:"size,omitempty"`
	Purpose   string                 `json:"purpose,omitempty"`
	CreatedAt time.Time              `json:"created_at"`
	Video     *VideoResourceMetadata `json:"video,omitempty"`
	// Alias 是客户端上传时指定的公开文件名
	Alias string `json:"alias,omitempty"`
	// SHA256 是文件内容的 SHA-256 摘要，Base64 编码
	SHA256 string `json:"sha256,omitempty"`
	// VideoDuration 是视频文件的时长
	VideoDuration time.Duration `json:"video_duration,omitempty"`
	// UsedAt 是内联附件最近一次被请求引用的时间
	UsedAt time.Time `json:"used_at,omitzero"`
	// DisplayName 是内联附件在请求中给出的文件名
	DisplayName string `json:"display_name,omitempty"`
	// ExpiresAt 是上传文件的到期时间，零值表示不过期
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Shared 表示上传文件已设为知道链接的任何人可查看
	Shared bool `json:"shared,omitempty"`
}

// generatedVideoRetention 是生成视频与其任务自完成起的保留时长
const generatedVideoRetention = 48 * time.Hour

// bidiSessionRetention 是 Live 续接凭证绑定自最近一次发放起的保留时长
const bidiSessionRetention = 24 * time.Hour

// temporaryFileRetention 是请求创建的临时 Drive 文件自上传起的保留时长，请求结束时删除，进程在请求进行中退出时由到期回收删除
const temporaryFileRetention = 48 * time.Hour

// expiresAt 返回绑定的到期时间，零值表示不按时间到期：内联附件按最近一次引用，上传文件按上传时确定的时间，生成视频与任务按完成时间，Live 续接凭证按发放时间
func (binding ResourceBinding) expiresAt() time.Time {
	switch binding.Kind {
	case "inline-media":
		return binding.UsedAt.Add(inlineMediaIdle)
	case "drive-file":
		return binding.ExpiresAt
	case "video-file":
		return binding.CreatedAt.Add(generatedVideoRetention)
	case "video-operation":
		if binding.Video != nil && binding.Video.CompletedAt != 0 {
			return time.Unix(binding.Video.CompletedAt, 0).Add(generatedVideoRetention)
		}
		return binding.CreatedAt.Add(generatedVideoRetention)
	case "bidi-session":
		return binding.CreatedAt.Add(bidiSessionRetention)
	}
	return time.Time{}
}

// driveFile 表示绑定对应 Drive 中的一个文件
func (binding ResourceBinding) driveFile() bool {
	return binding.Kind == "inline-media" || binding.Kind == "drive-file" || binding.Kind == "video-file"
}

// VideoResourceMetadata 保存 OpenAI 视频对象的持久字段与可下载的结果文件
type VideoResourceMetadata struct {
	Model   string `json:"model"`
	Seconds string `json:"seconds"`
	Size    string `json:"size"`
	File    string `json:"file,omitempty"`
	// Prompt 是创建任务时的提示词
	Prompt string `json:"prompt,omitempty"`
	// CompletedAt 是结果视频登记时的 Unix 秒数
	CompletedAt int64 `json:"completed_at,omitempty"`
	// Shared 表示结果视频要设为知道链接的任何人可查看；有结果文件时该文件已分享
	Shared bool `json:"shared,omitempty"`
}

type accountRuntimeState struct {
	Cooldowns          map[string]CooldownState   `json:"cooldowns,omitempty"`
	Resources          map[string]ResourceBinding `json:"resources,omitempty"`
	ModelAccess        map[string]ModelAccess     `json:"model_access,omitempty"`
	BenefitTier        BenefitTier                `json:"benefit_tier,omitempty"`
	CatalogFingerprint string                     `json:"catalog_fingerprint,omitempty"`
	Proxy              string                     `json:"proxy,omitempty"`
	// Restricted 是 Google 拒绝该账户使用 AI Studio 的原因与官网跳转页
	Restricted string `json:"restricted,omitempty"`
	// Assistant 是账户的 Build 写代码助手应用与其中可续接的对话
	Assistant *assistantApplet `json:"assistant,omitempty"`
	// Drive 是账户最近一次页面载入或 Drive 上传得知的 Google Drive 授权状态
	Drive DriveAccess `json:"drive,omitempty"`
}

// DriveAccess 是账户的 Google Drive 授权状态，空串表示还没有得知
type DriveAccess string

const (
	// DriveGranted 表示页面载入时取得了 Drive access token 或附件已上传到 Drive
	DriveGranted DriveAccess = "granted"
	// DriveDenied 表示页面载入时 GenerateAccessToken 返回 401 或 Drive 因缺少授权拒绝上传
	DriveDenied DriveAccess = "denied"
)

// ModelAccessState 表示账户对单个模型的实测调用资格
type ModelAccessState string

const (
	// ModelAccessVerified 表示账户已成功调用模型
	ModelAccessVerified ModelAccessState = "verified"
)

// ModelAccess 保存账户模型资格的实测结果
type ModelAccess struct {
	State     ModelAccessState `json:"state"`
	CheckedAt time.Time        `json:"checked_at"`
	Reason    string           `json:"reason,omitempty"`
}

// Account 表示一个稳定目录对应的 AI Studio 账户
// 锁归属：storageMu 串行化 account.json 与 storage-state.json 读写
// runtimeMu 串行化 runtime-state.json 读写与 runtime.lock；boundProxy、persistenceLocked 为原子字段
// 其余调度与缓存字段由 AccountPool.mu 保护；跨进程 runtime.lock 在 runtimeMu 内且在 mu 外获取
// 锁序：lease.operation -> storageMu -> pool.fileBindMu -> runtimeMu -> pool.mu
type Account struct {
	ID                    string        `json:"id"`
	Directory             string        `json:"-"`
	ConfigPath            string        `json:"-"`
	StoragePath           string        `json:"-"`
	RuntimePath           string        `json:"-"`
	Config                AccountConfig `json:"config"`
	StorageState          StorageState  `json:"-"`
	Models                []Model       `json:"models,omitempty"`
	BenefitTier           BenefitTier   `json:"benefit_tier"`
	State                 AccountState  `json:"state"`
	AddedAt               time.Time     `json:"added_at,omitzero"`
	LastUsed              time.Time     `json:"last_used,omitempty"`
	runtime               accountRuntimeState
	runtimeData           []byte
	active                int
	exclusive             bool
	exclusiveWaiters      int
	authRefreshers        int
	openingWaiters        int
	leaseLock             *flock.Flock
	storageMu             sync.Mutex
	storageStatInfo       os.FileInfo
	runtimeMu             sync.Mutex
	persistenceLocked     atomic.Bool
	authGeneration        uint64
	authCheckedAt         time.Time
	modelAccessGeneration uint64
	// verifiedAt 是只推进了检查时间、尚未写回 runtime-state 的模型成功记录，按资格键索引，写回后删除已写入的项
	verifiedAt map[string]time.Time
	// verifiedGeneration 是 verifiedAt 记录时的模型资格目录版本
	verifiedGeneration uint64
	stateMessage       string
	// transition 是停用收尾、目录同步或账户保存的进度，refresh 是立即刷新的进度
	// 约束：账户状态取操作非空的 transition，否则取 refresh
	transition    accountProgress
	refresh       accountProgress
	catalogErr    error
	initializedAt time.Time
	buildModels   []Model
	cachedCatalog modelCatalog
	// cachedModelIDs 与 cachedMigrated 缓存按 ID 排序的模型列表，仅在 Models 切片指针或长度变化时重算，由 pool.mu 保护
	cachedModelsPtr *Model
	cachedModelsLen int
	cachedModelIDs  []string
	cachedMigrated  []string
	// loginExpiringAt 是提前续签被 Google 拒绝时的认证版本号加 1，零值表示没有被拒，由 pool.mu 保护
	loginExpiringAt uint64
	// cachedDeviceBound 缓存 DeviceBoundSession 判定，仅在认证代数或 Cookies/扩展切片变化时重算，由 pool.mu 保护
	cachedDeviceBoundValid bool
	cachedDeviceBound      bool
	cachedAuthGen          uint64
	cachedCookiesPtr       *StateCookie
	cachedCookiesLen       int
	cachedAuthExtPtr       *byte
	cachedAuthExtLen       int
	// catalogSyncedAt 是目录缓存最近一次同步的时刻，没有一致的缓存时为零值
	catalogSyncedAt time.Time
	// hiddenModels 是目录中官网隐藏模型 ID 到依据模型 ID 的映射，hiddenDiscovered 表示该目录同步时探测过官网隐藏模型
	hiddenModels     map[string]string
	hiddenDiscovered bool
	// defaultModel 是官网页面下发的默认对话模型开关 45863024 的短模型名
	defaultModel string
	boundProxy   atomic.Pointer[string]
	// assistantBusy 表示账户正在运行写代码助手生成
	assistantBusy bool
	// pendingProofs 是已选定该账户、还没有取完 proof 的生成租约数
	pendingProofs int
	// quotaDayStart 是 quotaDayRequests 对应的配额日起点
	quotaDayStart time.Time
	// quotaDayRequests 是账户在当前配额日内的请求数
	quotaDayRequests int64

	// cookieSaving 在后台写回 Cookie 期间非空，全部写完时关闭
	cookieSaving chan struct{}
	// nextCookieSave 是写回期间再次要求的写回，只保留最后一次
	nextCookieSave func() error
}

// AccountStatus 表示管理界面使用的脱敏账户状态
type AccountStatus struct {
	ID          string                   `json:"id"`
	Label       string                   `json:"label"`
	Note        string                   `json:"note,omitempty"`
	State       AccountState             `json:"state"`
	Enabled     bool                     `json:"enabled"`
	Proxy       string                   `json:"proxy"`
	Egress      string                   `json:"egress"`
	Locale      string                   `json:"locale"`
	Timezone    string                   `json:"timezone"`
	Models      []string                 `json:"models"`
	BenefitTier string                   `json:"benefit_tier"`
	Cooldowns   map[string]CooldownState `json:"-"`
	AddedAt     *time.Time               `json:"added_at,omitempty"`
	LastUsed    *time.Time               `json:"last_used,omitempty"`
	Message     string                   `json:"message,omitempty"`
	Directory   string                   `json:"-"`
	// Transition 是账户正在进行的后台操作，没有时为空
	Transition AccountTransition `json:"-"`
	// TransitionStep 是后台操作当前的步骤，操作没有分步时为空
	TransitionStep AccountStep `json:"-"`
	// TransitionIndex 与 TransitionTotal 是立即刷新当前步骤的序号与步数，其他操作为 0
	TransitionIndex int `json:"-"`
	TransitionTotal int `json:"-"`
	// TransitionSince 是进入当前操作或步骤的时刻
	TransitionSince time.Time `json:"-"`
	// ActiveRequests 是账户上进行中的请求数
	ActiveRequests int `json:"-"`
	// CatalogError 是已有目录的账户最近一次权益或目录读取失败的原因，下一次读取成功后为空
	CatalogError string `json:"-"`
	// CatalogSyncedAt 是目录缓存最近一次同步的时刻，没有一致的缓存时为零值
	CatalogSyncedAt time.Time `json:"-"`
	// HiddenDiscovered 表示账户目录同步时探测过官网隐藏模型，HiddenModels 是目录中的官网隐藏模型数
	HiddenDiscovered bool `json:"-"`
	HiddenModels     int  `json:"-"`
	// VerificationRequired 表示账户因上游要求验证而受限，可在官网验证页完成验证后恢复
	VerificationRequired bool `json:"verification_required,omitempty"`
	// DeviceBoundSession 表示账户会话带 __Secure-1PSIDRTS 且缺少本地续签材料，约 2 小时内失效
	DeviceBoundSession bool `json:"device_bound_session,omitempty"`
	// LoginExpiring 表示账户会话仍有效，但提前续签时 Google 拒绝了续签材料，会话到期后需要重新登录
	LoginExpiring bool `json:"-"`
	// MigratedModels 是账户目录中被迁移到任务接口（ListModels field 79 为后台任务与模型目标）的模型 ID
	MigratedModels []string `json:"-"`
	// CallableModels 是账户按选号的同一判定可以调用的模型 ID，只有 AdminStatus 填写
	CallableModels []string `json:"-"`
}

// AccountTransition 是账户正在进行的后台操作
type AccountTransition string

const (
	// AccountDraining 表示账户已停用，正在等待在途请求结束并关闭 Worker
	AccountDraining AccountTransition = "draining"
	// AccountSyncing 表示账户已启用、添加、导入或重新登录，正在载入页面同步模型目录
	AccountSyncing AccountTransition = "syncing"
	// AccountSaving 表示正在保存账户配置或登录状态
	AccountSaving AccountTransition = "saving"
	// AccountRefreshing 表示正在立即刷新账户
	AccountRefreshing AccountTransition = "refreshing"
)

// AccountStep 是后台操作当前的步骤
type AccountStep string

const (
	// AccountStepWaiting 表示操作正在等账户的在途请求结束
	AccountStepWaiting AccountStep = "waiting"
	// AccountStepCatalog 表示正在载入页面读取权益与模型目录
	AccountStepCatalog AccountStep = "catalog"
	// AccountStepVerifying 表示正在发一次生成请求核对验证状态
	AccountStepVerifying AccountStep = "verifying"
)

// accountProgress 是一次后台操作的当前步骤、步骤序号与进入该步骤的时刻，没有序号时 index 与 total 为 0
type accountProgress struct {
	operation    AccountTransition
	step         AccountStep
	index, total int
	since        time.Time
}

// AccountSelection 描述账户调度所需的能力或粘性条件
type AccountSelection struct {
	ModelID string
	// Models 是模型组按优先级排列的各成员选号配置；非空时逐成员判断可见性、账户/通道限定与冷却
	Models           []AccountSelection
	ModelAccessScope string
	// GoogleSearch 为 true 时额外检查账户级搜索额度冷却
	GoogleSearch      bool
	Method            string
	Capability        string
	AccountID         string
	ResourceID        string
	AllowedAccountIDs []string
	keyAllowed        []string
	// PreferredAccountID 是可用时先于其他账户选择的账户
	PreferredAccountID string
	// PreferredAccountIDs 是按优先级排序的偏好账户列表，非空时优先于 PreferredAccountID
	PreferredAccountIDs []string
	// PreferIdlePage 为 true 时偏好账户只在当前有空闲页面时优先生效，否则退回当前路由策略
	PreferIdlePage bool
	// PreferDrive 为 true 时组内依次先选已授权 Drive、状态未知、Drive 不可用的账户，组间路由顺序不变
	PreferDrive bool
	// RequireDrive 为 true 时未指定账户的选号跳过 Drive 不可用的账户，全部不可用或按资源选到的所属账户不可用时返回 ErrNoDriveAccount
	RequireDrive bool
	// CopyResourceID 是要从所属账户复制到选中账户的文件，非空时未指定账户的选号跳过 Drive 不可用的账户，文件所属账户除外
	CopyResourceID string
	// RequireInteractionDrive 为 true 时未指定账户的选号同样跳过 Drive 不可用的账户，只针对经 Interaction 接口发送 ModelID 的账户
	RequireInteractionDrive bool
	PlaygroundOnly          bool
	Channel                 Channel
	PreferredChannel        Channel
	// IgnoreQuotaCooldown 为 true 时套餐限额、每日限额与权限拒绝冷却中的账户照常参与选号，余量多的优先
	// 拒绝记录有效期内曾拒绝过不大于 RequestSize 的请求的账户除外
	IgnoreQuotaCooldown bool
	// RequestSize 是请求输入正文的字节数，0 表示未知
	RequestSize int64
	// QuotaHits 以账户 ID 为键记录本次请求撞限的账户，它们冷却期间等同于已经试过，不等其恢复；nil 表示没有记录
	QuotaHits    *sync.Map
	anyTier      bool
	anyState     bool
	accountModel *Model
}

// ModelAccessKey 返回关联真实目录模型的独立资格键
func ModelAccessKey(scope string, modelID string) string {
	scope = strings.TrimSpace(scope)
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if scope == "" || modelID == "" {
		return modelID
	}
	return scope + ":" + modelID
}

// AccountCandidateGroups 表示 warm 与 standby 账户的实时可调度状态
type AccountCandidateGroups struct {
	WarmReady        []string
	WarmAvailable    []string
	WarmBusy         []string
	StandbyReady     []string
	StandbyBusy      []string
	EarliestCooldown CooldownState
	// Cooling 是支持请求、只因冷却接不了的账户与各自的冷却，不含本次请求撞限的账户
	Cooling  []AccountCooling
	Eligible bool
}

// AccountCooling 是一个账户对请求生效的冷却
type AccountCooling struct {
	AccountID string
	Cooldown  CooldownState
}

// AccountCandidateState 表示账户候选的模型资格状态
type AccountCandidateState struct {
	ModelAccess ModelAccessState
}

// AccountStore 从一个或多个账户文件或目录加载账户
type AccountStore struct {
	paths []string
	// failuresMu 保护 failures
	failuresMu sync.Mutex
	// failures 是最近一次 Load 中无法载入、尚未删除的账户目录
	failures []AccountLoadFailure
}

// AccountLoadFailure 是一个无法载入的账户目录与原因
type AccountLoadFailure struct {
	ID        string
	Directory string
	Err       error
}

// Failures 返回最近一次 Load 中无法载入、尚未删除的账户目录
func (s *AccountStore) Failures() []AccountLoadFailure {
	s.failuresMu.Lock()
	defer s.failuresMu.Unlock()
	return slices.Clone(s.failures)
}

// DeleteFailure 删除无法载入的账户目录 id，返回它是否是无法载入的账户目录
func (s *AccountStore) DeleteFailure(id string) (bool, error) {
	s.failuresMu.Lock()
	defer s.failuresMu.Unlock()
	index := slices.IndexFunc(s.failures, func(failure AccountLoadFailure) bool { return failure.ID == id })
	if index < 0 {
		return false, nil
	}
	if err := os.RemoveAll(s.failures[index].Directory); err != nil {
		return true, fmt.Errorf("删除账户目录: %w", err)
	}
	s.failures = slices.Delete(s.failures, index, index+1)
	return true, nil
}

// restrictedImportsName 是账户根目录中记下导入时被 Google 限制使用 AI Studio 的账户邮箱与原因的文件
const restrictedImportsName = "restricted-imports.json"

// RestrictedImports 返回账户根目录中记下的导入时被 Google 限制使用 AI Studio 的账户小写邮箱与原因，没有单一账户根目录时为空
func (s *AccountStore) RestrictedImports() (map[string]string, error) {
	records := make(map[string]string)
	if len(s.paths) != 1 {
		return records, nil
	}
	data, err := os.ReadFile(filepath.Join(s.paths[0], restrictedImportsName))
	if os.IsNotExist(err) {
		return records, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", restrictedImportsName, err)
	}
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", restrictedImportsName, err)
	}
	return records, nil
}

// RecordRestrictedImport 在账户根目录记下导入时被 Google 限制使用 AI Studio 的账户邮箱与原因
func (s *AccountStore) RecordRestrictedImport(email string, reason string) error {
	if len(s.paths) != 1 {
		return nil
	}
	records, err := s.RestrictedImports()
	if err != nil {
		return err
	}
	records[strings.ToLower(strings.TrimSpace(email))] = reason
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 %s: %w", restrictedImportsName, err)
	}
	if err := os.MkdirAll(s.paths[0], 0o755); err != nil {
		return fmt.Errorf("创建账户根目录: %w", err)
	}
	return atomicWriteFile(filepath.Join(s.paths[0], restrictedImportsName), data, 0o600)
}

// AccountUsageEntry 表示单个账户在指定模型与通道上的最近使用时刻
type AccountUsageEntry struct {
	Account  string
	Model    string
	Channel  Channel
	LastUsed time.Time
}

// AccountUsageSeed 保存启动或换代时注入账户池的历史使用信息
type AccountUsageSeed struct {
	Entries          []AccountUsageEntry
	QuotaDayStart    time.Time
	QuotaDayRequests map[string]int64
}

// channelUseKey 是账户与通道组合的最近使用键
type channelUseKey struct {
	accountID string
	channel   Channel
}

// quotaResetLocation 是配额日重置使用的太平洋时区
var quotaResetLocation = mustLoadQuotaResetLocation()

func mustLoadQuotaResetLocation() *time.Location {
	location, err := time.LoadLocation(quotaResetTimezone)
	if err != nil {
		panic(err)
	}
	return location
}

// QuotaDayStart 返回 now 所在配额日（太平洋时间 00:00）的起始时刻
func QuotaDayStart(now time.Time) time.Time {
	local := now.In(quotaResetLocation)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, quotaResetLocation)
}

// AccountPool 按账户能力、通道与 perAccountConcurrency 并发槽位调度请求
// 锁归属：mu 保护调度表、账户运行态字段与 driveFull；fileBindMu 串行化跨账户文件名查重与绑定；
// shortQuotaObserver 使用原子指针，sessions 合并同账户并发会话检查
// 锁序：lease.operation -> account.storageMu -> fileBindMu -> account.runtimeMu -> mu
// 跨进程 runtime.lock 始终在 account.runtimeMu 内且在 mu 之外获取
type AccountPool struct {
	mu                    sync.Mutex
	accounts              []*Account
	byID                  map[string]*Account
	resources             map[string]string
	perAccountConcurrency int
	routingStrategy       string
	lastPickTime          time.Time
	lastUsed              map[string]map[channelUseKey]time.Time
	channels              []Channel
	modelChannels         map[string]Channel
	apiKeyAccounts        map[string][]string
	modelAccounts         map[string][]string
	accountOrder          map[string]int
	changed               chan struct{}
	// sessionCheck 以官网页面的方式打开 AI Studio 检查账户会话，为空时认证失败直接标记需要重新登录
	sessionCheck func(context.Context, *Account) error
	// generateContentAccounts 是被迁移到任务接口的模型改走 GenerateContent 的账户
	generateContentAccounts map[string]bool
	// buildChatAccounts 是专用于 -build 对话模型的账户，为空时不区分
	buildChatAccounts map[string]bool
	// sessions 合并同一账户并发的会话检查
	sessions singleflight.Group
	// fileBindMu 串行化文件绑定，使公开文件名的重名检查与绑定成为一步
	fileBindMu sync.Mutex
	// shortQuotaObserver 在账户收到不带详情的 429 时被调用，由运行时在后台刷新该账户的订阅状态
	shortQuotaObserver atomic.Pointer[func(string)]
	// driveFull 记录 Drive 存储空间已满的账户及其过期时间，由 mu 保护
	driveFull map[string]driveFullEntry
}

// SetShortQuotaObserver 设置账户收到不带详情的 429 时的回调，fn 为空时清除
func (p *AccountPool) SetShortQuotaObserver(fn func(string)) {
	if fn == nil {
		p.shortQuotaObserver.Store(nil)
		return
	}
	p.shortQuotaObserver.Store(&fn)
}

// AccountLease 表示账户的一个并发请求槽位或管理独占租约
// 锁归属：operation 保护 released、holds、releaseDeferred、afterRelease 与租约期持久化写回；
// proofPending、afterSend、assistantDone 与账户槽位计数由 pool.mu 保护；sessionOnce 保证单租约只做一次会话检查
// 锁序：operation -> account.storageMu -> pool.fileBindMu -> account.runtimeMu -> pool.mu
type AccountLease struct {
	pool                  *AccountPool
	account               *Account
	exclusive             bool
	authGeneration        uint64
	modelAccessGeneration uint64
	checkedAt             time.Time
	refreshRuntime        bool
	// channel 是租约本次使用的上游通道
	channel Channel
	// modelID 是模型组选号时实际选中的模型 ID
	modelID string
	// googleSearch 表示本次请求使用 Google Search，CoolingDown 检查时一并核对搜索额度冷却
	googleSearch bool
	// ignoreQuotaCooldown 表示租约在全部账户冷却时取自套餐限额或每日限额冷却中的账户，这两种冷却不阻止它发送
	ignoreQuotaCooldown bool
	// requestSize 是租约所服务请求的输入字节数
	requestSize int64
	// proofPending 表示生成租约还没有取完 proof，计入账户的 pendingProofs
	proofPending bool
	// afterSend 是受保护请求发完后在后台执行一次的函数
	afterSend func()
	// assistantDone 表示本租约的写代码助手生成已结束，账户已可接其他 -build 请求
	assistantDone bool
	operation     sync.Mutex
	released      bool
	// holds 是 Retain 尚未结束的次数，大于 0 时 Release 推迟到最后一次结束
	holds int
	// releaseDeferred 表示 Release 已被推迟
	releaseDeferred bool
	// afterRelease 是租约归还后在后台执行的函数
	afterRelease []func()
	err          error
	// sessionOnce 使同一租约内的认证失败只检查一次会话
	sessionOnce sync.Once
	// sessionErr 是本租约会话检查的结果
	sessionErr error
}

// AccountRuntimeLease 保证同一邮箱只有一个 WAA runtime
type AccountRuntimeLease struct {
	lock *flock.Flock
	once sync.Once
	err  error
}

// AccountPublishLease 保护新账户从稳定目录发布到运行时
type AccountPublishLease struct {
	account     *Account
	requestLock *flock.Flock
	runtimeLock *flock.Flock
	once        sync.Once
	err         error
}

// DefaultAccountConfig 返回新账户的最小配置，语言与时区由调用方按出口位置填写
