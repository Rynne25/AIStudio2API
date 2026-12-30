export interface AntigravityMITMConfig {
  enabled: boolean
  listenAddr: string
  dir: string
  hostsAutoManage: boolean
  failsafeEnabled: boolean
  failsafeOn429: boolean
  bypassMode: boolean
  hideNativeModels: boolean
  insecureUpstream: boolean
  overrideIdeVersion: boolean
  holdOnRestartMs: number
}

export interface AntigravityGatewayStats {
  running: boolean
  listenAddr: string
  totalRequests: number
  localRequests: number
  passthroughRequests: number
  errors: number
  lastError?: string
  activeHosts?: string[]
  externalHosts: boolean
  managedHosts: boolean
  caCertPath?: string
  trustHint?: string
}

export interface AntigravityImportSummary {
  copied: string[]
  skipped: string[]
  missing: string[]
}

export interface AntigravityHostsStatus {
  path: string
  managedActive: boolean
  externalEntries: boolean
  externalLines?: string[]
  activeHosts?: string[]
}

export interface TokenSaverConfig {
  enabled: boolean
  rtkEnabled: boolean
  jsonPruneEnabled: boolean
  toonEnabled: boolean
  toolSchemaCompactEnabled: boolean
  compactEnabled: boolean
  toolDedupEnabled: boolean
  toolDedupMode: 'cache-safe' | 'recency'
  ponytailEnabled: boolean
  ponytailLevel: '' | 'lite' | 'full' | 'ultra'
  shortCallSkipEnabled: boolean
  shortCallMinChars: number
  epochThresholdTokens: number
  keepRecentTurns: number
  keepThoughtTurns: number
  keepRecentMediaTurns: number
  mediaInlineLimitBytes: number
  mediaTargetBytes: number
  compactStrategy: 'hybrid' | 'aggressive'
  eventsPath: string
  injectCodemodeHint: boolean
}

export interface TokenSaverLayerAggregate {
  requests: number
  hits: number
  tokensSaved: number
  bytesSaved: number
}

export interface TokenSaverStats {
  totalRequests: number
  totalTokensBefore: number
  totalTokensAfter: number
  totalTokensSaved: number
  savedPct: number
  totalOutputTokensSaved: number
  byLayer: Record<string, TokenSaverLayerAggregate>
}

export interface TokenSaverEvent {
  eventId: string
  provider: string
  model: string
  format: string
  shortSkipReason?: string
  tokensBeforeEst: number
  tokensAfterEst: number
  tokensSaved: number
  bytesBefore: number
  bytesAfter: number
  bytesSaved: number
  savedPct: number
  compressMs: number
  layers: string[]
  ts: string
}

export interface AntigravityAutoUpdateStatus {
  supported: boolean
  enabled: boolean
  activeSlot?: string
  deploying: boolean
  watchBinary?: string
  lastDeployAt?: string
  lastError?: string
}

export interface AntigravityAutoStartStatus {
  supported: boolean
  enabled: boolean
  elevated: boolean
  taskName?: string
  error?: string
}

export interface AntigravitySystemStatus {
  autoUpdate: AntigravityAutoUpdateStatus
  autoStart: AntigravityAutoStartStatus
}

export interface AntigravityCustomModel {
  id: string
  displayName: string
  targetModel: string
  tagTitle?: string
  supportsImages: boolean
  supportsThinking: boolean
  thinkingLevels?: string[]
  thinkingBudget?: number
  maxTokens?: number
  maxOutputTokens?: number
  enabled: boolean
}

export interface AntigravityModelsSnapshot {
  customModels: AntigravityCustomModel[]
  aliasCount: number
}

export interface AntigravityAuthBypassLayers {
  googleAccounts: boolean
  stateDb: boolean
  keyring: boolean
}

export interface AntigravityAuthBypassStatus {
  bypassed: boolean
  tokenPath: string
  email?: string
  method?: string
  userScoped: boolean
  layers?: AntigravityAuthBypassLayers
}

export interface AntigravityStatus {
  mitm: AntigravityMITMConfig
  gateway: AntigravityGatewayStats
  caExists: boolean
  tokenSaver: TokenSaverConfig
  tokenSaverPublicApi?: boolean
  stats: TokenSaverStats
  events: TokenSaverEvent[]
  authBypass?: AntigravityAuthBypassStatus
  system?: AntigravitySystemStatus
}

export interface MitmDoctorCheck {
  id: string
  label: string
  status: 'ok' | 'warn' | 'error'
  detail: string
  latencyMs?: number
  autoFixable: boolean
}

export interface MitmDoctorReport {
  ok: boolean
  checkedAt: string
  checks: MitmDoctorCheck[]
  summary: {
    ok: number
    warn: number
    error: number
  }
}

export interface TokenSaverPreset {
  id: string
  name: string
  badge: string
  description: string
  config: TokenSaverConfig
}

export interface TokenSaverLayerStats {
  hits: number
  tokensSaved: number
  bytesSaved: number
}

export interface PonytailStats {
  active: boolean
  level?: string
}

export interface TokenSaverSimulateRequest {
  body: unknown
  config?: TokenSaverConfig
  format?: 'gemini' | 'openai' | 'responses' | 'anthropic'
  model?: string
}

export interface TokenSaverSimulateResult {
  bytesBefore: number
  bytesAfter: number
  bytesSaved: number
  tokensBeforeEst: number
  tokensAfterEst: number
  tokensSaved: number
  savedPct: number
  compressMs: number
  shortSkipReason?: string
  layers: string[]
  compact: TokenSaverLayerStats
  rtk: TokenSaverLayerStats
  jsonPrune: TokenSaverLayerStats
  toon: TokenSaverLayerStats
  toolSchema: TokenSaverLayerStats
  dedup: TokenSaverLayerStats
  ponytail: PonytailStats
  preview?: string
}

export interface WatchdogIssue {
  severity: 'warning' | 'critical'
  layer: 'logs' | 'requests' | 'accounts' | 'runtime'
  title: string
  rootCause: string
  evidence: string[]
  suggestedFix: string
  route: string
}

export interface WatchdogMetrics {
  logErrors: number
  logWarnings: number
  recentRequests: number
  errorRatePct: number
  rateLimitedCount: number
  failedCount: number
  p95LatencyMs: number
  enabledAccounts: number
  coolingAccounts: number
  errorAccounts: number
  expiredAccounts: number
  mitmRunning: boolean
  serviceRunning: boolean
  camoufoxReady: boolean
}

export interface WatchdogReport {
  severity: 'ok' | 'warning' | 'critical'
  title: string
  summary: string
  issues: WatchdogIssue[]
  metrics: WatchdogMetrics
  generatedAt: string
  cached: boolean
}

export type RemoteSyncRole = 'off' | 'receiver' | 'sender'

export interface RemoteSyncDevice {
  machineId: string
  hostname: string
  firstSeen: number
  lastSeen: number
  packetCount: number
  accounts: string[]
}

export interface RemoteSyncEvent {
  timestamp: number
  direction: string
  kind: string
  email?: string
  device?: string
  message: string
}

export interface RemoteSyncStatus {
  isReceiver: boolean
  hidden?: boolean
  enabled?: boolean
  role?: RemoteSyncRole
  active?: boolean
  connectedSse?: boolean
  topic?: string
  machineId?: string
  hostname?: string
  ntfyUrl?: string
  passphraseSet?: boolean
  passphraseLength?: number
  lastSyncAt?: number
  lastError?: string
  devices?: RemoteSyncDevice[]
  events?: RemoteSyncEvent[]
}

export interface RemoteSyncConfigUpdate {
  enabled?: boolean
  passphrase?: string
  clearPassphrase?: boolean
  ntfyUrl?: string
}

export interface RemoteSyncPullResult {
  fetched: number
  imported: number
  skipped: number
  ignored: number
  errors: number
}

export interface RemoteSyncPushResult {
  pushed: number
  skipped: number
  errors: number
}

export interface AntigravityPoolConfig {
  enabled: boolean
  strategy: 'round_robin' | 'priority' | 'highest_quota' | 'least_used'
  maxRetries: number
  persistTokens: boolean
  clientId?: string
  clientSecret?: string
}

export interface AntigravityPoolQuotaGroup {
  key: string
  displayName?: string
  remainingPercentage: number
  resetAt?: string
  unlimited?: boolean
  category?: string
}

export interface AntigravityPoolQuotaSnapshot {
  fetchedAt: string
  groups?: AntigravityPoolQuotaGroup[]
  minRemaining: number
  soonestReset?: string
  error?: string
}

export interface AntigravityPoolWarmupItem {
  id: string
  email: string
  ok: boolean
  model?: string
  statusCode?: number
  error?: string
  validationUrl?: string
  appealUrl?: string
  disableReason?: string
}

export interface AntigravityPoolWarmupResult {
  total: number
  succeeded: number
  failed: number
  items?: AntigravityPoolWarmupItem[]
}

export interface AntigravityPoolExportAccount {
  email: string
  refreshToken: string
  tier?: string
  projectId?: string
  priority?: number
  sourceActive: boolean
}

export interface AntigravityPoolAutoPing {
  enabled: boolean
  anchor: string
  windowHours: number
  slotsPerDay: number
  model?: string
  accountIds?: string[]
  lastSlotKey?: string
  lastRunAt?: string
  lastResult?: string
  slots: string[]
  nextRun?: string
}

export interface AntigravityActiveClientTarget {
  target: string
  path?: string
  exists: boolean
  matchedId?: string
  matchedEmail?: string
  hasRefreshToken: boolean
}

export interface AntigravityActiveClientsStatus {
  clients: AntigravityActiveClientTarget[]
}

export interface AntigravitySwitchAccountResult {
  accountId: string
  email: string
  target: string
  updated: string[]
  backedUp?: string[]
}

export interface AntigravityPoolImportResult {
  added: number
  updated: number
  skipped: number
  total: number
}

export interface AntigravityPoolCheckResult {
  checked: number
  healthy: number
  disabled: number
  errors: number
}

export interface AntigravityPoolOAuthStart {
  authUrl: string
  redirectUri: string
  expiresAt: string
}

export interface AntigravityPoolAccount {
  id: string
  email: string
  name?: string
  priority: number
  tier?: string
  projectId?: string
  sourceActive: boolean
  disabled: boolean
  disableReason?: string
  hasAccessToken: boolean
  tokenValid: boolean
  expiresAt?: string
  lastUsedAt?: string
  lastError?: string
  lastErrorCode?: number
  lastErrorAt?: string
  successCount: number
  failureCount: number
  modelCooldowns?: Record<string, string>
  globalCooldown?: string
  validationBlock?: boolean
  validationUrl?: string
  appealUrl?: string
  lastWarmupAt?: string
  lastWarmupModel?: string
  quota?: AntigravityPoolQuotaSnapshot
}

export interface AntigravityPoolStatus {
  config: AntigravityPoolConfig
  totalAccounts: number
  healthyAccounts: number
  coolingAccounts: number
  disabledCount: number
  hasOAuthSecret: boolean
  oauthLoginPending?: boolean
  lastImportAt?: string
  lastImportError?: string
  rotationsTotal: number
  retriesTotal: number
  accounts: AntigravityPoolAccount[]
}
