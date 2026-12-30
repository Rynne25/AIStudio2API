export type Locale = 'vi' | 'zh-CN' | 'zh-TW' | 'en' | 'ja' | 'ko' | 'fr' | 'de'

export type TabID =
  | 'logs'
  | 'accounts'
  | 'access'
  | 'models'
  | 'requests'
  | 'usage'
  | 'antigravity'
  | 'settings'
  | 'playground'
  | 'version'

export type AccountState =
  | 'ready'
  | 'busy'
  | 'cooldown'
  | 'auth_required'
  | 'restricted'
  | 'unavailable'
  | 'disabled'

export interface Account {
  id: string
  label: string
  note?: string
  enabled: boolean
  state: AccountState
  proxy: string
  egress: string
  locale: string
  timezone: string
  models: string[]
  benefit_tier: string
  message: string
  // added_at 是账户加入列表的时间
  added_at?: string
  // pairing_renewed_at 是远程添加的账户最近一次由原电脑续签的时间
  pairing_renewed_at?: string
  // transition 是账户正在进行的后台操作：draining 停用收尾并关闭 Worker，syncing 同步模型目录，saving 保存配置，refreshing 立即刷新
  transition?: 'draining' | 'syncing' | 'saving' | 'refreshing'
  // transition_step 是后台操作当前的步骤：等该账户的在途请求结束、读取权益与模型目录、核对验证状态
  transition_step?: 'waiting' | 'catalog' | 'verifying'
  // transition_index 与 transition_total 是立即刷新当前步骤的序号与步数
  transition_index?: number
  transition_total?: number
  // transition_since 是进入当前后台阶段的时刻
  transition_since?: string
  active_requests: number
  // catalog_error 是已有模型目录的账户最近一次目录同步失败的原因
  catalog_error?: string
  // verification_required 表示账户因 Google 要求完成账户验证而受限，可在账户页打开验证页扫码
  verification_required?: boolean
  // device_bound_session 表示账户为设备绑定会话且缺少续签材料，约 2 小时内失效
  // 判定依据含 __Secure-1PSIDRTS、DBSC 载荷长度的 1PSIDTS/3PSIDTS 或绑定标记
  device_bound_session?: boolean
  // login_expiring 表示账户仍可使用，但 Google 已拒绝续签材料，当前登录到期后需要重新登录
  login_expiring?: boolean
  // migrated_models 是账户目录中被 Google 迁移到任务接口的模型 ID
  migrated_models?: string[]
  // callable_models 是账户按选号的同一判定可以调用的模型 ID，不看账户的启用、状态与冷却
  callable_models: string[]
}

// AccountExit 是一个账户出口代理的公网 IP 与按 IP 定位的国家，proxy 为空时是直连，查询失败时 error 为原因
export interface AccountExit {
  proxy: string
  ip?: string
  country?: string
  timezone?: string
  locale?: string
  error?: string
}

export interface ProxyPoolEntry {
  proxy: string
  available: boolean
  accounts: number
  checked_at?: string
  error?: string
}

export interface AccountRefresh {
  account: Account
  previous_tier: string
  tier: string
  previous_models: number
  models: number
}

export interface AccountDraft {
  label: string
  note: string
  enabled: boolean
  proxy: string
  locale: string
  timezone: string
}

export interface AccountLoginInput {
  proxy: string
  locale: string
  timezone: string
}

export interface ChromeImportProfile {
  id: string
  profile: string
  display_name: string
  email: string
  imported?: boolean
  benefit_tier?: string
  // restricted 是账户服务受限的原因，受限的账户不能导入
  restricted: string
}

// ChromeProfileTier 是按需检测单个本机 Chrome 账号权益的流式结果
export interface ChromeProfileTier {
  id: string
  benefit_tier?: string
  restricted?: string
  error?: string
}

export interface PairingToken {
  token: string
  expires_at: string
}

export interface ChromeImportInput extends AccountLoginInput {
  accounts: { id: string; email: string }[]
}

// CookieAccountItem 是一次 Cookie 导入中的一个账户：识别出的邮箱、Cookie 文本或调试浏览器地址与会话序号
export interface CookieAccountItem {
  email: string
  cookies: string
  cdp: string
  auth_user: number
}

// CookieAccountsInput 是一次导入的 Cookie 账户与共用的账户环境，语言与时区为空时按出口位置填写
export interface CookieAccountsInput extends AccountLoginInput {
  items: CookieAccountItem[]
}

// AccountTaskItem 是账户任务中的一个账户，label 为邮箱，浏览器登录完成前为空
export interface AccountTaskItem {
  label: string
  state: 'pending' | 'running' | 'done' | 'failed'
  code?: string
  error?: string
  // step 是处理中的账户当前的步骤：等待登录、读取浏览器里的登录状态、检查 AI Studio 访问、保存账户、核对验证状态、等待扫码验证
  step?: 'login' | 'reading' | 'checking' | 'saving' | 'verifying' | 'verify'
  // note 是进行中的账户最近一次核对验证状态没有成功的原因
  note?: string
}

// AccountTask 是在服务端运行的添加、重新登录、验证或刷新账户任务，view 为显示登录或验证画面的窗口 ID；刷新任务中账户的 label 为账户 ID
export interface AccountTask {
  id: string
  kind: 'login' | 'relogin' | 'verify' | 'chrome' | 'cookies' | 'browser' | 'refresh'
  view?: string
  state: 'running' | 'done' | 'failed'
  items: AccountTaskItem[]
  started_at: string
}

// CookieImportInput 是识别 Cookie 中账户时提交的 Cookie 文本与出口代理
export interface CookieImportInput {
  cookies: string
  proxy: string
}

export interface CookieBrowser {
  address: string
  browser: string
  email: string
  auth_user: number
  imported: boolean
  signed_out: boolean
  // device_bound 表示会话为设备绑定（含 __Secure-1PSIDRTS 或 DBSC 载荷长度的 1PSIDTS/3PSIDTS），导入副本约 2 小时内失效
  device_bound: boolean
  error: string
  // restricted 是账户服务受限的原因，受限的账户不能导入
  restricted: string
  // sign_in_required 为真时该账户已导入且需要重新登录，导入时原地更新它的认证状态
  sign_in_required: boolean
  benefit_tier?: string
}

export interface ChromiumBrowserEntry {
  id: string
  name: string
  root: string
  exists: boolean
  profiles: number
}

export interface VaultAccountEntry {
  id: string
  email: string
  hasSession: boolean
  canDecrypt: boolean
  cookies: number
  imported: boolean
  note?: string
}

export interface AccountCounters {
  total: number
  ready: number
  busy: number
  cooldown: number
  auth_required: number
}

// PreparationStatus 是 Camoufox 是否就绪、是否正在下载或解压、正在进行的下载与最近一次准备失败的原因
