<script setup lang="ts">
import type { AntigravityStatus } from '@/types'
import UiIcon from '../UiIcon.vue'

defineProps<{
  status: AntigravityStatus
  gatewayRunning: boolean
  busyAction: string
}>()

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
}>()
</script>

<template>
  <div class="grid grid-cols-2 gap-2 sm:grid-cols-4">
    <button
      type="button"
      class="flex h-8 items-center justify-center gap-1.5 rounded-lg border border-cyan-400/35 bg-cyan-500/18 px-2.5 text-xs font-semibold whitespace-nowrap text-cyan-100 shadow-[0_0_14px_rgba(34,211,238,0.14)] transition hover:border-cyan-300/55 hover:bg-cyan-500/28 disabled:opacity-40"
      :disabled="gatewayRunning || busyAction !== ''"
      @click="emit('startMITM')"
    >
      <UiIcon :name="busyAction === 'start' ? 'spinner' : 'play'" :size="13" />
      Bật cổng
    </button>
    <button
      type="button"
      class="flex h-8 items-center justify-center gap-1.5 rounded-lg border border-rose-400/35 bg-rose-500/16 px-2.5 text-xs font-semibold whitespace-nowrap text-rose-100 shadow-[0_0_14px_rgba(244,63,94,0.12)] transition hover:border-rose-300/55 hover:bg-rose-500/26 disabled:opacity-40"
      :disabled="!gatewayRunning || busyAction !== ''"
      @click="emit('stopMITM')"
    >
      <UiIcon :name="busyAction === 'stop' ? 'spinner' : 'service'" :size="13" />
      Dừng cổng
    </button>
    <button
      type="button"
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-gray-200 transition disabled:opacity-40"
      :disabled="busyAction !== ''"
      @click="emit('reloadMITM')"
    >
      <UiIcon :name="busyAction === 'reload' ? 'spinner' : 'refresh'" :size="13" />
      Tải ánh xạ
    </button>
    <button
      type="button"
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-gray-200 transition disabled:opacity-40"
      :disabled="busyAction !== ''"
      @click="emit('trustCA')"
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
      @click="emit('applyHosts')"
    >
      <UiIcon :name="busyAction === 'hostsApply' ? 'spinner' : 'network'" :size="13" />
      Áp dụng hosts
    </button>
    <button
      type="button"
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-gray-200 transition disabled:opacity-40"
      :disabled="busyAction !== ''"
      @click="emit('removeHosts')"
    >
      <UiIcon :name="busyAction === 'hostsRemove' ? 'spinner' : 'trash'" :size="13" />
      Gỡ hosts
    </button>
    <button
      type="button"
      :title="
        status.authBypass?.bypassed
          ? 'Đã ghi token giả lập (' +
            (status.authBypass.email || '') +
            '). Bản Antigravity mới vẫn xác thực Google OAuth trong OS Keyring nên có thể cần đăng nhập thật 1 lần.'
          : 'Ghi cấu hình đăng nhập giả lập'
      "
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap transition disabled:opacity-40"
      :class="
        status.authBypass?.bypassed
          ? 'border-cyan-400/45 bg-cyan-500/12 text-cyan-200'
          : 'text-gray-200'
      "
      :disabled="busyAction !== ''"
      @click="
        status.authBypass?.bypassed ? emit('removeAuthBypass') : emit('injectAuthBypassConfirm')
      "
    >
      <UiIcon
        :name="
          busyAction === 'authBypassInject' || busyAction === 'authBypassRemove'
            ? 'spinner'
            : 'login'
        "
        :size="13"
      />
      {{ status.authBypass?.bypassed ? 'Token giả lập: Bật' : 'Token giả lập' }}
    </button>
    <div class="ml-auto flex items-center gap-2">
      <label class="flex cursor-pointer items-center gap-1.5 text-[11px] text-gray-400">
        <input v-model="importOverwrite" type="checkbox" class="accent-indigo-400" />
        Ghi đè
      </label>
      <button
        type="button"
        class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs font-medium whitespace-nowrap text-indigo-100 transition disabled:opacity-40"
        :disabled="busyAction !== ''"
        @click="emit('import9Router')"
      >
        <UiIcon :name="busyAction === 'import' ? 'spinner' : 'download'" :size="13" />
        Nhập 9Router
      </button>
    </div>
  </div>
</template>
