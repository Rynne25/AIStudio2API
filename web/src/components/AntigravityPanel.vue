<script setup lang="ts">
import { onActivated, onMounted, ref } from 'vue'
import { EyeOff, KeyRound, Shield, SlidersHorizontal, Sparkles } from '@lucide/vue'
import AntigravityModelsCard from './AntigravityModelsCard.vue'
import DetailDialog from './DetailDialog.vue'
import PageHeader from './PageHeader.vue'
import UiIcon from './UiIcon.vue'
import AntigravityDoctorDialog from './antigravity/AntigravityDoctorDialog.vue'
import AntigravityEventsCard from './antigravity/AntigravityEventsCard.vue'
import AntigravityMitmCard from './antigravity/AntigravityMitmCard.vue'
import AntigravityPoolCard from './antigravity/AntigravityPoolCard.vue'
import AntigravitySimulatorDialog from './antigravity/AntigravitySimulatorDialog.vue'
import AntigravityStatsBar from './antigravity/AntigravityStatsBar.vue'
import AntigravitySystemCard from './antigravity/AntigravitySystemCard.vue'
import AntigravityTokenSaverCard from './antigravity/AntigravityTokenSaverCard.vue'
import AntigravityTokenSaverStatsCard from './antigravity/AntigravityTokenSaverStatsCard.vue'
import AntigravityWatchdogCard from './antigravity/AntigravityWatchdogCard.vue'
import { useAntigravityPanel } from './antigravity/useAntigravityPanel'

defineOptions({ name: 'AntigravityPanel' })

const emit = defineEmits<{
  notice: [message: string, tone: 'success' | 'error' | 'info']
}>()

type AntigravitySubTab = 'gateway' | 'pool' | 'models' | 'saver'
const SUB_TAB_KEY = 'aistudio2api.antigravity.subTab'

function readInitialSubTab(): AntigravitySubTab {
  try {
    const raw = window.localStorage.getItem(SUB_TAB_KEY)
    if (raw === 'gateway' || raw === 'pool' || raw === 'models' || raw === 'saver') return raw
  } catch {
    // ignore storage errors
  }
  return 'gateway'
}

const activeSubTab = ref<AntigravitySubTab>(readInitialSubTab())
const poolBadge = ref<{ healthy: number; total: number; enabled: boolean } | null>(null)

function setSubTab(tab: AntigravitySubTab): void {
  activeSubTab.value = tab
  try {
    window.localStorage.setItem(SUB_TAB_KEY, tab)
  } catch {
    // ignore storage errors
  }
}

function handlePoolSummary(summary: { healthy: number; total: number; enabled: boolean }): void {
  poolBadge.value = summary
}

const modelsCard = ref<{ reload: () => Promise<void> } | null>(null)
const showDoctorDialog = ref(false)
const showSimulatorDialog = ref(false)

const {
  status,
  loading,
  refreshing,
  loadError,
  busyAction,
  savingMITM,
  savingSaver,
  savingPublicApi,
  tokenSaverPublicApi,
  showMockTokenConfirm,
  mitmForm,
  saverForm,
  gatewayRunning,
  autoUpdateInfo,
  autoStartInfo,
  recentEvents,
  refresh,
  startMITM,
  stopMITM,
  reloadMITM,
  clearMITMError,
  applyHosts,
  removeHosts,
  trustCA,
  injectAuthBypass,
  removeAuthBypass,
  saveMITM,
  toggleHideNativeModels,
  toggleAutoUpdate,
  triggerDeploy,
  toggleAutoStart,
  saveTokenSaver,
  toggleTokenSaverPublicApi,
  initFromCache,
} = useAntigravityPanel((message, tone) => emit('notice', message, tone), modelsCard)

let skipFirstActivate = true

onMounted(() => {
  initFromCache()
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
      description="Cổng MITM HTTPS nội bộ, nén token đa tầng và triển khai Blue-Green."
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
          <div
            role="tablist"
            aria-label="Mục quản lý Antigravity"
            class="aurora-enter flex flex-wrap items-center gap-1.5 rounded-xl border border-line bg-panel/80 p-1.5 backdrop-blur-xl"
          >
            <button
              type="button"
              role="tab"
              :aria-selected="activeSubTab === 'gateway'"
              class="flex h-9 items-center gap-2 rounded-lg px-3.5 text-xs font-medium transition"
              :class="
                activeSubTab === 'gateway'
                  ? 'border border-cyan-400/40 bg-gradient-to-r from-indigo-500/30 to-cyan-500/20 text-white shadow-[0_0_16px_rgba(34,211,238,0.18)]'
                  : 'border border-transparent text-gray-300 hover:bg-white/5 hover:text-white'
              "
              @click="setSubTab('gateway')"
            >
              <Shield :size="14" aria-hidden="true" />
              <span>Cổng & Hệ thống</span>
            </button>

            <button
              type="button"
              role="tab"
              :aria-selected="activeSubTab === 'pool'"
              class="flex h-9 items-center gap-2 rounded-lg px-3.5 text-xs font-medium transition"
              :class="
                activeSubTab === 'pool'
                  ? 'border border-cyan-400/40 bg-gradient-to-r from-indigo-500/30 to-cyan-500/20 text-white shadow-[0_0_16px_rgba(34,211,238,0.18)]'
                  : 'border border-transparent text-gray-300 hover:bg-white/5 hover:text-white'
              "
              @click="setSubTab('pool')"
            >
              <KeyRound :size="14" aria-hidden="true" />
              <span>Xoay tài khoản</span>
              <span
                v-if="poolBadge"
                class="rounded-full border px-1.5 py-0.5 font-mono text-[10px] tabular-nums"
                :class="
                  poolBadge.enabled && poolBadge.healthy > 0
                    ? 'border-emerald-400/40 bg-emerald-500/15 text-emerald-200'
                    : poolBadge.total > 0
                      ? 'border-cyan-400/35 bg-cyan-500/10 text-cyan-200'
                      : 'border-line bg-raised text-gray-400'
                "
              >
                {{ poolBadge.healthy }}/{{ poolBadge.total }}
              </span>
            </button>

            <button
              type="button"
              role="tab"
              :aria-selected="activeSubTab === 'models'"
              class="flex h-9 items-center gap-2 rounded-lg px-3.5 text-xs font-medium transition"
              :class="
                activeSubTab === 'models'
                  ? 'border border-cyan-400/40 bg-gradient-to-r from-indigo-500/30 to-cyan-500/20 text-white shadow-[0_0_16px_rgba(34,211,238,0.18)]'
                  : 'border border-transparent text-gray-300 hover:bg-white/5 hover:text-white'
              "
              @click="setSubTab('models')"
            >
              <Sparkles :size="14" aria-hidden="true" />
              <span>Model AIStudio</span>
            </button>

            <button
              type="button"
              role="tab"
              :aria-selected="activeSubTab === 'saver'"
              class="flex h-9 items-center gap-2 rounded-lg px-3.5 text-xs font-medium transition"
              :class="
                activeSubTab === 'saver'
                  ? 'border border-cyan-400/40 bg-gradient-to-r from-indigo-500/30 to-cyan-500/20 text-white shadow-[0_0_16px_rgba(34,211,238,0.18)]'
                  : 'border border-transparent text-gray-300 hover:bg-white/5 hover:text-white'
              "
              @click="setSubTab('saver')"
            >
              <SlidersHorizontal :size="14" aria-hidden="true" />
              <span>Token Saver</span>
            </button>
          </div>

          <div v-show="activeSubTab === 'gateway'" class="flex flex-col gap-5">
            <AntigravityStatsBar :status="status" />

            <section class="grid gap-4 xl:grid-cols-2">
              <AntigravityMitmCard
                v-model:mitm-form="mitmForm"
                :status="status"
                :busy-action="busyAction"
                :saving-m-i-t-m="savingMITM"
                @start-m-i-t-m="startMITM"
                @stop-m-i-t-m="stopMITM"
                @reload-m-i-t-m="reloadMITM"
                @clear-m-i-t-m-error="clearMITMError"
                @trust-c-a="trustCA"
                @apply-hosts="applyHosts"
                @remove-hosts="removeHosts"
                @inject-auth-bypass-confirm="showMockTokenConfirm = true"
                @remove-auth-bypass="removeAuthBypass"
                @save-m-i-t-m="saveMITM"
                @open-doctor="showDoctorDialog = true"
              />

              <AntigravityTokenSaverStatsCard
                :stats="status.stats"
                @open-simulator="showSimulatorDialog = true"
              />
            </section>

            <AntigravitySystemCard
              :auto-update-info="autoUpdateInfo"
              :auto-start-info="autoStartInfo"
              :busy-action="busyAction"
              @toggle-auto-update="toggleAutoUpdate"
              @toggle-auto-start="toggleAutoStart"
            />

            <AntigravityWatchdogCard />
          </div>

          <div v-show="activeSubTab === 'pool'" class="flex flex-col gap-5">
            <AntigravityPoolCard
              @notice="(msg, tone) => emit('notice', msg, tone)"
              @summary="handlePoolSummary"
            />
          </div>

          <div v-show="activeSubTab === 'models'" class="flex flex-col gap-5">
            <AntigravityModelsCard
              ref="modelsCard"
              @notice="(msg, tone) => emit('notice', msg, tone)"
            />
          </div>

          <div v-show="activeSubTab === 'saver'" class="flex flex-col gap-5">
            <AntigravityTokenSaverStatsCard
              :stats="status.stats"
              @open-simulator="showSimulatorDialog = true"
            />

            <AntigravityTokenSaverCard
              v-model:saver-form="saverForm"
              :saving-saver="savingSaver"
              :public-api-enabled="tokenSaverPublicApi"
              :saving-public-api="savingPublicApi"
              @save-token-saver="saveTokenSaver"
              @toggle-public-api="toggleTokenSaverPublicApi"
              @open-simulator="showSimulatorDialog = true"
            />

            <AntigravityEventsCard :events="recentEvents" />
          </div>
        </template>
      </div>
    </div>

    <DetailDialog
      :open="showMockTokenConfirm"
      title="Xác nhận bật Token giả lập"
      description="Cảnh báo trước khi ghi token OAuth giả lập cho Antigravity"
      narrow
      @close="showMockTokenConfirm = false"
    >
      <div class="flex flex-col gap-3 text-xs leading-relaxed text-gray-300">
        <div class="rounded-lg border border-amber-400/35 bg-amber-500/10 p-3 text-amber-200">
          <p class="font-semibold text-amber-100">Lưu ý quan trọng trước khi bật:</p>
          <ul class="mt-1.5 list-disc space-y-1 pl-4">
            <li>
              Các model gốc của Google (native upstream models) sẽ gặp lỗi
              <span class="font-mono font-semibold">401</span> khi dùng token giả lập.
            </li>
            <li>
              Cần bật <span class="font-mono font-semibold">cổng MITM</span> và
              <span class="font-mono font-semibold">áp dụng hosts</span> (gồm cả
              <span class="font-mono">www.googleapis.com</span>) để AIStudio2API xử lý xác thực
              Google OAuth và Cloud Code cho phiên giả lập.
            </li>
          </ul>
        </div>
        <div class="flex items-center justify-end gap-2 pt-1">
          <button
            type="button"
            class="glass-btn h-8 rounded-lg px-3 text-xs font-medium text-gray-200 transition"
            @click="showMockTokenConfirm = false"
          >
            Hủy
          </button>
          <button
            type="button"
            class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
            :disabled="busyAction === 'authBypassInject'"
            @click="injectAuthBypass"
          >
            <UiIcon v-if="busyAction === 'authBypassInject'" name="spinner" :size="13" />
            Tiếp tục bật
          </button>
        </div>
      </div>
    </DetailDialog>

    <AntigravityDoctorDialog :open="showDoctorDialog" @close="showDoctorDialog = false" />

    <AntigravitySimulatorDialog
      :open="showSimulatorDialog"
      :saver-form="saverForm"
      @close="showSimulatorDialog = false"
    />
  </section>
</template>
