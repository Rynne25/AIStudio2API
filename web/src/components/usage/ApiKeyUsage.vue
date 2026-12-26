<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from '@/i18n'
import type { UsageReport } from '@/types'
import UiIcon from '../UiIcon.vue'
import { useUsageFormat } from './format'
import { rateTone, successRate } from './model'

const props = defineProps<{ report: UsageReport }>()
const emit = defineEmits<{ filter: [key: string] }>()

const { t } = useI18n()
const { compact, integer, usd, percent, dimensionLabel } = useUsageFormat()

const rows = computed(() => props.report.groups.api_key)
const total = computed(() => props.report.totals.requests)
</script>

<template>
  <section
    class="min-w-0 overflow-hidden rounded-2xl border border-indigo-200/15 bg-[rgba(15,19,38,0.68)] shadow-[0_8px_32px_-8px_rgba(3,5,15,0.65),inset_0_1px_0_rgba(255,255,255,0.08)] backdrop-blur-xl"
    :aria-label="t('usage.keyUsage')"
  >
    <header
      class="flex items-center gap-2 border-b border-indigo-200/15 bg-white/[0.02] px-4 py-3.5"
    >
      <span
        class="h-3.5 w-1 rounded-full bg-gradient-to-b from-indigo-400 to-cyan-400"
        aria-hidden="true"
      ></span>
      <h3 class="text-sm font-semibold text-slate-100">{{ t('usage.keyUsage') }}</h3>
      <span
        class="rounded-full border border-white/10 bg-white/[0.04] px-2 py-0.5 font-mono text-[11px] text-slate-300 tabular-nums"
        >{{ rows.length }}</span
      >
    </header>
    <div class="max-h-[min(26rem,48vh)] overflow-auto [scrollbar-gutter:stable]">
      <table class="w-full text-left text-xs whitespace-nowrap">
        <thead
          class="sticky top-0 z-10 border-b border-indigo-200/15 bg-[rgba(11,14,28,0.96)] align-bottom text-[11px] tracking-wider text-slate-400 uppercase"
        >
          <tr>
            <th scope="col" class="px-4 py-2.5 font-medium">{{ t('usage.dimension.api_key') }}</th>
            <th scope="col" class="px-2 py-2.5 text-right font-medium break-keep whitespace-normal">
              {{ t('usage.requests') }}
            </th>
            <th
              scope="col"
              class="px-2 py-2.5 text-right font-medium break-keep whitespace-normal max-sm:hidden"
            >
              {{ t('usage.successRate') }}
            </th>
            <th
              scope="col"
              class="px-2 py-2.5 text-right font-medium break-keep whitespace-normal max-sm:hidden"
            >
              {{ t('usage.tokens') }}
            </th>
            <th
              scope="col"
              class="min-w-28 px-2 py-2.5 text-right font-medium break-keep whitespace-normal"
            >
              <span
                v-tooltip="t('usage.costHelp')"
                class="cursor-help underline decoration-indigo-200/25 decoration-dotted underline-offset-4"
                >{{ t('usage.cost') }}</span
              >
            </th>
            <th scope="col" class="w-10 px-2">
              <span class="sr-only">{{ t('usage.onlyThis') }}</span>
            </th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="row in rows"
            :key="row.key"
            class="border-t border-indigo-200/10 text-slate-200 transition-colors hover:bg-white/[0.045]"
          >
            <th scope="row" class="w-[30%] max-w-0 px-4 py-2.5 font-normal max-sm:w-full">
              <span
                v-tooltip.overflow="dimensionLabel('api_key', row.key)"
                class="block truncate font-medium text-slate-100"
                >{{ dimensionLabel('api_key', row.key) }}</span
              >
              <div class="mt-1.5 h-1.5 overflow-hidden rounded-full bg-white/[0.07]">
                <div
                  class="h-full rounded-full bg-gradient-to-r from-indigo-400 to-cyan-400 transition-all duration-300"
                  :style="{ width: `${Math.max((row.requests / total) * 100, 1)}%` }"
                ></div>
              </div>
            </th>
            <td class="px-2 py-2.5 text-right font-mono tabular-nums">
              {{ integer(row.requests) }}
              <span class="ml-1 text-slate-400">{{ percent(row.requests / total, 0) }}</span>
            </td>
            <td
              class="px-2 py-2.5 text-right font-mono tabular-nums max-sm:hidden"
              :class="rateTone(successRate(row))"
            >
              {{ percent(successRate(row)) }}
            </td>
            <td class="px-2 py-2.5 text-right font-mono tabular-nums max-sm:hidden">
              {{ compact(row.total_tokens) }}
            </td>
            <td class="px-2 py-2.5 text-right font-mono tabular-nums text-cyan-200">
              {{ usd(report.api_key_cost[row.key] ?? 0) }}
            </td>
            <td class="px-2 py-2.5 text-right">
              <button
                v-tooltip="t('usage.onlyThis')"
                type="button"
                class="rounded-lg p-1.5 text-slate-400 transition-colors hover:bg-indigo-400/15 hover:text-cyan-200"
                :aria-label="`${t('usage.onlyThis')}: ${dimensionLabel('api_key', row.key)}`"
                @click="emit('filter', row.key)"
              >
                <UiIcon name="filter" :size="13" />
              </button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </section>
</template>
