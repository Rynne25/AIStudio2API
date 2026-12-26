<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogOverlay,
  DialogPortal,
  DialogRoot,
  DialogTitle,
} from 'reka-ui'
import { api } from '@/api'
import { copyText } from '@/clipboard'
import { useI18n } from '@/i18n'
import { byteLength, prettyBody } from '@/logs'
import type { RequestBody, UsageRecord } from '@/types'
import UiIcon from '../UiIcon.vue'
import { formatBytes, useUsageFormat } from './format'
import { latencyTone } from './model'

const props = defineProps<{ record: UsageRecord | null }>()
const emit = defineEmits<{ close: [] }>()

const { t, errorText, logText } = useI18n()
const { integer, duration, dateTime, dimensionLabel } = useUsageFormat()
const body = ref<RequestBody | null>(null)
const bodyState = ref<'idle' | 'loading' | 'ready' | 'error'>('idle')
const bodyError = ref('')
const copied = ref('')

watch(
  () => props.record,
  async (record) => {
    body.value = null
    bodyError.value = ''
    bodyState.value = 'idle'
    if (record === null || !record.has_body) return
    bodyState.value = 'loading'
    try {
      const value = await api.requestBody(record.id)
      if (props.record?.id !== record.id) return
      body.value = value
      bodyState.value = 'ready'
    } catch (error) {
      if (props.record?.id !== record.id) return
      bodyError.value = errorText(error)
      bodyState.value = 'error'
    }
  },
)

const summary = computed(() => {
  const record = props.record
  if (record === null) return []
  return [
    { label: t('usage.dimension.model'), value: record.model || '—' },
    { label: t('usage.dimension.account'), value: record.account || '—' },
    { label: t('usage.dimension.channel'), value: dimensionLabel('channel', record.channel) },
    { label: t('usage.dimension.protocol'), value: dimensionLabel('protocol', record.protocol) },
    { label: t('usage.path'), value: record.path, wide: true },
    { label: t('usage.dimension.status'), value: String(record.status) },
    { label: t('usage.duration'), value: duration(record.duration_ms) },
    { label: t('usage.firstEvent'), value: duration(record.first_event_ms) },
    { label: t('usage.queue'), value: duration(record.queue_ms) },
    ...(record.proof_ms > 0
      ? [
          { label: t('logs.field.waa'), value: duration(record.proof_ms) },
          { label: t('logs.proofLock'), value: duration(record.proof_phases.lock_ms) },
          {
            label: t('logs.proofInteraction'),
            value: duration(record.proof_phases.interaction_ms),
          },
          { label: t('logs.proofRefresh'), value: duration(record.proof_phases.refresh_ms) },
          { label: t('logs.proofCompute'), value: duration(record.proof_phases.compute_ms) },
        ]
      : []),
    { label: t('usage.toolCalls'), value: integer(record.tool_calls) },
    { label: t('usage.input'), value: integer(record.input_tokens) },
    { label: t('usage.cached'), value: integer(record.cached_tokens) },
    { label: t('usage.reasoning'), value: integer(record.reasoning_tokens) },
    { label: t('usage.reply'), value: integer(record.reply_tokens) },
    { label: t('usage.tokens'), value: integer(record.total_tokens) },
  ]
})

let copyTimer: number | undefined

async function copy(kind: string, text: string): Promise<void> {
  if (!(await copyText(text))) return
  copied.value = kind
  window.clearTimeout(copyTimer)
  copyTimer = window.setTimeout(() => {
    if (copied.value === kind) copied.value = ''
  }, 1200)
}
</script>

<template>
  <DialogRoot :open="record !== null" @update:open="(open: boolean) => !open && emit('close')">
    <DialogPortal>
      <DialogOverlay
        class="glass-overlay fixed inset-0 z-[70] bg-[rgba(4,6,14,0.72)] backdrop-blur-md transition-opacity duration-200"
      />
      <DialogContent
        v-if="record"
        class="glass-modal fixed inset-y-0 right-0 z-[71] flex h-dvh w-full max-w-2xl flex-col border-l border-indigo-200/20 bg-[rgba(10,13,26,0.97)] shadow-[-24px_0_64px_-12px_rgba(2,4,14,0.92),inset_1px_0_0_rgba(255,255,255,0.08)] backdrop-blur-2xl transition-transform duration-300 ease-out focus:outline-none data-[state=closed]:translate-x-full data-[state=open]:translate-x-0"
      >
        <header
          class="flex items-start gap-3 border-b border-indigo-200/15 bg-white/[0.02] px-5 py-4"
        >
          <div class="min-w-0 flex-1">
            <DialogTitle class="flex items-center gap-2 text-base font-semibold text-slate-50">
              <span
                class="h-4 w-1 rounded-full bg-gradient-to-b from-indigo-400 to-cyan-400"
                aria-hidden="true"
              ></span>
              {{ t('usage.detailTitle') }}
            </DialogTitle>
            <DialogDescription
              class="mt-1.5 flex flex-wrap items-center gap-2 text-xs text-slate-400"
            >
              <code
                class="rounded-md border border-indigo-200/15 bg-white/[0.04] px-1.5 py-0.5 font-mono text-cyan-200"
                >{{ record.id }}</code
              >
              <button
                type="button"
                class="flex items-center gap-1 rounded-lg px-1.5 py-0.5 text-slate-400 transition-colors hover:bg-white/10 hover:text-white"
                @click="copy('id', record.id)"
              >
                <UiIcon :name="copied === 'id' ? 'check' : 'copy'" :size="12" />
                <span class="grid text-left whitespace-nowrap">
                  <span
                    class="[grid-area:1/1]"
                    :class="{ invisible: copied === 'id' }"
                    :aria-hidden="copied === 'id'"
                    >{{ t('common.copy') }}</span
                  >
                  <span
                    class="[grid-area:1/1]"
                    :class="{ invisible: copied !== 'id' }"
                    :aria-hidden="copied !== 'id'"
                    >{{ t('common.copied') }}</span
                  >
                </span>
              </button>
              <span class="tabular-nums">{{ dateTime(record.time, true) }}</span>
            </DialogDescription>
          </div>
          <DialogClose
            class="rounded p-1 text-gray-500 hover:bg-raised hover:text-white"
            :aria-label="t('common.close')"
          >
            <UiIcon name="close" :size="16" />
          </DialogClose>
        </header>
        <div class="min-h-0 flex-1 space-y-5 overflow-y-auto px-5 py-4 text-sm">
          <section class="rounded-2xl border border-indigo-200/12 bg-white/[0.025] p-4">
            <h3 class="mb-2.5 text-[11px] font-medium tracking-wider text-slate-400 uppercase">
              {{ t('usage.detailSummary') }}
            </h3>
            <div class="mb-3 flex items-center gap-2.5">
              <span
                class="rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset"
                :class="
                  record.state === 'failed'
                    ? 'bg-rose-500/15 text-rose-300 ring-rose-400/30'
                    : record.state === 'cancelled'
                      ? 'bg-slate-500/15 text-slate-300 ring-slate-400/25'
                      : record.state === 'completed' || record.state === 'tool_calls'
                        ? 'bg-cyan-500/15 text-cyan-200 ring-cyan-400/30'
                        : 'bg-amber-500/15 text-amber-200 ring-amber-400/30'
                "
                >{{ dimensionLabel('state', record.state) }}</span
              >
              <span class="flex items-center gap-1.5 font-mono text-xs text-slate-300">
                <span
                  class="h-1.5 w-1.5 rounded-full"
                  :class="latencyTone(record.duration_ms, 'duration')"
                ></span>
                {{ duration(record.duration_ms) }}
              </span>
            </div>
            <dl class="grid grid-cols-1 gap-x-6 gap-y-2 text-xs sm:grid-cols-2">
              <div
                v-for="item in summary"
                :key="item.label"
                class="flex min-w-0 justify-between gap-3"
                :class="item.wide ? 'sm:col-span-2' : ''"
              >
                <dt class="shrink-0 text-slate-400">{{ item.label }}</dt>
                <dd
                  v-tooltip="item.value"
                  class="truncate text-right font-mono text-slate-100 tabular-nums"
                >
                  {{ item.value }}
                </dd>
              </div>
            </dl>
          </section>
          <section
            v-if="record.error"
            class="rounded-2xl border border-rose-400/25 bg-rose-500/[0.06] p-4"
          >
            <h3 class="mb-2 text-[11px] font-medium tracking-wider text-rose-300 uppercase">
              {{ t('usage.detailError') }}
            </h3>
            <pre
              class="rounded-xl border border-rose-400/25 bg-[rgba(7,9,19,0.7)] p-3 font-mono text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-rose-200"
              >{{ logText(record.error) }}</pre>
          </section>
          <section class="rounded-2xl border border-indigo-200/12 bg-white/[0.025] p-4">
            <h3 class="mb-2.5 text-[11px] font-medium tracking-wider text-slate-400 uppercase">
              {{ t('usage.detailAttempts') }}
            </h3>
            <p v-if="record.attempts.length === 0" class="text-xs text-slate-400">
              {{ t('usage.detailAttemptsNone') }}
            </p>
            <ol v-else class="space-y-2.5 border-l border-indigo-200/20 pl-4">
              <li v-for="(attempt, index) in record.attempts" :key="index" class="relative text-xs">
                <span
                  class="absolute top-1.5 -left-[1.3rem] h-2 w-2 rounded-full bg-rose-400 shadow-[0_0_8px_rgba(251,113,133,0.7)]"
                  aria-hidden="true"
                ></span>
                <div class="flex flex-wrap gap-x-3 text-slate-200">
                  <span>{{ attempt.account }}</span>
                  <span class="text-slate-400">{{
                    dimensionLabel('channel', attempt.channel)
                  }}</span>
                  <span class="font-mono text-slate-400 tabular-nums">{{
                    duration(attempt.duration_ms)
                  }}</span>
                </div>
                <p class="mt-0.5 font-mono [overflow-wrap:anywhere] text-rose-300/90">
                  {{ logText(attempt.error) }}
                </p>
              </li>
            </ol>
          </section>
          <section class="rounded-2xl border border-indigo-200/12 bg-white/[0.025] p-4">
            <h3 class="mb-2.5 text-[11px] font-medium tracking-wider text-slate-400 uppercase">
              {{ t('usage.detailBody') }}
            </h3>
            <p v-if="!record.has_body" class="text-xs text-slate-400">
              {{ t('usage.detailBodyNone') }}
            </p>
            <p v-else-if="bodyState === 'loading'" class="text-xs text-slate-400">
              {{ t('common.loading') }}
            </p>
            <p v-else-if="bodyState === 'error'" class="text-xs text-rose-300" role="alert">
              {{ bodyError }}
            </p>
            <template v-else-if="body">
              <div
                v-for="part in [
                  {
                    kind: 'request',
                    label: t('usage.detailRequest'),
                    text: body.request,
                    size: body.request_size,
                  },
                  {
                    kind: 'response',
                    label: t('usage.detailResponse'),
                    text: body.response,
                    size: body.response_size,
                  },
                ]"
                :key="part.kind"
                class="mb-3 last:mb-0"
              >
                <div class="mb-1.5 flex items-center gap-2 text-xs text-slate-400">
                  <span class="font-medium text-slate-200">{{ part.label }}</span>
                  <span v-if="part.size > byteLength(part.text)" class="text-amber-300/90">{{
                    t('usage.detailTruncated')
                      .replace('{saved}', formatBytes(byteLength(part.text)))
                      .replace('{size}', formatBytes(part.size))
                  }}</span>
                  <button
                    type="button"
                    class="ml-auto flex items-center gap-1 rounded-lg px-2 py-0.5 text-slate-400 transition-colors hover:bg-white/10 hover:text-white"
                    @click="copy(part.kind, part.text)"
                  >
                    <UiIcon :name="copied === part.kind ? 'check' : 'copy'" :size="12" />
                    <span class="grid text-left whitespace-nowrap">
                      <span
                        class="[grid-area:1/1]"
                        :class="{ invisible: copied === part.kind }"
                        :aria-hidden="copied === part.kind"
                        >{{ t('common.copy') }}</span
                      >
                      <span
                        class="[grid-area:1/1]"
                        :class="{ invisible: copied !== part.kind }"
                        :aria-hidden="copied !== part.kind"
                        >{{ t('common.copied') }}</span
                      >
                    </span>
                  </button>
                </div>
                <pre
                  class="max-h-80 overflow-auto rounded-xl border border-indigo-200/15 bg-[rgba(7,9,19,0.85)] p-3 font-mono text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-slate-200"
                  >{{ prettyBody(part.text) }}</pre>
              </div>
            </template>
          </section>
        </div>
      </DialogContent>
    </DialogPortal>
  </DialogRoot>
</template>
