<script setup lang="ts">
import { computed } from 'vue'
import type { AntigravityMITMConfig, AntigravityStatus } from '@/types'
import UiIcon from '../UiIcon.vue'
import UiSwitch from '../UiSwitch.vue'
import AntigravityMitmActions from './AntigravityMitmActions.vue'
import { friendlyPermissionError, INTERCEPTED_DOMAINS } from './helpers'

const props = defineProps<{
  status: AntigravityStatus
  busyAction: string
  savingMITM: boolean
}>()

const mitmForm = defineModel<AntigravityMITMConfig>('mitmForm', { required: true })
const importOverwrite = defineModel<boolean>('importOverwrite', { required: true })

const emit = defineEmits<{
  startMITM: []
  stopMITM: []
  reloadMITM: []
  trustCA: []
  applyHosts: []
  removeHosts: []
  injectAuthBypassConfirm: []
  removeAuthBypass: []
  import9Router: []
  saveMITM: []
  openDoctor: []
}>()

const gatewayRunning = computed(() => Boolean(props.status.gateway.running))
const gatewayErrorDisplay = computed(() =>
  friendlyPermissionError(props.status.gateway.lastError ?? '', mitmForm.value.listenAddr),
)
</script>

<template>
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
              Tên miền chặn &amp; chuyển tiếp TLS nội bộ ({{ status.gateway.listenAddr || ':443' }})
            </p>
          </div>
        </div>
        <div class="flex items-center gap-2">
          <button
            type="button"
            class="glass-btn flex h-7 items-center gap-1.5 rounded-lg px-2.5 text-[11px] font-medium text-indigo-200 transition hover:text-white"
            @click="emit('openDoctor')"
          >
            <UiIcon name="security" :size="12" />
            Kiểm tra kết nối (Doctor)
          </button>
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
      </div>

      <div class="flex flex-col gap-2">
        <div
          v-for="domain in INTERCEPTED_DOMAINS"
          :key="domain"
          class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-3 py-2"
        >
          <div class="flex min-w-0 items-center gap-2">
            <span
              class="h-1.5 w-1.5 shrink-0 rounded-full"
              :class="gatewayRunning ? 'bg-cyan-400 shadow-[0_0_8px_#22d3ee]' : 'bg-gray-500'"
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

      <div class="grid gap-3 border-t border-line pt-3 sm:grid-cols-3">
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
        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Giữ kết nối khi restart (ms)</span>
          <input
            v-model.number="mitmForm.holdOnRestartMs"
            type="number"
            min="-1"
            step="500"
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
          <label class="flex cursor-pointer items-center gap-2 text-xs text-gray-300">
            <UiSwitch id="ag-mitm-idever" v-model="mitmForm.overrideIdeVersion" />
            <span>Giả lập phiên bản IDE mới</span>
          </label>
        </div>
        <button
          type="button"
          class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
          :disabled="savingMITM"
          @click="emit('saveMITM')"
        >
          <UiIcon v-if="savingMITM" name="spinner" :size="12" />
          Lưu cổng MITM
        </button>
      </div>

      <div
        v-if="status.authBypass?.layers"
        class="glass-sub flex flex-wrap items-center gap-2 rounded-lg border border-line px-3 py-2 text-[11px]"
      >
        <span class="text-gray-400">Lớp Auth Bypass:</span>
        <span
          class="rounded border px-1.5 py-0.5 font-mono"
          :class="
            status.authBypass.layers.googleAccounts
              ? 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300'
              : 'border-line bg-raised text-gray-500'
          "
        >
          google_accounts.json
        </span>
        <span
          class="rounded border px-1.5 py-0.5 font-mono"
          :class="
            status.authBypass.layers.stateDb
              ? 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300'
              : 'border-line bg-raised text-gray-500'
          "
        >
          state.vscdb
        </span>
        <span
          class="rounded border px-1.5 py-0.5 font-mono"
          :class="
            status.authBypass.layers.keyring
              ? 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300'
              : 'border-line bg-raised text-gray-500'
          "
        >
          OS Keyring
        </span>
      </div>
    </div>

    <div class="flex flex-col gap-2 border-t border-line pt-3">
      <AntigravityMitmActions
        v-model:import-overwrite="importOverwrite"
        :status="status"
        :gateway-running="gatewayRunning"
        :busy-action="busyAction"
        @start-m-i-t-m="emit('startMITM')"
        @stop-m-i-t-m="emit('stopMITM')"
        @reload-m-i-t-m="emit('reloadMITM')"
        @trust-c-a="emit('trustCA')"
        @apply-hosts="emit('applyHosts')"
        @remove-hosts="emit('removeHosts')"
        @inject-auth-bypass-confirm="emit('injectAuthBypassConfirm')"
        @remove-auth-bypass="emit('removeAuthBypass')"
        @import9-router="emit('import9Router')"
      />
      <p
        v-if="gatewayErrorDisplay"
        class="rounded-lg border border-amber-400/35 bg-amber-500/10 px-3 py-2 font-mono text-xs break-words text-amber-200"
      >
        {{ gatewayErrorDisplay }}
      </p>
    </div>
  </article>
</template>
