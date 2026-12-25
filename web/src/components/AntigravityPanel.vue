<script setup lang="ts">
import { computed, onActivated, onMounted, reactive, ref } from 'vue'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import type { AntigravityMITMConfig, AntigravityStatus, TokenSaverConfig } from '@/types'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'
import UiSwitch from './UiSwitch.vue'

defineOptions({ name: 'AntigravityPanel' })

const emit = defineEmits<{
  notice: [message: string, tone: 'success' | 'error' | 'info']
}>()

const { errorText } = useI18n()

const layerOrder = ['COMPACT', 'RTK', 'TOOL_SCHEMA', 'DEDUP', 'PONYTAIL'] as const

const status = ref<AntigravityStatus | null>(null)
const loading = ref(true)
const loadError = ref('')
const busyAction = ref('')
const importOverwrite = ref(false)
const savingMITM = ref(false)
const savingSaver = ref(false)
const mitmReady = ref(false)
const saverReady = ref(false)

const mitmForm = reactive<AntigravityMITMConfig>({
  enabled: false,
  listenAddr: ':443',
  dir: '',
  hostsAutoManage: false,
  failsafeEnabled: false,
  failsafeOn429: false,
  bypassMode: false,
  insecureUpstream: false,
})

const saverForm = reactive<TokenSaverConfig>({
  enabled: true,
  rtkEnabled: true,
  toolSchemaCompactEnabled: true,
  compactEnabled: true,
  toolDedupEnabled: true,
  toolDedupMode: 'cache-safe',
  ponytailEnabled: true,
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
  injectCodemodeHint: true,
})

const nf = new Intl.NumberFormat()

const gatewayRunning = computed(() => Boolean(status.value?.gateway.running))
const hostsState = computed(() => {
  const gw = status.value?.gateway
  if (!gw) return { label: '—', tone: 'text-gray-400 border-line bg-raised' }
  if (gw.managedHosts)
    return { label: 'Managed', tone: 'text-green-300 border-green-500/40 bg-green-500/10' }
  if (gw.externalHosts)
    return { label: 'External 9Router', tone: 'text-amber-300 border-amber-500/40 bg-amber-500/10' }
  return { label: 'Clean', tone: 'text-gray-300 border-line bg-raised' }
})

const layerRows = computed(() =>
  layerOrder.map((name) => {
    const agg = status.value?.stats.byLayer?.[name]
    return {
      name,
      requests: agg?.requests ?? 0,
      hits: agg?.hits ?? 0,
      tokensSaved: agg?.tokensSaved ?? 0,
      bytesSaved: agg?.bytesSaved ?? 0,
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
  status.value = next
  if (resetForms || !mitmReady.value) syncMITMForm(next.mitm)
  if (resetForms || !saverReady.value) syncSaverForm(next.tokenSaver)
}

function formatNum(value: number | undefined): string {
  return nf.format(value ?? 0)
}

function formatPct(value: number | undefined): string {
  return `${(value ?? 0).toFixed(1)}%`
}

function formatTime(ts: string): string {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? ts : d.toLocaleTimeString()
}

async function refresh(resetForms = false): Promise<void> {
  if (!status.value) loading.value = true
  try {
    const next = await api.antigravityStatus()
    applyStatus(next, resetForms)
    loadError.value = ''
  } catch (reason) {
    loadError.value = errorText(reason)
  } finally {
    loading.value = false
  }
}

async function runAction(
  name: string,
  fn: () => Promise<string>,
  after?: 'refresh' | 'none',
): Promise<void> {
  busyAction.value = name
  try {
    const message = await fn()
    if (after === 'refresh') await refresh(false)
    emit('notice', message, 'success')
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    busyAction.value = ''
  }
}

async function startMITM(): Promise<void> {
  await runAction(
    'start',
    async () => {
      applyStatus(await api.startAntigravityMITM(), false)
      return 'Đã khởi động MITM gateway.'
    },
    'none',
  )
}

async function stopMITM(): Promise<void> {
  await runAction(
    'stop',
    async () => {
      applyStatus(await api.stopAntigravityMITM(), false)
      return 'Đã dừng MITM gateway.'
    },
    'none',
  )
}

async function reloadMITM(): Promise<void> {
  await runAction(
    'reload',
    async () => {
      await api.reloadAntigravityMITM()
      return 'Đã tải lại ánh xạ MITM.'
    },
    'refresh',
  )
}

async function importFrom9Router(): Promise<void> {
  await runAction(
    'import',
    async () => {
      const res = await api.importAntigravity9Router(importOverwrite.value)
      return `Import xong: chép ${res.copied.length}, bỏ qua ${res.skipped.length}, thiếu ${res.missing.length}.`
    },
    'refresh',
  )
}

async function applyHosts(): Promise<void> {
  await runAction(
    'hostsApply',
    async () => {
      const res = await api.applyAntigravityHosts(false)
      if (res.externalEntries && !res.managedActive) {
        return 'Phát hiện mục hosts từ 9Router, giữ nguyên để tránh xung đột.'
      }
      return 'Đã áp dụng hosts MITM.'
    },
    'refresh',
  )
}

async function removeHosts(): Promise<void> {
  await runAction(
    'hostsRemove',
    async () => {
      await api.removeAntigravityHosts()
      return 'Đã gỡ mục hosts do AIStudio2API quản lý.'
    },
    'refresh',
  )
}

async function trustCA(): Promise<void> {
  await runAction(
    'trustCA',
    async () => {
      await api.trustAntigravityCA()
      return 'Đã thêm chứng chỉ CA vào kho tin cậy.'
    },
    'refresh',
  )
}

async function saveMITM(): Promise<void> {
  savingMITM.value = true
  try {
    const next = await api.updateAntigravityMITM({ ...mitmForm })
    applyStatus(next, true)
    emit('notice', 'Đã lưu cấu hình MITM.', 'success')
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    savingMITM.value = false
  }
}

async function saveTokenSaver(): Promise<void> {
  savingSaver.value = true
  try {
    const updated = await api.updateTokenSaverConfig({ ...saverForm })
    syncSaverForm(updated)
    if (status.value) status.value.tokenSaver = updated
    emit('notice', 'Đã lưu cấu hình Token Saver.', 'success')
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    savingSaver.value = false
  }
}

onMounted(() => {
  void refresh(true)
})
onActivated(() => {
  void refresh(false)
})
</script>

<template>
  <section class="flex min-h-0 flex-1 flex-col overflow-auto [scrollbar-gutter:stable]">
    <header class="page-x flex flex-wrap items-center gap-3 border-b border-line py-4">
      <div class="min-w-0 flex-1">
        <h2 class="text-xl font-semibold text-white">Antigravity MITM &amp; Token Saver</h2>
        <p class="mt-1 text-sm text-gray-500">
          Quản lý cổng MITM nội bộ, hosts/CA và thống kê tiết kiệm token trực tiếp.
        </p>
      </div>
      <button
        type="button"
        class="flex shrink-0 items-center gap-1.5 rounded border border-line bg-raised px-3 py-1.5 text-xs font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
        :disabled="loading || busyAction !== ''"
        @click="refresh(false)"
      >
        <UiIcon :name="loading ? 'spinner' : 'refresh'" :size="14" />
        Làm mới
      </button>
    </header>

    <div class="page-x flex flex-col gap-4 py-4 md:py-6">
      <p
        v-if="loadError"
        role="alert"
        class="rounded border border-red-500/40 bg-red-500/10 p-3 text-sm break-words text-red-300"
      >
        {{ loadError }}
      </p>

      <div v-if="loading && !status" class="rounded-lg border border-line bg-panel p-6 text-sm text-gray-500">
        Đang tải trạng thái Antigravity...
      </div>

      <template v-else-if="status">
        <!-- MITM Gateway status & actions -->
        <article class="rounded-lg border border-line bg-panel p-4">
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-line pb-3">
            <div class="flex items-center gap-2">
              <UiIcon name="security" :size="16" class="text-blue-400" />
              <h3 class="text-sm font-semibold text-white">MITM Gateway</h3>
            </div>
            <span
              class="inline-flex items-center gap-1.5 rounded border px-2 py-0.5 font-mono text-xs font-semibold"
              :class="
                gatewayRunning
                  ? 'border-green-500/40 bg-green-500/10 text-green-300'
                  : 'border-line bg-raised text-gray-400'
              "
            >
              <span
                class="size-1.5 rounded-full"
                :class="gatewayRunning ? 'bg-green-400' : 'bg-gray-500'"
              />
              {{ gatewayRunning ? 'Running' : 'Stopped' }}
            </span>
          </div>

          <dl class="mt-3 grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <div class="rounded border border-line bg-canvas px-3 py-2">
              <dt class="text-xs text-gray-500">Listen addr</dt>
              <dd class="mt-0.5 font-mono text-sm text-white">
                {{ status.gateway.listenAddr || mitmForm.listenAddr || ':443' }}
              </dd>
            </div>
            <div class="rounded border border-line bg-canvas px-3 py-2">
              <dt class="text-xs text-gray-500">Hosts status</dt>
              <dd class="mt-1">
                <span class="rounded border px-1.5 py-0.5 text-xs font-medium" :class="hostsState.tone">
                  {{ hostsState.label }}
                </span>
              </dd>
            </div>
            <div class="rounded border border-line bg-canvas px-3 py-2">
              <dt class="text-xs text-gray-500">Requests (local / pass / err)</dt>
              <dd class="mt-0.5 font-mono text-sm text-gray-200 tabular-nums">
                {{ formatNum(status.gateway.localRequests) }} /
                {{ formatNum(status.gateway.passthroughRequests) }} /
                {{ formatNum(status.gateway.errors) }}
              </dd>
            </div>
            <div class="rounded border border-line bg-canvas px-3 py-2">
              <dt class="text-xs text-gray-500">CA certificate</dt>
              <dd class="mt-0.5 truncate font-mono text-xs text-gray-300" :title="status.gateway.caCertPath">
                {{ status.gateway.caCertPath || '—' }}
                <span
                  class="ml-1 text-xs"
                  :class="status.caExists ? 'text-green-400' : 'text-amber-400'"
                >
                  {{ status.caExists ? '(OK)' : '(Thiếu)' }}
                </span>
              </dd>
            </div>
          </dl>

          <p
            v-if="status.gateway.lastError"
            class="mt-3 rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 font-mono text-xs break-words text-amber-200"
          >
            {{ status.gateway.lastError }}
          </p>

          <div class="mt-4 flex flex-wrap items-center gap-2">
            <button
              type="button"
              class="flex items-center gap-1.5 rounded bg-green-600 px-3 py-1.5 text-xs font-semibold text-white transition hover:bg-green-500 disabled:opacity-50"
              :disabled="gatewayRunning || busyAction !== ''"
              @click="startMITM"
            >
              <UiIcon :name="busyAction === 'start' ? 'spinner' : 'play'" :size="13" />
              Start
            </button>
            <button
              type="button"
              class="flex items-center gap-1.5 rounded bg-red-600 px-3 py-1.5 text-xs font-semibold text-white transition hover:bg-red-500 disabled:opacity-50"
              :disabled="!gatewayRunning || busyAction !== ''"
              @click="stopMITM"
            >
              <UiIcon :name="busyAction === 'stop' ? 'spinner' : 'stop'" :size="13" />
              Stop
            </button>
            <button
              type="button"
              class="flex items-center gap-1.5 rounded border border-line bg-raised px-3 py-1.5 text-xs font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
              :disabled="busyAction !== ''"
              @click="reloadMITM"
            >
              <UiIcon :name="busyAction === 'reload' ? 'spinner' : 'refresh'" :size="13" />
              Reload mappings
            </button>
            <button
              type="button"
              class="flex items-center gap-1.5 rounded border border-line bg-raised px-3 py-1.5 text-xs font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
              :disabled="busyAction !== ''"
              @click="trustCA"
            >
              <UiIcon :name="busyAction === 'trustCA' ? 'spinner' : 'lock'" :size="13" />
              Tin cậy CA
            </button>
            <button
              type="button"
              class="flex items-center gap-1.5 rounded border border-line bg-raised px-3 py-1.5 text-xs font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
              :disabled="busyAction !== ''"
              @click="applyHosts"
            >
              <UiIcon :name="busyAction === 'hostsApply' ? 'spinner' : 'network'" :size="13" />
              Áp dụng hosts
            </button>
            <button
              type="button"
              class="flex items-center gap-1.5 rounded border border-line bg-raised px-3 py-1.5 text-xs font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
              :disabled="busyAction !== ''"
              @click="removeHosts"
            >
              <UiIcon :name="busyAction === 'hostsRemove' ? 'spinner' : 'trash'" :size="13" />
              Gỡ hosts
            </button>
            <div class="ml-auto flex flex-wrap items-center gap-2">
              <label class="flex cursor-pointer items-center gap-1.5 text-xs text-gray-400">
                <input v-model="importOverwrite" type="checkbox" />
                Ghi đè
              </label>
              <button
                type="button"
                class="flex items-center gap-1.5 rounded border border-line bg-raised px-3 py-1.5 text-xs font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
                :disabled="busyAction !== ''"
                @click="importFrom9Router"
              >
                <UiIcon
                  :name="busyAction === 'import' ? 'spinner' : 'importAccounts'"
                  :size="13"
                />
                Import từ 9Router
              </button>
            </div>
          </div>
        </article>

        <!-- MITM config & Token Saver stats -->
        <div class="grid gap-4 lg:grid-cols-2">
          <article class="rounded-lg border border-line bg-panel p-4">
            <div class="flex items-center justify-between gap-2 border-b border-line pb-3">
              <h3 class="text-sm font-semibold text-white">Cấu hình MITM</h3>
              <button
                type="button"
                class="flex items-center gap-1.5 rounded bg-blue-600 px-3 py-1 text-xs font-semibold text-white transition hover:bg-blue-500 disabled:opacity-50"
                :disabled="savingMITM"
                @click="saveMITM"
              >
                <UiIcon v-if="savingMITM" name="spinner" :size="12" />
                Lưu
              </button>
            </div>

            <div class="mt-3 flex flex-col divide-y divide-line">
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-mitm-enabled" class="text-sm text-gray-200">Bật MITM gateway</label>
                <UiSwitch id="ag-mitm-enabled" v-model="mitmForm.enabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-mitm-addr" class="text-sm text-gray-200">Listen addr</label>
                <input
                  id="ag-mitm-addr"
                  v-model="mitmForm.listenAddr"
                  type="text"
                  placeholder=":443"
                  class="w-40 rounded border border-line bg-canvas px-2.5 py-1 font-mono text-xs text-gray-200 focus:border-blue-500 focus:outline-none"
                />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-mitm-hosts" class="text-sm text-gray-200">hostsAutoManage</label>
                <UiSwitch id="ag-mitm-hosts" v-model="mitmForm.hostsAutoManage" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-mitm-failsafe" class="text-sm text-gray-200">failsafeEnabled</label>
                <UiSwitch id="ag-mitm-failsafe" v-model="mitmForm.failsafeEnabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-mitm-failsafe429" class="text-sm text-gray-200">failsafeOn429</label>
                <UiSwitch id="ag-mitm-failsafe429" v-model="mitmForm.failsafeOn429" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-mitm-bypass" class="text-sm text-gray-200">bypassMode</label>
                <UiSwitch id="ag-mitm-bypass" v-model="mitmForm.bypassMode" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-mitm-insecure" class="text-sm text-gray-200">insecureUpstream</label>
                <UiSwitch id="ag-mitm-insecure" v-model="mitmForm.insecureUpstream" />
              </div>
            </div>
          </article>

          <!-- Token Saver stats & breakdown -->
          <article class="flex flex-col rounded-lg border border-line bg-panel p-4">
            <div class="flex items-center justify-between gap-2 border-b border-line pb-3">
              <div class="flex items-center gap-2">
                <UiIcon name="tokens" :size="16" class="text-green-400" />
                <h3 class="text-sm font-semibold text-white">Token Saver</h3>
              </div>
              <span
                class="rounded border border-green-500/40 bg-green-500/10 px-2 py-0.5 font-mono text-xs font-semibold text-green-300 tabular-nums"
              >
                -{{ formatPct(status.stats.savedPct) }}
              </span>
            </div>

            <dl class="mt-3 grid grid-cols-2 gap-2 sm:grid-cols-4">
              <div class="rounded border border-line bg-canvas px-3 py-2">
                <dt class="text-xs text-gray-500">Requests</dt>
                <dd class="mt-0.5 font-mono text-base font-semibold text-white tabular-nums">
                  {{ formatNum(status.stats.totalRequests) }}
                </dd>
              </div>
              <div class="rounded border border-line bg-canvas px-3 py-2">
                <dt class="text-xs text-gray-500">Tokens saved</dt>
                <dd class="mt-0.5 font-mono text-base font-semibold text-green-300 tabular-nums">
                  {{ formatNum(status.stats.totalTokensSaved) }}
                </dd>
              </div>
              <div class="rounded border border-line bg-canvas px-3 py-2">
                <dt class="text-xs text-gray-500">Saved %</dt>
                <dd class="mt-0.5 font-mono text-base font-semibold text-white tabular-nums">
                  {{ formatPct(status.stats.savedPct) }}
                </dd>
              </div>
              <div class="rounded border border-line bg-canvas px-3 py-2">
                <dt class="text-xs text-gray-500">Output saved</dt>
                <dd class="mt-0.5 font-mono text-base font-semibold text-blue-300 tabular-nums">
                  {{ formatNum(status.stats.totalOutputTokensSaved) }}
                </dd>
              </div>
            </dl>

            <div class="mt-3 overflow-x-auto">
              <table class="w-full text-left text-xs">
                <thead class="border-b border-line text-gray-500">
                  <tr>
                    <th class="py-1.5 pr-2 font-medium">Layer</th>
                    <th class="px-2 py-1.5 text-right font-medium">Reqs</th>
                    <th class="px-2 py-1.5 text-right font-medium">Hits</th>
                    <th class="py-1.5 pl-2 text-right font-medium">Saved tokens</th>
                  </tr>
                </thead>
                <tbody class="divide-y divide-line font-mono tabular-nums">
                  <tr v-for="row in layerRows" :key="row.name">
                    <td class="py-1.5 pr-2 text-gray-200">{{ row.name }}</td>
                    <td class="px-2 py-1.5 text-right text-gray-400">
                      {{ formatNum(row.requests) }}
                    </td>
                    <td class="px-2 py-1.5 text-right text-gray-400">{{ formatNum(row.hits) }}</td>
                    <td class="py-1.5 pl-2 text-right text-green-300">
                      {{ formatNum(row.tokensSaved) }}
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>
          </article>
        </div>

        <!-- Token Saver config -->
        <article class="rounded-lg border border-line bg-panel p-4">
          <div class="flex items-center justify-between gap-2 border-b border-line pb-3">
            <h3 class="text-sm font-semibold text-white">Cấu hình Token Saver</h3>
            <button
              type="button"
              class="flex items-center gap-1.5 rounded bg-blue-600 px-3 py-1 text-xs font-semibold text-white transition hover:bg-blue-500 disabled:opacity-50"
              :disabled="savingSaver"
              @click="saveTokenSaver"
            >
              <UiIcon v-if="savingSaver" name="spinner" :size="12" />
              Lưu
            </button>
          </div>

          <div class="mt-3 grid gap-x-8 md:grid-cols-2">
            <div class="flex flex-col divide-y divide-line">
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-enabled" class="text-sm font-medium text-white"
                  >Master enabled</label
                >
                <UiSwitch id="ag-ts-enabled" v-model="saverForm.enabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-rtk" class="text-sm text-gray-200">rtkEnabled</label>
                <UiSwitch id="ag-ts-rtk" v-model="saverForm.rtkEnabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-schema" class="text-sm text-gray-200"
                  >toolSchemaCompactEnabled</label
                >
                <UiSwitch id="ag-ts-schema" v-model="saverForm.toolSchemaCompactEnabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-compact" class="text-sm text-gray-200">compactEnabled</label>
                <UiSwitch id="ag-ts-compact" v-model="saverForm.compactEnabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-dedup" class="text-sm text-gray-200">toolDedupEnabled</label>
                <UiSwitch id="ag-ts-dedup" v-model="saverForm.toolDedupEnabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-ponytail" class="text-sm text-gray-200">ponytailEnabled</label>
                <UiSwitch id="ag-ts-ponytail" v-model="saverForm.ponytailEnabled" />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-short" class="text-sm text-gray-200">shortCallSkipEnabled</label>
                <UiSwitch id="ag-ts-short" v-model="saverForm.shortCallSkipEnabled" />
              </div>
            </div>

            <div class="flex flex-col divide-y divide-line">
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-dedup-mode" class="text-sm text-gray-200">toolDedupMode</label>
                <UiSelect
                  id="ag-ts-dedup-mode"
                  v-model="saverForm.toolDedupMode"
                  class="w-36 rounded border border-line bg-canvas px-2.5 py-1 text-xs text-gray-200"
                >
                  <option value="cache-safe">cache-safe</option>
                  <option value="recency">recency</option>
                </UiSelect>
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-ponytail-level" class="text-sm text-gray-200"
                  >ponytailLevel</label
                >
                <UiSelect
                  id="ag-ts-ponytail-level"
                  v-model="saverForm.ponytailLevel"
                  class="w-36 rounded border border-line bg-canvas px-2.5 py-1 text-xs text-gray-200"
                >
                  <option value="lite">lite</option>
                  <option value="full">full</option>
                  <option value="ultra">ultra</option>
                </UiSelect>
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-strategy" class="text-sm text-gray-200">compactStrategy</label>
                <UiSelect
                  id="ag-ts-strategy"
                  v-model="saverForm.compactStrategy"
                  class="w-36 rounded border border-line bg-canvas px-2.5 py-1 text-xs text-gray-200"
                >
                  <option value="hybrid">hybrid</option>
                  <option value="aggressive">aggressive</option>
                </UiSelect>
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-epoch" class="text-sm text-gray-200">epochThresholdTokens</label>
                <input
                  id="ag-ts-epoch"
                  v-model.number="saverForm.epochThresholdTokens"
                  type="number"
                  min="1"
                  class="w-36 rounded border border-line bg-canvas px-2.5 py-1 text-right font-mono text-xs text-gray-200 tabular-nums focus:border-blue-500 focus:outline-none"
                />
              </div>
              <div class="flex items-center justify-between gap-3 py-2.5">
                <label for="ag-ts-keep" class="text-sm text-gray-200">keepRecentTurns</label>
                <input
                  id="ag-ts-keep"
                  v-model.number="saverForm.keepRecentTurns"
                  type="number"
                  min="0"
                  class="w-36 rounded border border-line bg-canvas px-2.5 py-1 text-right font-mono text-xs text-gray-200 tabular-nums focus:border-blue-500 focus:outline-none"
                />
              </div>
            </div>
          </div>
        </article>

        <!-- Recent Token Saver events -->
        <article class="rounded-lg border border-line bg-panel p-4">
          <div class="flex items-center justify-between gap-2 border-b border-line pb-3">
            <h3 class="text-sm font-semibold text-white">Sự kiện Token Saver gần đây</h3>
            <span class="text-xs text-gray-500 tabular-nums">
              {{ recentEvents.length }} / {{ status.events.length }}
            </span>
          </div>

          <p v-if="recentEvents.length === 0" class="py-4 text-xs text-gray-500">
            Chưa có sự kiện nén token nào.
          </p>
          <div v-else class="mt-2 overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead class="border-b border-line text-gray-500">
                <tr>
                  <th class="py-1.5 pr-3 font-medium">Time</th>
                  <th class="px-2 py-1.5 font-medium">Model</th>
                  <th class="px-2 py-1.5 font-medium">Layers</th>
                  <th class="px-2 py-1.5 text-right font-medium">Saved tokens</th>
                  <th class="py-1.5 pl-2 text-right font-medium">Saved %</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-line font-mono tabular-nums">
                <tr v-for="ev in recentEvents" :key="ev.eventId">
                  <td class="py-1.5 pr-3 whitespace-nowrap text-gray-400">
                    {{ formatTime(ev.ts) }}
                  </td>
                  <td class="px-2 py-1.5 whitespace-nowrap text-gray-200">{{ ev.model || '—' }}</td>
                  <td class="px-2 py-1.5 text-gray-300">
                    {{ ev.layers?.length ? ev.layers.join(', ') : ev.shortSkipReason || '—' }}
                  </td>
                  <td class="px-2 py-1.5 text-right text-green-300">
                    {{ formatNum(ev.tokensSaved) }}
                  </td>
                  <td class="py-1.5 pl-2 text-right text-gray-200">
                    {{ formatPct(ev.savedPct) }}
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </article>
      </template>
    </div>
  </section>
</template>
