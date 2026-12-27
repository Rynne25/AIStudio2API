<script setup lang="ts">
import { ref, watch } from 'vue'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import type { MitmDoctorReport } from '@/types'
import DetailDialog from '../DetailDialog.vue'
import UiIcon from '../UiIcon.vue'
import { formatTime } from './helpers'

const props = defineProps<{
  open: boolean
}>()

const emit = defineEmits<{
  close: []
}>()

const { errorText } = useI18n()
const loading = ref(false)
const error = ref('')
const report = ref<MitmDoctorReport | null>(null)

async function runDoctor(): Promise<void> {
  loading.value = true
  error.value = ''
  try {
    report.value = await api.antigravityMitmDoctor()
  } catch (reason) {
    error.value = errorText(reason)
  } finally {
    loading.value = false
  }
}

watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) void runDoctor()
  },
)

function statusBadge(status: 'ok' | 'warn' | 'error'): { label: string; cls: string } {
  if (status === 'ok') {
    return {
      label: 'Đạt',
      cls: 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300',
    }
  }
  if (status === 'warn') {
    return {
      label: 'Cảnh báo',
      cls: 'border-amber-400/35 bg-amber-500/12 text-amber-300',
    }
  }
  return {
    label: 'Lỗi',
    cls: 'border-rose-400/35 bg-rose-500/12 text-rose-300',
  }
}
</script>

<template>
  <DetailDialog
    :open="open"
    title="Kiểm tra kết nối MITM (Doctor)"
    description="Kiểm tra 5 lớp kết nối: Cổng lắng nghe, DNS trực tiếp, TLS Handshake, CA Trust và Hosts."
    @close="emit('close')"
  >
    <div class="flex flex-col gap-3 text-xs">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div v-if="report" class="flex flex-wrap items-center gap-2">
          <span
            class="rounded-full border px-2.5 py-0.5 font-mono text-[11px] font-semibold"
            :class="
              report.ok
                ? 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300'
                : 'border-rose-400/35 bg-rose-500/12 text-rose-300'
            "
          >
            {{ report.ok ? 'Sẵn sàng' : 'Có vấn đề' }}
          </span>
          <span class="font-mono text-[11px] text-gray-400">
            Đạt {{ report.summary.ok }} · Cảnh báo {{ report.summary.warn }} · Lỗi
            {{ report.summary.error }}
          </span>
          <span class="font-mono text-[11px] text-gray-500">
            {{ formatTime(report.checkedAt) }}
          </span>
        </div>
        <button
          type="button"
          class="glass-btn ml-auto flex h-7 items-center gap-1.5 rounded-lg px-2.5 text-xs font-medium text-gray-200 transition disabled:opacity-50"
          :disabled="loading"
          @click="runDoctor"
        >
          <UiIcon :name="loading ? 'spinner' : 'refresh'" :size="12" />
          Chạy lại
        </button>
      </div>

      <div
        v-if="error"
        class="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-rose-200"
      >
        {{ error }}
      </div>

      <div v-else-if="loading && !report" class="flex items-center gap-2 py-8 text-gray-400">
        <UiIcon name="spinner" :size="15" />
        Đang kiểm tra 5 lớp kết nối MITM...
      </div>

      <div v-else-if="report" class="flex flex-col gap-2">
        <div
          v-for="check in report.checks"
          :key="check.id"
          class="glass-sub flex flex-col gap-1.5 rounded-lg border border-line p-3"
        >
          <div class="flex items-center justify-between gap-2">
            <div class="flex min-w-0 items-center gap-2">
              <span class="font-semibold text-white">{{ check.label }}</span>
              <span
                v-if="check.latencyMs !== undefined"
                class="rounded border border-indigo-400/25 bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[10px] text-indigo-200 tabular-nums"
              >
                {{ Math.round(check.latencyMs) }} ms
              </span>
            </div>
            <div class="flex shrink-0 items-center gap-1.5">
              <span
                v-if="check.autoFixable"
                class="rounded border border-sky-400/30 bg-sky-500/10 px-1.5 py-0.5 text-[10px] text-sky-200"
              >
                Tự sửa được
              </span>
              <span
                class="rounded-full border px-2 py-0.5 font-mono text-[10px] font-semibold"
                :class="statusBadge(check.status).cls"
              >
                {{ statusBadge(check.status).label }}
              </span>
            </div>
          </div>
          <p class="font-mono text-[11px] break-words text-gray-300">{{ check.detail }}</p>
        </div>
      </div>
    </div>
  </DetailDialog>
</template>
