<script setup lang="ts">
import { computed } from 'vue'
import type { TokenSaverStats } from '@/types'
import UiIcon from '../UiIcon.vue'
import { formatCompact, formatNum, formatPct, LAYER_LABELS, LAYER_ORDER } from './helpers'

const props = defineProps<{
  stats: TokenSaverStats
}>()

const emit = defineEmits<{
  openSimulator: []
}>()

const maxLayerSaved = computed(() => {
  let max = 1
  for (const name of LAYER_ORDER) {
    const val = props.stats.byLayer?.[name]?.tokensSaved ?? 0
    if (val > max) max = val
  }
  return max
})

const layerRows = computed(() =>
  LAYER_ORDER.map((name) => {
    const agg = props.stats.byLayer?.[name]
    const tokensSaved = agg?.tokensSaved ?? 0
    return {
      name,
      label: LAYER_LABELS[name] ?? name,
      requests: agg?.requests ?? 0,
      hits: agg?.hits ?? 0,
      tokensSaved,
      barPct: Math.min(100, Math.round((tokensSaved / maxLayerSaved.value) * 100)),
    }
  }),
)
</script>

<template>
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
            <p class="text-[11px] text-gray-400">Hiệu quả nén thực tế qua các tầng bảo vệ quota.</p>
          </div>
        </div>
        <div class="flex items-center gap-2">
          <button
            type="button"
            class="glass-btn flex h-7 shrink-0 items-center gap-1.5 rounded-lg px-2.5 text-[11px] font-medium whitespace-nowrap text-cyan-200 transition hover:text-white"
            @click="emit('openSimulator')"
          >
            <UiIcon name="play" :size="11" />
            Mô phỏng (Dry-run)
          </button>
          <span
            class="rounded-full border border-cyan-400/35 bg-cyan-500/12 px-2.5 py-0.5 font-mono text-xs font-semibold text-cyan-300 tabular-nums"
          >
            {{ formatPct(stats.savedPct) }}
          </span>
        </div>
      </div>

      <div class="mt-4 flex flex-col gap-3">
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
  </article>
</template>
