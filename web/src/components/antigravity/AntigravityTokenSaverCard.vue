<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api } from '@/api'
import type { TokenSaverConfig, TokenSaverPreset } from '@/types'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import UiSwitch from '../UiSwitch.vue'

defineProps<{
  savingSaver: boolean
  publicApiEnabled: boolean
  savingPublicApi: boolean
}>()

const saverForm = defineModel<TokenSaverConfig>('saverForm', { required: true })

const emit = defineEmits<{
  saveTokenSaver: []
  togglePublicApi: [enabled: boolean]
  openSimulator: []
}>()

const presets = ref<TokenSaverPreset[]>([])
const activePresetId = ref('')
const loadingPresets = ref(false)

const fallbackLabels: Record<string, string> = {
  safe: 'An toàn',
  balanced: 'Cân bằng',
  max: 'Tiết kiệm tối đa',
}

async function loadPresets(): Promise<void> {
  if (loadingPresets.value) return
  loadingPresets.value = true
  try {
    presets.value = await api.tokenSaverPresets()
  } catch {
    presets.value = []
  } finally {
    loadingPresets.value = false
  }
}

function applyPreset(preset: TokenSaverPreset): void {
  Object.assign(saverForm.value, preset.config)
  activePresetId.value = preset.id
}

onMounted(() => {
  void loadPresets()
})
</script>

<template>
  <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
    <div class="flex flex-wrap items-center justify-between gap-2 border-b border-line pb-3">
      <div class="flex flex-wrap items-center gap-2">
        <h3 class="text-sm font-semibold text-white">Cấu hình Token Saver</h3>
        <div v-if="presets.length > 0" class="flex flex-wrap items-center gap-1.5">
          <button
            v-for="preset in presets"
            :key="preset.id"
            v-tooltip="preset.description"
            type="button"
            class="rounded-full border px-2.5 py-0.5 text-[11px] font-medium transition"
            :class="
              activePresetId === preset.id
                ? 'border-cyan-400/50 bg-cyan-500/20 text-cyan-200'
                : 'border-line bg-raised text-gray-300 hover:border-indigo-400/40 hover:text-white'
            "
            @click="applyPreset(preset)"
          >
            {{ fallbackLabels[preset.id] || preset.name }}
          </button>
        </div>
      </div>

      <div class="flex items-center gap-2">
        <button
          type="button"
          class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-3 text-xs font-medium text-cyan-200 transition hover:text-white"
          @click="emit('openSimulator')"
        >
          <UiIcon name="play" :size="12" />
          Mô phỏng (Dry-run)
        </button>
        <button
          type="button"
          class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
          :disabled="savingSaver"
          @click="emit('saveTokenSaver')"
        >
          <UiIcon v-if="savingSaver" name="spinner" :size="12" />
          Lưu cấu hình
        </button>
      </div>
    </div>

    <div class="mt-3 grid gap-x-8 md:grid-cols-2">
      <div class="flex flex-col divide-y divide-line">
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-enabled" class="text-sm font-medium text-white">
            Bật toàn bộ Token Saver
          </label>
          <UiSwitch id="ag-ts-enabled" v-model="saverForm.enabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-public-api" class="text-sm text-cyan-200">
            Áp dụng cho Public API
          </label>
          <UiSwitch
            id="ag-ts-public-api"
            :model-value="publicApiEnabled"
            :disabled="savingPublicApi"
            @update:model-value="emit('togglePublicApi', $event)"
          />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-compact" class="text-sm text-gray-200">
            COMPACT — Gom ngữ cảnh cũ
          </label>
          <UiSwitch id="ag-ts-compact" v-model="saverForm.compactEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-rtk" class="text-sm text-gray-200"> RTK — Nén đầu ra công cụ </label>
          <UiSwitch id="ag-ts-rtk" v-model="saverForm.rtkEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-jsonprune" class="text-sm text-gray-200">
            JSON Prune — Cắt gọn JSON rỗng
          </label>
          <UiSwitch id="ag-ts-jsonprune" v-model="saverForm.jsonPruneEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-toon" class="text-sm text-gray-200">
            TOON — Nén mảng JSON dạng bảng
          </label>
          <UiSwitch id="ag-ts-toon" v-model="saverForm.toonEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-schema" class="text-sm text-gray-200">
            TOOL_SCHEMA — Thu gọn lược đồ
          </label>
          <UiSwitch id="ag-ts-schema" v-model="saverForm.toolSchemaCompactEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-dedup" class="text-sm text-gray-200"> DEDUP — Loại trùng lặp </label>
          <UiSwitch id="ag-ts-dedup" v-model="saverForm.toolDedupEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-ponytail" class="text-sm text-gray-200">
            PONYTAIL — Nén phản hồi đầu ra
          </label>
          <UiSwitch id="ag-ts-ponytail" v-model="saverForm.ponytailEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-shortskip" class="text-sm text-gray-200">Bỏ qua request ngắn</label>
          <UiSwitch id="ag-ts-shortskip" v-model="saverForm.shortCallSkipEnabled" />
        </div>
        <div class="flex items-center justify-between gap-3 py-2.5">
          <label for="ag-ts-codemode" class="text-sm text-gray-200">
            Gợi ý Code Mode cho công cụ
          </label>
          <UiSwitch id="ag-ts-codemode" v-model="saverForm.injectCodemodeHint" />
        </div>
      </div>

      <div class="grid content-start gap-3 py-2.5 sm:grid-cols-2">
        <div>
          <span class="mb-1 block text-xs text-gray-400">Chế độ DEDUP</span>
          <UiSelect
            v-model="saverForm.toolDedupMode"
            :options="[
              { value: 'cache-safe', label: 'An toàn cache (cache-safe)' },
              { value: 'recency', label: 'Ưu tiên mới nhất (recency)' },
            ]"
          />
        </div>
        <div>
          <span class="mb-1 block text-xs text-gray-400">Mức PONYTAIL</span>
          <UiSelect
            v-model="saverForm.ponytailLevel"
            :options="[
              { value: '', label: 'Tắt' },
              { value: 'lite', label: 'Nhẹ (lite)' },
              { value: 'full', label: 'Đầy đủ (full)' },
              { value: 'ultra', label: 'Tối đa (ultra)' },
            ]"
          />
        </div>
        <div>
          <span class="mb-1 block text-xs text-gray-400">Chiến lược COMPACT</span>
          <UiSelect
            v-model="saverForm.compactStrategy"
            :options="[
              { value: 'hybrid', label: 'Kết hợp (hybrid)' },
              { value: 'aggressive', label: 'Mạnh tay (aggressive)' },
            ]"
          />
        </div>
        <label class="block">
          <span class="mb-1 block text-xs text-gray-400">Ngưỡng epoch (token)</span>
          <input
            v-model.number="saverForm.epochThresholdTokens"
            type="number"
            min="1000"
            class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
          />
        </label>
        <label class="block">
          <span class="mb-1 block text-xs text-gray-400">Giữ lượt gần nhất</span>
          <input
            v-model.number="saverForm.keepRecentTurns"
            type="number"
            min="1"
            class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
          />
        </label>
        <label class="block">
          <span class="mb-1 block text-xs text-gray-400">Giữ lượt suy luận</span>
          <input
            v-model.number="saverForm.keepThoughtTurns"
            type="number"
            min="0"
            class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
          />
        </label>
        <label class="block">
          <span class="mb-1 block text-xs text-gray-400">Giữ lượt có ảnh/media</span>
          <input
            v-model.number="saverForm.keepRecentMediaTurns"
            type="number"
            min="0"
            class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
          />
        </label>
        <label class="block">
          <span class="mb-1 block text-xs text-gray-400">Độ dài tối thiểu bỏ qua</span>
          <input
            v-model.number="saverForm.shortCallMinChars"
            type="number"
            min="0"
            class="glass-sub w-full rounded-lg border border-line px-2.5 py-1.5 font-mono text-xs text-white"
          />
        </label>
      </div>
    </div>
  </article>
</template>
