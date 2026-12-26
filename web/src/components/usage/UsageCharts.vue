<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, useTemplateRef } from 'vue'
import { useI18n } from '@/i18n'
import { useTheme } from '@/theme'
import type { UsageDimension, UsageReport } from '@/types'
import UiSelect from '../UiSelect.vue'
import ChartLegend from './ChartLegend.vue'
import UsageChart, {
  type ChartSeries,
  type ChartSpec,
  type ChartTooltipData,
} from './UsageChart.vue'
import { useUsageFormat } from './format'
import { preference } from '@/preference'
import { assignColors, otherColor, successRate } from './model'

const props = defineProps<{
  report: UsageReport
  stack: UsageDimension
  dimensions: UsageDimension[]
}>()
const emit = defineEmits<{ 'update:stack': [value: UsageDimension] }>()

const { t } = useI18n()
const { theme: uiTheme } = useTheme()
const { compact, integer, duration, percent, bucketLabel, dimensionLabel } = useUsageFormat()
const root = useTemplateRef<HTMLElement>('root')
// visible 标记已进入视口的图表，未入屏前延迟挂载 SVG
const visible = reactive({ traffic: false, outcomes: false, latency: false })
let observer: IntersectionObserver

onMounted(() => {
  observer = new IntersectionObserver((entries) => {
    for (const entry of entries) {
      if (!entry.isIntersecting) continue
      visible[(entry.target as HTMLElement).dataset.chart as ChartKey] = true
      observer.unobserve(entry.target)
    }
  })
  root.value!.querySelectorAll('[data-chart]').forEach((figure) => observer.observe(figure))
})
onUnmounted(() => observer.disconnect())
const metric = preference<'requests' | 'tokens'>('usage.trafficMetric', 'requests', (value) =>
  ['requests', 'tokens'].includes(value as string),
)

type ChartKey = 'traffic' | 'outcomes' | 'latency'
const hidden = reactive<Record<ChartKey, string[]>>({
  traffic: [],
  outcomes: [],
  latency: [],
})
const focused = reactive<Record<ChartKey, string | null>>({
  traffic: null,
  outcomes: null,
  latency: null,
})

function legendItems(spec: ChartSpec): { name: string; color: string }[] {
  return spec.series.map((item) => ({ name: item.name, color: item.color }))
}

function toggle(key: ChartKey, name: string): void {
  hidden[key] = hidden[key].includes(name)
    ? hidden[key].filter((item) => item !== name)
    : [...hidden[key], name]
}

function focus(key: ChartKey, name: string | null): void {
  focused[key] = name
}

const theme = computed(() => {
  void uiTheme.value
  return {
    axis: '#94a3b8',
    grid: 'rgba(199, 210, 254, 0.08)',
    line: 'rgba(199, 210, 254, 0.22)',
    surface: 'rgba(10, 13, 26, 0.96)',
    text: '#f1f5f9',
  }
})

const labels = computed(() => {
  const { buckets, bucket_seconds: seconds, from, to } = props.report
  const multiDay = new Date(to).getTime() - new Date(from).getTime() > 86_400_000
  return buckets.map((bucket) => bucketLabel(bucket.at, seconds, multiDay))
})

// barData 把柱状序列的零值写成 null，零高的柱不生成图形元素，提示框仍按 0 显示
const barData = (values: number[]): (number | null)[] => values.map((value) => value || null)

function buildTooltip(
  index: number,
  visibleSeries: ChartSeries[],
  format: (value: number, series: ChartSeries) => string,
  options: { sort?: boolean; total?: boolean } = {},
): ChartTooltipData | null {
  const entries = visibleSeries
    .map((series) => {
      const raw = series.data[index]
      const value = series.type === 'bar' ? (raw ?? 0) : raw
      return { series, value }
    })
    .filter(
      (entry): entry is { series: ChartSeries; value: number } =>
        entry.value !== null && entry.value !== undefined,
    )
  if (entries.length === 0) return null
  if (options.sort) entries.sort((a, b) => b.value - a.value)
  const rows = entries.map((entry) => ({
    name: entry.series.name,
    color: entry.series.color,
    text: format(entry.value, entry.series),
  }))
  const total =
    options.total && entries[0]
      ? {
          label: t('usage.total'),
          text: format(
            entries.reduce((sum, entry) => sum + entry.value, 0),
            entries[0].series,
          ),
        }
      : undefined
  return { title: labels.value[index] ?? '', rows, total }
}

const trafficSpec = computed<ChartSpec>(() => {
  const { series, stack_by: stackBy } = props.report
  const colors = assignColors(series.filter((item) => !item.other).map((item) => item.key))
  const usedNames = new Set<string>()
  const uniqueName = (item: (typeof series)[number]): string => {
    const baseName = item.other ? t('usage.other') : dimensionLabel(stackBy, item.key)
    let name = baseName
    if (usedNames.has(name)) name = item.other ? `${baseName} (…)` : `${baseName} (${item.key})`
    let suffix = 2
    while (usedNames.has(name)) {
      name = `${baseName} (${suffix++})`
    }
    usedNames.add(name)
    return name
  }
  return {
    labels: labels.value,
    theme: theme.value,
    leftAxis: { formatter: compact },
    axisPointer: 'shadow',
    ariaLabel: t('usage.chartTraffic'),
    tooltip: (index, visibleSeries) =>
      buildTooltip(index, visibleSeries, (value) => integer(value), { sort: true, total: true }),
    series: series.map((item) => ({
      name: uniqueName(item),
      type: 'bar',
      stack: 'traffic',
      barMaxWidth: 22,
      color: item.other ? otherColor : colors.get(item.key)!,
      data: barData(metric.value === 'tokens' ? item.tokens : item.requests),
    })),
  }
})

const outcomesSpec = computed<ChartSpec>(() => {
  const buckets = props.report.buckets
  const rateName = t('usage.successRate')
  const rates = buckets.map((item) => {
    const value = successRate(item)
    return value === null ? null : Math.round(value * 1000) / 10
  })
  const rate = (value: number) => percent(value / 100, 0)
  const bar = (name: string, color: string, data: number[]): ChartSeries => ({
    name,
    type: 'bar',
    stack: 'outcomes',
    barMaxWidth: 22,
    color,
    data: barData(data),
  })
  return {
    labels: labels.value,
    theme: theme.value,
    leftAxis: { formatter: compact },
    rightAxis: { min: 0, max: 100, formatter: rate },
    axisPointer: 'shadow',
    ariaLabel: t('usage.chartOutcomes'),
    tooltip: (index, visibleSeries) =>
      buildTooltip(index, visibleSeries, (value, item) =>
        item.name === rateName ? percent(value / 100) : integer(value),
      ),
    series: [
      bar(
        t('usage.succeeded'),
        '#22d3ee',
        buckets.map((item) => item.succeeded),
      ),
      bar(
        t('usage.rateLimited'),
        '#fbbf24',
        buckets.map((item) => item.rate_limited),
      ),
      bar(
        t('usage.otherErrors'),
        '#fb7185',
        buckets.map((item) => item.failed - item.rate_limited),
      ),
      bar(
        t('usage.canceled'),
        otherColor,
        buckets.map((item) => item.canceled),
      ),
      {
        name: rateName,
        type: 'line',
        yAxisIndex: 1,
        color: '#818cf8',
        data: rates,
      },
    ],
  }
})

// durationSteps 是耗时坐标轴可选的刻度间隔，单位毫秒
const durationSteps = [
  100, 200, 500, 1_000, 2_000, 5_000, 10_000, 15_000, 30_000, 60_000, 120_000, 300_000, 600_000,
  900_000, 1_800_000, 3_600_000,
]

// latencyRows 是耗时分位表的各行，排队只有平均值，分位列为 null
const latencyRows = computed(() => {
  const { duration: total, first_event: first, queue_avg_ms: queue } = props.report.totals
  return [
    {
      label: t('usage.duration'),
      help: t('usage.durationHelp'),
      values: [total.p50_ms, total.p95_ms, total.p99_ms, total.avg_ms],
    },
    {
      label: t('usage.firstEvent'),
      help: t('usage.firstEventHelp'),
      values: [first.p50_ms, first.p95_ms, first.p99_ms, first.avg_ms],
    },
    { label: t('usage.queue'), help: t('usage.queueHelp'), values: [null, null, null, queue] },
  ]
})

// axisDuration 格式化耗时坐标轴刻度，零刻度显示 0
const axisDuration = (value: number): string => (value === 0 ? '0' : duration(value))

const latencySpec = computed<ChartSpec>(() => {
  const { buckets, totals } = props.report
  const zeroToNull = (value: number) => (value > 0 ? Math.round(value) : null)
  const peak = Math.max(
    totals.duration.p95_ms,
    ...buckets.flatMap((item) => [item.duration.p95_ms, item.first_event.p95_ms]),
  )
  const step = durationSteps.find((item) => peak / item <= 5) ?? 3_600_000
  const line = (name: string, color: string, data: (number | null)[]): ChartSeries => ({
    name,
    type: 'line',
    color,
    data,
  })
  return {
    labels: labels.value,
    theme: theme.value,
    leftAxis: {
      formatter: axisDuration,
      ...(peak > 0 ? { interval: step, max: Math.ceil(peak / step) * step } : {}),
    },
    rightPadding: totals.duration.p95_ms > 0 ? 72 : 8,
    axisPointer: 'line',
    ariaLabel: t('usage.chartLatency'),
    tooltip: (index, visibleSeries) =>
      buildTooltip(index, visibleSeries, (value) => duration(value)),
    series: [
      line(
        `${t('usage.duration')} P50`,
        '#38bdf8',
        buckets.map((item) => zeroToNull(item.duration.p50_ms)),
      ),
      {
        ...line(
          `${t('usage.duration')} P95`,
          '#818cf8',
          buckets.map((item) => zeroToNull(item.duration.p95_ms)),
        ),
        markLine:
          totals.duration.p95_ms > 0
            ? {
                value: Math.round(totals.duration.p95_ms),
                color: '#818cf8',
                label: `P95\n${duration(totals.duration.p95_ms)}`,
              }
            : undefined,
      },
      line(
        `${t('usage.firstEvent')} P95`,
        '#f472b6',
        buckets.map((item) => zeroToNull(item.first_event.p95_ms)),
      ),
    ],
  }
})
</script>

<template>
  <div ref="root" class="grid grid-cols-1 gap-4 xl:grid-cols-2">
    <figure
      class="min-w-0 rounded-2xl border border-indigo-200/15 bg-[rgba(15,19,38,0.68)] p-4 shadow-[0_8px_32px_-8px_rgba(3,5,15,0.65),inset_0_1px_0_rgba(255,255,255,0.08)] backdrop-blur-xl xl:col-span-2"
    >
      <div class="mb-3 flex flex-wrap items-center gap-2">
        <figcaption class="mr-auto flex items-center gap-2">
          <span
            class="h-3.5 w-1 rounded-full bg-gradient-to-b from-indigo-400 to-cyan-400"
            aria-hidden="true"
          ></span>
          <span class="text-sm font-semibold text-slate-100">{{ t('usage.chartTraffic') }}</span>
          <span class="ml-1 text-xs text-slate-400">{{ t('usage.chartTrafficHelp') }}</span>
        </figcaption>
        <UiSelect
          :model-value="stack"
          :aria-label="t('usage.stackBy')"
          class="w-32 rounded-xl border border-indigo-200/20 bg-[rgba(8,10,22,0.82)] px-2.5 py-1 text-xs text-slate-200 transition-colors hover:border-indigo-300/35"
          @update:model-value="emit('update:stack', $event as UsageDimension)"
        >
          <option v-for="item in props.dimensions" :key="item" :value="item">
            {{ t(`usage.dimension.${item}`) }}
          </option>
        </UiSelect>
        <div
          class="inline-flex rounded-xl border border-indigo-200/15 bg-[rgba(8,10,22,0.75)] p-0.5"
          role="radiogroup"
          :aria-label="t('usage.chartTraffic')"
        >
          <button
            v-for="item in ['requests', 'tokens'] as const"
            :key="item"
            type="button"
            role="radio"
            :aria-checked="metric === item"
            class="rounded-lg px-2.5 py-1 text-xs font-medium transition-all duration-200"
            :class="
              metric === item
                ? 'bg-gradient-to-r from-indigo-500/35 to-cyan-500/25 text-cyan-200 shadow-[inset_0_1px_0_rgba(255,255,255,0.12)] ring-1 ring-cyan-400/35'
                : 'text-slate-400 hover:text-slate-200'
            "
            @click="metric = item"
          >
            {{ t(item === 'requests' ? 'usage.metricRequests' : 'usage.metricTokens') }}
          </button>
        </div>
      </div>
      <ChartLegend
        :items="legendItems(trafficSpec)"
        :hidden="hidden.traffic"
        @toggle="toggle('traffic', $event)"
        @focus="focus('traffic', $event)"
      />
      <div data-chart="traffic" class="h-72">
        <UsageChart
          v-if="visible.traffic"
          :spec="trafficSpec"
          :hidden="hidden.traffic"
          :focused="focused.traffic"
        />
      </div>
    </figure>
    <figure
      class="flex min-w-0 flex-col rounded-2xl border border-indigo-200/15 bg-[rgba(15,19,38,0.68)] p-4 shadow-[0_8px_32px_-8px_rgba(3,5,15,0.65),inset_0_1px_0_rgba(255,255,255,0.08)] backdrop-blur-xl"
    >
      <figcaption class="mb-2.5 flex items-center gap-2 text-sm font-semibold text-slate-100">
        <span
          class="h-3.5 w-1 rounded-full bg-gradient-to-b from-cyan-400 to-indigo-400"
          aria-hidden="true"
        ></span>
        {{ t('usage.chartOutcomes') }}
      </figcaption>
      <ChartLegend
        :items="legendItems(outcomesSpec)"
        :hidden="hidden.outcomes"
        @toggle="toggle('outcomes', $event)"
        @focus="focus('outcomes', $event)"
      />
      <div data-chart="outcomes" class="min-h-60 flex-1">
        <UsageChart
          v-if="visible.outcomes"
          :spec="outcomesSpec"
          :hidden="hidden.outcomes"
          :focused="focused.outcomes"
        />
      </div>
    </figure>
    <figure
      class="flex min-w-0 flex-col rounded-2xl border border-indigo-200/15 bg-[rgba(15,19,38,0.68)] p-4 shadow-[0_8px_32px_-8px_rgba(3,5,15,0.65),inset_0_1px_0_rgba(255,255,255,0.08)] backdrop-blur-xl"
    >
      <figcaption class="mb-2.5 flex items-center gap-2 text-sm font-semibold text-slate-100">
        <span
          class="h-3.5 w-1 rounded-full bg-gradient-to-b from-indigo-400 to-pink-400"
          aria-hidden="true"
        ></span>
        {{ t('usage.chartLatency') }}
      </figcaption>
      <table class="mb-3 w-full text-xs tabular-nums">
        <thead class="text-slate-400">
          <tr>
            <th scope="col" class="py-1 pr-2 text-left font-medium">
              <span class="sr-only">{{ t('usage.metric') }}</span>
            </th>
            <th
              v-for="column in ['P50', 'P95', 'P99', t('usage.average')]"
              :key="column"
              scope="col"
              class="py-1 pl-2 text-right font-medium"
            >
              {{ column }}
            </th>
          </tr>
        </thead>
        <tbody class="font-mono text-slate-200">
          <tr v-for="row in latencyRows" :key="row.label" class="border-t border-indigo-200/10">
            <th scope="row" class="py-1.5 pr-2 text-left font-sans font-normal text-slate-400">
              <span
                v-tooltip="row.help"
                class="cursor-help underline decoration-indigo-200/25 decoration-dotted underline-offset-4"
                >{{ row.label }}</span
              >
            </th>
            <td
              v-for="(value, index) in row.values"
              :key="index"
              class="py-1.5 pl-2 text-right whitespace-nowrap"
            >
              {{ value === null ? '' : duration(value) }}
            </td>
          </tr>
        </tbody>
      </table>
      <ChartLegend
        :items="legendItems(latencySpec)"
        :hidden="hidden.latency"
        @toggle="toggle('latency', $event)"
        @focus="focus('latency', $event)"
      />
      <div data-chart="latency" class="min-h-60 flex-1">
        <UsageChart
          v-if="visible.latency"
          :spec="latencySpec"
          :hidden="hidden.latency"
          :focused="focused.latency"
        />
      </div>
    </figure>
  </div>
</template>
