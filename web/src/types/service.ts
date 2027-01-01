import type { AccountCounters, ProxyPoolEntry } from './accounts'
import type { ProofPhases } from './usage'

export interface PreparationStatus {
  ready: boolean
  preparing: boolean
  download?: { received: number; total: number }
  error?: string
}

export interface ServiceStatus {
  state: 'STOPPED' | 'LAUNCHING' | 'RUNNING'
  running: boolean
  ready: boolean
  version: string
  active_requests: number
  accounts: AccountCounters
  camoufox: PreparationStatus
  chrome_import: boolean
  transition?: ServiceTransition
  transition_since?: string
  time: string
}

// ServiceTransition 是生成服务的启停阶段：
// 启动（检测代理池、等待 Camoufox、等待首个目录、开始预热）与停止（停止在途请求、等目录同步停止、关闭 Worker）
export type ServiceTransition =
  | 'probe_proxies'
  | 'wait_camoufox'
  | 'wait_catalog'
  | 'start_prewarm'
  | 'cancel_requests'
  | 'wait_catalog_stop'
  | 'close_workers'

export interface UpdateStatus {
  current: string
  latest?: string
  available: boolean
  mode: 'binary' | 'container' | 'development' | 'managed'
  managed_by?: string
  notes?: string
  url?: string
  published_at?: string
  checked_at?: string
  error?: string
  // error_kind 在 GitHub 限流导致检查失败时为 rate_limited，其余失败时省略
  error_kind?: 'rate_limited'
  // retry_at 是检查失败后服务端预计恢复并重新检查的时刻，只在 error 非空时出现
  retry_at?: string
  updating: boolean
  progress?: UpdateProgress
  log_dir: string
}

// UpdateProgress 是进行中的在线更新的阶段与发行包的已下载和总字节数，总字节数未知时为 0
export interface UpdateProgress {
  stage: 'download' | 'install' | 'restart'
  downloaded: number
  total: number
}

export interface AdminLog {
  time: string
  level: 'INFO' | 'WARN' | 'ERROR'
  source: string
  message: string
  fields?: LogField[]
  stage?: AdminLogStage
  event: string
  request?: RequestLog
}

// LogField 是日志按顺序排列的一个字段，key 为英文标识
export interface LogField {
  key: string
  value: string
}

// AdminLogStage 是分阶段运行日志所属的阶段，step 与 steps 为当前步骤与总步骤数，state 为结束状态
interface AdminLogStage {
  name: string
  step?: number
  steps?: number
  state?: 'completed' | 'failed' | 'cancelled'
}

interface RequestLog {
  id: string
  state: 'running' | 'completed' | 'tool_calls' | 'limited' | 'blocked' | 'failed' | 'cancelled'
  started_at?: string
  model?: string
  method?: string
  path?: string
  status?: number
  duration_ms?: number
  tool_calls?: number
  finish_reason?: string
  error?: string
  input_messages?: number
  input_text_chars?: number
  input_media?: number
  input_media_bytes?: number
  input_files?: number
  parameters?: Record<string, string>
  first_event_ms?: number
  proof_ms?: number
  proof_phases?: ProofPhases
  upstream_bytes?: number
  channel?: UpstreamChannel
  usage?: {
    input_tokens: number
    cached_tokens: number
    reasoning_tokens: number
    reply_tokens: number
    output_tokens: number
    total_tokens: number
    average_tokens_per_second?: number
    speed_warning?: 'buffered' | 'stalled'
    speed_note?: 'whole_request'
  }
}

// ModelPrice 是模型价格表中的一行，input 与 output 为每百万 token 美元
// 按次计价时对应 input_per_request 或 output_per_request 为真
export interface ModelPrice {
  text?: string
  label?: string
  up_to?: number
  thinking?: boolean
  input?: number
  input_per_request?: boolean
  output?: number
  output_per_request?: boolean
}

// ModelDetails 是官网模型卡片中的说明、别名、提醒、价格与日期，日期为 Unix 秒
interface ModelDetails {
  summary?: string
  alias?: string
  warning?: string
  docs_url?: string
  model_card_url?: string
  release_date?: number
  knowledge_cutoff?: number
  pricing?: ModelPrice[]
  pricing_url?: string
  pricing_note?: string
}

interface Language {
  code: string
  name: string
}

// VoiceDetail 是音色的试听地址、音高、描述、口音、性别、特质与用途
export interface VoiceDetail {
  name: string
  sample_url?: string
  pitch?: string
  descriptions?: string[]
  locale?: string
  accent?: string
  gender?: string
  trait?: string
  use_case?: string
}

export interface Model {
  id: string
  name: string
  description?: string
  methods: string[]
  input_token_limit?: number
  output_token_limit?: number
  temperature?: number
  max_temperature?: number
  top_p?: number
  top_k?: number
  thinking_levels?: ThinkingLevel[]
  default_thinking_level?: ThinkingLevel
  thinking_budget?: ThinkingBudget
  tool_compatibility?: [string, string][]
  details?: ModelDetails
  capabilities?: Record<string, boolean>
  capability_options?: Record<string, string[]>
  voice_details?: VoiceDetail[]
  // default_voice 是 Live 模型默认选中的音色，实时翻译模型默认不选
  default_voice?: string
  languages?: Language[]
  access_modes?: number[]
  paid?: boolean
  // hidden 表示官网前端已配置、ListModels 尚未列出、经上游确认可用的模型
  hidden?: boolean
  agent_model?: string
  channels?: UpstreamChannel[]
  // unavailable 是本服务调用不了模型的原因：只对付费 API key 开放，或上游没有提供任何方法；调用得了时没有
  unavailable?: 'paid_api_key' | 'no_methods'
}

export type ThinkingLevel = 'MINIMAL' | 'LOW' | 'MEDIUM' | 'HIGH' | 'EXTRA_HIGH'

// ThinkingBudget 是可设思考预算的模型的预算默认值、上下限与能否关闭思考
export interface ThinkingBudget {
  default?: number
  max?: number
  min?: number
  can_disable?: boolean
}

export type UpstreamChannel = 'playground' | 'build' | 'assistant'

export interface Cooldown {
  account_id: string
  account_label: string
  channel: UpstreamChannel | 'search'
  model_id: string
  scope: string
  until: string
  reason?: string
}

export type RequestState = 'queued' | 'running' | 'completed' | 'cancelled' | 'failed'

export interface RequestSummary {
  id: string
  model: string
  account_id: string
  account_label: string
  channel?: UpstreamChannel
  state: RequestState
  started_at: string
  // sent_at 是最近一次取得账户发往上游的时刻
  sent_at?: string
  // last_data_at 是最近一次收到上游输出的时刻
  last_data_at?: string
}

// FirstEventLatency 是一个模型与通道近期原请求首事件等待的 p95 与样本数
export interface FirstEventLatency {
  model: string
  channel: UpstreamChannel
  samples: number
  p95_ms: number
}

// PathListing 是路径选择器当前位置的内容，path 为空表示文件系统根列表
// CamoufoxInstallation 是本机识别到的一个 Camoufox
export interface CamoufoxInstallation {
  path: string
  dir: string
  version: string
  source: string
  builtin: boolean
  same_major: boolean
  firefox_major: number
  warning?: string
  unavailable_features?: string[]
}

// CamoufoxLocalReport 对应 GET /api/camoufox/local
export interface CamoufoxLocalReport {
  builtin_version: string
  firefox_major: number
  installations: CamoufoxInstallation[]
}

// CamoufoxRelease 是可下载的一个 Camoufox 版本标签
export interface CamoufoxRelease {
  tag: string
  version: string
  builtin: boolean
  same_major: boolean
  firefox_major: number
  has_asset: boolean
  installed: boolean
}

// CamoufoxVersionReport 对应 GET /api/camoufox/versions
export interface CamoufoxVersionReport {
  builtin_version: string
  firefox_major: number
  versions: CamoufoxRelease[]
}

export interface PathListing {
  path: string
  parent: string
  entries: { name: string; path: string; dir: boolean }[]
}

export interface ServiceConfig {
  auto_start: boolean
  hide_dock_icon: boolean
  request_body_log: boolean
  log_file: boolean
  log_max_total_mb: number
  admin_auth_enabled: boolean
  admin_username: string
  admin_password?: string
  admin_password_set: boolean
  build_native_nonstream: boolean
  nonstream_keepalive: boolean
  fake_stream: boolean
  output_continuation_step: number
  youtube_links: boolean
  // youtube_links_processing 是 YouTube 链接转换出的视频的处理方式：default 与官网相同，agentic 在支持的模型上使用 AGENTIC
  youtube_links_processing: 'default' | 'agentic'
  // file_sharing 允许把上传的文件与生成的视频设为知道链接的任何人可查看，file_sharing_uploads 与 file_sharing_videos 让没有指定 share 的上传与视频任务也分享
  file_sharing: boolean
  file_sharing_uploads: boolean
  file_sharing_videos: boolean
  search_model_aliases: boolean
  discover_hidden_models: boolean
  google_search: boolean
  continuation_rewrite: boolean
  continuation_prompt: string
  reply_tool: boolean
  user_message_rewrite: 'off' | 'traditional' | 'martian'
  thinking_guard: boolean
  strip_thought_signatures: boolean
  first_event_hedge: string
  first_event_hedge_models: string
  first_event_timeout: string
  auth_states: string
  listen_addr: string
  preview_listen_addr: string
  proxy_api_key: string
  active_listen_addr: string
  reserved_listen_addr: string
  active_preview_listen_addr: string
  management_restart_required: boolean
  service_restart_required: boolean
  active_requests: number
  proxy: string
  active_proxy: string
  proxy_pool: ProxyPoolEntry[]
  init_timeout: string
  request_timeout: string
  warm_worker_limit: number
  max_active_workers: number
  warm_startup_concurrency: number
  per_account_concurrency: number
  max_account_switches: number
  // account_switch_interval 是同一请求换号前从上一次失败起等待的秒数，off 为不等待
  account_switch_interval: string
  // max_quota_switches 是同一请求因额度用尽换号的次数上限，off 为不限
  max_quota_switches: string
  // max_high_demand_switches 是上游返回 503 后的换号次数上限，shared 为与 max_account_switches 共用
  max_high_demand_switches: string
  routing_strategy: 'round-robin' | 'fill-first'
  account_order: string
  upstream_channels: UpstreamChannel[]
  model_mapping: string
  model_groups: string
  model_channels: string
  model_accounts: string
  api_key_accounts: string
  waa_backend: 'camoufox' | 'spidermonkey'
  camoufox_headed: boolean
  camoufox_browser_mode: 'isolated' | 'shared'
  // camoufox_path 与 camoufox_version 都为空时使用内置版本，填了路径以路径为准
  camoufox_path: string
  camoufox_version: string
  camoufox_builtin_version: string
  camoufox_firefox_major: number
  camoufox_active_version: string
  camoufox_version_warning: string
  camoufox_unavailable_features?: string[]
  camoufox_display_available: boolean
  media_output: 'inline' | 'url'
  media_base_url: string
  build_chat_models: boolean
  build_chat_protocol: 'auto' | 'agency' | 'legacy'
  // hide_models 是逗号分隔、不在公开 API 中提供的目录模型 ID
  hide_models: string
  // generate_content_accounts 是逗号分隔、被迁移到任务接口的模型改走 GenerateContent 的账户 ID
  generate_content_accounts: string
  // build_chat_accounts 是逗号分隔、专用于 -build 对话模型的账户 ID
  build_chat_accounts: string
  // sillytavern_api_keys 是逗号分隔、For SillyTavern 各项生效的 API key，为空时对全部 key 生效
  sillytavern_api_keys: string
  environment: string[]
  invalid: InvalidConfigValue[]
}

// InvalidConfigValue 是加载时取值无效、按默认值生效的配置项
export interface InvalidConfigValue {
  key: string
  value: string
  reason: string
}

export type UsageDimension = 'model' | 'account' | 'channel' | 'protocol' | 'state' | 'api_key'
