<script setup lang="ts">
import {
  computed,
  onActivated,
  onBeforeUnmount,
  onDeactivated,
  onMounted,
  reactive,
  ref,
  watch,
} from 'vue'
import {
  Activity,
  ArrowDown,
  ArrowRightLeft,
  ArrowUp,
  ArrowUpDown,
  ChevronDown,
  Clock,
  Download,
  ExternalLink,
  Flame,
  LogIn,
  Plus,
  RefreshCw,
  RotateCcw,
  Search,
  Settings2,
  Trash2,
  Upload,
} from '@lucide/vue'
import { api } from '@/api'
import type {
  AntigravityActiveClientsStatus,
  AntigravityPoolAccount,
  AntigravityPoolAutoPing,
  AntigravityPoolConfig,
  AntigravityPoolStatus,
} from '@/types'
import UiIcon from '../UiIcon.vue'
import UiSwitch from '../UiSwitch.vue'

const emit = defineEmits<{
  notice: [message: string, tone: 'success' | 'error' | 'info']
  summary: [summary: { healthy: number; total: number; enabled: boolean }]
}>()

const pool = ref<AntigravityPoolStatus | null>(null)
const loading = ref(false)
const busy = ref('')
const showSettings = ref(false)
const showImport = ref(false)
const showAutoPing = ref(false)
const autoPing = ref<AntigravityPoolAutoPing | null>(null)
const activeClients = ref<AntigravityActiveClientsStatus | null>(null)
const autoPingForm = reactive({
  enabled: false,
  anchor: '09:30',
  windowHours: 5,
  slotsPerDay: 3,
  model: '',
})
const importMode = ref<'single' | 'json' | 'sqlite'>('single')
const filterText = ref('')
const statusFilter = ref<'all' | 'healthy' | 'cooling' | 'disabled' | 'verify' | 'tos'>('all')
const tierFilter = ref<'all' | 'pro' | 'free'>('all')
type SortField = 'priority' | 'email' | 'tier' | 'status' | 'quota' | 'success'
const sortField = ref<SortField>('priority')
const sortDir = ref<'asc' | 'desc'>('asc')
const secretInput = ref('')
const jsonInput = ref('')
const sqlitePathInput = ref('')
const addEmail = ref('')
const addRefreshToken = ref('')
const addProjectId = ref('')
const addPriority = ref(0)

const form = reactive<AntigravityPoolConfig>({
  enabled: false,
  strategy: 'round_robin',
  maxRetries: 3,
  persistTokens: false,
  clientId: '',
})

let oauthPollTimer: ReturnType<typeof setInterval> | null = null

function emitSummary(st: AntigravityPoolStatus | null) {
  if (!st) return
  emit('summary', {
    healthy: st.healthyAccounts,
    total: st.totalAccounts,
    enabled: st.config.enabled,
  })
}

function stopOAuthPoll() {
  if (oauthPollTimer) {
    clearInterval(oauthPollTimer)
    oauthPollTimer = null
  }
}

function startOAuthPoll() {
  stopOAuthPoll()
  oauthPollTimer = setInterval(() => {
    if (!pool.value?.oauthLoginPending) {
      stopOAuthPoll()
      return
    }
    void load()
  }, 2500)
}

function isAllowedOAuthURL(raw: string): boolean {
  try {
    return new URL(raw).protocol === 'https:'
  } catch {
    return false
  }
}

function syncForm(st: AntigravityPoolStatus) {
  form.enabled = st.config.enabled
  form.strategy = st.config.strategy
  form.maxRetries = st.config.maxRetries
  form.persistTokens = st.config.persistTokens
  form.clientId = st.config.clientId || ''
  emitSummary(st)
}

async function load() {
  loading.value = true
  try {
    const [st, ap, ac] = await Promise.all([
      api.antigravityPoolStatus(),
      api.antigravityPoolAutoPing().catch(() => null),
      api.antigravityPoolActiveClients().catch(() => null),
    ])
    pool.value = st
    syncForm(st)
    if (ap) {
      autoPing.value = ap
      autoPingForm.enabled = ap.enabled
      autoPingForm.anchor = ap.anchor
      autoPingForm.windowHours = ap.windowHours
      autoPingForm.slotsPerDay = ap.slotsPerDay
      autoPingForm.model = ap.model || ''
    }
    if (ac) {
      activeClients.value = ac
    }
  } catch (err) {
    emit(
      'notice',
      err instanceof Error ? err.message : 'Không tải được trạng thái pool Antigravity.',
      'error',
    )
  } finally {
    loading.value = false
  }
}

async function saveAutoPing() {
  busy.value = 'autoping'
  try {
    const ap = await api.updateAntigravityPoolAutoPing({
      enabled: autoPingForm.enabled,
      anchor: autoPingForm.anchor,
      windowHours: Number(autoPingForm.windowHours) || 5,
      slotsPerDay: Number(autoPingForm.slotsPerDay) || 3,
      model: autoPingForm.model.trim(),
    })
    autoPing.value = ap
    emit(
      'notice',
      ap.enabled
        ? `Đã bật Auto-Ping (${ap.slots.join(' / ')}).`
        : 'Đã tắt lịch Auto-Ping.',
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Lưu lịch Auto-Ping thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

function activeTargetsForAccount(id: string): string[] {
  const list = activeClients.value?.clients ?? []
  return list.filter((c) => c.matchedId === id).map((c) => c.target.toUpperCase())
}

async function switchToLocal(acc: AntigravityPoolAccount, target: 'ide' | '2.0' | 'cli' | 'all') {
  if (!confirm(`Chuyển tài khoản ${acc.email || acc.id} sang ${target.toUpperCase()}? (File state.vscdb sẽ được tự backup .bak-aistudio)`)) {
    return
  }
  busy.value = `switch:${acc.id}`
  try {
    const res = await api.switchAntigravityPoolAccount(acc.id, target)
    activeClients.value = await api.antigravityPoolActiveClients().catch(() => activeClients.value)
    emit(
      'notice',
      `Đã chuyển ${res.email || res.accountId} → ${res.target.toUpperCase()} (${res.updated.length} đích). Khởi động lại Antigravity để áp dụng.`,
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Chuyển tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function saveConfig() {
  busy.value = 'save'
  try {
    const payload: AntigravityPoolConfig = {
      enabled: form.enabled,
      strategy: form.strategy,
      maxRetries: Math.max(1, Math.min(10, Number(form.maxRetries) || 3)),
      persistTokens: form.persistTokens,
      clientId: form.clientId || '',
    }
    const sec = secretInput.value.trim()
    if (sec) payload.clientSecret = sec
    const st = await api.updateAntigravityPool(payload)
    pool.value = st
    syncForm(st)
    secretInput.value = ''
    emit('notice', 'Đã lưu cấu hình pool tài khoản Antigravity.', 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Lưu cấu hình pool thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function toggleEnabled(val: boolean) {
  const prev = form.enabled
  const base = pool.value?.config
  form.enabled = val
  busy.value = 'toggle'
  try {
    const st = await api.updateAntigravityPool({
      enabled: val,
      strategy: base?.strategy ?? form.strategy,
      maxRetries: Math.max(1, Math.min(10, Number(base?.maxRetries ?? form.maxRetries) || 3)),
      persistTokens: base?.persistTokens ?? form.persistTokens,
      clientId: base?.clientId ?? form.clientId ?? '',
    })
    pool.value = st
    syncForm(st)
    emit(
      'notice',
      val
        ? 'Đã bật xoay tài khoản Antigravity gốc.'
        : 'Đã tắt xoay tài khoản Antigravity gốc.',
      'info',
    )
  } catch (err) {
    form.enabled = prev
    emit('notice', err instanceof Error ? err.message : 'Cập nhật trạng thái pool thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function addSingleAccount() {
  const rt = addRefreshToken.value.trim()
  if (!rt) {
    emit('notice', 'Vui lòng nhập refreshToken.', 'error')
    return
  }
  busy.value = 'add'
  try {
    const res = await api.addAntigravityPoolAccounts({
      email: addEmail.value.trim(),
      refreshToken: rt,
      projectId: addProjectId.value.trim(),
      priority: Number(addPriority.value) || 0,
    })
    pool.value = res.status
    syncForm(res.status)
    addEmail.value = ''
    addRefreshToken.value = ''
    addProjectId.value = ''
    addPriority.value = 0
    emit(
      'notice',
      `Đã lưu tài khoản (thêm ${res.result.added}, cập nhật ${res.result.updated}).`,
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Thêm tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function importJSON() {
  const raw = jsonInput.value.trim()
  if (!raw) {
    emit('notice', 'Vui lòng dán JSON tài khoản.', 'error')
    return
  }
  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch {
    emit('notice', 'JSON không hợp lệ.', 'error')
    return
  }
  busy.value = 'json'
  try {
    const res = await api.addAntigravityPoolAccounts(parsed)
    pool.value = res.status
    syncForm(res.status)
    jsonInput.value = ''
    emit(
      'notice',
      `Nhập JSON xong: thêm ${res.result.added}, cập nhật ${res.result.updated}, bỏ qua ${res.result.skipped}.`,
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Nhập JSON thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function importSQLiteOneShot() {
  const dbPath = sqlitePathInput.value.trim()
  if (!dbPath) {
    emit('notice', 'Vui lòng nhập đường dẫn tệp SQLite.', 'error')
    return
  }
  busy.value = 'sqlite'
  try {
    const res = await api.importAntigravityPoolSQLite(dbPath)
    pool.value = res.status
    syncForm(res.status)
    emit(
      'notice',
      `Nhập SQLite xong: thêm ${res.result.added}, cập nhật ${res.result.updated}, bỏ qua ${res.result.skipped}.`,
      'success',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Nhập SQLite thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function startOAuth() {
  busy.value = 'oauth'
  try {
    const res = await api.startAntigravityPoolOAuth()
    await load()
    startOAuthPoll()
    if (res.authUrl && isAllowedOAuthURL(res.authUrl)) {
      window.open(res.authUrl, '_blank', 'noopener,noreferrer')
      emit('notice', 'Đã mở trang đăng nhập Google OAuth trên trình duyệt.', 'info')
    } else if (res.authUrl) {
      emit('notice', 'URL đăng nhập OAuth không hợp lệ (chỉ cho phép https://).', 'error')
    }
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Không khởi tạo được Google OAuth.', 'error')
  } finally {
    busy.value = ''
  }
}

async function cancelOAuth() {
  busy.value = 'oauth'
  stopOAuthPoll()
  try {
    await api.cancelAntigravityPoolOAuth()
    await load()
    emit('notice', 'Đã hủy phiên đăng nhập OAuth.', 'info')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Hủy OAuth thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function checkAll() {
  busy.value = 'check'
  try {
    const res = await api.checkAntigravityPool('')
    pool.value = res.status
    syncForm(res.status)
    emit(
      'notice',
      `Đã kiểm tra ${res.result.checked} tài khoản: ${res.result.healthy} khỏe, ${res.result.disabled} khóa/tắt, ${res.result.errors} lỗi tạm.`,
      res.result.healthy > 0 ? 'success' : 'info',
    )
  } catch (err) {
    emit(
      'notice',
      err instanceof Error ? err.message : 'Kiểm tra live tài khoản thất bại.',
      'error',
    )
  } finally {
    busy.value = ''
  }
}

async function checkOne(acc: AntigravityPoolAccount) {
  busy.value = `chk:${acc.id}`
  try {
    const res = await api.checkAntigravityPool(acc.id)
    pool.value = res.status
    syncForm(res.status)
    emit(
      'notice',
      res.result.healthy > 0
        ? `Tài khoản ${acc.email || acc.id} đang hoạt động tốt.`
        : `Tài khoản ${acc.email || acc.id}: ${res.result.disabled > 0 ? 'bị tắt/xác minh' : 'lỗi kiểm tra'}.`,
      res.result.healthy > 0 ? 'success' : 'error',
    )
  } catch (err) {
    emit(
      'notice',
      err instanceof Error ? err.message : 'Kiểm tra tài khoản thất bại.',
      'error',
    )
  } finally {
    busy.value = ''
  }
}

async function warmupAll() {
  busy.value = 'warmup'
  try {
    const res = await api.warmupAntigravityPool('', '')
    pool.value = res.status
    syncForm(res.status)
    emit(
      'notice',
      `Warmup xong ${res.result.total} tài khoản: ${res.result.succeeded} OK, ${res.result.failed} lỗi.`,
      res.result.succeeded > 0 ? 'success' : 'error',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Warmup hàng loạt thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function warmupOne(acc: AntigravityPoolAccount) {
  busy.value = `warm:${acc.id}`
  try {
    const res = await api.warmupAntigravityPool(acc.id, '')
    pool.value = res.status
    syncForm(res.status)
    const item = res.result.items?.[0]
    emit(
      'notice',
      res.result.succeeded > 0
        ? `Warmup ${acc.email || acc.id} OK (${item?.model || 'default'}).`
        : `Warmup ${acc.email || acc.id} lỗi: ${item?.error || 'không rõ'}.`,
      res.result.succeeded > 0 ? 'success' : 'error',
    )
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Warmup thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function exportPoolJSON() {
  busy.value = 'export'
  try {
    const items = await api.exportAntigravityPool()
    const blob = new Blob([JSON.stringify(items, null, 2)], { type: 'application/json' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `antigravity-accounts-${new Date().toISOString().slice(0, 10)}.json`
    a.click()
    URL.revokeObjectURL(url)
    emit('notice', `Đã xuất ${items.length} tài khoản ra file JSON.`, 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Xuất JSON thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

function quotaBarClass(pct: number): string {
  if (pct >= 50) return 'bg-emerald-400'
  if (pct >= 20) return 'bg-amber-400'
  return 'bg-rose-400'
}

function formatResetShort(raw?: string): string {
  if (!raw) return ''
  const ms = Date.parse(raw) - Date.now()
  if (!Number.isFinite(ms) || ms <= 0) return 'sắp reset'
  const mins = Math.floor(ms / 60000)
  if (mins < 60) return `${mins}m`
  const hrs = Math.floor(mins / 60)
  if (hrs < 24) return `${hrs}h${mins % 60 > 0 ? `${mins % 60}m` : ''}`
  return `${Math.floor(hrs / 24)}d${hrs % 24}h`
}

function safeExternalURL(raw?: string): string {
  if (!raw) return ''
  try {
    const u = new URL(raw)
    return u.protocol === 'https:' ? u.toString() : ''
  } catch {
    return ''
  }
}

async function resetAll() {
  busy.value = 'reset'
  try {
    const st = await api.resetAntigravityPool('')
    pool.value = st
    syncForm(st)
    emit('notice', 'Đã reset trạng thái lỗi / cooldown của toàn bộ tài khoản.', 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Reset pool thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function resetOne(acc: AntigravityPoolAccount) {
  busy.value = `reset:${acc.id}`
  try {
    const st = await api.resetAntigravityPool(acc.id)
    pool.value = st
    syncForm(st)
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Reset tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function toggleAccountDisabled(acc: AntigravityPoolAccount) {
  busy.value = `dis:${acc.id}`
  try {
    const st = await api.setAntigravityPoolAccountDisabled(acc.id, !acc.disabled)
    pool.value = st
    syncForm(st)
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Cập nhật tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function removeAccount(acc: AntigravityPoolAccount) {
  busy.value = `del:${acc.id}`
  try {
    const st = await api.removeAntigravityPoolAccount(acc.id)
    pool.value = st
    syncForm(st)
    emit('notice', `Đã xóa tài khoản ${acc.email || acc.id}.`, 'info')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Xóa tài khoản thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

async function updatePriority(acc: AntigravityPoolAccount, nextPriority: number) {
  const value = Math.max(1, Math.floor(Number(nextPriority) || 1))
  if (value === (acc.priority || 1)) return
  busy.value = `prio:${acc.id}`
  try {
    const st = await api.setAntigravityPoolAccountPriority(acc.id, value)
    pool.value = st
    syncForm(st)
    emit('notice', `Đã cập nhật thứ tự #${value} cho ${acc.email || acc.id}.`, 'success')
  } catch (err) {
    emit('notice', err instanceof Error ? err.message : 'Đổi thứ tự ưu tiên thất bại.', 'error')
  } finally {
    busy.value = ''
  }
}

function toggleSort(field: SortField) {
  if (sortField.value === field) {
    sortDir.value = sortDir.value === 'asc' ? 'desc' : 'asc'
  } else {
    sortField.value = field
    sortDir.value = field === 'quota' || field === 'success' || field === 'tier' ? 'desc' : 'asc'
  }
}

function tierRank(tier?: string): number {
  const t = (tier || '').toLowerCase()
  if (t.includes('ultra') || t.includes('enterprise')) return 4
  if (t.includes('pro')) return 3
  if (t.includes('plus')) return 2
  if (t.includes('free')) return 1
  return 0
}

function statusRank(acc: AntigravityPoolAccount): number {
  const s = accountState(acc)
  if (s === 'healthy') return 0
  if (s === 'cooling') return 1
  if (acc.disableReason === 'validation_blocked' || acc.validationBlock) return 2
  if (acc.disableReason === 'tos_disabled') return 3
  return 4
}

function accountState(acc: AntigravityPoolAccount): 'healthy' | 'cooling' | 'disabled' {
  if (acc.disabled) return 'disabled'
  const hasGlobalCD = Boolean(acc.globalCooldown && Date.parse(acc.globalCooldown) > Date.now())
  const hasModelCD = Boolean(acc.modelCooldowns && Object.keys(acc.modelCooldowns).length > 0)
  if (hasGlobalCD || hasModelCD) return 'cooling'
  return 'healthy'
}

function accountBadge(acc: AntigravityPoolAccount) {
  if (acc.disabled) {
    const reasonLabel: Record<string, string> = {
      validation_blocked: 'Cần xác minh',
      tos_disabled: 'Khóa ToS',
      invalid_grant: 'Hết quyền',
      unauthorized: 'Lỗi 401',
      source_inactive: 'Không hoạt động',
      manual: 'Đã tắt',
    }
    const label = (acc.disableReason && reasonLabel[acc.disableReason]) || 'Đã tắt'
    return {
      label,
      cls: 'border-rose-400/35 bg-rose-500/12 text-rose-200',
    }
  }
  const hasGlobalCD = Boolean(acc.globalCooldown && Date.parse(acc.globalCooldown) > Date.now())
  if (hasGlobalCD) {
    return {
      label: 'Cooldown',
      cls: 'border-amber-400/35 bg-amber-500/12 text-amber-200',
    }
  }
  const modelCDCount = acc.modelCooldowns ? Object.keys(acc.modelCooldowns).length : 0
  if (modelCDCount > 0) {
    return {
      label: `CD (${modelCDCount})`,
      cls: 'border-amber-400/35 bg-amber-500/12 text-amber-200',
    }
  }
  return {
    label: 'Khỏe',
    cls: 'border-emerald-400/35 bg-emerald-500/12 text-emerald-200',
  }
}

const verifyCount = computed(
  () => (pool.value?.accounts ?? []).filter((a) => a.disableReason === 'validation_blocked' || a.validationBlock).length,
)

const tosCount = computed(
  () => (pool.value?.accounts ?? []).filter((a) => a.disableReason === 'tos_disabled').length,
)

const filteredAccounts = computed(() => {
  const list = pool.value?.accounts ?? []
  const q = filterText.value.trim().toLowerCase()
  const matched = list.filter((acc) => {
    if (statusFilter.value === 'verify') {
      if (acc.disableReason !== 'validation_blocked' && !acc.validationBlock) return false
    } else if (statusFilter.value === 'tos') {
      if (acc.disableReason !== 'tos_disabled') return false
    } else if (statusFilter.value !== 'all' && accountState(acc) !== statusFilter.value) {
      return false
    }
    if (tierFilter.value !== 'all') {
      const t = (acc.tier || '').toLowerCase()
      const isPro = t.includes('pro') || t.includes('ultra') || t.includes('plus') || t.includes('enterprise')
      if (tierFilter.value === 'pro' && !isPro) return false
      if (tierFilter.value === 'free' && isPro) return false
    }
    if (!q) return true
    return (
      (acc.email || '').toLowerCase().includes(q) ||
      (acc.id || '').toLowerCase().includes(q) ||
      (acc.tier || '').toLowerCase().includes(q) ||
      (acc.projectId || '').toLowerCase().includes(q) ||
      (acc.lastError || '').toLowerCase().includes(q) ||
      (acc.disableReason || '').toLowerCase().includes(q)
    )
  })
  const dir = sortDir.value === 'asc' ? 1 : -1
  return [...matched].sort((a, b) => {
    let cmp = 0
    switch (sortField.value) {
      case 'priority':
        cmp = (a.priority || 9999) - (b.priority || 9999)
        break
      case 'email':
        cmp = (a.email || a.id).localeCompare(b.email || b.id)
        break
      case 'tier':
        cmp = tierRank(a.tier) - tierRank(b.tier)
        break
      case 'status':
        cmp = statusRank(a) - statusRank(b)
        break
      case 'quota': {
        const qa = a.quota && a.quota.minRemaining >= 0 ? a.quota.minRemaining : -1
        const qb = b.quota && b.quota.minRemaining >= 0 ? b.quota.minRemaining : -1
        cmp = qa - qb
        break
      }
      case 'success':
        cmp = a.successCount - b.successCount
        break
    }
    if (cmp !== 0) return cmp * dir
    const pDiff = (a.priority || 9999) - (b.priority || 9999)
    if (pDiff !== 0) return pDiff
    return (a.email || a.id).localeCompare(b.email || b.id)
  })
})

watch(
  () => pool.value?.oauthLoginPending,
  (pending) => {
    if (pending) startOAuthPoll()
    else stopOAuthPoll()
  },
)

onMounted(() => void load())
onActivated(() => void load())
onDeactivated(stopOAuthPoll)
onBeforeUnmount(stopOAuthPoll)
</script>

<template>
  <div class="flex flex-col gap-4">
    <!-- Compact KPI summary row -->
    <section class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
      <article class="aurora-enter rounded-xl border border-line bg-panel px-4 py-3.5 backdrop-blur-xl">
        <p class="text-[11px] font-medium text-gray-400">Tổng tài khoản</p>
        <div class="mt-1.5 flex items-baseline gap-2">
          <span class="font-mono text-2xl font-semibold text-white tabular-nums">
            {{ pool?.totalAccounts ?? 0 }}
          </span>
          <span class="text-[11px] text-emerald-300 tabular-nums">
            {{ pool?.healthyAccounts ?? 0 }} khỏe
          </span>
        </div>
      </article>

      <article class="aurora-enter rounded-xl border border-line bg-panel px-4 py-3.5 backdrop-blur-xl">
        <p class="text-[11px] font-medium text-gray-400">Trạng thái giới hạn</p>
        <div class="mt-1.5 flex items-baseline gap-2.5">
          <span class="font-mono text-2xl font-semibold text-amber-200 tabular-nums">
            {{ pool?.coolingAccounts ?? 0 }}
          </span>
          <span class="text-[11px] text-gray-400">cooldown · {{ pool?.disabledCount ?? 0 }} tắt</span>
        </div>
      </article>

      <article class="aurora-enter rounded-xl border border-line bg-panel px-4 py-3.5 backdrop-blur-xl">
        <p class="text-[11px] font-medium text-gray-400">Lượt xoay / Failover</p>
        <div class="mt-1.5 flex items-baseline gap-2">
          <span class="font-mono text-2xl font-semibold text-cyan-200 tabular-nums">
            {{ pool?.rotationsTotal ?? 0 }}
          </span>
          <span class="text-[11px] text-gray-400 tabular-nums">
            {{ pool?.retriesTotal ?? 0 }} thử lại
          </span>
        </div>
      </article>

      <article class="aurora-enter rounded-xl border border-line bg-panel px-4 py-3.5 backdrop-blur-xl">
        <p class="text-[11px] font-medium text-gray-400">Chế độ & Xác thực</p>
        <div class="mt-1.5 flex flex-wrap items-center gap-1.5">
          <span
            class="rounded-full border px-2 py-0.5 font-mono text-[10px]"
            :class="
              form.enabled
                ? 'border-emerald-400/35 bg-emerald-500/15 text-emerald-200'
                : 'border-line bg-raised text-gray-300'
            "
          >
            {{ form.enabled ? 'Đang xoay' : 'Đang tắt' }}
          </span>
          <span
            class="rounded-full border px-2 py-0.5 font-mono text-[10px]"
            :class="
              pool?.hasOAuthSecret
                ? 'border-cyan-400/35 bg-cyan-500/12 text-cyan-200'
                : 'border-amber-400/35 bg-amber-500/12 text-amber-200'
            "
          >
            {{ pool?.hasOAuthSecret ? 'Có OAuth secret' : 'Thiếu OAuth secret' }}
          </span>
        </div>
      </article>
    </section>

    <!-- Main unified pool card -->
    <article class="aurora-enter rounded-xl border border-line bg-panel backdrop-blur-xl">
      <!-- Header toolbar -->
      <div class="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-4">
        <div class="min-w-0">
          <h3 class="text-sm font-semibold text-white">
            Kho tài khoản Antigravity gốc (Độc lập)
          </h3>
          <p class="mt-0.5 text-xs text-gray-400">
            Mã hóa DPAPI cục bộ, tự xoay và failover theo từng model · Chiến lược
            <span class="font-mono text-gray-200">{{ form.strategy }}</span>
            <span v-if="pool?.lastImportAt" class="text-gray-500">
              · Cập nhật {{ new Date(pool.lastImportAt).toLocaleString('vi-VN') }}
            </span>
          </p>
        </div>

        <div class="flex flex-wrap items-center gap-2">
          <label class="flex cursor-pointer items-center gap-2 rounded-lg border border-line bg-raised px-2.5 py-1.5 text-xs text-gray-200">
            <UiSwitch
              id="ag-pool-enabled"
              :model-value="form.enabled"
              :disabled="busy !== ''"
              @update:model-value="toggleEnabled"
            />
            <span>{{ form.enabled ? 'Đang bật' : 'Đang tắt' }}</span>
          </label>

          <button
            v-if="!pool?.oauthLoginPending"
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs font-medium text-cyan-100 disabled:opacity-40"
            :disabled="busy !== '' || !pool?.hasOAuthSecret"
            title="Đăng nhập Google OAuth để thêm trực tiếp vào kho riêng"
            @click="startOAuth"
          >
            <LogIn :size="13" />
            OAuth
          </button>
          <button
            v-else
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg border-amber-400/35 px-2.5 text-xs font-medium text-amber-200"
            :disabled="busy !== ''"
            @click="cancelOAuth"
          >
            <UiIcon name="spinner" :size="13" />
            Hủy OAuth
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs text-gray-200 disabled:opacity-40"
            :class="showImport ? 'border-cyan-400/40 bg-cyan-500/12 text-cyan-100' : ''"
            @click="showImport = !showImport"
          >
            <Plus :size="13" />
            Thêm / Nhập
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs text-gray-200 disabled:opacity-40"
            :class="showSettings ? 'border-indigo-400/40 bg-indigo-500/15 text-indigo-100' : ''"
            @click="showSettings = !showSettings"
          >
            <Settings2 :size="13" />
            Cấu hình
            <ChevronDown :size="12" class="transition-transform" :class="showSettings ? 'rotate-180' : ''" />
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs font-medium text-emerald-200 disabled:opacity-40"
            :disabled="busy !== '' || !pool?.hasOAuthSecret || (pool?.totalAccounts ?? 0) === 0"
            title="Refresh token, gọi loadCodeAssist và lấy quota thực tế toàn bộ tài khoản"
            @click="checkAll"
          >
            <UiIcon v-if="busy === 'check'" name="spinner" :size="13" />
            <Activity v-else :size="13" />
            Kiểm tra live
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs font-medium text-amber-200 disabled:opacity-40"
            :disabled="busy !== '' || !pool?.hasOAuthSecret || (pool?.healthyAccounts ?? 0) === 0"
            title="Gửi request tối thiểu để kích hoạt đồng hồ reset quota cho các tài khoản đang khỏe"
            @click="warmupAll"
          >
            <UiIcon v-if="busy === 'warmup'" name="spinner" :size="13" />
            <Flame v-else :size="13" />
            Warmup
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs text-gray-200 disabled:opacity-40"
            :class="showAutoPing ? 'border-amber-400/40 bg-amber-500/12 text-amber-100' : ''"
            title="Lịch tự động ping warmup cố định theo giờ địa phương"
            @click="showAutoPing = !showAutoPing"
          >
            <Clock :size="13" />
            Auto-Ping
            <span
              v-if="autoPing?.enabled"
              class="h-1.5 w-1.5 rounded-full bg-emerald-400"
            />
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs text-gray-200 disabled:opacity-40"
            :disabled="busy !== '' || (pool?.totalAccounts ?? 0) === 0"
            title="Xuất danh sách tài khoản ra file JSON để sao lưu"
            @click="exportPoolJSON"
          >
            <Download :size="13" />
            Xuất JSON
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs text-gray-200 disabled:opacity-40"
            :disabled="busy !== '' || loading"
            title="Reset lỗi & cooldown toàn bộ"
            @click="resetAll"
          >
            <RotateCcw :size="13" />
            Reset lỗi
          </button>

          <button
            type="button"
            class="glass-btn flex h-8 w-8 items-center justify-center rounded-lg text-gray-300 hover:text-white disabled:opacity-40"
            :disabled="loading"
            title="Làm mới danh sách"
            @click="load"
          >
            <RefreshCw :size="13" :class="loading ? 'animate-spin' : ''" />
          </button>
        </div>
      </div>

      <!-- Error banner -->
      <div
        v-if="pool?.lastImportError"
        class="mx-5 mt-4 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs text-rose-200"
      >
        Lỗi nhập gần nhất: {{ pool.lastImportError }}
      </div>

      <!-- OAuth hint -->
      <div
        v-if="pool && !pool.hasOAuthSecret"
        class="mx-5 mt-4 rounded-lg border border-amber-400/25 bg-amber-500/8 px-3 py-2 text-xs text-amber-200/90"
      >
        Chưa có <span class="font-mono">OAuth Client Secret</span> — bạn vẫn xem và quản lý đủ
        {{ pool.totalAccounts }} tài khoản, nhưng cần nhập secret trong mục
        <button
          type="button"
          class="font-semibold underline underline-offset-2 hover:text-white"
          @click="showSettings = true"
        >
          Cấu hình
        </button>
        để tự gia hạn <span class="font-mono">refreshToken</span> hoặc dùng nút đăng nhập OAuth.
      </div>

      <!-- Collapsible Auto-Ping drawer -->
      <div
        v-if="showAutoPing"
        class="grid gap-3 border-b border-line bg-black/15 px-5 py-4 sm:grid-cols-2 lg:grid-cols-6 lg:items-end"
      >
        <label class="flex h-8 cursor-pointer items-center gap-2 rounded-lg border border-line bg-raised px-2.5 text-xs text-gray-200">
          <UiSwitch
            id="ag-autoping-enabled"
            :model-value="autoPingForm.enabled"
            @update:model-value="autoPingForm.enabled = $event"
          />
          <span>Bật Auto-Ping</span>
        </label>
        <label class="block space-y-1 text-[11px] text-gray-400">
          <span>Mốc giờ (HH:MM)</span>
          <input
            v-model="autoPingForm.anchor"
            type="text"
            placeholder="09:30"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white"
          />
        </label>
        <label class="block space-y-1 text-[11px] text-gray-400">
          <span>Chu kỳ (giờ)</span>
          <input
            v-model.number="autoPingForm.windowHours"
            type="number"
            min="1"
            max="24"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 text-xs text-white"
          />
        </label>
        <label class="block space-y-1 text-[11px] text-gray-400">
          <span>Số lượt / ngày</span>
          <input
            v-model.number="autoPingForm.slotsPerDay"
            type="number"
            min="1"
            max="8"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 text-xs text-white"
          />
        </label>
        <label class="block space-y-1 text-[11px] text-gray-400">
          <span>Model (tùy chọn)</span>
          <input
            v-model="autoPingForm.model"
            type="text"
            placeholder="gemini-2.5-flash"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white"
          />
        </label>
        <div class="flex flex-col gap-1">
          <button
            type="button"
            class="glass-btn-primary flex h-8 items-center justify-center rounded-lg px-3.5 text-xs font-semibold text-white disabled:opacity-40"
            :disabled="busy !== ''"
            @click="saveAutoPing"
          >
            Lưu lịch
          </button>
        </div>
        <div v-if="autoPing" class="sm:col-span-2 lg:col-span-6 flex flex-wrap items-center gap-3 text-[11px] text-gray-400">
          <span>Khung giờ: <strong class="font-mono text-gray-200">{{ autoPing.slots.join(' · ') }}</strong></span>
          <span v-if="autoPing.nextRun">Lượt tới: <strong class="font-mono text-cyan-200">{{ new Date(autoPing.nextRun).toLocaleString('vi-VN') }}</strong></span>
          <span v-if="autoPing.lastResult">Gần nhất: <strong class="font-mono text-emerald-200">{{ autoPing.lastResult }}</strong></span>
        </div>
      </div>

      <!-- Collapsible Settings drawer -->
      <div v-if="showSettings" class="border-b border-line bg-white/[0.015] px-5 py-4">
        <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <label class="block">
            <span class="mb-1 block text-[11px] text-gray-400">Chiến lược xoay</span>
            <select
              v-model="form.strategy"
              class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 text-xs text-white"
            >
              <option value="round_robin">Round-robin (đều)</option>
              <option value="highest_quota">Highest quota (ưu tiên còn nhiều %)</option>
              <option value="least_used">Least used (ít dùng nhất)</option>
              <option value="priority">Priority (ưu tiên số nhỏ)</option>
            </select>
          </label>

          <label class="block">
            <span class="mb-1 block text-[11px] text-gray-400">Số lần thử lại (maxRetries)</span>
            <input
              v-model.number="form.maxRetries"
              type="number"
              min="1"
              max="10"
              class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white"
            />
          </label>

          <label class="block">
            <span class="mb-1 block text-[11px] text-gray-400">OAuth Client Secret (DPAPI)</span>
            <input
              v-model="secretInput"
              type="password"
              autocomplete="new-password"
              spellcheck="false"
              placeholder="Để trống để giữ nguyên"
              class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white"
            />
          </label>

          <div class="flex items-end justify-between gap-2">
            <label class="flex cursor-pointer items-center gap-2 pb-1.5 text-[11px] text-gray-300">
              <UiSwitch id="ag-pool-persist" v-model="form.persistTokens" />
              <span>Lưu cache accessToken</span>
            </label>
            <button
              type="button"
              class="glass-btn-primary flex h-8 shrink-0 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white disabled:opacity-40"
              :disabled="busy === 'save'"
              @click="saveConfig"
            >
              <UiIcon v-if="busy === 'save'" name="spinner" :size="12" />
              Lưu
            </button>
          </div>
        </div>
      </div>

      <!-- Collapsible Import drawer -->
      <div v-if="showImport" class="border-b border-line bg-white/[0.015] px-5 py-4">
        <div class="mb-3 flex flex-wrap items-center gap-1.5">
          <button
            v-for="tab in [
              { id: 'single', label: 'Thêm 1 tài khoản' },
              { id: 'json', label: 'Dán JSON' },
              { id: 'sqlite', label: 'Nhập SQLite (1 lần)' },
            ] as const"
            :key="tab.id"
            type="button"
            class="rounded-md border px-2.5 py-1 text-[11px] font-medium transition"
            :class="
              importMode === tab.id
                ? 'border-cyan-400/40 bg-cyan-500/15 text-cyan-100'
                : 'border-line bg-raised text-gray-400 hover:text-gray-200'
            "
            @click="importMode = tab.id"
          >
            {{ tab.label }}
          </button>
        </div>

        <div v-if="importMode === 'single'" class="grid gap-2 sm:grid-cols-12">
          <input
            v-model="addEmail"
            type="text"
            placeholder="email@gmail.com"
            class="glass-sub h-8 rounded-lg border border-line px-2.5 text-xs text-white sm:col-span-3"
          />
          <input
            v-model="addProjectId"
            type="text"
            placeholder="projectId (tùy chọn)"
            class="glass-sub h-8 rounded-lg border border-line px-2.5 font-mono text-xs text-white sm:col-span-2"
          />
          <input
            v-model="addRefreshToken"
            type="password"
            autocomplete="new-password"
            spellcheck="false"
            placeholder="refreshToken"
            class="glass-sub h-8 rounded-lg border border-line px-2.5 font-mono text-xs text-white sm:col-span-4"
          />
          <input
            v-model.number="addPriority"
            type="number"
            placeholder="Ưu tiên"
            title="Độ ưu tiên (số nhỏ ưu tiên trước)"
            class="glass-sub h-8 rounded-lg border border-line px-2 font-mono text-xs text-white sm:col-span-1"
          />
          <button
            type="button"
            class="glass-btn-primary flex h-8 items-center justify-center gap-1 rounded-lg px-3 text-xs font-semibold text-white disabled:opacity-40 sm:col-span-2"
            :disabled="busy !== ''"
            @click="addSingleAccount"
          >
            <Plus :size="13" />
            Thêm
          </button>
        </div>

        <div v-else-if="importMode === 'json'" class="flex flex-col gap-2 sm:flex-row sm:items-end">
          <textarea
            v-model="jsonInput"
            rows="2"
            placeholder='[{"email":"...","refreshToken":"...","projectId":"..."}]'
            class="glass-sub min-w-0 flex-1 rounded-lg border border-line px-2.5 py-1.5 font-mono text-[11px] text-white"
          />
          <button
            type="button"
            class="glass-btn-primary flex h-8 shrink-0 items-center justify-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white disabled:opacity-40"
            :disabled="busy !== ''"
            @click="importJSON"
          >
            <Upload :size="12" />
            Nhập JSON
          </button>
        </div>

        <div v-else class="flex flex-col gap-2 sm:flex-row">
          <input
            v-model="sqlitePathInput"
            type="text"
            placeholder="C:\duong-dan\accounts.sqlite (nhập 1 lần, chỉ đọc)"
            class="glass-sub h-8 min-w-0 flex-1 rounded-lg border border-line px-2.5 font-mono text-xs text-white"
          />
          <button
            type="button"
            class="glass-btn-primary flex h-8 shrink-0 items-center justify-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white disabled:opacity-40"
            :disabled="busy !== ''"
            @click="importSQLiteOneShot"
          >
            <Upload :size="12" />
            Nhập SQLite
          </button>
        </div>
      </div>

      <!-- Filter bar -->
      <div class="flex flex-wrap items-center justify-between gap-2 px-5 py-3">
        <div class="flex flex-wrap items-center gap-2">
          <div class="relative w-60 max-w-full">
            <Search :size="13" class="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-gray-500" />
            <input
              v-model="filterText"
              type="text"
              placeholder="Tìm email, projectId, tier, lỗi..."
              class="glass-sub h-8 w-full rounded-lg border border-line pr-2.5 pl-8 text-xs text-white"
            />
          </div>

          <div class="flex flex-wrap items-center gap-1 rounded-lg border border-line bg-raised p-0.5 text-[11px]">
            <button
              v-for="f in [
                { id: 'all', label: 'Tất cả', count: pool?.totalAccounts ?? 0 },
                { id: 'healthy', label: 'Khỏe', count: pool?.healthyAccounts ?? 0 },
                { id: 'cooling', label: 'Cooldown', count: pool?.coolingAccounts ?? 0 },
                { id: 'disabled', label: 'Tắt', count: pool?.disabledCount ?? 0 },
                { id: 'verify', label: 'Xác minh', count: verifyCount },
                { id: 'tos', label: 'ToS', count: tosCount },
              ] as const"
              :key="f.id"
              type="button"
              class="rounded-md px-2 py-1 transition tabular-nums"
              :class="
                statusFilter === f.id
                  ? 'bg-white/10 font-medium text-white'
                  : 'text-gray-400 hover:text-gray-200'
              "
              @click="statusFilter = f.id"
            >
              {{ f.label }} {{ f.count }}
            </button>
          </div>

          <div class="flex items-center gap-1 rounded-lg border border-line bg-raised p-0.5 text-[11px]">
            <button
              v-for="t in [
                { id: 'all', label: 'Mọi gói' },
                { id: 'pro', label: 'Pro/Ultra' },
                { id: 'free', label: 'Free' },
              ] as const"
              :key="t.id"
              type="button"
              class="rounded-md px-2 py-1 transition"
              :class="
                tierFilter === t.id
                  ? 'bg-cyan-500/20 font-medium text-cyan-100'
                  : 'text-gray-400 hover:text-gray-200'
              "
              @click="tierFilter = t.id"
            >
              {{ t.label }}
            </button>
          </div>
        </div>

        <div class="flex items-center gap-2">
          <select
            :value="`${sortField}:${sortDir}`"
            aria-label="Sắp xếp danh sách tài khoản"
            class="glass-sub h-8 rounded-lg border border-line px-2.5 text-[11px] text-gray-200"
            @change="
              (e) => {
                const [f, d] = (e.target as HTMLSelectElement).value.split(':') as [
                  SortField,
                  'asc' | 'desc',
                ]
                sortField = f
                sortDir = d
              }
            "
          >
            <option value="priority:asc">Thứ tự # tăng (1 → N)</option>
            <option value="priority:desc">Thứ tự # giảm (N → 1)</option>
            <option value="status:asc">Trạng thái (Khỏe trước)</option>
            <option value="tier:desc">Gói (Ultra/Pro/Plus trước)</option>
            <option value="quota:desc">Quota (cao nhất trước)</option>
            <option value="email:asc">Email (A → Z)</option>
            <option value="success:desc">Lượt OK nhiều nhất</option>
          </select>
          <span class="text-[11px] text-gray-500 tabular-nums whitespace-nowrap">
            {{ filteredAccounts.length }}/{{ pool?.totalAccounts ?? 0 }}
          </span>
        </div>
      </div>

      <!-- Accounts table -->
      <div class="max-h-[540px] overflow-auto border-t border-line">
        <table class="w-full text-left text-xs">
          <thead class="sticky top-0 z-10 border-b border-line bg-raised text-[11px] text-gray-400">
            <tr>
              <th class="w-16 px-4 py-2.5 font-medium">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 transition hover:text-white"
                  @click="toggleSort('priority')"
                >
                  <span>#</span>
                  <ArrowUp v-if="sortField === 'priority' && sortDir === 'asc'" :size="11" class="text-cyan-300" />
                  <ArrowDown v-else-if="sortField === 'priority' && sortDir === 'desc'" :size="11" class="text-cyan-300" />
                  <ArrowUpDown v-else :size="10" class="opacity-40" />
                </button>
              </th>
              <th class="px-3 py-2.5 font-medium">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 transition hover:text-white"
                  @click="toggleSort('email')"
                >
                  <span>Tài khoản</span>
                  <ArrowUp v-if="sortField === 'email' && sortDir === 'asc'" :size="11" class="text-cyan-300" />
                  <ArrowDown v-else-if="sortField === 'email' && sortDir === 'desc'" :size="11" class="text-cyan-300" />
                  <ArrowUpDown v-else :size="10" class="opacity-40" />
                </button>
              </th>
              <th class="px-3 py-2.5 font-medium">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 transition hover:text-white"
                  @click="toggleSort('tier')"
                >
                  <span>Gói</span>
                  <ArrowUp v-if="sortField === 'tier' && sortDir === 'asc'" :size="11" class="text-cyan-300" />
                  <ArrowDown v-else-if="sortField === 'tier' && sortDir === 'desc'" :size="11" class="text-cyan-300" />
                  <ArrowUpDown v-else :size="10" class="opacity-40" />
                </button>
              </th>
              <th class="px-3 py-2.5 font-medium">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 transition hover:text-white"
                  @click="toggleSort('status')"
                >
                  <span>Trạng thái</span>
                  <ArrowUp v-if="sortField === 'status' && sortDir === 'asc'" :size="11" class="text-cyan-300" />
                  <ArrowDown v-else-if="sortField === 'status' && sortDir === 'desc'" :size="11" class="text-cyan-300" />
                  <ArrowUpDown v-else :size="10" class="opacity-40" />
                </button>
              </th>
              <th class="px-3 py-2.5 font-medium">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 transition hover:text-white"
                  @click="toggleSort('quota')"
                >
                  <span>Quota</span>
                  <ArrowUp v-if="sortField === 'quota' && sortDir === 'asc'" :size="11" class="text-cyan-300" />
                  <ArrowDown v-else-if="sortField === 'quota' && sortDir === 'desc'" :size="11" class="text-cyan-300" />
                  <ArrowUpDown v-else :size="10" class="opacity-40" />
                </button>
              </th>
              <th class="px-3 py-2.5 text-right font-medium">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 transition hover:text-white"
                  @click="toggleSort('success')"
                >
                  <span>OK / Lỗi</span>
                  <ArrowUp v-if="sortField === 'success' && sortDir === 'asc'" :size="11" class="text-cyan-300" />
                  <ArrowDown v-else-if="sortField === 'success' && sortDir === 'desc'" :size="11" class="text-cyan-300" />
                  <ArrowUpDown v-else :size="10" class="opacity-40" />
                </button>
              </th>
              <th class="px-3 py-2.5 font-medium">Project / Ghi chú</th>
              <th class="px-4 py-2.5 text-right font-medium">Thao tác</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-line">
            <tr
              v-for="(acc, idx) in filteredAccounts"
              :key="acc.id"
              class="transition-colors hover:bg-white/[0.03]"
              :class="acc.disabled ? 'opacity-80' : ''"
            >
              <td class="px-4 py-2">
                <input
                  type="number"
                  min="1"
                  max="9999"
                  :value="acc.priority || idx + 1"
                  :disabled="busy !== ''"
                  aria-label="Thứ tự ưu tiên"
                  class="h-6 w-12 rounded border border-transparent bg-transparent px-1 font-mono text-[11px] text-gray-400 tabular-nums transition hover:border-line hover:bg-white/5 focus:border-cyan-400/50 focus:bg-canvas focus:text-white focus:outline-none"
                  @change="(e) => updatePriority(acc, Number((e.target as HTMLInputElement).value))"
                />
              </td>
              <td class="px-3 py-2">
                <div class="font-mono text-xs text-gray-100">{{ acc.email || acc.id }}</div>
                <div
                  v-if="activeTargetsForAccount(acc.id).length > 0 || acc.lastWarmupAt"
                  class="mt-0.5 flex flex-wrap items-center gap-1.5 text-[10px]"
                >
                  <span
                    v-for="tag in activeTargetsForAccount(acc.id)"
                    :key="tag"
                    class="rounded border border-cyan-400/35 bg-cyan-500/12 px-1 py-0 text-[9px] font-semibold text-cyan-200"
                  >
                    Đang dùng: {{ tag }}
                  </span>
                  <span
                    v-if="acc.lastWarmupAt"
                    class="text-amber-300/80"
                    :title="`Warmup: ${acc.lastWarmupModel || ''}`"
                  >
                    warm {{ formatResetShort(acc.lastWarmupAt) || 'ok' }}
                  </span>
                </div>
              </td>
              <td class="px-3 py-2">
                <span
                  v-if="acc.tier"
                  class="inline-flex rounded-md border px-1.5 py-0.5 text-[10px] font-medium uppercase whitespace-nowrap"
                  :class="
                    acc.tier.toLowerCase().includes('ultra')
                      ? 'border-amber-400/35 bg-amber-500/15 text-amber-200'
                      : acc.tier.toLowerCase().includes('pro')
                        ? 'border-indigo-400/35 bg-indigo-500/18 text-indigo-200'
                        : acc.tier.toLowerCase().includes('plus')
                          ? 'border-cyan-400/35 bg-cyan-500/14 text-cyan-200'
                          : 'border-white/10 bg-white/6 text-gray-400'
                  "
                >
                  {{ acc.tier }}
                </span>
                <span v-else class="text-[10px] text-gray-600">—</span>
              </td>
              <td class="px-3 py-2">
                <div class="flex items-center gap-1">
                  <span
                    class="inline-flex items-center rounded-full border px-2 py-0.5 text-[10px] font-medium whitespace-nowrap"
                    :class="accountBadge(acc).cls"
                  >
                    {{ accountBadge(acc).label }}
                  </span>
                  <a
                    v-if="safeExternalURL(acc.validationUrl)"
                    :href="safeExternalURL(acc.validationUrl)"
                    target="_blank"
                    rel="noopener noreferrer"
                    class="inline-flex items-center gap-0.5 rounded border border-amber-400/35 bg-amber-500/10 px-1.5 py-0.5 text-[10px] text-amber-200 hover:bg-amber-500/20"
                    title="Mở trang xác minh Google"
                  >
                    Xác minh
                    <ExternalLink :size="9" />
                  </a>
                  <a
                    v-else-if="safeExternalURL(acc.appealUrl)"
                    :href="safeExternalURL(acc.appealUrl)"
                    target="_blank"
                    rel="noopener noreferrer"
                    class="inline-flex items-center gap-0.5 rounded border border-rose-400/35 bg-rose-500/10 px-1.5 py-0.5 text-[10px] text-rose-200 hover:bg-rose-500/20"
                    title="Mở trang kháng nghị Google"
                  >
                    Kháng nghị
                    <ExternalLink :size="9" />
                  </a>
                </div>
              </td>
              <td class="px-3 py-2">
                <div v-if="acc.quota && acc.quota.minRemaining >= 0" class="w-28">
                  <div class="flex items-center justify-between text-[10px] tabular-nums">
                    <span class="font-mono text-gray-200">{{ acc.quota.minRemaining.toFixed(0) }}%</span>
                    <span v-if="acc.quota.soonestReset" class="text-gray-500">
                      ↻ {{ formatResetShort(acc.quota.soonestReset) }}
                    </span>
                  </div>
                  <div class="mt-1 h-1.5 overflow-hidden rounded-full bg-white/10">
                    <div
                      class="h-full rounded-full transition-all"
                      :class="quotaBarClass(acc.quota.minRemaining)"
                      :style="{ width: `${Math.max(2, Math.min(100, acc.quota.minRemaining))}%` }"
                    />
                  </div>
                </div>
                <span v-else class="text-[10px] text-gray-600">—</span>
              </td>
              <td class="px-3 py-2 text-right font-mono text-[11px] tabular-nums">
                <span class="text-emerald-300">{{ acc.successCount }}</span>
                <span class="text-gray-600"> / </span>
                <span :class="acc.failureCount > 0 ? 'text-rose-300' : 'text-gray-500'">
                  {{ acc.failureCount }}
                </span>
              </td>
              <td
                class="max-w-[190px] truncate px-3 py-2 font-mono text-[11px]"
                :class="acc.lastError ? 'text-rose-300/90' : 'text-gray-400'"
                :title="acc.lastError || acc.projectId"
              >
                {{ acc.lastError || (acc.tokenValid ? 'Token hợp lệ' : acc.projectId || 'Chờ làm mới') }}
              </td>
              <td class="px-4 py-2 text-right">
                <div class="inline-flex items-center gap-1">
                  <button
                    type="button"
                    class="rounded-md border border-emerald-400/30 px-2 py-0.5 text-[10px] text-emerald-200 hover:bg-emerald-500/12 disabled:opacity-40"
                    :disabled="busy !== '' || !pool?.hasOAuthSecret"
                    title="Kiểm tra live & lấy quota"
                    @click="checkOne(acc)"
                  >
                    Test
                  </button>
                  <button
                    type="button"
                    class="rounded-md border border-amber-400/30 px-1.5 py-0.5 text-[10px] text-amber-200 hover:bg-amber-500/12 disabled:opacity-40"
                    :disabled="busy !== '' || !pool?.hasOAuthSecret || acc.disabled"
                    title="Warmup tài khoản để kích hoạt đồng hồ reset quota"
                    @click="warmupOne(acc)"
                  >
                    <Flame :size="10" />
                  </button>
                  <button
                    type="button"
                    class="rounded-md border border-cyan-400/30 px-1.5 py-0.5 text-[10px] text-cyan-200 hover:bg-cyan-500/12 disabled:opacity-40"
                    :disabled="busy !== '' || acc.disabled"
                    title="Chuyển tài khoản này vào Antigravity IDE/2.0 (có tự backup state.vscdb)"
                    @click="switchToLocal(acc, 'all')"
                  >
                    <ArrowRightLeft :size="10" />
                  </button>
                  <button
                    type="button"
                    class="rounded-md border border-line px-2 py-0.5 text-[10px] text-gray-300 hover:bg-white/5 disabled:opacity-40"
                    :disabled="busy !== ''"
                    @click="resetOne(acc)"
                  >
                    Reset
                  </button>
                  <button
                    type="button"
                    class="rounded-md border border-line px-2 py-0.5 text-[10px] text-gray-300 hover:bg-white/5 disabled:opacity-40"
                    :disabled="busy !== ''"
                    @click="toggleAccountDisabled(acc)"
                  >
                    {{ acc.disabled ? 'Bật' : 'Tắt' }}
                  </button>
                  <button
                    type="button"
                    class="rounded-md border border-rose-400/30 p-1 text-rose-300 hover:bg-rose-500/15 disabled:opacity-40"
                    :disabled="busy !== ''"
                    title="Xóa tài khoản"
                    @click="removeAccount(acc)"
                  >
                    <Trash2 :size="11" />
                  </button>
                </div>
              </td>
            </tr>
            <tr v-if="filteredAccounts.length === 0">
              <td colspan="8" class="px-4 py-10 text-center text-xs text-gray-500">
                {{
                  (pool?.totalAccounts ?? 0) === 0
                    ? 'Chưa có tài khoản nào trong kho riêng. Nhấn "Thêm / Nhập" hoặc "OAuth" để thêm.'
                    : 'Không có tài khoản nào khớp bộ lọc hiện tại.'
                }}
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </article>
  </div>
</template>
