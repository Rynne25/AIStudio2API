<script setup lang="ts">
import { computed, ref } from 'vue'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import type { TokenSaverConfig, TokenSaverSimulateResult } from '@/types'
import DetailDialog from '../DetailDialog.vue'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import { formatCompact, formatNum, formatPct } from './helpers'

const props = defineProps<{
  open: boolean
  saverForm: TokenSaverConfig
}>()

const emit = defineEmits<{
  close: []
}>()

const { errorText } = useI18n()

const format = ref<'gemini' | 'openai' | 'responses' | 'anthropic'>('gemini')
const model = ref('gemini-2.5-pro')
const payloadText = ref('')
const running = ref(false)
const error = ref('')
const result = ref<TokenSaverSimulateResult | null>(null)

const samplePayload = JSON.stringify(
  {
    contents: [
      {
        role: 'user',
        parts: [{ text: 'Hãy đọc file log và tóm tắt lỗi chính.' }],
      },
      {
        role: 'model',
        parts: [{ functionCall: { name: 'read_log', args: { path: 'app.log' } } }],
      },
      {
        role: 'user',
        parts: [
          {
            functionResponse: {
              name: 'read_log',
              response: {
                items: [
                  { id: 1, level: 'INFO', msg: 'Boot OK', extra: null, tags: [] },
                  { id: 2, level: 'WARN', msg: 'Slow query 410ms', extra: null, tags: [] },
                  { id: 3, level: 'ERROR', msg: 'Upstream timeout 504', extra: null, tags: [] },
                  { id: 4, level: 'ERROR', msg: 'Retry exhausted', extra: null, tags: [] },
                ],
                meta: { empty: '', nested: {} },
              },
            },
          },
        ],
      },
    ],
  },
  null,
  2,
)

function loadSample(): void {
  payloadText.value = samplePayload
  format.value = 'gemini'
  error.value = ''
}

const simLayers = computed(() => {
  if (!result.value) return []
  return [
    { key: 'COMPACT', stats: result.value.compact },
    { key: 'RTK', stats: result.value.rtk },
    { key: 'JSON_PRUNE', stats: result.value.jsonPrune },
    { key: 'TOON', stats: result.value.toon },
    { key: 'TOOL_SCHEMA', stats: result.value.toolSchema },
    { key: 'DEDUP', stats: result.value.dedup },
    { key: 'PONYTAIL', stats: result.value.ponytail },
  ]
})

async function runSimulation(): Promise<void> {
  error.value = ''
  result.value = null
  const raw = payloadText.value.trim()
  if (!raw) {
    error.value = 'Vui lòng dán JSON request hoặc nhấn "Nạp mẫu" để thử nghiệm.'
    return
  }
  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch (reason) {
    error.value = `JSON không hợp lệ: ${errorText(reason)}`
    return
  }

  running.value = true
  try {
    result.value = await api.simulateTokenSaver({
      body: parsed,
      config: { ...props.saverForm },
      format: format.value,
      model: model.value.trim() || 'gemini-2.5-pro',
    })
  } catch (reason) {
    error.value = errorText(reason)
  } finally {
    running.value = false
  }
}
</script>

<template>
  <DetailDialog
    :open="open"
    title="Mô phỏng Token Saver (Dry-run)"
    description="Thử nghiệm nén payload trực tiếp mà không ghi log hay ảnh hưởng thống kê thật."
    @close="emit('close')"
  >
    <div class="flex flex-col gap-3 text-xs">
      <div class="grid gap-2 sm:grid-cols-3">
        <div>
          <span class="mb-1 block text-[11px] text-gray-400">Định dạng API</span>
          <UiSelect
            v-model="format"
            :options="[
              { value: 'gemini', label: 'Gemini' },
              { value: 'openai', label: 'OpenAI Chat' },
              { value: 'responses', label: 'OpenAI Responses' },
              { value: 'anthropic', label: 'Anthropic Messages' },
            ]"
          />
        </div>
        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Tên mô hình</span>
          <input
            v-model="model"
            type="text"
            class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
          />
        </label>
        <div class="flex items-end gap-2">
          <button
            type="button"
            class="glass-btn h-8 rounded-lg px-3 text-xs font-medium text-gray-200 transition"
            @click="loadSample"
          >
            Nạp mẫu
          </button>
          <button
            type="button"
            class="glass-btn-primary flex h-8 flex-1 items-center justify-center gap-1.5 rounded-lg px-3 text-xs font-semibold text-white transition disabled:opacity-50"
            :disabled="running"
            @click="runSimulation"
          >
            <UiIcon :name="running ? 'spinner' : 'play'" :size="12" />
            Chạy mô phỏng
          </button>
        </div>
      </div>

      <label class="block">
        <span class="mb-1 block text-[11px] text-gray-400">JSON Request Payload</span>
        <textarea
          v-model="payloadText"
          rows="7"
          placeholder='{"contents": [...]}'
          class="glass-sub w-full rounded-lg border border-line p-2.5 font-mono text-[11px] text-gray-200 focus:border-cyan-400/50 focus:outline-none"
        ></textarea>
      </label>

      <div
        v-if="error"
        class="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-rose-200"
      >
        {{ error }}
      </div>

      <template v-if="result">
        <div class="grid gap-2.5 sm:grid-cols-4">
          <div class="glass-sub rounded-lg border border-line p-2.5">
            <p class="text-[11px] text-gray-400">Kích thước (Bytes)</p>
            <p class="mt-1 font-mono font-semibold text-white tabular-nums">
              {{ formatNum(result.bytesBefore) }} → {{ formatNum(result.bytesAfter) }}
            </p>
          </div>
          <div class="glass-sub rounded-lg border border-line p-2.5">
            <p class="text-[11px] text-gray-400">Token ước tính</p>
            <p class="mt-1 font-mono font-semibold text-cyan-300 tabular-nums">
              {{ formatCompact(result.tokensBeforeEst) }} →
              {{ formatCompact(result.tokensAfterEst) }}
            </p>
          </div>
          <div class="glass-sub rounded-lg border border-line p-2.5">
            <p class="text-[11px] text-gray-400">Tiết kiệm</p>
            <p class="mt-1 font-mono font-semibold text-sky-300 tabular-nums">
              -{{ formatCompact(result.tokensSaved) }} ({{ formatPct(result.savedPct) }})
            </p>
          </div>
          <div class="glass-sub rounded-lg border border-line p-2.5">
            <p class="text-[11px] text-gray-400">Thời gian nén</p>
            <p class="mt-1 font-mono font-semibold text-indigo-200 tabular-nums">
              {{ Math.round(result.compressMs) }} ms
            </p>
          </div>
        </div>

        <p
          v-if="result.shortSkipReason"
          class="rounded-lg border border-amber-400/35 bg-amber-500/10 px-3 py-2 text-amber-200"
        >
          Đã bỏ qua nén: {{ result.shortSkipReason }}
        </p>

        <div class="grid gap-1.5 sm:grid-cols-2 lg:grid-cols-4">
          <div
            v-for="item in simLayers"
            :key="item.key"
            class="glass-sub flex items-center justify-between gap-2 rounded-lg border border-line px-2.5 py-1.5 font-mono text-[11px]"
          >
            <span class="text-indigo-200">{{ item.key }}</span>
            <span
              v-if="'tokensSaved' in item.stats"
              class="tabular-nums"
              :class="item.stats.tokensSaved > 0 ? 'text-cyan-300' : 'text-gray-500'"
            >
              -{{ formatNum(item.stats.tokensSaved) }}t ({{ item.stats.hits }})
            </span>
            <span
              v-else-if="'active' in item.stats"
              class="tabular-nums"
              :class="item.stats.active ? 'text-cyan-300' : 'text-gray-500'"
            >
              {{ item.stats.active ? item.stats.level || 'on' : 'off' }}
            </span>
          </div>
        </div>

        <div v-if="result.preview" class="flex flex-col gap-1">
          <span class="text-[11px] text-gray-400">Xem trước đầu ra sau nén</span>
          <pre
            class="glass-sub max-h-44 overflow-auto rounded-lg border border-line p-2.5 font-mono text-[11px] whitespace-pre-wrap text-gray-200"
            >{{ result.preview }}</pre>
        </div>
      </template>
    </div>
  </DetailDialog>
</template>
