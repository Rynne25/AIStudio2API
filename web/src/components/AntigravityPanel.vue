<script setup lang="ts">
import { computed, onActivated, onMounted, reactive, ref } from 'vue'
import { EyeOff } from '@lucide/vue'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import type { AntigravityMITMConfig, AntigravityStatus, TokenSaverConfig } from '@/types'
import AntigravityModelsCard from './AntigravityModelsCard.vue'
import PageHeader from './PageHeader.vue'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'
import UiSwitch from './UiSwitch.vue'

defineOptions({ name: 'AntigravityPanel' })

// Module-level SWR cache so revisiting the Antigravity tab renders instantly at 0ms
let cachedAntigravityStatus: AntigravityStatus | null = null

const emit = defineEmits<{
  notice: [message: string, tone: 'success' | 'error' | 'info']
}>()

const { errorText } = useI18n()

const status = ref<AntigravityStatus | null>(cachedAntigravityStatus)
const modelsCard = ref<{ reload: () => Promise<void> } | null>(null)
const loading = ref(!cachedAntigravityStatus)
const refreshing = ref(false)
const loadError = ref('')
const busyAction = ref('')
const savingMITM = ref(false)
const savingSaver = ref(false)
const importOverwrite = ref(false)
const mitmReady = ref(false)
const saverReady = ref(false)

const interceptedDomains = [
  'daily-cloudcode-pa.googleapis.com',
  'cloudcode-pa.googleapis.com',
] as const

const layerOrder = ['COMPACT', 'RTK', 'TOOL_SCHEMA', 'DEDUP', 'PONYTAIL'] as const
const layerLabels: Record<string, string> = {
  COMPACT: 'Gom ngữ cảnh cũ',
  RTK: 'Nén đầu ra công cụ',
  TOOL_SCHEMA: 'Thu gọn lược đồ công cụ',
  DEDUP: 'Loại trùng lịch sử',
  PONYTAIL: 'Cắt gọn phản hồi mẫu',
}

const mitmForm = reactive<AntigravityMITMConfig>({
  enabled: true,
  listenAddr: ':443',
  dir: 'runtime/mitm',
  hostsAutoManage: true,
  failsafeEnabled: true,
  failsafeOn429: false,
  bypassMode: false,
  hideNativeModels: false,
  insecureUpstream: false,
})

const saverForm = reactive<TokenSaverConfig>({
  enabled: true,
  rtkEnabled: true,
  toolSchemaCompactEnabled: true,
  compactEnabled: true,
  toolDedupEnabled: true,
  toolDedupMode: 'cache-safe',
  ponytailEnabled: false,
  ponytailLevel: 'full',
  shortCallSkipEnabled: false,
  shortCallMinChars: 1500,
  epochThresholdTokens: 120000,
  keepRecentTurns: 4,
  keepThoughtTurns: 2,
  keepRecentMediaTurns: 2,
  mediaInlineLimitBytes: 5500000,
  mediaTargetBytes: 4000000,
  compactStrategy: 'hybrid',
  eventsPath: '',
  injectCodemodeHint: false,
})

const nf = new Intl.NumberFormat('vi-VN')

const gatewayRunning = computed(() => Boolean(status.value?.gateway.running))
const hostsState = computed(() => {
  const gw = status.value?.gateway
  if (!gw) return { label: '—', tone: 'text-gray-400 border-line bg-raised' }
  if (gw.managedHosts)
    return { label: 'Tự quản lý', tone: 'text-cyan-300 border-cyan-400/35 bg-cyan-500/12' }
  if (gw.externalHosts)
    return {
      label: '9Router bên ngoài',
      tone: 'text-amber-300 border-amber-400/35 bg-amber-500/12',
    }
  return { label: 'Chưa ghi', tone: 'text-gray-300 border-line bg-raised' }
})

const autoUpdateInfo = computed(() => status.value?.system?.autoUpdate)
const autoStartInfo = computed(() => status.value?.system?.autoStart)

const maxLayerSaved = computed(() => {
  let max = 1
  for (const name of layerOrder) {
    const val = status.value?.stats.byLayer?.[name]?.tokensSaved ?? 0
    if (val > max) max = val
  }
  return max
})

const layerRows = computed(() =>
  layerOrder.map((name) => {
    const agg = status.value?.stats.byLayer?.[name]
    const tokensSaved = agg?.tokensSaved ?? 0
    return {
      name,
      label: layerLabels[name] ?? name,
      requests: agg?.requests ?? 0,
      hits: agg?.hits ?? 0,
      tokensSaved,
      barPct: Math.min(100, Math.round((tokensSaved / maxLayerSaved.value) * 100)),
    }
  }),
)

const recentEvents = computed(() => (status.value?.events ?? []).slice(0, 20))

function syncMITMForm(cfg: AntigravityMITMConfig): void {
  Object.assign(mitmForm, cfg)
  mitmReady.value = true
}

function syncSaverForm(cfg: TokenSaverConfig): void {
  Object.assign(saverForm, cfg)
  saverReady.value = true
}

function applyStatus(next: AntigravityStatus, resetForms = false): void {
  cachedAntigravityStatus = next
  status.value = next
  if (resetForms || !mitmReady.value) syncMITMForm(next.mitm)
  if (resetForms || !saverReady.value) syncSaverForm(next.tokenSaver)
}

function formatNum(value: number | undefined): string {
  return nf.format(Math.round(value ?? 0))
}

function formatCompact(value: number | undefined): string {
  const n = value ?? 0
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return nf.format(Math.round(n))
}

function formatPct(value: number | undefined): string {
  return `${(value ?? 0).toFixed(1)}%`
}

function formatTime(ts: string): string {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? ts : d.toLocaleTimeString('vi-VN')
}

let inFlightRefresh: Promise<void> | null = null

async function refresh(resetForms = false): Promise<void> {
  if (inFlightRefresh) return inFlightRefresh
  if (!status.value) {
    loading.value = true
  } else {
    refreshing.value = true
  }
  loadError.value = ''
  const task = (async () => {
    try {
      applyStatus(await api.antigravityStatus(), resetForms)
    } catch (reason) {
      loadError.value = errorText(reason)
    } finally {
      loading.value = false
      refreshing.value = false
      inFlightRefresh = null
    }
  })()
  inFlightRefresh = task
  return task
}

async function runAction(
  name: string,
  fn: () => Promise<string>,
  mode: 'none' | 'refresh' = 'refresh',
): Promise<void> {
  busyAction.value = name
  try {
    const message = await fn()
    emit('notice', message, 'success')
    if (mode === 'refresh') await refresh(false)
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    busyAction.value = ''
  }
}

const startMITM = () =>
  runAction(
    'start',
    async () => {
      applyStatus(await api.startAntigravityMITM(), false)
      return 'Đã khởi động cổng MITM.'
    },
    'none',
  )

const stopMITM = () =>
  runAction(
    'stop',
    async () => {
      applyStatus(await api.stopAntigravityMITM(), false)
      return 'Đã dừng cổng MITM.'
    },
    'none',
  )

const reloadMITM = () =>
  runAction('reload', async () => {
    await api.reloadAntigravityMITM()
    void modelsCard.value?.reload()
    return 'Đã tải lại ánh xạ mô hình.'
  })

const importFrom9Router = () =>
  runAction('import', async () => {
    const res = await api.importAntigravity9Router(importOverwrite.value)
    return `Đã nhập từ 9Router: chép ${res.copied.length}, bỏ qua ${res.skipped.length}, thiếu ${res.missing.length}.`
  })

const applyHosts = () =>
  runAction('hostsApply', async () => {
    const res = await api.applyAntigravityHosts(false)
    if (res.externalEntries && !res.managedActive) {
      return 'Phát hiện mục hosts của 9Router bên ngoài, giữ nguyên để tránh xung đột.'
    }
    return 'Đã áp dụng cấu hình hosts.'
  })

const removeHosts = () =>
  runAction('hostsRemove', async () => {
    await api.removeAntigravityHosts()
    return 'Đã gỡ mục hosts do AIStudio2API quản lý.'
  })

const trustCA = () =>
  runAction('trustCA', async () => {
    await api.trustAntigravityCA()
    return 'Đã tin cậy chứng chỉ gốc Root CA.'
  })

const injectAuthBypass = () =>
  runAction('authBypassInject', async () => {
    const res = await api.injectAntigravityAuthBypass()
    applyStatus(res, false)
    return 'Đã ghi token giả lập cũ. Lưu ý: bản Antigravity mới dùng OAuth trong Windows Credential Manager nên vẫn có thể yêu cầu đăng nhập Google thật 1 lần.'
  })

const removeAuthBypass = () =>
  runAction('authBypassRemove', async () => {
    const res = await api.removeAntigravityAuthBypass()
    applyStatus(res, false)
    return 'Đã gỡ bỏ phiên đăng nhập giả lập.'
  })

async function saveMITM(): Promise<void> {
  savingMITM.value = true
  try {
    const next = await api.updateAntigravityMITM({ ...mitmForm })
    applyStatus(next, true)
    emit('notice', 'Đã lưu cấu hình cổng MITM.', 'success')
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    savingMITM.value = false
  }
}

async function toggleHideNativeModels(enabled: boolean): Promise<void> {
  mitmForm.hideNativeModels = enabled
  busyAction.value = 'hideNative'
  try {
    const next = await api.updateAntigravityMITM({ ...mitmForm })
    applyStatus(next, true)
    emit(
      'notice',
      enabled
        ? 'Đã ẩn mô hình gốc Antigravity. Nhấn nút làm mới danh sách trong Antigravity để áp dụng.'
        : 'Đã hiện lại mô hình gốc Antigravity.',
      'success',
    )
  } catch (reason) {
    mitmForm.hideNativeModels = !enabled
    emit('notice', errorText(reason), 'error')
  } finally {
    busyAction.value = ''
  }
}

async function toggleAutoUpdate(enabled: boolean): Promise<void> {
  busyAction.value = 'autoUpdate'
  try {
    const res = await api.setAntigravityAutoUpdate(enabled)
    if (status.value?.system) status.value.system.autoUpdate = res
    emit(
      'notice',
      enabled ? 'Đã bật tự động cập nhật Blue-Green.' : 'Đã tạm tắt tự động cập nhật.',
      'success',
    )
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    busyAction.value = ''
  }
}

async function triggerDeploy(): Promise<void> {
  busyAction.value = 'deploy'
  try {
    const res = await api.triggerAntigravityDeploy()
    if (status.value?.system) status.value.system.autoUpdate = res
    emit(
      'notice',
      `Đã chuyển đổi không gián đoạn sang slot ${res.activeSlot?.toUpperCase() || ''}.`,
      'success',
    )
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    busyAction.value = ''
  }
}

async function toggleAutoStart(enabled: boolean): Promise<void> {
  busyAction.value = 'autoStart'
  try {
    const res = await api.setAntigravityAutoStart(enabled)
    if (status.value?.system) status.value.system.autoStart = res
    emit(
      'notice',
      enabled ? 'Đã bật tự chạy khi mở Windows với quyền Admin.' : 'Đã tắt tự chạy cùng Windows.',
      'success',
    )
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    busyAction.value = ''
  }
}

async function saveTokenSaver(): Promise<void> {
  savingSaver.value = true
  try {
    const next = await api.updateTokenSaverConfig({ ...saverForm })
    syncSaverForm(next)
    if (status.value) status.value.tokenSaver = next
    emit('notice', 'Đã lưu cấu hình nén Token Saver.', 'success')
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    savingSaver.value = false
  }
}

let skipFirstActivate = true

onMounted(() => {
  if (cachedAntigravityStatus) {
    syncMITMForm(cachedAntigravityStatus.mitm)
    syncSaverForm(cachedAntigravityStatus.tokenSaver)
    void refresh(false)
  } else {
    void refresh(true)
  }
})
onActivated(() => {
  if (skipFirstActivate) {
    skipFirstActivate = false
    return
  }
  void refresh(false)
})
</script>

<template>
  <section class="flex min-h-0 flex-1 flex-col overflow-hidden">
    <PageHeader
      title="Antigravity"
      description="Cổng MITM HTTPS nội bộ, nén token 5 tầng và triển khai Blue-Green."
      icon="security"
      :badge="
        gatewayRunning
          ? `${status?.gateway.listenAddr || ':443'}${autoUpdateInfo?.activeSlot ? ` · Slot ${autoUpdateInfo.activeSlot.toUpperCase()}` : ''}`
          : 'Đã dừng'
      "
      :badge-tone="gatewayRunning ? 'cyan' : 'rose'"
      :pulse="gatewayRunning"
    >
      <template #actions>
        <button
          type="button"
          class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-3 text-xs font-medium text-gray-200 transition disabled:opacity-50"
          :disabled="loading || refreshing || busyAction !== ''"
          @click="refresh(false)"
        >
          <UiIcon :name="loading || refreshing ? 'spinner' : 'refresh'" :size="13" />
          Làm mới
        </button>

        <button
          v-tooltip="
            mitmForm.hideNativeModels ? 'Hiện model gốc Antigravity' : 'Ẩn model gốc Antigravity'
          "
          type="button"
          :aria-label="
            mitmForm.hideNativeModels ? 'Hiện model gốc Antigravity' : 'Ẩn model gốc Antigravity'
          "
          :aria-pressed="mitmForm.hideNativeModels"
          class="flex h-8 w-8 items-center justify-center rounded-lg border transition disabled:opacity-45"
          :class="
            mitmForm.hideNativeModels
              ? 'border-cyan-400/45 bg-gradient-to-br from-indigo-500/35 to-cyan-500/25 text-cyan-200 shadow-[0_0_16px_rgba(34,211,238,0.28),0_0_8px_rgba(99,102,241,0.3)] hover:brightness-110'
              : 'glass-btn text-gray-300 hover:text-white'
          "
          :disabled="busyAction !== '' || !status"
          @click="toggleHideNativeModels(!mitmForm.hideNativeModels)"
        >
          <UiIcon v-if="busyAction === 'hideNative'" name="spinner" :size="14" />
          <EyeOff v-else-if="mitmForm.hideNativeModels" :size="14" aria-hidden="true" />
          <UiIcon v-else name="eye" :size="14" />
        </button>

        <button
          type="button"
          class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
          :disabled="busyAction !== '' || !autoUpdateInfo?.supported"
          @click="triggerDeploy"
        >
          <UiIcon :name="busyAction === 'deploy' ? 'spinner' : 'refresh'" :size="13" />
          Triển khai
        </button>
      </template>
    </PageHeader>

    <div class="panel-scroll min-h-0 flex-1">
      <div class="page-x flex flex-col gap-5 py-4 md:py-5">
        <div
          v-if="loadError"
          class="aurora-enter rounded-xl border border-rose-500/40 bg-rose-500/10 px-4 py-3 text-xs text-rose-200 backdrop-blur-md"
        >
          {{ loadError }}
        </div>

        <template v-if="status">
          <!-- 4-Card Hero KPI Glass Row -->
          <section class="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
            <article
              class="aurora-enter aurora-glow-hover rounded-xl border border-line bg-panel p-4 backdrop-blur-xl"
            >
              <div class="flex items-center justify-between gap-2">
                <p class="text-xs font-medium text-gray-400">Tổng request qua cổng</p>
                <span
                  class="flex h-7 w-7 items-center justify-center rounded-lg border border-indigo-400/25 bg-indigo-500/15 text-indigo-300"
                >
                  <UiIcon name="requests" :size="14" />
                </span>
              </div>
              <p class="mt-2 font-mono text-2xl font-semibold text-white tabular-nums">
                {{ formatNum(status.stats.totalRequests) }}
              </p>
              <p class="mt-1.5 font-mono text-xs text-gray-400 tabular-nums">
                Nội bộ {{ formatNum(status.gateway.localRequests) }} · Chuyển tiếp
                {{ formatNum(status.gateway.passthroughRequests) }}
              </p>
            </article>

            <article
              class="aurora-enter aurora-glow-hover rounded-xl border border-line bg-panel p-4 backdrop-blur-xl"
            >
              <div class="flex items-center justify-between gap-2">
                <p class="text-xs font-medium text-gray-400">Token đầu vào tiết kiệm</p>
                <span
                  class="flex h-7 w-7 items-center justify-center rounded-lg border border-cyan-400/25 bg-cyan-500/15 text-cyan-300"
                >
                  <UiIcon name="throughput" :size="14" />
                </span>
              </div>
              <p class="mt-2 font-mono text-2xl font-semibold text-cyan-300 tabular-nums">
                {{ formatCompact(status.stats.totalTokensSaved) }}
              </p>
              <p class="mt-1.5 font-mono text-xs text-gray-400 tabular-nums">
                {{ formatCompact(status.stats.totalTokensBefore) }} →
                {{ formatCompact(status.stats.totalTokensAfter) }}
              </p>
            </article>

            <article
              class="aurora-enter aurora-glow-hover rounded-xl border border-line bg-panel p-4 backdrop-blur-xl"
            >
              <div class="flex items-center justify-between gap-2">
                <p class="text-xs font-medium text-gray-400">Tỉ lệ tiết kiệm</p>
                <span
                  class="flex h-7 w-7 items-center justify-center rounded-lg border border-indigo-400/25 bg-indigo-500/15 text-indigo-300"
                >
                  <UiIcon name="capacity" :size="14" />
                </span>
              </div>
              <div class="mt-2 flex items-center gap-2">
                <span
                  class="inline-flex items-center rounded-full border border-indigo-400/35 bg-gradient-to-r from-indigo-500/25 via-cyan-500/20 to-rose-500/20 px-3 py-0.5 font-mono text-xl font-semibold tabular-nums shadow-[0_0_20px_rgba(99,102,241,0.22)]"
                >
                  <span class="kpi-accent-gradient">{{ formatPct(status.stats.savedPct) }}</span>
                </span>
              </div>
              <p class="mt-1.5 text-xs text-gray-400">
                {{
                  status.gateway.errors > 0
                    ? `${formatNum(status.gateway.errors)} lỗi cổng`
                    : 'Ổn định, 0 lỗi'
                }}
              </p>
            </article>

            <article
              class="aurora-enter aurora-glow-hover rounded-xl border border-line bg-panel p-4 backdrop-blur-xl"
            >
              <div class="flex items-center justify-between gap-2">
                <p class="text-xs font-medium text-gray-400">Token đầu ra giảm</p>
                <span
                  class="flex h-7 w-7 items-center justify-center rounded-lg border border-sky-400/25 bg-sky-500/15 text-sky-300"
                >
                  <UiIcon name="security" :size="14" />
                </span>
              </div>
              <p class="mt-2 font-mono text-2xl font-semibold text-sky-300 tabular-nums">
                {{ formatCompact(status.stats.totalOutputTokensSaved) }}
              </p>
              <p class="mt-1.5 flex flex-wrap items-center gap-1.5 text-xs">
                <span class="rounded border px-1.5 py-0.5 text-[11px]" :class="hostsState.tone">
                  Hosts: {{ hostsState.label }}
                </span>
                <span
                  class="rounded border px-1.5 py-0.5 text-[11px]"
                  :class="
                    status.caExists
                      ? 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300'
                      : 'border-amber-400/35 bg-amber-500/12 text-amber-300'
                  "
                >
                  {{ status.caExists ? 'CA OK' : 'Thiếu CA' }}
                </span>
              </p>
            </article>
          </section>

          <!-- 2-Column Main Grid -->
          <section class="grid gap-4 lg:grid-cols-2">
            <!-- Left: Cổng MITM & Định tuyến -->
            <article
              class="aurora-enter flex flex-col justify-between gap-4 rounded-xl border border-line bg-panel p-5 backdrop-blur-xl"
            >
              <div class="flex flex-col gap-4">
                <div class="flex items-center justify-between gap-3 border-b border-line pb-3">
                  <div class="flex items-center gap-2.5">
                    <span
                      class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-indigo-400/35 bg-indigo-500/20 text-indigo-300"
                    >
                      <UiIcon name="network" :size="15" />
                    </span>
                    <div>
                      <h3 class="text-sm font-semibold text-white">Cổng MITM &amp; Định tuyến</h3>
                      <p class="text-[11px] text-gray-400">
                        Tên miền chặn &amp; chuyển tiếp TLS nội bộ ({{
                          status.gateway.listenAddr || ':443'
                        }})
                      </p>
                    </div>
                  </div>
                  <span
                    class="rounded-full border px-2 py-0.5 font-mono text-[11px]"
                    :class="
                      gatewayRunning
                        ? 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300'
                        : 'border-rose-400/35 bg-rose-500/12 text-rose-300'
                    "
                  >
                    {{ gatewayRunning ? 'LIVE' : 'STOPPED' }}
                  </span>
                </div>

                <!-- Intercepted Domain Rows -->
                <div class="flex flex-col gap-2">
                  <div
                    v-for="domain in interceptedDomains"
                    :key="domain"
                    class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-3 py-2"
                  >
                    <div class="flex min-w-0 items-center gap-2">
                      <span
                        class="h-1.5 w-1.5 shrink-0 rounded-full"
                        :class="
                          gatewayRunning ? 'bg-cyan-400 shadow-[0_0_8px_#22d3ee]' : 'bg-gray-500'
                        "
                      ></span>
                      <span class="truncate font-mono text-xs text-gray-200">{{ domain }}</span>
                    </div>
                    <span
                      class="shrink-0 rounded border border-indigo-400/30 bg-indigo-500/12 px-1.5 py-0.5 font-mono text-[10px] text-indigo-200"
                    >
                      TLS :443
                    </span>
                  </div>
                </div>

                <!-- Quick 2x2 Switches -->
                <div class="grid gap-2.5 sm:grid-cols-2">
                  <div
                    class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-3 py-2.5"
                  >
                    <label for="ag-mitm-enabled" class="text-xs font-medium text-gray-200">
                      Bật cổng MITM
                    </label>
                    <UiSwitch id="ag-mitm-enabled" v-model="mitmForm.enabled" />
                  </div>
                  <div
                    class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-3 py-2.5"
                  >
                    <label for="ag-mitm-hosts" class="text-xs font-medium text-gray-200">
                      Tự quản lý hosts
                    </label>
                    <UiSwitch id="ag-mitm-hosts" v-model="mitmForm.hostsAutoManage" />
                  </div>
                  <div
                    class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-3 py-2.5"
                  >
                    <label for="ag-mitm-failsafe" class="text-xs font-medium text-gray-200">
                      Dự phòng failsafe
                    </label>
                    <UiSwitch id="ag-mitm-failsafe" v-model="mitmForm.failsafeEnabled" />
                  </div>
                  <div
                    class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-3 py-2.5"
                  >
                    <label for="ag-mitm-bypass" class="text-xs font-medium text-gray-200">
                      Chuyển thẳng (bypass)
                    </label>
                    <UiSwitch id="ag-mitm-bypass" v-model="mitmForm.bypassMode" />
                  </div>
                </div>
              </div>

              <!-- Gateway Action Bar -->
              <div class="flex flex-col gap-2 border-t border-line pt-3">
                <div class="grid grid-cols-2 gap-2 sm:grid-cols-4">
                  <button
                    type="button"
                    class="flex h-8 items-center justify-center gap-1.5 rounded-lg border border-cyan-400/35 bg-cyan-500/18 px-2.5 text-xs font-semibold whitespace-nowrap text-cyan-100 shadow-[0_0_14px_rgba(34,211,238,0.14)] transition hover:border-cyan-300/55 hover:bg-cyan-500/28 disabled:opacity-40"
                    :disabled="gatewayRunning || busyAction !== ''"
                    @click="startMITM"
                  >
                    <UiIcon :name="busyAction === 'start' ? 'spinner' : 'play'" :size="13" />
                    Bật cổng
                  </button>
                  <button
                    type="button"
                    class="flex h-8 items-center justify-center gap-1.5 rounded-lg border border-rose-400/35 bg-rose-500/16 px-2.5 text-xs font-semibold whitespace-nowrap text-rose-100 shadow-[0_0_14px_rgba(244,63,94,0.12)] transition hover:border-rose-300/55 hover:bg-rose-500/26 disabled:opacity-40"
                    :disabled="!gatewayRunning || busyAction !== ''"
                    @click="stopMITM"
                  >
                    <UiIcon :name="busyAction === 'stop' ? 'spinner' : 'service'" :size="13" />
                    Dừng cổng
                  </button>
                  <button
                    type="button"
                    class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-gray-200 transition disabled:opacity-40"
                    :disabled="busyAction !== ''"
                    @click="reloadMITM"
                  >
                    <UiIcon :name="busyAction === 'reload' ? 'spinner' : 'refresh'" :size="13" />
                    Tải ánh xạ
                  </button>
                  <button
                    type="button"
                    class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-gray-200 transition disabled:opacity-40"
                    :disabled="busyAction !== ''"
                    @click="trustCA"
                  >
                    <UiIcon :name="busyAction === 'trustCA' ? 'spinner' : 'lock'" :size="13" />
                    Tin cậy CA
                  </button>
                </div>
                <div class="flex flex-wrap items-center gap-2">
                  <button
                    type="button"
                    class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-gray-200 transition disabled:opacity-40"
                    :disabled="busyAction !== ''"
                    @click="applyHosts"
                  >
                    <UiIcon
                      :name="busyAction === 'hostsApply' ? 'spinner' : 'network'"
                      :size="13"
                    />
                    Áp dụng hosts
                  </button>
                  <button
                    type="button"
                    class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-gray-200 transition disabled:opacity-40"
                    :disabled="busyAction !== ''"
                    @click="removeHosts"
                  >
                    <UiIcon :name="busyAction === 'hostsRemove' ? 'spinner' : 'trash'" :size="13" />
                    Gỡ hosts
                  </button>
                  <button
                    type="button"
                    :title="
                      status?.authBypass?.bypassed
                        ? 'Đã ghi token giả lập (' +
                          (status?.authBypass?.email || '') +
                          '). Bản Antigravity mới vẫn xác thực Google OAuth trong OS Keyring nên có thể cần đăng nhập thật 1 lần.'
                        : 'Chỉ ghi file token giả lập kiểu cũ (không vượt qua được OAuth trên bản Antigravity mới dùng OS Keyring)'
                    "
                    class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap transition disabled:opacity-40"
                    :class="
                      status?.authBypass?.bypassed
                        ? 'border-cyan-400/45 bg-cyan-500/12 text-cyan-200'
                        : 'text-gray-200'
                    "
                    :disabled="busyAction !== ''"
                    @click="status?.authBypass?.bypassed ? removeAuthBypass() : injectAuthBypass()"
                  >
                    <UiIcon
                      :name="
                        busyAction === 'authBypassInject' || busyAction === 'authBypassRemove'
                          ? 'spinner'
                          : 'login'
                      "
                      :size="13"
                    />
                    {{ status?.authBypass?.bypassed ? 'Token giả lập: Bật' : 'Token giả lập' }}
                  </button>
                  <div class="ml-auto flex items-center gap-2">
                    <label
                      class="flex cursor-pointer items-center gap-1.5 text-[11px] text-gray-400"
                    >
                      <input v-model="importOverwrite" type="checkbox" class="accent-indigo-400" />
                      Ghi đè
                    </label>
                    <button
                      type="button"
                      class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-indigo-100 transition disabled:opacity-40"
                      :disabled="busyAction !== ''"
                      @click="importFrom9Router"
                    >
                      <UiIcon :name="busyAction === 'import' ? 'spinner' : 'download'" :size="13" />
                      Nhập 9Router
                    </button>
                  </div>
                </div>
                <p
                  v-if="status.gateway.lastError"
                  class="rounded-lg border border-amber-400/35 bg-amber-500/10 px-3 py-2 font-mono text-xs break-words text-amber-200"
                >
                  {{ status.gateway.lastError }}
                </p>
              </div>
            </article>

            <!-- Right: Token Saver 5-Layer Breakdown -->
            <article
              class="aurora-enter flex flex-col justify-between gap-4 rounded-xl border border-line bg-panel p-5 backdrop-blur-xl"
            >
              <div>
                <div class="flex items-center justify-between gap-3 border-b border-line pb-3">
                  <div class="flex items-center gap-2.5">
                    <span
                      class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-cyan-400/35 bg-cyan-500/15 text-cyan-300"
                    >
                      <UiIcon name="throughput" :size="15" />
                    </span>
                    <div>
                      <h3 class="text-sm font-semibold text-white">Token Saver</h3>
                      <p class="text-[11px] text-gray-400">
                        Hiệu quả nén thực tế qua 5 tầng bảo vệ quota.
                      </p>
                    </div>
                  </div>
                  <span
                    class="rounded-full border border-cyan-400/35 bg-cyan-500/12 px-2.5 py-0.5 font-mono text-xs font-semibold text-cyan-300 tabular-nums"
                  >
                    {{ formatPct(status.stats.savedPct) }}
                  </span>
                </div>

                <div class="mt-4 flex flex-col gap-3.5">
                  <div v-for="row in layerRows" :key="row.name" class="space-y-1.5">
                    <div class="flex items-baseline justify-between gap-2 text-xs">
                      <div class="flex min-w-0 items-center gap-2">
                        <span class="font-mono font-semibold text-indigo-200">{{ row.name }}</span>
                        <span class="truncate text-gray-400">{{ row.label }}</span>
                      </div>
                      <span class="shrink-0 font-mono text-cyan-300 tabular-nums">
                        -{{ formatCompact(row.tokensSaved) }} ({{ formatNum(row.hits) }}/{{
                          formatNum(row.requests)
                        }})
                      </span>
                    </div>
                    <div class="bar-track h-2 w-full overflow-hidden rounded-full">
                      <div
                        class="h-full rounded-full bg-gradient-to-r from-indigo-500 via-cyan-400 to-rose-400 shadow-[0_0_10px_rgba(34,211,238,0.35)] transition-all duration-300"
                        :style="{ width: `${row.barPct}%` }"
                      ></div>
                    </div>
                  </div>
                </div>
              </div>

              <div class="grid gap-3 border-t border-line pt-3 sm:grid-cols-2">
                <label class="block">
                  <span class="mb-1 block text-[11px] text-gray-400">Địa chỉ lắng nghe</span>
                  <input
                    v-model="mitmForm.listenAddr"
                    type="text"
                    class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
                  />
                </label>
                <label class="block">
                  <span class="mb-1 block text-[11px] text-gray-400">Thư mục dữ liệu MITM</span>
                  <input
                    v-model="mitmForm.dir"
                    type="text"
                    class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
                  />
                </label>
              </div>
              <div class="flex flex-wrap items-center justify-between gap-2">
                <div class="flex flex-wrap items-center gap-4">
                  <label class="flex cursor-pointer items-center gap-2 text-xs text-gray-300">
                    <UiSwitch id="ag-mitm-429" v-model="mitmForm.failsafeOn429" />
                    <span>Dự phòng khi 429</span>
                  </label>
                  <label class="flex cursor-pointer items-center gap-2 text-xs text-gray-300">
                    <UiSwitch id="ag-mitm-insecure" v-model="mitmForm.insecureUpstream" />
                    <span>Bỏ kiểm tra TLS</span>
                  </label>
                </div>
                <button
                  type="button"
                  class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
                  :disabled="savingMITM"
                  @click="saveMITM"
                >
                  <UiIcon v-if="savingMITM" name="spinner" :size="12" />
                  Lưu cổng MITM
                </button>
              </div>
            </article>
          </section>

          <!-- AIStudio Custom Models inside Antigravity -->
          <AntigravityModelsCard
            ref="modelsCard"
            @notice="(msg, tone) => emit('notice', msg, tone)"
          />

          <!-- Automation & Model Visibility Card -->
          <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
            <div
              class="flex flex-wrap items-center justify-between gap-2 border-b border-line pb-3"
            >
              <div>
                <h3 class="text-sm font-semibold text-white">Tự động hóa &amp; hiển thị mô hình</h3>
                <p class="mt-0.5 text-xs text-gray-400">
                  Cập nhật không rớt chat, khởi động cùng Windows quyền Admin và làm gọn danh sách
                  mô hình.
                </p>
              </div>
              <span
                v-if="autoUpdateInfo?.activeSlot"
                class="rounded-full border border-indigo-400/35 bg-indigo-500/15 px-2.5 py-0.5 font-mono text-[11px] text-indigo-200"
              >
                Đang chạy Slot {{ autoUpdateInfo.activeSlot.toUpperCase() }}
              </span>
            </div>

            <div class="mt-4 grid gap-3 md:grid-cols-3">
              <!-- Toggle 1: Auto Blue-Green Update -->
              <div
                class="glass-sub flex items-start justify-between gap-3 rounded-lg border border-line p-3.5"
              >
                <div class="min-w-0">
                  <label for="ag-sys-autoupdate" class="block text-sm font-medium text-white">
                    Tự động cập nhật Blue-Green
                  </label>
                  <p class="mt-1 text-xs text-gray-400">
                    {{
                      autoUpdateInfo?.supported
                        ? `Đang canh bản build mới · Slot ${autoUpdateInfo.activeSlot?.toUpperCase() || '?'}`
                        : 'Không kết nối được aistudio-switch (:2049)'
                    }}
                  </p>
                  <p
                    v-if="autoUpdateInfo?.lastDeployAt"
                    class="mt-1 font-mono text-[11px] text-gray-500"
                  >
                    Lần cuối: {{ formatTime(autoUpdateInfo.lastDeployAt) }}
                  </p>
                </div>
                <UiSwitch
                  id="ag-sys-autoupdate"
                  :model-value="Boolean(autoUpdateInfo?.enabled)"
                  :disabled="busyAction !== ''"
                  @update:model-value="toggleAutoUpdate"
                />
              </div>

              <!-- Toggle 2: Windows Auto-Start as Admin -->
              <div
                class="glass-sub flex items-start justify-between gap-3 rounded-lg border border-line p-3.5"
              >
                <div class="min-w-0">
                  <label for="ag-sys-autostart" class="block text-sm font-medium text-white">
                    Tự chạy cùng Windows (Admin)
                  </label>
                  <p class="mt-1 text-xs text-gray-400">
                    {{
                      autoStartInfo?.supported
                        ? autoStartInfo.elevated
                          ? `Task ${autoStartInfo.taskName} · RunLevel Highest`
                          : `Task ${autoStartInfo.taskName} · Sẽ cấp quyền Admin`
                        : 'Chỉ hỗ trợ trên Windows'
                    }}
                  </p>
                  <p v-if="autoStartInfo?.error" class="mt-1 text-[11px] text-amber-300">
                    {{ autoStartInfo.error }}
                  </p>
                </div>
                <UiSwitch
                  id="ag-sys-autostart"
                  :model-value="Boolean(autoStartInfo?.enabled)"
                  :disabled="busyAction !== '' || !autoStartInfo?.supported"
                  @update:model-value="toggleAutoStart"
                />
              </div>

              <!-- Toggle 3: Hide Native Antigravity Models -->
              <div
                class="glass-sub flex items-start justify-between gap-3 rounded-lg border border-line p-3.5"
              >
                <div class="min-w-0">
                  <label for="ag-sys-hidenative" class="block text-sm font-medium text-white">
                    Ẩn model gốc Antigravity
                  </label>
                  <p class="mt-1 text-xs text-gray-400">
                    Chỉ giữ lại các model có nhãn AIStudio trong menu chọn mô hình cho gọn.
                  </p>
                </div>
                <UiSwitch
                  id="ag-sys-hidenative"
                  :model-value="mitmForm.hideNativeModels"
                  :disabled="busyAction !== ''"
                  @update:model-value="toggleHideNativeModels"
                />
              </div>
            </div>
          </article>

          <!-- Token Saver Config -->
          <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
            <div class="flex items-center justify-between gap-2 border-b border-line pb-3">
              <h3 class="text-sm font-semibold text-white">Cấu hình Token Saver</h3>
              <button
                type="button"
                class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
                :disabled="savingSaver"
                @click="saveTokenSaver"
              >
                <UiIcon v-if="savingSaver" name="spinner" :size="12" />
                Lưu cấu hình
              </button>
            </div>

            <div class="mt-3 grid gap-x-8 md:grid-cols-2">
              <div class="flex flex-col divide-y divide-line">
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-enabled" class="text-sm font-medium text-white">
                    Bật toàn bộ Token Saver
                  </label>
                  <UiSwitch id="ag-ts-enabled" v-model="saverForm.enabled" />
                </div>
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-compact" class="text-sm text-gray-200">
                    COMPACT — Gom ngữ cảnh cũ
                  </label>
                  <UiSwitch id="ag-ts-compact" v-model="saverForm.compactEnabled" />
                </div>
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-rtk" class="text-sm text-gray-200">
                    RTK — Nén đầu ra công cụ
                  </label>
                  <UiSwitch id="ag-ts-rtk" v-model="saverForm.rtkEnabled" />
                </div>
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-schema" class="text-sm text-gray-200">
                    TOOL_SCHEMA — Thu gọn lược đồ
                  </label>
                  <UiSwitch id="ag-ts-schema" v-model="saverForm.toolSchemaCompactEnabled" />
                </div>
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-dedup" class="text-sm text-gray-200">
                    DEDUP — Loại trùng lặp
                  </label>
                  <UiSwitch id="ag-ts-dedup" v-model="saverForm.toolDedupEnabled" />
                </div>
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-ponytail" class="text-sm text-gray-200">
                    PONYTAIL — Nén phản hồi đầu ra
                  </label>
                  <UiSwitch id="ag-ts-ponytail" v-model="saverForm.ponytailEnabled" />
                </div>
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-shortskip" class="text-sm text-gray-200">
                    Bỏ qua request ngắn
                  </label>
                  <UiSwitch id="ag-ts-shortskip" v-model="saverForm.shortCallSkipEnabled" />
                </div>
                <div class="flex items-center justify-between gap-3 py-2.5">
                  <label for="ag-ts-codemode" class="text-sm text-gray-200">
                    Gợi ý Code Mode cho công cụ
                  </label>
                  <UiSwitch id="ag-ts-codemode" v-model="saverForm.injectCodemodeHint" />
                </div>
              </div>

              <div class="grid content-start gap-3 py-2.5 sm:grid-cols-2">
                <div>
                  <span class="mb-1 block text-xs text-gray-400">Chế độ DEDUP</span>
                  <UiSelect
                    v-model="saverForm.toolDedupMode"
                    :options="[
                      { value: 'cache-safe', label: 'An toàn cache (cache-safe)' },
                      { value: 'recency', label: 'Ưu tiên mới nhất (recency)' },
                    ]"
                  />
                </div>
                <div>
                  <span class="mb-1 block text-xs text-gray-400">Mức PONYTAIL</span>
                  <UiSelect
                    v-model="saverForm.ponytailLevel"
                    :options="[
                      { value: '', label: 'Tắt' },
                      { value: 'lite', label: 'Nhẹ (lite)' },
                      { value: 'full', label: 'Đầy đủ (full)' },
                      { value: 'ultra', label: 'Tối đa (ultra)' },
                    ]"
                  />
                </div>
                <div>
                  <span class="mb-1 block text-xs text-gray-400">Chiến lược COMPACT</span>
                  <UiSelect
                    v-model="saverForm.compactStrategy"
                    :options="[
                      { value: 'hybrid', label: 'Kết hợp (hybrid)' },
                      { value: 'aggressive', label: 'Mạnh tay (aggressive)' },
                    ]"
                  />
                </div>
                <label class="block">
                  <span class="mb-1 block text-xs text-gray-400">Ngưỡng epoch (token)</span>
                  <input
                    v-model.number="saverForm.epochThresholdTokens"
                    type="number"
                    min="1000"
                    class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
                  />
                </label>
                <label class="block">
                  <span class="mb-1 block text-xs text-gray-400">Giữ lượt gần nhất</span>
                  <input
                    v-model.number="saverForm.keepRecentTurns"
                    type="number"
                    min="1"
                    class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
                  />
                </label>
                <label class="block">
                  <span class="mb-1 block text-xs text-gray-400">Giữ lượt suy luận</span>
                  <input
                    v-model.number="saverForm.keepThoughtTurns"
                    type="number"
                    min="0"
                    class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
                  />
                </label>
                <label class="block">
                  <span class="mb-1 block text-xs text-gray-400">Giữ lượt có ảnh/media</span>
                  <input
                    v-model.number="saverForm.keepRecentMediaTurns"
                    type="number"
                    min="0"
                    class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
                  />
                </label>
                <label class="block">
                  <span class="mb-1 block text-xs text-gray-400">Độ dài tối thiểu bỏ qua</span>
                  <input
                    v-model.number="saverForm.shortCallMinChars"
                    type="number"
                    min="0"
                    class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
                  />
                </label>
              </div>
            </div>
          </article>

          <!-- Recent Events Table -->
          <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
            <div class="flex items-center justify-between border-b border-line pb-3">
              <h3 class="text-sm font-semibold text-white">Nhật ký nén gần đây</h3>
              <span class="font-mono text-xs text-gray-400 tabular-nums">
                {{ recentEvents.length }} dòng
              </span>
            </div>

            <div class="table-scroll mt-3 max-h-96">
              <table class="w-full text-left text-xs">
                <thead
                  class="sticky top-0 border-b border-line bg-overlay/90 text-gray-400 backdrop-blur-md"
                >
                  <tr>
                    <th class="py-2 pr-3 font-medium">Thời gian</th>
                    <th class="px-2 py-2 font-medium">Mô hình</th>
                    <th class="px-2 py-2 text-right font-medium">Trước</th>
                    <th class="px-2 py-2 text-right font-medium">Sau</th>
                    <th class="px-2 py-2 text-right font-medium">Tiết kiệm</th>
                    <th class="px-2 py-2 text-right font-medium">Tỉ lệ</th>
                    <th class="px-2 py-2 font-medium">Tầng áp dụng</th>
                    <th class="py-2 pl-2 text-right font-medium">Độ trễ</th>
                  </tr>
                </thead>
                <tbody class="divide-y divide-line font-mono tabular-nums">
                  <tr v-if="recentEvents.length === 0">
                    <td colspan="8" class="py-6 text-center font-sans text-gray-400">
                      Chưa có request nào đi qua Token Saver.
                    </td>
                  </tr>
                  <tr
                    v-for="ev in recentEvents"
                    :key="ev.eventId"
                    class="transition hover:bg-indigo-500/[0.06]"
                  >
                    <td class="py-2 pr-3 whitespace-nowrap text-gray-400">
                      {{ formatTime(ev.ts) }}
                    </td>
                    <td class="px-2 py-2 whitespace-nowrap text-gray-200">{{ ev.model }}</td>
                    <td class="px-2 py-2 text-right text-gray-400">
                      {{ formatCompact(ev.tokensBeforeEst) }}
                    </td>
                    <td class="px-2 py-2 text-right text-gray-200">
                      {{ formatCompact(ev.tokensAfterEst) }}
                    </td>
                    <td class="px-2 py-2 text-right text-cyan-300">
                      {{ formatCompact(ev.tokensSaved) }}
                    </td>
                    <td class="px-2 py-2 text-right text-sky-300">{{ formatPct(ev.savedPct) }}</td>
                    <td class="px-2 py-2 whitespace-nowrap text-indigo-200">
                      {{ ev.layers.join(', ') || '—' }}
                    </td>
                    <td class="py-2 pl-2 text-right text-gray-400">
                      {{ Math.round(ev.compressMs) }} ms
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>
          </article>
        </template>
      </div>
    </div>
  </section>
</template>
