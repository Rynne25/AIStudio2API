<script setup lang="ts">
import { computed, onMounted, reactive, ref, shallowRef } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import type { AntigravityCustomModel, AntigravityModelsSnapshot } from '@/types'
import UiIcon from './UiIcon.vue'
import UiSwitch from './UiSwitch.vue'

defineOptions({ name: 'AntigravityModelsCard' })

const emit = defineEmits<{
  notice: [message: string, tone: 'success' | 'error' | 'info']
}>()

const { errorText } = useI18n()
const { catalogModels } = useConsole()

const snapshot = shallowRef<AntigravityModelsSnapshot>({ customModels: [], aliasCount: 0 })
const availableIds = shallowRef<string[]>([])
const loading = ref(false)
const busyId = ref('')
const adding = ref(false)
const showForm = ref(false)

const form = reactive({
  targetModel: '',
  displayName: '',
  id: '',
  tagTitle: 'AIStudio',
  supportsImages: true,
  supportsThinking: true,
  includeXHigh: true,
})

const customModels = computed(() => snapshot.value.customModels)
const enabledCount = computed(() => customModels.value.filter((m) => m.enabled).length)

const presetOptions = computed(() => {
  const existingTargets = new Set(
    customModels.value.map((m) => m.targetModel.replace(/^aistudio2api\//i, '').toLowerCase()),
  )
  const base = availableIds.value.length
    ? availableIds.value
    : [
        'gemini-4-neon',
        'gemini-4-hydrogen',
        'gemini-4-argon',
        'gemini-4-carbon',
        'gemini-helium',
        'gemini-3.8-flash',
        'gemini-3.1-pro-preview',
      ]
  return base.filter((id) => !existingTargets.has(id.toLowerCase()))
})

function suggestName(raw: string): string {
  const clean = raw.replace(/^aistudio2api\//i, '').trim()
  if (!clean) return ''
  return clean
    .split(/[-_]+/)
    .map((part) => (part ? part[0]!.toUpperCase() + part.slice(1) : ''))
    .join(' ')
}

function suggestId(raw: string): string {
  const clean = raw
    .replace(/^aistudio2api\//i, '')
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9._-]+/g, '-')
    .replace(/^-+|-+$/g, '')
  return clean ? `9r-${clean}` : ''
}

function onTargetInput(value: string): void {
  form.targetModel = value
  if (!form.displayName || form.displayName === suggestName(value.slice(0, -1))) {
    form.displayName = suggestName(value)
  }
  if (!form.id || form.id.startsWith('9r-')) {
    form.id = suggestId(value)
  }
}

function pickPreset(modelId: string): void {
  form.targetModel = modelId
  form.displayName = suggestName(modelId)
  form.id = suggestId(modelId)
  showForm.value = true
}

function resetForm(): void {
  form.targetModel = ''
  form.displayName = ''
  form.id = ''
  form.tagTitle = 'AIStudio'
  form.supportsImages = true
  form.supportsThinking = true
  form.includeXHigh = true
}

async function load(): Promise<void> {
  loading.value = true
  try {
    const cachedCatalog = catalogModels.value
    const [modelsSnap, catalog] = await Promise.all([
      api.antigravityModels(),
      cachedCatalog.length > 0 ? Promise.resolve(cachedCatalog) : api.models().catch(() => []),
    ])
    snapshot.value = modelsSnap
    availableIds.value = catalog
      .map((m) => m.id)
      .filter((id) => id && !id.toLowerCase().startsWith('tab'))
      .slice(0, 40)
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    loading.value = false
  }
}

async function submitModel(): Promise<void> {
  const rawTarget = form.targetModel.trim()
  if (!rawTarget) {
    emit('notice', 'Hãy chọn hoặc nhập tên model AIStudio đích.', 'error')
    return
  }
  const targetModel = rawTarget.includes('/') ? rawTarget : `aistudio2api/${rawTarget}`
  const payload: AntigravityCustomModel = {
    id: form.id.trim() || suggestId(rawTarget),
    displayName: form.displayName.trim() || suggestName(rawTarget),
    targetModel,
    tagTitle: form.tagTitle.trim() || 'AIStudio',
    supportsImages: form.supportsImages,
    supportsThinking: form.supportsThinking,
    ...(form.supportsThinking
      ? {
          thinkingLevels: form.includeXHigh
            ? ['low', 'medium', 'high', 'xhigh']
            : ['low', 'medium', 'high'],
          thinkingBudget: 24576,
        }
      : {}),
    maxTokens: 1048576,
    maxOutputTokens: 65535,
    enabled: true,
  }
  adding.value = true
  try {
    snapshot.value = await api.upsertAntigravityModel(payload)
    resetForm()
    showForm.value = false
    emit(
      'notice',
      `Đã thêm "${payload.displayName}" vào Antigravity. Nhấn làm mới danh sách model trong Antigravity để dùng.`,
      'success',
    )
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    adding.value = false
  }
}

async function toggleEnabled(item: AntigravityCustomModel, enabled: boolean): Promise<void> {
  busyId.value = item.id
  try {
    snapshot.value = await api.upsertAntigravityModel({ ...item, enabled })
    emit(
      'notice',
      enabled ? `Đã bật ${item.displayName}.` : `Đã tạm ẩn ${item.displayName}.`,
      'success',
    )
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    busyId.value = ''
  }
}

async function removeModel(item: AntigravityCustomModel): Promise<void> {
  busyId.value = item.id
  try {
    snapshot.value = await api.deleteAntigravityModel(item.id)
    emit('notice', `Đã gỡ ${item.displayName} khỏi Antigravity.`, 'success')
  } catch (reason) {
    emit('notice', errorText(reason), 'error')
  } finally {
    busyId.value = ''
  }
}

onMounted(() => void load())
defineExpose({ reload: load })
</script>

<template>
  <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
    <!-- Card Header -->
    <div class="flex flex-wrap items-center justify-between gap-3 border-b border-line pb-3">
      <div class="flex items-center gap-2.5">
        <span
          class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-indigo-400/35 bg-indigo-500/20 text-indigo-300"
        >
          <UiIcon name="models" :size="15" />
        </span>
        <div>
          <div class="flex flex-wrap items-center gap-2">
            <h3 class="text-sm font-semibold text-white">Model AIStudio trong Antigravity</h3>
            <span
              class="rounded-full border border-cyan-400/30 bg-cyan-500/12 px-2 py-0.5 font-mono text-[10px] font-semibold text-cyan-200 tabular-nums"
            >
              {{ enabledCount }}/{{ customModels.length }} bật
            </span>
            <span
              class="rounded-full border border-indigo-400/30 bg-indigo-500/12 px-2 py-0.5 font-mono text-[10px] text-indigo-200 tabular-nums"
            >
              {{ snapshot.aliasCount }} alias
            </span>
          </div>
          <p class="mt-0.5 text-[11px] text-gray-400">
            Thêm, bật/tắt hoặc gỡ trực tiếp các model AIStudio hiển thị trong menu chọn mô hình của Antigravity.
          </p>
        </div>
      </div>

      <div class="flex items-center gap-2">
        <button
          type="button"
          class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-2.5 text-xs font-medium text-gray-200 transition disabled:opacity-45"
          :disabled="loading"
          @click="load"
        >
          <UiIcon :name="loading ? 'spinner' : 'refresh'" :size="13" />
          Tải lại
        </button>
        <button
          type="button"
          class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3 text-xs font-semibold text-white transition"
          @click="showForm = !showForm"
        >
          <UiIcon :name="showForm ? 'close' : 'add'" :size="13" />
          {{ showForm ? 'Đóng' : 'Thêm model' }}
        </button>
      </div>
    </div>

    <!-- Collapsible Add Model Form -->
    <div
      v-if="showForm"
      class="glass-sub mt-4 flex flex-col gap-3 rounded-xl border border-indigo-400/30 p-3.5"
    >
      <div v-if="presetOptions.length" class="flex flex-wrap items-center gap-1.5">
        <span class="mr-1 text-[11px] text-gray-400">Gợi ý nhanh:</span>
        <button
          v-for="preset in presetOptions.slice(0, 8)"
          :key="preset"
          type="button"
          class="rounded-md border border-white/10 bg-white/5 px-2 py-0.5 font-mono text-[10px] text-gray-200 transition hover:border-cyan-400/40 hover:bg-cyan-500/15 hover:text-cyan-200"
          @click="pickPreset(preset)"
        >
          + {{ preset }}
        </button>
      </div>

      <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Model AIStudio đích *</span>
          <input
            :value="form.targetModel"
            type="text"
            list="ag-aistudio-models"
            placeholder="vd: gemini-4-neon"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white placeholder:text-gray-500"
            @input="onTargetInput(($event.target as HTMLInputElement).value)"
          />
          <datalist id="ag-aistudio-models">
            <option v-for="id in availableIds" :key="id" :value="id" />
          </datalist>
        </label>
        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Tên hiển thị</span>
          <input
            v-model="form.displayName"
            type="text"
            placeholder="vd: Gemini 4 Neon"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 text-xs text-white placeholder:text-gray-500"
          />
        </label>
        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Mã định danh (ID)</span>
          <input
            v-model="form.id"
            type="text"
            placeholder="vd: 9r-gemini-4-neon"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 font-mono text-xs text-white placeholder:text-gray-500"
          />
        </label>
        <label class="block">
          <span class="mb-1 block text-[11px] text-gray-400">Nhãn (Tag)</span>
          <input
            v-model="form.tagTitle"
            type="text"
            placeholder="AIStudio"
            class="glass-sub h-8 w-full rounded-lg border border-line px-2.5 text-xs text-white placeholder:text-gray-500"
          />
        </label>
      </div>

      <div class="flex flex-wrap items-center justify-between gap-3 pt-1">
        <div class="flex flex-wrap items-center gap-4">
          <label class="flex cursor-pointer items-center gap-2 text-xs text-gray-300">
            <UiSwitch id="ag-new-thinking" v-model="form.supportsThinking" />
            <span>Hỗ trợ suy luận</span>
          </label>
          <label class="flex cursor-pointer items-center gap-2 text-xs text-gray-300">
            <UiSwitch id="ag-new-images" v-model="form.supportsImages" />
            <span>Nhận ảnh</span>
          </label>
          <label
            v-if="form.supportsThinking"
            class="flex cursor-pointer items-center gap-2 text-xs text-gray-300"
          >
            <UiSwitch id="ag-new-xhigh" v-model="form.includeXHigh" />
            <span>Bậc xhigh</span>
          </label>
        </div>

        <div class="flex items-center gap-2">
          <button
            type="button"
            class="glass-btn h-8 rounded-lg px-3 text-xs font-medium text-gray-300 transition"
            @click="resetForm"
          >
            Xóa nhập
          </button>
          <button
            type="button"
            class="glass-btn-primary flex h-8 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold text-white transition disabled:opacity-50"
            :disabled="adding || !form.targetModel.trim()"
            @click="submitModel"
          >
            <UiIcon :name="adding ? 'spinner' : 'check'" :size="13" />
            Lưu &amp; áp dụng
          </button>
        </div>
      </div>
    </div>

    <!-- Custom Models Grid -->
    <div v-if="customModels.length" class="mt-4 grid gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
      <div
        v-for="item in customModels"
        :key="item.id"
        class="glass-sub group flex items-center justify-between gap-2.5 rounded-xl border px-3 py-2.5 transition"
        :class="
          item.enabled
            ? 'border-white/10 hover:border-cyan-400/30'
            : 'border-white/5 opacity-60 hover:opacity-90'
        "
      >
        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-1.5">
            <span
              class="h-1.5 w-1.5 shrink-0 rounded-full"
              :class="item.enabled ? 'bg-cyan-400 shadow-[0_0_8px_rgba(34,211,238,0.8)]' : 'bg-gray-500'"
            ></span>
            <p class="truncate text-xs font-semibold text-white">{{ item.displayName }}</p>
            <span
              v-if="item.tagTitle"
              class="shrink-0 rounded border border-indigo-400/30 bg-indigo-500/12 px-1.5 py-0.5 text-[9px] font-medium text-indigo-200"
            >
              {{ item.tagTitle }}
            </span>
          </div>
          <p class="mt-0.5 truncate font-mono text-[10px] text-gray-400" :title="item.targetModel">
            {{ item.targetModel }}
          </p>
          <div class="mt-1 flex flex-wrap items-center gap-1">
            <span
              v-if="item.supportsThinking"
              class="rounded border border-cyan-400/20 bg-cyan-500/10 px-1.5 py-px font-mono text-[9px] text-cyan-200"
            >
              {{ item.thinkingLevels?.length ? item.thinkingLevels.join('/') : 'thinking' }}
            </span>
            <span
              v-if="item.supportsImages"
              class="rounded border border-white/10 bg-white/5 px-1.5 py-px text-[9px] text-gray-300"
            >
              ảnh
            </span>
          </div>
        </div>

        <div class="flex shrink-0 items-center gap-1.5">
          <UiSwitch
            :id="`ag-model-${item.id}`"
            :model-value="item.enabled"
            :disabled="busyId === item.id"
            @update:model-value="toggleEnabled(item, $event)"
          />
          <button
            type="button"
            class="flex h-7 w-7 items-center justify-center rounded-lg border border-transparent text-gray-400 transition hover:border-rose-400/35 hover:bg-rose-500/15 hover:text-rose-200 disabled:opacity-45"
            :aria-label="`Gỡ ${item.displayName}`"
            :disabled="busyId === item.id"
            @click="removeModel(item)"
          >
            <UiIcon :name="busyId === item.id ? 'spinner' : 'trash'" :size="13" />
          </button>
        </div>
      </div>
    </div>

    <div
      v-else-if="!loading"
      class="mt-4 flex items-center justify-between gap-3 rounded-xl border border-dashed border-white/12 px-4 py-5 text-xs text-gray-400"
    >
      <span>Chưa có model AIStudio nào được gắn vào Antigravity.</span>
      <button
        type="button"
        class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-3 text-xs font-medium text-cyan-200"
        @click="showForm = true"
      >
        <UiIcon name="add" :size="13" />
        Thêm ngay
      </button>
    </div>
  </article>
</template>
