<script setup lang="ts">
import {
  computed,
  onMounted,
  onUnmounted,
  ref,
  shallowRef,
  useId,
  useTemplateRef,
  watch,
} from 'vue'
import { PopoverContent, PopoverPortal, PopoverRoot, PopoverTrigger } from 'reka-ui'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import { clearSearchOnEscape } from '@/keyboard'
import type { UsageRecord } from '@/types'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import RecordDrawer from './RecordDrawer.vue'
import { useUsageFormat } from './format'
import { preference } from '@/preference'
import { latencyTone } from './model'

type Column =
  | 'model'
  | 'account'
  | 'api_key'
  | 'channel'
  | 'protocol'
  | 'tokens'
  | 'latency'
  | 'queue'
  | 'attempts'

const props = defineProps<{
  scope: string
  baseQuery: () => URLSearchParams | null
  status: string
  search: string
  total: number
  statusOptions: string[]
  refreshKey: number
  // apiKeys 表示提供 API key 列
  apiKeys: boolean
}>()
const emit = defineEmits<{ 'update:status': [value: string]; 'update:search': [value: string] }>()

const { t, errorText } = useI18n()
const { compact, integer, duration, dateTime, dimensionLabel } = useUsageFormat()
const id = useId()
const pageSizes = [20, 50, 100]
const allColumns: Column[] = [
  'model',
  'account',
  'api_key',
  'channel',
  'protocol',
  'tokens',
  'latency',
  'queue',
  'attempts',
]
const columnLabels: Record<Column, () => string> = {
  model: () => t('usage.dimension.model'),
  account: () => t('usage.dimension.account'),
  api_key: () => t('usage.dimension.api_key'),
  channel: () => t('usage.dimension.channel'),
  protocol: () => t('usage.dimension.protocol'),
  tokens: () => t('usage.tokens'),
  latency: () => `${t('usage.duration')} · ${t('usage.firstEvent')}`,
  queue: () => t('usage.queue'),
  attempts: () => t('usage.attempts'),
}
// secondary 是内容区较窄时收起的列，详情悬窗中仍完整显示
const secondary: Column[] = ['protocol', 'queue']
const secondaryClass = 'hidden @min-[72rem]:table-cell'
const pageSize = preference('usage.pageSize', 20, (value) => pageSizes.includes(value as number))
const visible = preference<Column[]>(
  'usage.columns',
  ['model', 'account', 'api_key', 'channel', 'tokens', 'latency', 'attempts'],
  (value) => Array.isArray(value) && value.every((item) => allColumns.includes(item as Column)),
)
const columns = computed(() => allColumns.filter((item) => item !== 'api_key' || props.apiKeys))
const shownColumns = computed(() => columns.value.filter((item) => visible.value.includes(item)))
// dense 表示显示 API key 列，此时完成时间以外的列收窄内边距、耗时列收窄，宽度让给模型与账户列
const dense = computed(() => shownColumns.value.includes('api_key'))
const cellX = computed(() => (dense.value ? 'px-2.5' : 'px-4'))
// latencyBox 是耗时列文字行与条形的宽度，收窄时文字行至少 6rem、随耗时文字加宽，条形与文字行同宽
const latencyBox = computed(() =>
  dense.value ? { text: 'min-w-24', bar: 'w-full' } : { text: 'w-36', bar: 'w-36' },
)
// nameWidths 是模型与账户两列分到的剩余宽度，内容区不足 66rem 时模型列多分；其他列放不下时各保留 6rem
const nameWidths = computed(() =>
  dense.value
    ? {
        model: 'w-3/5 min-w-24 @min-[66rem]:w-1/2',
        account: 'w-2/5 min-w-24 @min-[66rem]:w-1/2',
      }
    : { model: 'w-1/2 min-w-24', account: 'w-1/2 min-w-24' },
)

const items = shallowRef<UsageRecord[]>([])
const cursors = ref<(string | undefined)[]>([undefined])
const page = ref(0)
const nextCursor = ref<string | undefined>()
const state = ref<'loading' | 'ready' | 'error'>('loading')
const loading = ref(false)
const error = ref('')
const selected = ref<UsageRecord | null>(null)
const searchText = ref(props.search)
let controller: AbortController | undefined
let searchTimer: number | undefined
// lastTarget 记录最近一次发起的翻页或筛选目标，失败重试时按同一目标重新请求
let lastTarget: { page: number; cursors: (string | undefined)[] } = {
  page: 0,
  cursors: [undefined],
}

const filtered = computed(() => props.status !== '' || props.search !== '')

function parameters(cursor?: string): URLSearchParams | null {
  const query = props.baseQuery()
  if (query === null) return null
  if (props.status !== '') query.set('status', props.status)
  if (props.search !== '') query.set('q', props.search)
  if (cursor !== undefined) query.set('cursor', cursor)
  return query
}

// load 读取指定页，请求返回后再更新页码与游标历史；较早发出的请求被取消
async function load(targetPage = page.value, targetCursors = cursors.value): Promise<void> {
  controller?.abort()
  const current = new AbortController()
  controller = current
  lastTarget = { page: targetPage, cursors: targetCursors }
  loading.value = true
  if (items.value.length === 0) state.value = 'loading'
  error.value = ''
  const query = parameters(targetCursors[targetPage])
  if (query === null) {
    loading.value = false
    return
  }
  query.set('limit', String(pageSize.value))
  try {
    const result = await api.usageRecords(query, current.signal)
    if (current.signal.aborted) return
    cursors.value = targetCursors
    page.value = targetPage
    items.value = result.items
    nextCursor.value = result.next_cursor
    state.value = 'ready'
  } catch (reason) {
    if (current.signal.aborted) return
    error.value = errorText(reason)
    state.value = 'error'
  } finally {
    if (controller === current) loading.value = false
  }
}

function restart(): void {
  void load(0, [undefined])
}

// move 前后翻页，请求期间忽略重复点击，返回后再更新页码与游标
function move(step: 1 | -1): void {
  if (loading.value) return
  const targetPage = page.value + step
  if (targetPage < 0) return
  if (step === 1 && nextCursor.value === undefined) return
  const targetCursors =
    step === 1 ? [...cursors.value.slice(0, page.value + 1), nextCursor.value] : cursors.value
  void load(targetPage, targetCursors)
}

watch(() => [props.scope, props.status, props.search, pageSize.value], restart, { immediate: true })
watch(
  () => props.refreshKey,
  () => void load(),
)
watch(
  () => props.search,
  (value) => {
    searchText.value = value
  },
)
watch(searchText, (value) => {
  window.clearTimeout(searchTimer)
  searchTimer = window.setTimeout(() => emit('update:search', value.trim()), 300)
})

// wide 表示宽度放得下表格，由表格外框的容器查询决定；放不下时显示卡片列表，两者只渲染一种
const wide = ref(true)
const root = useTemplateRef<HTMLElement>('root')
const tableBox = useTemplateRef<HTMLElement>('tableBox')
let resizeFrame = 0
const resize = new ResizeObserver(() => {
  if (resizeFrame) return
  resizeFrame = window.requestAnimationFrame(() => {
    resizeFrame = 0
    if (root.value && root.value.clientWidth > 0 && tableBox.value)
      wide.value = getComputedStyle(tableBox.value).display !== 'none'
  })
})
onMounted(() => resize.observe(root.value!))
onUnmounted(() => {
  resize.disconnect()
  if (resizeFrame) {
    window.cancelAnimationFrame(resizeFrame)
    resizeFrame = 0
  }
  controller?.abort()
  window.clearTimeout(searchTimer)
})

function download(): void {
  const query = parameters()
  if (query === null) return
  const link = document.createElement('a')
  link.href = api.usageExportURL(query)
  link.download = ''
  link.click()
}

// toggleColumn 切换列显示并保持 allColumns 的列顺序
function toggleColumn(column: Column, checked: boolean): void {
  visible.value = checked
    ? allColumns.filter((item) => item === column || visible.value.includes(item))
    : visible.value.filter((item) => item !== column)
}

function stateClass(record: UsageRecord): string {
  if (record.state === 'failed')
    return 'bg-rose-500/15 text-rose-300 ring-1 ring-inset ring-rose-400/25'
  if (record.state === 'cancelled')
    return 'bg-slate-500/15 text-slate-300 ring-1 ring-inset ring-slate-400/20'
  if (record.state === 'completed' || record.state === 'tool_calls')
    return 'bg-cyan-500/15 text-cyan-200 ring-1 ring-inset ring-cyan-400/30'
  return 'bg-amber-500/15 text-amber-200 ring-1 ring-inset ring-amber-400/25'
}

// latencyWidth 把耗时映射到 [4, 100] 的条形百分比宽度，3 分钟满格，下限 4% 保证极短请求仍可见
function latencyWidth(milliseconds: number): number {
  return Math.min(100, Math.max(4, (milliseconds / 180_000) * 100))
}
</script>

<template>
  <!-- 不在屏幕内时跳过排版，占位高度按行高估算 -->
  <section
    ref="root"
    class="@container min-w-0 overflow-hidden rounded-2xl border border-indigo-200/15 bg-[rgba(15,19,38,0.68)] shadow-[0_8px_32px_-8px_rgba(3,5,15,0.65),inset_0_1px_0_rgba(255,255,255,0.08)] backdrop-blur-xl [content-visibility:auto]"
    :style="{ containIntrinsicHeight: `auto ${items.length * (wide ? 53 : 91) + 146}px` }"
  >
    <header
      class="flex flex-wrap items-center gap-2 border-b border-indigo-200/15 bg-white/[0.02] px-4 py-3.5"
    >
      <div class="mr-auto min-w-0">
        <h3
          :id="`${id}-title`"
          class="flex items-center gap-2 text-sm font-semibold text-slate-100"
        >
          <span
            class="h-3.5 w-1 rounded-full bg-gradient-to-b from-indigo-400 to-cyan-400"
            aria-hidden="true"
          ></span>
          {{ t('usage.records') }}
        </h3>
        <p v-if="!filtered" class="pl-3 font-mono text-[11px] text-slate-400">
          {{
            t(total === 1 ? 'usage.recordsCountOne' : 'usage.recordsCount').replace(
              '{count}',
              integer(total),
            )
          }}
        </p>
      </div>
      <label class="relative w-full @md:w-auto">
        <span class="sr-only">{{ t('usage.recordsSearch') }}</span>
        <UiIcon
          name="search"
          :size="13"
          class="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-slate-400"
        />
        <input
          v-model="searchText"
          type="search"
          :placeholder="t('usage.recordsSearch')"
          class="w-full rounded-xl border border-indigo-200/20 bg-[rgba(8,10,22,0.82)] py-1.5 pr-2.5 pl-8 text-xs text-slate-100 placeholder:text-slate-500 transition-colors focus:border-cyan-400/70 focus:outline-none @md:w-80"
          @keydown.esc="
            clearSearchOnEscape($event, () => {
              searchText = ''
            })
          "
        />
      </label>
      <UiSelect
        :model-value="status"
        :aria-label="t('usage.dimension.status')"
        class="min-w-40 shrink-0 rounded-xl border border-indigo-200/20 bg-[rgba(8,10,22,0.82)] px-2.5 py-1.5 text-xs text-slate-200"
        @update:model-value="emit('update:status', String($event))"
      >
        <option value="">{{ t('usage.recordsAllStatus') }}</option>
        <option v-for="code in statusOptions" :key="code" :value="code">
          {{ code }}
        </option>
      </UiSelect>
      <PopoverRoot>
        <PopoverTrigger
          class="flex items-center gap-1.5 rounded-xl border border-indigo-200/20 bg-[rgba(8,10,22,0.82)] px-2.5 py-1.5 text-xs text-slate-200 transition-colors hover:border-indigo-300/35 hover:text-white data-[state=open]:border-cyan-400/60"
        >
          <UiIcon name="columns" :size="13" />
          {{ t('usage.columns') }}
        </PopoverTrigger>
        <PopoverPortal>
          <PopoverContent
            align="end"
            :side-offset="6"
            class="ui-popover glass-popover z-[60] w-48 rounded-xl border border-indigo-200/25 bg-[rgba(10,13,26,0.97)] p-2 shadow-[0_20px_50px_-10px_rgba(2,4,14,0.92),inset_0_1px_0_rgba(255,255,255,0.1)] backdrop-blur-2xl"
          >
            <fieldset>
              <legend class="sr-only">{{ t('usage.columns') }}</legend>
              <label
                v-for="column in columns"
                :key="column"
                :for="`${id}-column-${column}`"
                class="flex cursor-pointer items-center gap-2 rounded-lg px-2 py-1.5 text-xs text-slate-200 transition-colors hover:bg-white/[0.08]"
              >
                <input
                  :id="`${id}-column-${column}`"
                  type="checkbox"
                  :checked="visible.includes(column)"
                  @change="toggleColumn(column, ($event.target as HTMLInputElement).checked)"
                />
                {{ columnLabels[column]() }}
              </label>
            </fieldset>
          </PopoverContent>
        </PopoverPortal>
      </PopoverRoot>
      <button
        type="button"
        class="flex items-center gap-1.5 rounded-xl border border-indigo-200/20 bg-[rgba(8,10,22,0.82)] px-2.5 py-1.5 text-xs text-slate-200 transition-colors hover:border-indigo-300/35 hover:bg-indigo-400/10 hover:text-white"
        @click="download"
      >
        <UiIcon name="download" :size="13" />
        {{ t('usage.export') }}
      </button>
    </header>

    <div
      v-if="state === 'error'"
      class="flex items-center gap-3 px-4 py-6 text-sm text-rose-300"
      role="alert"
    >
      <UiIcon name="warning" :size="16" />
      <span class="flex-1">{{ error }}</span>
      <button
        type="button"
        class="rounded-xl border border-rose-400/40 px-3 py-1 text-xs hover:bg-rose-500/20"
        @click="load(lastTarget.page, lastTarget.cursors)"
      >
        {{ t('usage.retry') }}
      </button>
    </div>
    <div v-else-if="state === 'loading'" class="space-y-2 p-4" aria-hidden="true">
      <div
        v-for="index in 6"
        :key="index"
        class="h-8 animate-pulse rounded-lg bg-white/[0.05]"
      ></div>
    </div>
    <div
      v-else-if="items.length === 0"
      class="flex flex-col items-center gap-2 px-4 py-12 text-center text-sm text-slate-400"
    >
      <UiIcon name="empty" :size="28" class="text-slate-600" />
      {{ t('usage.recordsEmpty') }}
    </div>
    <template v-else>
      <div ref="tableBox" class="hidden overflow-x-auto @min-[56rem]:block">
        <table v-if="wide" class="w-full text-left text-xs" :aria-labelledby="`${id}-title`">
          <thead
            class="sticky top-0 z-10 border-b border-indigo-200/15 bg-[rgba(11,14,28,0.96)] align-bottom text-[11px] tracking-wider text-slate-400 uppercase"
          >
            <tr>
              <th scope="col" class="px-4 py-2.5 font-medium whitespace-nowrap">
                {{ t('usage.time') }}
              </th>
              <th scope="col" class="py-2.5 font-medium whitespace-nowrap" :class="cellX">
                {{ t('usage.result') }}
              </th>
              <th
                v-for="column in shownColumns"
                :key="column"
                scope="col"
                class="py-2.5 font-medium break-keep"
                :class="[
                  cellX,
                  ['tokens', 'queue', 'attempts'].includes(column) ? 'text-right' : '',
                  secondary.includes(column) ? secondaryClass : '',
                ]"
              >
                {{ columnLabels[column]() }}
              </th>
            </tr>
          </thead>
          <tbody
            class="transition-opacity duration-150"
            :class="{ 'opacity-50': loading }"
            :aria-busy="loading"
          >
            <tr
              v-for="(record, index) in items"
              :key="index"
              class="cursor-pointer border-t border-indigo-200/10 text-slate-200 transition-colors hover:bg-white/[0.045]"
              :class="record.state === 'failed' ? 'bg-rose-500/[0.07]' : ''"
              @click="selected = record"
            >
              <td class="px-4 py-2.5 whitespace-nowrap">
                <button
                  type="button"
                  class="text-left font-mono text-slate-100 tabular-nums transition-colors hover:text-cyan-300"
                  :aria-label="`${t('usage.openDetail')} ${record.id}`"
                  @click.stop="selected = record"
                >
                  {{ dateTime(record.time, true) }}
                </button>
              </td>
              <td class="py-2.5 whitespace-nowrap" :class="cellX">
                <span
                  class="inline-block rounded-full px-2 py-0.5 text-[11px] font-medium"
                  :class="stateClass(record)"
                  >{{ dimensionLabel('state', record.state) }}</span
                >
                <span class="ml-1.5 font-mono text-slate-400 tabular-nums">{{
                  record.status
                }}</span>
              </td>
              <template v-for="column in shownColumns" :key="column">
                <td
                  v-if="column === 'model'"
                  class="max-w-0 py-2"
                  :class="[cellX, nameWidths.model]"
                >
                  <span v-tooltip="record.model" class="block truncate">{{
                    record.model || '—'
                  }}</span>
                </td>
                <td
                  v-else-if="column === 'account'"
                  class="max-w-0 py-2"
                  :class="[cellX, nameWidths.account]"
                >
                  <span v-tooltip="record.account" class="block truncate">{{
                    record.account || '—'
                  }}</span>
                </td>
                <td v-else-if="column === 'api_key'" class="py-2 whitespace-nowrap" :class="cellX">
                  {{ dimensionLabel('api_key', record.api_key) }}
                </td>
                <td v-else-if="column === 'channel'" class="py-2 whitespace-nowrap" :class="cellX">
                  {{ record.channel ? dimensionLabel('channel', record.channel) : '—' }}
                </td>
                <td
                  v-else-if="column === 'protocol'"
                  class="py-2 whitespace-nowrap"
                  :class="[cellX, secondaryClass]"
                >
                  {{ dimensionLabel('protocol', record.protocol) }}
                </td>
                <td
                  v-else-if="column === 'tokens'"
                  class="py-2.5 text-right font-mono whitespace-nowrap tabular-nums"
                  :class="cellX"
                >
                  <div class="text-slate-100">{{ compact(record.total_tokens) }}</div>
                  <div class="text-[11px] text-slate-400">
                    {{ t('usage.input') }} {{ compact(record.input_tokens) }} ·
                    {{ t('usage.output') }}
                    {{ compact(record.reasoning_tokens + record.reply_tokens) }}
                  </div>
                </td>
                <td v-else-if="column === 'latency'" class="py-2.5" :class="cellX">
                  <div
                    class="flex items-center justify-between gap-2 font-mono whitespace-nowrap tabular-nums"
                    :class="latencyBox.text"
                  >
                    <span class="text-slate-100">{{ duration(record.duration_ms) }}</span>
                    <span
                      v-tooltip="t('usage.firstEventHelp')"
                      class="text-[11px] text-slate-400"
                      >{{ duration(record.first_event_ms) }}</span
                    >
                  </div>
                  <div
                    class="mt-1.5 h-1.5 overflow-hidden rounded-full bg-white/[0.08]"
                    :class="latencyBox.bar"
                  >
                    <div
                      class="h-full rounded-full transition-all duration-300"
                      :class="latencyTone(record.duration_ms, 'duration')"
                      :style="{ width: `${latencyWidth(record.duration_ms)}%` }"
                    ></div>
                  </div>
                </td>
                <td
                  v-else-if="column === 'queue'"
                  class="py-2.5 text-right font-mono tabular-nums"
                  :class="[cellX, secondaryClass]"
                >
                  {{ duration(record.queue_ms) }}
                </td>
                <td
                  v-else-if="column === 'attempts'"
                  class="py-2.5 text-right font-mono tabular-nums"
                  :class="cellX"
                >
                  <span :class="record.attempts.length > 0 ? 'text-amber-300' : 'text-slate-600'">{{
                    record.attempts.length
                  }}</span>
                </td>
              </template>
            </tr>
          </tbody>
        </table>
      </div>
      <ul
        v-if="!wide"
        class="divide-y divide-indigo-200/10 transition-opacity duration-150"
        :class="{ 'opacity-50': loading }"
        :aria-busy="loading"
      >
        <li v-for="(record, index) in items" :key="index">
          <button
            type="button"
            class="w-full px-4 py-3 text-left text-xs transition-colors hover:bg-white/[0.04]"
            :class="record.state === 'failed' ? 'bg-rose-500/[0.07]' : ''"
            :aria-label="`${t('usage.openDetail')} ${record.id}`"
            @click="selected = record"
          >
            <div class="flex items-center gap-2">
              <span
                class="rounded-full px-2 py-0.5 text-[11px] font-medium"
                :class="stateClass(record)"
                >{{ dimensionLabel('state', record.state) }}</span
              >
              <span class="font-mono text-slate-400 tabular-nums">{{ record.status }}</span>
              <span class="ml-auto font-mono text-slate-400 tabular-nums">{{
                dateTime(record.time, true)
              }}</span>
            </div>
            <div
              v-tooltip.overflow="record.model"
              class="mt-1.5 truncate font-medium text-slate-100"
            >
              {{ record.model || '—' }}
            </div>
            <div class="mt-0.5 flex gap-3 font-mono text-slate-400 tabular-nums">
              <span v-tooltip.overflow="record.account" class="truncate font-sans">{{
                record.account || '—'
              }}</span>
              <span class="ml-auto shrink-0"
                >{{ t('usage.duration') }} {{ duration(record.duration_ms) }}</span
              >
              <span class="shrink-0"
                >{{ t('usage.tokens') }} {{ compact(record.total_tokens) }}</span
              >
            </div>
          </button>
        </li>
      </ul>
    </template>

    <footer
      class="flex flex-wrap items-center gap-2 border-t border-indigo-200/15 bg-white/[0.02] px-4 py-2.5 text-xs text-slate-400"
    >
      <UiSelect
        :model-value="pageSize"
        :aria-label="t('usage.pageSize').replace('{count}', String(pageSize))"
        class="w-32 rounded-xl border border-indigo-200/20 bg-[rgba(8,10,22,0.82)] px-2.5 py-1 text-xs text-slate-200"
        @update:model-value="pageSize = Number($event)"
      >
        <option v-for="size in pageSizes" :key="size" :value="size">
          {{ t('usage.pageSize').replace('{count}', String(size)) }}
        </option>
      </UiSelect>
      <div class="ml-auto flex items-center gap-2">
        <span class="font-mono tabular-nums">{{
          t('usage.page').replace('{page}', String(page + 1))
        }}</span>
        <button
          type="button"
          class="flex items-center gap-1 rounded-xl border border-indigo-200/20 bg-white/[0.03] px-2.5 py-1 text-slate-200 transition-colors hover:bg-indigo-400/15 hover:text-white disabled:opacity-40"
          :disabled="loading || page === 0"
          @click="move(-1)"
        >
          <UiIcon name="chevronLeft" :size="12" />{{ t('usage.previousPage') }}
        </button>
        <button
          type="button"
          class="flex items-center gap-1 rounded-xl border border-indigo-200/20 bg-white/[0.03] px-2.5 py-1 text-slate-200 transition-colors hover:bg-indigo-400/15 hover:text-white disabled:opacity-40"
          :disabled="loading || nextCursor === undefined"
          @click="move(1)"
        >
          {{ t('usage.nextPage') }}<UiIcon name="chevronRight" :size="12" />
        </button>
      </div>
    </footer>
    <RecordDrawer :record="selected" @close="selected = null" />
  </section>
</template>
