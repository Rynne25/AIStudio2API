<script setup lang="ts">
import { CalendarDate, Time } from '@internationalized/date'
import { computed, ref, shallowRef } from 'vue'
import {
  PopoverContent,
  PopoverPortal,
  PopoverRoot,
  PopoverTrigger,
  RangeCalendarCell,
  RangeCalendarCellTrigger,
  RangeCalendarGrid,
  RangeCalendarGridBody,
  RangeCalendarGridHead,
  RangeCalendarGridRow,
  RangeCalendarHeadCell,
  RangeCalendarHeader,
  RangeCalendarHeading,
  RangeCalendarNext,
  RangeCalendarPrev,
  RangeCalendarRoot,
  TimeFieldInput,
  TimeFieldRoot,
  type DateRange,
  type DateValue,
  type TimeValue,
} from 'reka-ui'
import { useI18n } from '@/i18n'
import UiIcon from '../UiIcon.vue'
import { useUsageFormat } from './format'
import {
  calendarPresets,
  liveRange,
  quotaDayStart,
  relativePresets,
  retention,
  validRange,
  type RangePreset,
} from './model'

interface DaySlotState {
  today: boolean
  selected: boolean
  selectionStart: boolean
  selectionEnd: boolean
  highlighted: boolean
  highlightedStart: boolean
  highlightedEnd: boolean
  outsideView: boolean
}

const props = defineProps<{
  range: RangePreset
  resolved: { from: Date; to: Date } | null
}>()
const emit = defineEmits<{ apply: [range: RangePreset, from: string, to: string] }>()

const { t, locale } = useI18n()
const { dateTime } = useUsageFormat()
const open = ref(false)
const now = ref(new Date())
const timeEdited = ref(false)

function toCalendarDate(date: Date): CalendarDate {
  return new CalendarDate(date.getFullYear(), date.getMonth() + 1, date.getDate())
}

function toTime(date: Date): Time {
  return new Time(date.getHours(), date.getMinutes())
}

function combineLocal(date: DateValue, time: TimeValue): Date {
  return new Date(date.year, date.month - 1, date.day, time.hour, time.minute)
}

function formatIsoDate(date: DateValue): string {
  const pad = (value: number): string => String(value).padStart(2, '0')
  return `${date.year}-${pad(date.month)}-${pad(date.day)}`
}

const selectedDates = shallowRef<DateRange>({ start: undefined, end: undefined })
const calendarMonth = shallowRef<DateValue>(toCalendarDate(now.value))
const startTime = shallowRef<TimeValue | null>(null)
const endTime = shallowRef<TimeValue | null>(null)

const summary = computed(() =>
  props.resolved === null
    ? ''
    : `${dateTime(props.resolved.from)} – ${dateTime(props.resolved.to)}`,
)

function localClock(date: Date): string {
  const pad = (value: number): string => String(value).padStart(2, '0')
  return `${pad(date.getHours())}:${pad(date.getMinutes())}`
}

const quotaStart = computed(() =>
  localClock(
    props.range === 'quotaDay' && props.resolved !== null
      ? props.resolved.from
      : quotaDayStart(
          liveRange(props.range) && props.resolved !== null ? props.resolved.to : now.value,
        ),
  ),
)

function presetLabel(preset: RangePreset): string {
  if (preset === 'quotaDay') return t('usage.range.quotaDay').replace('{time}', quotaStart.value)
  return t(`usage.range.${preset}`)
}

// weekdayFormat 为中文提供单字星期表头，其余语言使用简写以区分重名星期
const weekdayFormat = computed<'narrow' | 'short'>(() =>
  locale.value.startsWith('zh') ? 'narrow' : 'short',
)

const presetGroups = [
  { label: 'usage.rangeRecent' as const, items: relativePresets },
  { label: 'usage.rangeCalendar' as const, items: calendarPresets },
]

// retentionFloor 是按分钟对齐的 90 天保留起点，与近 90 天预设保持一致
const retentionFloor = computed(() => Math.floor(now.value.getTime() / 60_000) * 60_000 - retention)
const retentionDayNum = computed(() => {
  const d = new Date(retentionFloor.value)
  return d.getFullYear() * 10_000 + (d.getMonth() + 1) * 100 + d.getDate()
})

function isBeforeRetentionDay(day: DateValue): boolean {
  return day.year * 10_000 + day.month * 100 + day.day < retentionDayNum.value
}

const selectingEnd = computed(
  () => selectedDates.value.start !== undefined && selectedDates.value.end === undefined,
)

const draftRange = computed<{ from: Date; to: Date } | null>(() => {
  const { start, end } = selectedDates.value
  if (start === undefined || end === undefined) return null
  if (startTime.value === null || endTime.value === null) return null
  return {
    from: combineLocal(start, startTime.value),
    to: combineLocal(end, endTime.value),
  }
})

const customError = computed(() => {
  const draft = draftRange.value
  if (draft === null) return ''
  const error = validRange(draft.from, draft.to)
  if (error === 'usage.rangeInvalid') return t(error)
  if (draft.from.getTime() < retentionFloor.value) return t('usage.rangeRetention')
  return error === '' ? '' : t(error)
})

const canApply = computed(() => draftRange.value !== null && customError.value === '')

function prepare(value: boolean): void {
  open.value = value
  if (!value) return
  now.value = new Date()
  const range = props.resolved ?? {
    from: new Date(now.value.getTime() - 86_400_000),
    to: now.value,
  }
  selectedDates.value = {
    start: toCalendarDate(range.from),
    end: toCalendarDate(range.to),
  }
  calendarMonth.value = toCalendarDate(range.to)
  startTime.value = toTime(range.from)
  endTime.value = toTime(range.to)
  timeEdited.value = false
}

// updateDates 同步日历选区；未手动修改时间且起止时刻相同时，单日选区默认覆盖全天
function updateDates(value: DateRange): void {
  selectedDates.value = value
  if (
    !timeEdited.value &&
    value.start !== undefined &&
    value.end !== undefined &&
    value.start.compare(value.end) === 0 &&
    startTime.value !== null &&
    endTime.value !== null &&
    startTime.value.hour === endTime.value.hour &&
    startTime.value.minute === endTime.value.minute
  ) {
    startTime.value = new Time(0, 0)
    endTime.value = new Time(23, 59)
  }
}

function updateStartTime(value: TimeValue | undefined): void {
  timeEdited.value = true
  startTime.value = value ?? null
}

function updateEndTime(value: TimeValue | undefined): void {
  timeEdited.value = true
  endTime.value = value ?? null
}

function focusMonth(date: DateValue): void {
  calendarMonth.value = date.copy()
}

function dayClasses(day: DateValue, state: DaySlotState): string[] {
  const classes: string[] = []
  const endpoint = state.selectionStart || state.selectionEnd
  const previewEdge =
    !endpoint && state.highlighted && (state.highlightedStart || state.highlightedEnd)
  const inBand = !endpoint && !previewEdge && (state.selected || state.highlighted)

  if (endpoint) {
    classes.push(
      'bg-gradient-to-br',
      'from-indigo-500',
      'to-cyan-500',
      'font-semibold',
      'text-slate-950',
      'shadow-[0_0_12px_rgba(34,211,238,0.45)]',
    )
    if (state.selectionStart && state.selectionEnd) {
      classes.push('rounded-lg')
    } else if (state.selectionStart) {
      if (
        selectingEnd.value &&
        (!state.highlighted || (state.highlightedStart && state.highlightedEnd))
      )
        classes.push('rounded-lg')
      else if (selectingEnd.value && state.highlightedEnd) classes.push('rounded-r-lg')
      else classes.push('rounded-l-lg')
    } else {
      classes.push('rounded-r-lg')
    }
  } else if (previewEdge) {
    classes.push('bg-indigo-500/30', 'text-cyan-200', 'ring-1', 'ring-inset', 'ring-cyan-400/60')
    classes.push(state.highlightedStart ? 'rounded-l-lg' : 'rounded-r-lg')
  } else if (inBand) {
    classes.push('rounded-none', 'bg-indigo-500/20', 'text-indigo-200', 'hover:bg-indigo-500/30')
  } else {
    classes.push('rounded-lg', 'text-slate-200', 'hover:bg-white/10', 'hover:text-white')
  }

  if (state.outsideView) classes.push('opacity-40')
  else if (!endpoint && !inBand && !previewEdge && isBeforeRetentionDay(day))
    classes.push('opacity-45')

  if (state.today) {
    classes.push(
      'relative',
      'after:pointer-events-none',
      'after:absolute',
      'after:bottom-[2px]',
      'after:left-1/2',
      'after:h-[3px]',
      'after:w-[3px]',
      'after:-translate-x-1/2',
      'after:rounded-full',
      endpoint ? 'after:bg-current' : 'after:bg-cyan-400',
    )
  }

  return classes
}

function choose(range: RangePreset): void {
  emit('apply', range, '', '')
  open.value = false
}

function applyCustom(): void {
  const draft = draftRange.value
  if (draft === null || customError.value !== '') return
  emit('apply', 'custom', draft.from.toISOString(), draft.to.toISOString())
  open.value = false
}
</script>

<template>
  <PopoverRoot :open="open" @update:open="prepare">
    <PopoverTrigger
      class="flex min-w-0 items-center gap-2 rounded-xl border border-indigo-200/20 bg-[rgba(13,17,34,0.82)] px-3 py-1.5 text-left text-sm text-slate-100 shadow-[inset_0_1px_0_rgba(255,255,255,0.06)] transition-all duration-200 hover:border-indigo-300/35 hover:bg-[rgba(20,25,48,0.88)] data-[state=open]:border-cyan-400/60 data-[state=open]:shadow-[0_0_0_1px_rgba(34,211,238,0.2)]"
      :aria-label="`${t('usage.range')}: ${presetLabel(range)} ${summary}`"
    >
      <UiIcon name="calendar" :size="14" class="text-cyan-300/80" />
      <span class="font-medium whitespace-nowrap">{{ presetLabel(range) }}</span>
      <span
        v-tooltip.overflow="summary"
        class="hidden truncate font-mono text-xs text-slate-400 tabular-nums sm:inline"
        >{{ summary }}</span
      >
      <UiIcon name="chevronDown" :size="12" class="text-slate-400" />
    </PopoverTrigger>
    <PopoverPortal>
      <PopoverContent
        align="start"
        :side-offset="8"
        :collision-padding="12"
        class="ui-popover glass-popover z-[60] max-h-(--reka-popover-content-available-height) w-[min(36rem,calc(100vw-24px))] overflow-y-auto rounded-2xl border border-indigo-200/25 bg-[rgba(10,13,26,0.97)] p-4 text-sm shadow-[0_24px_60px_-12px_rgba(2,4,14,0.92),inset_0_1px_0_rgba(255,255,255,0.1)] backdrop-blur-2xl"
      >
        <div class="grid gap-4 sm:grid-cols-[1fr_1.1fr]">
          <div class="space-y-3">
            <section v-for="group in presetGroups" :key="group.label">
              <h4 class="mb-1.5 text-[11px] font-medium tracking-wider text-slate-400 uppercase">
                {{ t(group.label) }}
              </h4>
              <div class="grid grid-cols-2 gap-1.5">
                <button
                  v-for="item in group.items"
                  :key="item"
                  v-tooltip="item === 'quotaDay' ? t('usage.range.quotaDayHelp') : undefined"
                  type="button"
                  :aria-pressed="range === item"
                  class="rounded-xl border px-2.5 py-1.5 text-left text-xs transition-all duration-150"
                  :class="
                    range === item
                      ? 'border-cyan-400/40 bg-gradient-to-r from-indigo-500/30 to-cyan-500/20 font-medium text-cyan-200 shadow-[inset_0_1px_0_rgba(255,255,255,0.1)]'
                      : 'border-transparent bg-white/[0.03] text-slate-300 hover:border-indigo-200/20 hover:bg-white/[0.08] hover:text-white'
                  "
                  @click="choose(item)"
                >
                  {{ presetLabel(item) }}
                </button>
              </div>
            </section>
          </div>
          <form class="space-y-2.5 border-line sm:border-l sm:pl-4" @submit.prevent="applyCustom">
            <h4 class="text-xs font-medium tracking-wide text-gray-500 uppercase">
              {{ t('usage.rangeCustom') }}
            </h4>
            <RangeCalendarRoot
              v-slot="{ grid, weekDays }"
              :model-value="selectedDates"
              :placeholder="calendarMonth"
              :locale="locale"
              :weekday-format="weekdayFormat"
              :calendar-label="t('usage.rangeCustom')"
              :fixed-weeks="true"
              :prevent-deselect="true"
              class="select-none"
              @update:model-value="updateDates"
              @update:placeholder="(value) => (calendarMonth = value)"
            >
              <RangeCalendarHeader class="mb-1.5 flex items-center justify-between">
                <RangeCalendarPrev
                  v-tooltip="t('usage.rangePrevMonth')"
                  :aria-label="t('usage.rangePrevMonth')"
                  class="inline-flex h-7 w-7 items-center justify-center rounded-md text-gray-400 transition-colors hover:bg-raised hover:text-white disabled:opacity-40"
                >
                  <UiIcon name="chevronLeft" :size="14" />
                </RangeCalendarPrev>
                <RangeCalendarHeading class="text-xs font-medium text-gray-200 tabular-nums" />
                <RangeCalendarNext
                  v-tooltip="t('usage.rangeNextMonth')"
                  :aria-label="t('usage.rangeNextMonth')"
                  class="inline-flex h-7 w-7 items-center justify-center rounded-md text-gray-400 transition-colors hover:bg-raised hover:text-white disabled:opacity-40"
                >
                  <UiIcon name="chevronRight" :size="14" />
                </RangeCalendarNext>
              </RangeCalendarHeader>
              <RangeCalendarGrid
                v-for="month in grid"
                :key="month.value.toString()"
                class="w-full table-fixed border-collapse"
              >
                <RangeCalendarGridHead>
                  <RangeCalendarGridRow>
                    <RangeCalendarHeadCell
                      v-for="day in weekDays"
                      :key="day"
                      class="pb-1 text-center text-xs font-normal text-gray-500"
                    >
                      {{ day }}
                    </RangeCalendarHeadCell>
                  </RangeCalendarGridRow>
                </RangeCalendarGridHead>
                <RangeCalendarGridBody>
                  <RangeCalendarGridRow v-for="(weekDates, rowIndex) in month.rows" :key="rowIndex">
                    <RangeCalendarCell
                      v-for="day in weekDates"
                      :key="day.toString()"
                      :date="day"
                      class="p-0 py-0.5 text-center"
                    >
                      <RangeCalendarCellTrigger
                        v-slot="slotProps"
                        :day="day"
                        :month="month.value"
                        class="block w-full cursor-pointer rounded-md"
                      >
                        <span
                          class="flex h-7 w-full items-center justify-center text-xs tabular-nums transition-colors"
                          :class="dayClasses(day, slotProps)"
                        >
                          {{ slotProps.dayValue }}
                        </span>
                      </RangeCalendarCellTrigger>
                    </RangeCalendarCell>
                  </RangeCalendarGridRow>
                </RangeCalendarGridBody>
              </RangeCalendarGrid>
            </RangeCalendarRoot>
            <div
              class="grid grid-cols-[auto_1fr_auto] items-center gap-x-2 gap-y-1.5 border-t border-line pt-2.5"
            >
              <label for="usage-range-start-time" class="text-xs text-gray-400">
                {{ t('usage.rangeStart') }}
              </label>
              <button
                v-if="selectedDates.start"
                type="button"
                class="justify-self-start rounded px-1.5 py-0.5 text-xs text-gray-200 tabular-nums transition-colors hover:bg-raised hover:text-white"
                @click="focusMonth(selectedDates.start)"
              >
                {{ formatIsoDate(selectedDates.start) }}
              </button>
              <span v-else class="px-1.5 py-0.5 text-xs text-gray-500">—</span>
              <TimeFieldRoot
                id="usage-range-start-time"
                v-slot="{ segments }"
                :model-value="startTime"
                :hour-cycle="24"
                granularity="minute"
                :locale="locale"
                :aria-label="t('usage.rangeStart')"
                class="inline-flex items-center rounded-lg border bg-[rgba(7,9,19,0.9)] px-1.5 py-0.5 text-xs text-slate-100 tabular-nums transition-colors focus-within:border-cyan-400/70"
                :class="customError !== '' ? 'border-rose-400/60' : 'border-indigo-200/20'"
                @update:model-value="updateStartTime"
              >
                <template v-for="(item, index) in segments" :key="`${item.part}-${index}`">
                  <TimeFieldInput
                    v-if="item.part === 'literal'"
                    :part="item.part"
                    class="px-0.5 text-slate-500 select-none"
                  >
                    {{ item.value }}
                  </TimeFieldInput>
                  <TimeFieldInput
                    v-else
                    :part="item.part"
                    class="min-w-[1.5rem] rounded px-1 py-0.5 text-center outline-none focus:bg-cyan-500/20 focus:text-cyan-200 data-[placeholder]:text-slate-500"
                  >
                    {{ item.value }}
                  </TimeFieldInput>
                </template>
              </TimeFieldRoot>

              <label for="usage-range-end-time" class="text-xs text-slate-400">
                {{ t('usage.rangeEnd') }}
              </label>
              <button
                v-if="selectedDates.end"
                type="button"
                class="justify-self-start rounded-md px-1.5 py-0.5 text-xs text-slate-200 tabular-nums transition-colors hover:bg-white/10 hover:text-white"
                @click="focusMonth(selectedDates.end)"
              >
                {{ formatIsoDate(selectedDates.end) }}
              </button>
              <span v-else class="px-1.5 py-0.5 text-xs text-slate-500">—</span>
              <TimeFieldRoot
                id="usage-range-end-time"
                v-slot="{ segments }"
                :model-value="endTime"
                :hour-cycle="24"
                granularity="minute"
                :locale="locale"
                :aria-label="t('usage.rangeEnd')"
                class="inline-flex items-center rounded-lg border bg-[rgba(7,9,19,0.9)] px-1.5 py-0.5 text-xs text-slate-100 tabular-nums transition-colors focus-within:border-cyan-400/70"
                :class="customError !== '' ? 'border-rose-400/60' : 'border-indigo-200/20'"
                @update:model-value="updateEndTime"
              >
                <template v-for="(item, index) in segments" :key="`${item.part}-${index}`">
                  <TimeFieldInput
                    v-if="item.part === 'literal'"
                    :part="item.part"
                    class="px-0.5 text-slate-500 select-none"
                  >
                    {{ item.value }}
                  </TimeFieldInput>
                  <TimeFieldInput
                    v-else
                    :part="item.part"
                    class="min-w-[1.5rem] rounded px-1 py-0.5 text-center outline-none focus:bg-cyan-500/20 focus:text-cyan-200 data-[placeholder]:text-slate-500"
                  >
                    {{ item.value }}
                  </TimeFieldInput>
                </template>
              </TimeFieldRoot>
            </div>
            <p v-if="customError !== ''" class="text-xs text-rose-300" role="alert">
              {{ customError }}
            </p>
            <p v-else-if="selectingEnd" class="text-xs text-slate-400">
              {{ t('usage.rangeSelectEnd') }}
            </p>
            <button
              type="submit"
              :disabled="!canApply"
              class="w-full rounded-xl bg-gradient-to-r from-indigo-500 to-cyan-500 px-3 py-1.5 text-xs font-semibold text-slate-950 shadow-[0_8px_20px_-6px_rgba(34,211,238,0.5)] transition-all duration-200 hover:brightness-110 active:scale-[0.98] disabled:opacity-45"
            >
              {{ t('usage.rangeApply') }}
            </button>
          </form>
        </div>
      </PopoverContent>
    </PopoverPortal>
  </PopoverRoot>
</template>
