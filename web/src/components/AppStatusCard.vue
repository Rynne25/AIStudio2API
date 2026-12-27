<script setup lang="ts">
import { useI18n } from '@/i18n'
import type { ServiceStatus } from '@/types'
import UiIcon from './UiIcon.vue'

defineProps<{
  disconnected: boolean
  transitionStep: string
  transitionElapsed: string
  statusTextColor: string
  statusColor: string
  serviceStates: readonly ('running' | 'launching' | 'stopping' | 'stopped' | 'unavailable')[]
  loadingStatus: boolean
  serviceState: 'running' | 'launching' | 'stopping' | 'stopped' | 'unavailable'
  status: ServiceStatus | null
  shortVersion: string
  startPending: boolean
  stopPending: boolean
}>()

const emit = defineEmits<{
  start: []
  stop: []
}>()

const { t } = useI18n()
</script>

<template>
  <div class="min-w-0 overflow-hidden border-t border-line p-2 [grid-area:status] md:p-3">
    <div
      class="status-glass-card flex flex-col gap-2.5 rounded-xl border border-indigo-200/15 p-2.5 md:p-3"
    >
      <div class="flex min-h-6 items-center justify-between gap-2">
        <div
          v-if="disconnected"
          class="flex min-w-0 flex-1 items-center gap-2 text-xs font-medium text-amber-300"
          role="status"
        >
          <span
            class="size-2 shrink-0 rounded-full bg-amber-400 animate-pulse"
            aria-hidden="true"
          ></span>
          <span v-tooltip.overflow="t('app.reconnecting')" class="truncate">{{
            t('app.reconnecting')
          }}</span>
        </div>
        <div
          v-else-if="transitionStep"
          class="flex min-w-0 flex-1 items-center justify-between gap-2 text-xs"
          :class="statusTextColor"
        >
          <div class="flex min-w-0 items-center gap-2">
            <span
              class="size-2 shrink-0 rounded-full"
              :class="statusColor"
              aria-hidden="true"
            ></span>
            <span v-tooltip.overflow="transitionStep" class="truncate font-medium">{{
              transitionStep
            }}</span>
          </div>
          <span class="shrink-0 font-mono text-[11px] text-gray-400 tabular-nums">{{
            transitionElapsed
          }}</span>
        </div>
        <div v-else class="flex min-w-0 flex-1 items-center justify-between gap-2 overflow-hidden">
          <div class="flex min-w-0 shrink-0 items-center gap-2">
            <span
              class="size-2 shrink-0 rounded-full"
              :class="statusColor"
              aria-hidden="true"
            ></span>
            <span
              class="grid shrink-0 text-[11px] font-semibold tracking-wider whitespace-nowrap uppercase"
              :class="statusTextColor"
            >
              <span
                v-for="state in serviceStates"
                :key="state"
                class="[grid-area:1/1]"
                :class="{ invisible: loadingStatus || state !== serviceState }"
                >{{ t(`state.${state}`) }}</span
              >
            </span>
          </div>
          <span
            v-if="!loadingStatus"
            v-tooltip="status?.version"
            class="min-w-0 truncate whitespace-nowrap rounded-md border border-indigo-300/20 bg-indigo-500/12 px-1.5 py-0.5 font-mono text-[10px] font-medium text-indigo-200/90"
          >
            {{ shortVersion }}
          </span>
        </div>
        <button
          v-if="serviceState === 'stopped' || serviceState === 'unavailable' || disconnected"
          :class="{ invisible: serviceState === 'unavailable' || disconnected }"
          class="glass-btn-primary flex shrink-0 items-center gap-1.5 rounded-lg px-3 py-1 text-xs font-semibold text-white disabled:opacity-50 md:hidden"
          type="button"
          :disabled="startPending || stopPending || disconnected"
          @click="emit('start')"
        >
          <UiIcon :name="startPending ? 'spinner' : 'play'" :size="13" />
          {{ t('app.start') }}
        </button>
        <button
          v-else
          class="glass-btn-danger flex shrink-0 items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium disabled:opacity-50 md:hidden"
          type="button"
          :disabled="stopPending || serviceState === 'stopping'"
          @click="emit('stop')"
        >
          <UiIcon
            :name="stopPending || serviceState === 'stopping' ? 'spinner' : 'service'"
            :size="13"
          />
          {{ t('app.stop') }}
        </button>
      </div>
      <button
        v-if="serviceState === 'stopped' || serviceState === 'unavailable' || disconnected"
        :class="{ invisible: serviceState === 'unavailable' || disconnected }"
        class="glass-btn-primary hidden w-full items-center justify-center gap-2 rounded-lg py-2 text-sm font-semibold text-white disabled:opacity-50 md:flex"
        type="button"
        :disabled="startPending || stopPending || disconnected"
        @click="emit('start')"
      >
        <UiIcon :name="startPending ? 'spinner' : 'play'" :size="15" />
        {{ t('app.start') }}
      </button>
      <button
        v-else
        class="glass-btn-danger hidden w-full items-center justify-center gap-2 rounded-xl py-2.5 text-[13px] font-semibold tracking-wide disabled:opacity-50 md:flex"
        type="button"
        :disabled="stopPending || serviceState === 'stopping'"
        @click="emit('stop')"
      >
        <UiIcon
          :name="stopPending || serviceState === 'stopping' ? 'spinner' : 'service'"
          :size="15"
          class="text-rose-200"
        />
        <span>{{ t('app.stop') }}</span>
      </button>
    </div>
  </div>
</template>
