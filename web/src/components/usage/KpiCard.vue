<script setup lang="ts">
import { computed } from 'vue'
import type { IconName } from '@/icons'
import UiIcon from '../UiIcon.vue'

const props = defineProps<{
  label: string
  icon: IconName
  value: string
  raw: number | null
  help: string
  details: { label: string; value: string; tone?: string | undefined }[]
  delta?:
    | {
        text: string
        tone: 'good' | 'bad' | 'neutral'
        direction: 'up' | 'down' | null
        help: string
      }
    | undefined
  spark: number[]
  color: string
  tone?: string | undefined
}>()

// sparkPath 把序列归一化到 100×28 视口，上下各留 2 px 防描边裁切
const sparkPath = computed(() => {
  const values = props.spark
  if (values.length < 2) return ''
  const high = Math.max(...values)
  const low = Math.min(...values)
  const span = high - low || 1
  return values
    .map((value, index) => {
      const x = (index / (values.length - 1)) * 100
      const y = 26 - ((value - low) / span) * 24
      return `${index === 0 ? 'M' : 'L'}${x.toFixed(2)},${y.toFixed(2)}`
    })
    .join(' ')
})
const deltaClass = computed(() => {
  if (props.delta === undefined) return ''
  return {
    good: 'text-cyan-300 bg-cyan-500/10 ring-1 ring-cyan-400/25',
    bad: 'text-rose-300 bg-rose-500/10 ring-1 ring-rose-400/25',
    neutral: 'text-slate-400 bg-white/[0.04] ring-1 ring-white/10',
  }[props.delta.tone]
})
</script>

<template>
  <article
    class="group relative flex min-w-0 flex-col overflow-hidden rounded-2xl border border-indigo-200/15 bg-[rgba(15,19,38,0.68)] p-4 shadow-[0_8px_32px_-8px_rgba(3,5,15,0.65),inset_0_1px_0_rgba(255,255,255,0.08)] backdrop-blur-xl transition-[transform,border-color,background-color,box-shadow] duration-300 ease-out hover:-translate-y-0.5 hover:border-indigo-300/30 hover:bg-[rgba(20,25,48,0.78)] hover:shadow-[0_14px_38px_-10px_rgba(3,5,15,0.75),0_0_24px_-12px_var(--kpi-glow)]"
    :style="{ '--kpi-glow': color }"
  >
    <span
      class="pointer-events-none absolute inset-x-4 top-0 h-px opacity-75 transition-opacity duration-300 group-hover:opacity-100"
      :style="{
        background: `linear-gradient(90deg, transparent, ${color}, transparent)`,
      }"
      aria-hidden="true"
    ></span>
    <span
      class="pointer-events-none absolute -top-10 -right-10 h-24 w-24 rounded-full opacity-15 blur-2xl transition-opacity duration-300 group-hover:opacity-30"
      :style="{ backgroundColor: color }"
      aria-hidden="true"
    ></span>
    <div class="relative flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-slate-400">
      <span class="flex min-w-0 items-center gap-2">
        <span
          class="flex h-6 w-6 shrink-0 items-center justify-center rounded-lg border border-white/10 bg-white/[0.04] shadow-inner transition-transform duration-300 group-hover:scale-105"
          :style="{ color }"
        >
          <UiIcon :name="icon" :size="13" />
        </span>
        <span
          v-tooltip="help"
          class="cursor-help truncate font-medium tracking-tight text-slate-300 underline decoration-indigo-200/25 decoration-dotted underline-offset-4"
          >{{ label }}</span
        >
      </span>
      <span
        v-if="delta"
        v-tooltip="delta.help"
        class="ml-auto flex shrink-0 items-center gap-0.5 rounded-full px-1.5 py-0.5 text-[11px] font-medium tabular-nums"
        :class="deltaClass"
      >
        <UiIcon v-if="delta.direction" :name="delta.direction" :size="11" />{{ delta.text }}
        <span class="sr-only">{{ delta.help }}</span>
      </span>
    </div>
    <data
      v-tooltip.overflow="value"
      :value="raw ?? ''"
      class="relative mt-3 block truncate font-mono text-2xl font-semibold tracking-tight tabular-nums"
      :class="tone ?? 'text-slate-50'"
      >{{ value }}</data
    >
    <p class="relative mt-1.5 truncate text-[11px] text-slate-400">
      <template v-for="(detail, index) in details" :key="detail.label">
        <span v-if="index > 0" aria-hidden="true" class="text-slate-600"> · </span
        >{{ detail.label }}
        <span
          v-if="detail.value"
          class="font-mono tabular-nums"
          :class="detail.tone ?? 'text-slate-200'"
          >{{ detail.value }}</span
        >
      </template>
    </p>
    <svg
      v-if="sparkPath"
      class="relative mt-auto h-8 w-full pt-2.5 opacity-90 transition-opacity duration-300 group-hover:opacity-100"
      viewBox="0 0 100 28"
      preserveAspectRatio="none"
      aria-hidden="true"
    >
      <path
        :d="sparkPath"
        fill="none"
        :stroke="color"
        stroke-width="1.6"
        stroke-linecap="round"
        stroke-linejoin="round"
        vector-effect="non-scaling-stroke"
        :style="{ filter: `drop-shadow(0 0 4px ${color}80)` }"
      />
    </svg>
  </article>
</template>
