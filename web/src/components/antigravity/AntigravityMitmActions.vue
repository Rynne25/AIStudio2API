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
}>()
</script>

<template>
  <div class="grid grid-cols-2 gap-2 sm:flex sm:flex-wrap">
    <button
      type="button"
      class="flex h-8 items-center justify-center gap-1.5 rounded-lg border border-cyan-400/35 bg-cyan-500/18 px-3 text-xs font-semibold text-cyan-100 shadow-[0_0_14px_rgba(34,211,238,0.14)] transition hover:border-cyan-300/55 hover:bg-cyan-500/28 disabled:opacity-40"
      :disabled="gatewayRunning || busyAction !== ''"
      @click="emit('startMITM')"
    >
      <UiIcon :name="busyAction === 'start' ? 'spinner' : 'play'" :size="13" />
      <span>Bật cổng</span>
    </button>
    <button
      type="button"
      class="flex h-8 items-center justify-center gap-1.5 rounded-lg border border-rose-400/35 bg-rose-500/16 px-3 text-xs font-semibold text-rose-100 shadow-[0_0_14px_rgba(244,63,94,0.12)] transition hover:border-rose-300/55 hover:bg-rose-500/26 disabled:opacity-40"
      :disabled="!gatewayRunning || busyAction !== ''"
      @click="emit('stopMITM')"
    >
      <UiIcon :name="busyAction === 'stop' ? 'spinner' : 'service'" :size="13" />
      <span>Dừng cổng</span>
    </button>
    <button
      type="button"
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-3 text-xs font-medium text-gray-200 transition disabled:opacity-40"
      :disabled="busyAction !== ''"
      @click="emit('reloadMITM')"
    >
      <UiIcon :name="busyAction === 'reload' ? 'spinner' : 'refresh'" :size="13" />
      <span>Tải ánh xạ</span>
    </button>
    <button
      type="button"
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-3 text-xs font-medium text-gray-200 transition disabled:opacity-40"
      :disabled="busyAction !== ''"
      @click="emit('trustCA')"
    >
      <UiIcon :name="busyAction === 'trustCA' ? 'spinner' : 'lock'" :size="13" />
      <span>Tin cậy CA</span>
    </button>
    <button
      type="button"
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-3 text-xs font-medium text-gray-200 transition disabled:opacity-40"
      :disabled="busyAction !== ''"
      @click="emit('applyHosts')"
    >
      <UiIcon :name="busyAction === 'hostsApply' ? 'spinner' : 'network'" :size="13" />
      <span>Áp dụng hosts</span>
    </button>
    <button
      type="button"
      class="glass-btn flex h-8 items-center justify-center gap-1.5 rounded-lg px-3 text-xs font-medium text-gray-200 transition disabled:opacity-40"
      :disabled="busyAction !== ''"
      @click="emit('removeHosts')"
    >
      <UiIcon :name="busyAction === 'hostsRemove' ? 'spinner' : 'trash'" :size="13" />
      <span>Gỡ hosts</span>
    </button>
  </div>

  <!-- Secondary/legacy tools kept inside the Advanced section -->
  <slot name="advanced" :import-overwrite="importOverwrite" />
</template>
