<script setup lang="ts">
import { computed, ref, shallowRef, useId, useTemplateRef, watch } from 'vue'
import { useI18n } from '@/i18n'
import { useRevealCurrent } from '@/navScroll'
import { usePaged } from '@/paging'
import type { UsageDimension, UsagePair, UsageReport, UsageStats } from '@/types'
import DisclosureChevron from '../DisclosureChevron.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'
import UiPager from '../UiPager.vue'
import UsageAgo from './UsageAgo.vue'
import { useUsageFormat } from './format'
import { preference } from '@/preference'
import { rateTone, successRate, upstreamRate } from './model'

type Tab = UsageDimension | 'status'
type SortKey =
  | 'key'
  | 'requests'
  | 'rate'
  | 'upstream'
  | 'upstreamRate'
  | 'searches'
  | 'tokens'
  | 'p50'
  | 'p95'
  | 'first'
  | 'last'
type Row = UsageReport['groups'][Tab][number]

type Breakdown = 'account' | 'model'
type Pairs = UsagePair[]

const props = defineProps<{
  report: UsageReport
  loadPairs: (dimension: Breakdown, key: string) => Promise<Pairs>
  // apiKeys 表示列出 API key 标签页
  apiKeys: boolean
}>()
const emit = defineEmits<{
  filter: [dimension: UsageDimension, key: string]
  status: [code: string]
}>()

const { t, errorText } = useI18n()
const { compact, integer, duration, percent, dimensionLabel } = useUsageFormat()
const id = useId()
const allTabs: Tab[] = ['account', 'model', 'channel', 'protocol', 'state', 'api_key', 'status']
const tabs = computed(() => allTabs.filter((item) => item !== 'api_key' || props.apiKeys))
const chosen = preference<Tab>('usage.rankingTab', 'account', (value) =>
  allTabs.includes(value as Tab),
)
// tab 是显示的标签页，记住的 API key 标签页不可用时显示账户
const tab = computed<Tab>({
  get: () => (tabs.value.includes(chosen.value) ? chosen.value : 'account'),
  set: (value) => (chosen.value = value),
})
useRevealCurrent(useTemplateRef<HTMLElement>('tabList'), tab)
const sort = ref<{ key: SortKey; descending: boolean }>({ key: 'requests', descending: true })
const expanded = ref(new Set<string>())
// shown 是显示组合明细的行：展开的行与正在收起的行，收起过渡结束后移除
const shown = ref(new Set<string>())
watch(tab, () => {
  expanded.value = new Set()
  shown.value = new Set()
})

// Column 是一列：label 是一行放得下的列名，name 是它的完整说法，help 是列的说明
interface Column {
  key: SortKey
  label: () => string
  numeric: boolean
  name?: () => string
  help?: () => string
}
const allColumns: Column[] = [
  { key: 'key', label: () => t(`usage.dimension.${tab.value}`), numeric: false },
  { key: 'requests', label: () => t('usage.requests'), numeric: true },
  {
    key: 'rate',
    label: () => t('usage.column.rate'),
    numeric: true,
    name: () => t('usage.successRate'),
  },
  {
    key: 'upstream',
    label: () => t('usage.upstreamCalls'),
    numeric: true,
    help: () => t('usage.upstreamCallsHelp'),
  },
  {
    key: 'upstreamRate',
    label: () => t('usage.upstreamRate'),
    numeric: true,
    help: () => t('usage.upstreamRateHelp'),
  },
  {
    key: 'searches',
    label: () => t('usage.searches'),
    numeric: true,
    help: () => t('usage.searchesHelp'),
  },
  { key: 'tokens', label: () => t('usage.tokens'), numeric: true },
  { key: 'p50', label: () => `${t('usage.duration')} P50`, numeric: true },
  {
    key: 'p95',
    label: () => t('usage.column.p95'),
    numeric: true,
    name: () => `${t('usage.duration')} P95`,
  },
  {
    key: 'first',
    label: () => t('usage.column.firstEvent'),
    numeric: true,
    name: () => `${t('usage.firstEvent')} P95`,
  },
  {
    key: 'last',
    label: () => t('usage.column.last'),
    numeric: true,
    name: () => t('usage.lastRequest'),
  },
]

// columnTip 是列名的悬停说明：列的说明，或与列名不同的完整说法
function columnTip(column: Column): string | undefined {
  const name = column.name?.()
  return column.help?.() ?? (name === column.label() ? undefined : name)
}

function sortValue(row: Row, column: SortKey): number | string {
  switch (column) {
    case 'key':
      return dimensionLabel(tab.value, row.key).toLowerCase()
    case 'requests':
      return row.requests
    case 'rate':
      return successRate(row) ?? -1
    case 'upstream':
      return row.upstream?.calls ?? 0
    case 'upstreamRate':
      return upstreamRate(row.upstream) ?? -1
    case 'searches':
      return row.searches
    case 'tokens':
      return row.total_tokens
    case 'p50':
      return row.duration.p50_ms
    case 'p95':
      return row.duration.p95_ms
    case 'first':
      return row.first_event.p95_ms
    case 'last':
      return row.last_at ? new Date(row.last_at).getTime() : 0
  }
}

const rows = computed(() => {
  const { key, descending } = sort.value
  return [...props.report.groups[tab.value]].sort((a, b) => {
    const left = sortValue(a, key)
    const right = sortValue(b, key)
    const order = left < right ? -1 : left > right ? 1 : 0
    return descending ? -order : order
  })
})

const { page, pages, paged: pagedRows } = usePaged(rows, 50)
watch([tab, sort], () => (page.value = 1))

const breakdown = computed<Breakdown | null>(() =>
  tab.value === 'account' || tab.value === 'model' ? tab.value : null,
)
// columns 是当前标签页的列，上游调用两列只在账户与模型标签页显示
const columns = computed(() =>
  allColumns.filter(
    (column) =>
      breakdown.value !== null || (column.key !== 'upstream' && column.key !== 'upstreamRate'),
  ),
)
watch(columns, (value) => {
  if (!value.some((column) => column.key === sort.value.key))
    sort.value = { key: 'requests', descending: true }
})
// pairs 保存已展开行按需读取的组合明细或读取失败的原因，键为维度与行取值
const pairs = shallowRef(new Map<string, Pairs | string>())

// fetchPairs 读取一行在当前范围与筛选下的组合明细，报告已更新时丢弃结果
async function fetchPairs(dimension: Breakdown, key: string): Promise<void> {
  const report = props.report
  const result = await props.loadPairs(dimension, key).catch((reason: unknown) => errorText(reason))
  if (props.report === report) pairs.value = new Map(pairs.value).set(`${dimension}:${key}`, result)
}

// 报告更新后重新读取仍展开的行，新明细到达前保留旧明细，其余行的明细在下次展开时读取
watch(
  () => props.report,
  () => {
    const dimension = breakdown.value
    const open = new Set([...expanded.value].map((key) => `${dimension}:${key}`))
    pairs.value = new Map([...pairs.value].filter(([name]) => open.has(name)))
    if (dimension !== null) for (const key of expanded.value) void fetchPairs(dimension, key)
  },
)

const details = computed(() => {
  const result = new Map<
    string,
    { note: string | null; rows: { key: string; label: string; stats: UsageStats }[] }
  >()
  const dimension = breakdown.value
  if (dimension === null) return result
  const other = dimension === 'account' ? 'model' : 'account'
  for (const key of shown.value) {
    const list = pairs.value.get(`${dimension}:${key}`)
    if (list === undefined || typeof list === 'string') {
      result.set(key, { note: list ?? t('common.loading'), rows: [] })
      continue
    }
    const rows = list
      .filter((pair) => pair[dimension] === key)
      .map((pair) => ({ key: pair[other], label: dimensionLabel(other, pair[other]), stats: pair }))
    result.set(key, { note: null, rows })
  }
  return result
})

function toggleSort(key: SortKey): void {
  sort.value =
    sort.value.key === key
      ? { key, descending: !sort.value.descending }
      : { key, descending: key !== 'key' }
}

function toggleRow(key: string): void {
  const next = new Set(expanded.value)
  if (next.has(key)) next.delete(key)
  else {
    next.add(key)
    shown.value = new Set(shown.value).add(key)
    if (!pairs.value.has(`${breakdown.value}:${key}`)) void fetchPairs(breakdown.value!, key)
  }
  expanded.value = next
}

function hideRow(key: string): void {
  if (expanded.value.has(key) || !shown.value.has(key)) return
  const next = new Set(shown.value)
  next.delete(key)
  shown.value = next
}

function selectTabByKey(current: Tab, step: 1 | -1): void {
  const list = tabs.value
  const next = list[(list.indexOf(current) + step + list.length) % list.length]!
  tab.value = next
  document.getElementById(`${id}-tab-${next}`)?.focus()
}

function applyFilter(key: string): void {
  if (tab.value === 'status') emit('status', key)
  else emit('filter', tab.value, key)
}

const total = computed(() => props.report.totals.requests)

// childCells 是组合明细行在各数值列中的文字与颜色，最后请求列由 UsageAgo 显示相对时间
function childCells(stats: UsageStats): { key: string; text: string; tone?: string }[] {
  return [
    { key: 'requests', text: integer(stats.requests) },
    { key: 'rate', text: percent(successRate(stats)), tone: rateTone(successRate(stats)) },
    { key: 'upstream', text: '—' },
    { key: 'upstreamRate', text: '—' },
    { key: 'searches', text: integer(stats.searches) },
    { key: 'tokens', text: compact(stats.total_tokens) },
    { key: 'p50', text: duration(stats.duration.p50_ms) },
    { key: 'p95', text: duration(stats.duration.p95_ms) },
    { key: 'first', text: duration(stats.first_event.p95_ms) },
    { key: 'last', text: '—' },
  ]
}
</script>

<template>
  <!-- 不在屏幕内时跳过排版，占位高度按行高估算 -->
  <section
    class="min-w-0 overflow-hidden rounded-2xl border border-indigo-200/15 bg-[rgba(15,19,38,0.68)] shadow-[0_8px_32px_-8px_rgba(3,5,15,0.65),inset_0_1px_0_rgba(255,255,255,0.08)] backdrop-blur-xl [content-visibility:auto]"
    :style="{ containIntrinsicHeight: `auto ${pagedRows.length * 43 + 119}px` }"
  >
    <header
      class="flex flex-wrap items-center gap-3 border-b border-indigo-200/15 bg-white/[0.02] px-4 pt-3.5"
    >
      <h3 class="mr-auto flex items-center gap-2 pb-3 text-sm font-semibold text-slate-100">
        <span
          class="h-3.5 w-1 rounded-full bg-gradient-to-b from-indigo-400 to-cyan-400"
          aria-hidden="true"
        ></span>
        {{ t('usage.ranking') }}
      </h3>
      <div
        ref="tabList"
        role="tablist"
        :aria-label="t('usage.ranking')"
        class="flex gap-1 overflow-x-auto"
      >
        <button
          v-for="item in tabs"
          :id="`${id}-tab-${item}`"
          :key="item"
          type="button"
          role="tab"
          :aria-selected="tab === item"
          :aria-controls="`${id}-panel`"
          :tabindex="tab === item ? 0 : -1"
          class="border-b-2 px-3 pb-2.5 text-xs font-medium whitespace-nowrap transition-all duration-200"
          :class="
            tab === item
              ? 'border-cyan-400 text-cyan-200'
              : 'border-transparent text-slate-400 hover:text-slate-200'
          "
          @click="tab = item"
          @keydown.right.prevent="selectTabByKey(item, 1)"
          @keydown.left.prevent="selectTabByKey(item, -1)"
        >
          {{ t(`usage.dimension.${item}`) }}
          <span class="ml-1 font-mono text-slate-500 tabular-nums">{{
            report.groups[item].length
          }}</span>
        </button>
      </div>
    </header>
    <div
      :id="`${id}-panel`"
      role="tabpanel"
      :aria-labelledby="`${id}-tab-${tab}`"
      class="relative overflow-x-auto"
    >
      <table
        class="w-full text-left text-xs whitespace-nowrap"
        :class="breakdown !== null ? 'min-w-[67rem]' : 'min-w-[60rem]'"
      >
        <thead
          class="sticky top-0 z-10 border-b border-indigo-200/15 bg-[rgba(11,14,28,0.96)] text-[11px] tracking-wider text-slate-400 uppercase"
        >
          <tr>
            <th
              v-for="column in columns"
              :key="column.key"
              scope="col"
              class="py-2.5 font-medium"
              :class="column.numeric ? 'px-1.5 text-right' : 'px-4'"
              :aria-sort="
                sort.key === column.key ? (sort.descending ? 'descending' : 'ascending') : 'none'
              "
            >
              <button
                v-tooltip="columnTip(column)"
                type="button"
                class="inline-flex items-center gap-1 text-right transition-colors hover:text-cyan-200"
                :class="sort.key === column.key ? 'text-cyan-200' : ''"
                @click="toggleSort(column.key)"
              >
                {{ column.label() }}
                <UiIcon
                  v-if="sort.key === column.key"
                  name="chevronDown"
                  :size="11"
                  :class="sort.descending ? '' : 'rotate-180'"
                />
              </button>
            </th>
            <th scope="col" class="w-10 px-2">
              <span class="sr-only">{{ t('usage.onlyThis') }}</span>
            </th>
          </tr>
        </thead>
        <tbody>
          <template v-for="row in pagedRows" :key="row.key">
            <tr
              class="border-t border-indigo-200/10 text-slate-200 transition-colors hover:bg-white/[0.045]"
              :class="{ 'cursor-pointer': breakdown !== null }"
              @click="breakdown !== null && toggleRow(row.key)"
            >
              <th scope="row" class="w-[30%] max-w-0 min-w-52 px-4 py-2.5 font-normal">
                <div class="flex items-center gap-1.5">
                  <button
                    v-if="breakdown !== null"
                    type="button"
                    class="flex size-4 shrink-0 items-center justify-center rounded text-slate-400 transition-colors hover:bg-white/10 hover:text-white"
                    :aria-expanded="expanded.has(row.key)"
                    :aria-label="
                      expanded.has(row.key) ? t('usage.hideBreakdown') : t('usage.showBreakdown')
                    "
                    @click.stop="toggleRow(row.key)"
                  >
                    <DisclosureChevron :open="expanded.has(row.key)"
                      ><UiIcon name="chevronRight" :size="12"
                    /></DisclosureChevron>
                  </button>
                  <span v-else class="w-4 shrink-0"></span>
                  <div class="min-w-0 flex-1">
                    <span
                      v-tooltip="dimensionLabel(tab, row.key)"
                      class="block truncate font-medium text-slate-100"
                      >{{ dimensionLabel(tab, row.key) }}</span
                    >
                    <div class="mt-1.5 h-1.5 overflow-hidden rounded-full bg-white/[0.07]">
                      <div
                        class="h-full rounded-full bg-gradient-to-r from-indigo-400 to-cyan-400 transition-all duration-300"
                        :style="{ width: `${Math.max((row.requests / total) * 100, 1)}%` }"
                      ></div>
                    </div>
                  </div>
                </div>
              </th>
              <td class="px-1.5 py-2.5 text-right font-mono tabular-nums">
                {{ integer(row.requests) }}
                <span class="ml-1 text-slate-400">{{ percent(row.requests / total, 0) }}</span>
              </td>
              <td
                class="px-1.5 py-2.5 text-right font-mono tabular-nums"
                :class="rateTone(successRate(row))"
              >
                {{ percent(successRate(row)) }}
              </td>
              <template v-if="breakdown !== null">
                <td class="px-1.5 py-2.5 text-right font-mono tabular-nums">
                  {{ integer(row.upstream?.calls ?? 0) }}
                </td>
                <td
                  class="px-1.5 py-2.5 text-right font-mono tabular-nums"
                  :class="rateTone(upstreamRate(row.upstream))"
                >
                  {{ percent(upstreamRate(row.upstream)) }}
                </td>
              </template>
              <td class="px-1.5 py-2.5 text-right font-mono tabular-nums">
                {{ integer(row.searches) }}
              </td>
              <td class="px-1.5 py-2.5 text-right font-mono tabular-nums">
                {{ compact(row.total_tokens) }}
              </td>
              <td class="px-1.5 py-2.5 text-right font-mono tabular-nums">
                {{ duration(row.duration.p50_ms) }}
              </td>
              <td class="px-1.5 py-2.5 text-right font-mono tabular-nums">
                {{ duration(row.duration.p95_ms) }}
              </td>
              <td class="px-1.5 py-2.5 text-right font-mono tabular-nums">
                {{ duration(row.first_event.p95_ms) }}
              </td>
              <td class="px-1.5 py-2.5 text-right font-mono text-slate-400">
                <UsageAgo v-if="row.last_at" :at="row.last_at" /><template v-else>—</template>
              </td>
              <td class="px-2 py-2.5 text-right">
                <button
                  v-tooltip="t('usage.onlyThis')"
                  type="button"
                  class="rounded-lg p-1.5 text-slate-400 transition-colors hover:bg-indigo-400/15 hover:text-cyan-200"
                  :aria-label="`${t('usage.onlyThis')}: ${dimensionLabel(tab, row.key)}`"
                  @click.stop="applyFilter(row.key)"
                >
                  <UiIcon name="filter" :size="13" />
                </button>
              </td>
            </tr>
            <template v-if="details.has(row.key)">
              <tr
                v-if="details.get(row.key)!.note !== null"
                class="bg-[rgba(7,9,20,0.6)] text-slate-400"
              >
                <td :colspan="columns.length + 1" class="p-0">
                  <UiCollapse :open="expanded.has(row.key)" @closed="hideRow(row.key)">
                    <div class="py-1.5 pr-4 pl-11">{{ details.get(row.key)!.note }}</div>
                  </UiCollapse>
                </td>
              </tr>
              <tr
                v-for="child in details.get(row.key)!.rows"
                :key="`${row.key}/${child.key}`"
                class="bg-[rgba(7,9,20,0.6)] text-slate-300"
              >
                <th scope="row" class="w-[30%] max-w-0 min-w-52 p-0 font-normal">
                  <UiCollapse :open="expanded.has(row.key)" @closed="hideRow(row.key)">
                    <span v-tooltip="child.label" class="block truncate py-1.5 pr-4 pl-11">{{
                      child.label
                    }}</span>
                  </UiCollapse>
                </th>
                <td v-for="cell in childCells(child.stats)" :key="cell.key" class="p-0">
                  <UiCollapse :open="expanded.has(row.key)">
                    <div class="px-1.5 py-1.5 text-right font-mono tabular-nums" :class="cell.tone">
                      <UsageAgo
                        v-if="cell.key === 'last' && child.stats.last_at"
                        :at="child.stats.last_at"
                      />
                      <template v-else>{{ cell.text }}</template>
                    </div>
                  </UiCollapse>
                </td>
                <td></td>
              </tr>
            </template>
          </template>
        </tbody>
      </table>
    </div>
    <UiPager v-model="page" :pages="pages" />
  </section>
</template>
