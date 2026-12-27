import type { Account, AccountTask } from './accounts'
import type {
  AdminLog,
  Cooldown,
  Model,
  RequestSummary,
  ServiceStatus,
  UsageDimension,
} from './service'

export type UsageFilters = Partial<Record<UsageDimension, string[]>>

interface UsageLatency {
  avg_ms: number
  p50_ms: number
  p95_ms: number
  p99_ms: number
}

export interface UsageStats {
  requests: number
  succeeded: number
  failed: number
  canceled: number
  rate_limited: number
  input_tokens: number
  cached_tokens: number
  reasoning_tokens: number
  reply_tokens: number
  total_tokens: number
  duration: UsageLatency
  first_event: UsageLatency
  queue_avg_ms: number
  last_at?: string
  // searches 是上游响应带有 Google 搜索依据的请求数
  searches: number
}

// UsageUpstream 汇总实际发往上游的生成调用，含换号前失败与对冲落败的每一次
export interface UsageUpstream {
  calls: number
  succeeded: number
  failed: number
  canceled: number
}

interface UsageBucket extends UsageStats {
  at: string
  cost: number
}

interface UsageGroup extends UsageStats {
  key: string
  // upstream 只在账户与模型维度给出
  upstream?: UsageUpstream
}

export interface UsagePair extends UsageStats {
  account: string
  model: string
}

export interface QuotaModelSummary {
  id: string
  avg_day_ok: number
  avg_day_in_tokens: number
  recent_hour_ok: number
  today_ok: number
  today_in_tokens: number
}

// QuotaLimit 是一个账户撞到一个模型每日限额的观测，同一账户每个配额日一条
export interface QuotaLimit {
  account: string
  model: string
  time: string
  // tier 是撞限时账户的权益档位，没有记录档位的请求没有此项
  tier?: string
  // requests 是报文写明的每日次数上限
  requests?: number
  // input_tokens 是撞到每日 Token 上限当日的输入 Token 用量
  input_tokens?: number
  // old 表示这是估算窗口之外、该账户自己最近一次的记录
  old?: boolean
}

export interface QuotaReport {
  today_qday: string
  quota_start: string
  next_reset: string
  models: QuotaModelSummary[]
  limits: QuotaLimit[]
  searches: QuotaSearchUsage[]
}

// QuotaSearchUsage 是一个账户今日声明了 Google 搜索的成功次数，limit 是上游报出的每日上限，没有撞过时为 0
interface QuotaSearchUsage {
  account: string
  requests: number
  limit: number
}

interface UsageSeries {
  key: string
  other?: boolean
  requests: number[]
  tokens: number[]
}

export interface UsageReport {
  from: string
  to: string
  bucket_seconds: number
  generated_at: string
  latest_at?: string
  totals: UsageStats
  previous: UsageStats
  cost: number
  previous_cost: number
  api_key_cost: Record<string, number>
  unpriced_models: string[]
  recent: { minutes: number; requests: number; tokens: number }
  buckets: UsageBucket[]
  stack_by: UsageDimension
  series: UsageSeries[]
  groups: Record<UsageDimension | 'status', UsageGroup[]>
  options: Record<UsageDimension, string[]>
}

interface RequestAttempt {
  account: string
  model?: string
  channel: string
  error: string
  duration_ms: number
}

// ProofPhases 是 WAA 耗时的分项毫秒数
export interface ProofPhases {
  lock_ms: number
  interaction_ms: number
  refresh_ms: number
  compute_ms: number
}

export interface UsageRecord {
  id: string
  time: string
  protocol: string
  path: string
  model: string
  // model_group 是请求所用的模型组名，model 为实际回答的成员
  model_group?: string
  account: string
  channel: string
  api_key: string
  status: number
  state: string
  duration_ms: number
  first_event_ms: number
  last_output_ms: number
  first_output_tokens: number
  output_chunks: number
  reasoning_chunks: number
  max_chunk_gap_ms: number
  queue_ms: number
  proof_ms: number
  proof_phases: ProofPhases
  input_tokens: number
  cached_tokens: number
  reasoning_tokens: number
  reply_tokens: number
  total_tokens: number
  tool_calls: number
  error: string
  attempts: RequestAttempt[]
  has_body: boolean
}

export interface UsageRecordPage {
  items: UsageRecord[]
  next_cursor?: string
}

export interface RequestBody {
  id: string
  time: string
  request: string
  request_size: number
  response: string
  response_size: number
}

export type AdminEvent =
  | { type: 'status'; data: ServiceStatus }
  | { type: 'log'; data: AdminLog }
  | { type: 'accounts'; data: { accounts: Account[] } }
  | { type: 'models'; data: { models: Model[] } }
  | { type: 'cooldowns'; data: Cooldown[] }
  | { type: 'account_tasks'; data: { tasks: AccountTask[] } }
  | { type: 'request'; data: RequestSummary }

export interface PromptSummary {
  id: string
  title: string
  model: string
  description: string
  created_at: string
  updated_at: string
  // turns 是保存时对话的消息条数，没有记录时缺省
  turns?: number
  // tokens 是保存时整段对话的 token 数，没有记录时缺省
  tokens?: number
}

// GeneratedImage 是保存的对话中由模型生成的一张图片，size 为删除后释放的字节数
export interface GeneratedImage {
  id: string
  mime_type: string
  size: number
  created_at: string
  prompt_id: string
  prompt_title: string
}

export interface PromptInput<T> {
  title: string
  model: string
  description: string
  turns?: number
  tokens?: number
  data: T
}

export interface SavedPrompt<T> extends PromptSummary {
  data: T
}

export interface SystemInstructionPreset {
  id: string
  title: string
  text: string
}
