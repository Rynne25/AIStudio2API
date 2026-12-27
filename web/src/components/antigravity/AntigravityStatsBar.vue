<script setup lang="ts">
import { computed } from 'vue'
import type { AntigravityStatus } from '@/types'
import UiIcon from '../UiIcon.vue'
import { formatCompact, formatNum, formatPct } from './helpers'

const props = defineProps<{
  status: AntigravityStatus
}>()

const hostsState = computed(() => {
  const gw = props.status.gateway
  if (gw.managedHosts) {
    return { label: 'Tự quản lý', tone: 'text-cyan-300 border-cyan-400/35 bg-cyan-500/12' }
  }
  if (gw.externalHosts) {
    return {
      label: '9Router bên ngoài',
      tone: 'text-amber-300 border-amber-400/35 bg-amber-500/12',
    }
  }
  return { label: 'Chưa ghi', tone: 'text-gray-300 border-line bg-raised' }
})
</script>

<template>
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
</template>
