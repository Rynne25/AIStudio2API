<script setup lang="ts">
import type { IconName } from '@/icons'
import UiIcon from './UiIcon.vue'

defineProps<{
  title: string
  description?: string | undefined
  icon?: IconName | undefined
  badge?: string | undefined
  badgeTone?: 'cyan' | 'indigo' | 'amber' | 'rose' | 'neutral' | undefined
  pulse?: boolean | undefined
}>()

const badgeClasses: Record<string, string> = {
  cyan: 'border-cyan-400/35 bg-cyan-500/12 text-cyan-200 shadow-[0_0_14px_rgba(34,211,238,0.16)]',
  indigo: 'border-indigo-400/35 bg-indigo-500/15 text-indigo-200',
  amber: 'border-amber-400/35 bg-amber-500/12 text-amber-200',
  rose: 'border-rose-400/35 bg-rose-500/12 text-rose-200',
  neutral: 'border-line bg-raised text-gray-300',
}

const dotClasses: Record<string, string> = {
  cyan: 'status-dot-live bg-cyan-400 shadow-[0_0_8px_#22d3ee]',
  indigo: 'bg-indigo-400 shadow-[0_0_8px_#818cf8]',
  amber: 'bg-amber-400 shadow-[0_0_8px_#fbbf24]',
  rose: 'bg-rose-400 shadow-[0_0_8px_#fb7185]',
  neutral: 'bg-gray-400',
}
</script>

<template>
  <div class="page-x shrink-0 pt-5 pb-3 md:pt-6">
    <header
      class="aurora-enter page-header-glass flex flex-wrap items-center justify-between gap-x-4 gap-y-3 rounded-xl border border-line bg-panel px-5 py-4 backdrop-blur-xl @4xl:flex-nowrap"
    >
      <div class="flex min-w-[min(100%,18rem)] flex-1 items-center gap-3.5">
        <div
          v-if="icon"
          class="flex h-10 w-10 shrink-0 items-center justify-center rounded-xl border border-indigo-300/25 bg-gradient-to-br from-indigo-500/24 to-cyan-500/14 text-cyan-300 shadow-[inset_0_1px_0_rgba(255,255,255,0.18),0_0_18px_-6px_rgba(99,102,241,0.5)]"
        >
          <UiIcon :name="icon" :size="18" />
        </div>
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center gap-2">
            <h2 class="truncate text-lg font-semibold tracking-tight text-white">{{ title }}</h2>
            <span
              v-if="badge"
              class="inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-xs font-medium"
              :class="badgeClasses[badgeTone ?? 'cyan']"
            >
              <span
                v-if="pulse"
                class="h-1.5 w-1.5 rounded-full"
                :class="dotClasses[badgeTone ?? 'cyan']"
              ></span>
              {{ badge }}
            </span>
            <slot name="meta" />
          </div>
          <p v-if="description" class="mt-1 text-xs leading-5 text-gray-400">
            {{ description }}
          </p>
        </div>
      </div>
      <div
        v-if="$slots.actions"
        class="flex min-w-0 max-w-full flex-wrap items-center gap-2 @4xl:shrink-0 @4xl:flex-nowrap"
      >
        <slot name="actions" />
      </div>
    </header>
  </div>
</template>
