<script setup lang="ts">
import { ref } from 'vue'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import type { WatchdogReport } from '@/types'
import UiIcon from '../UiIcon.vue'
import { formatTime } from './helpers'

const { errorText } = useI18n()

const loading = ref(false)
const error = ref('')
const report = ref<WatchdogReport | null>(null)
const expanded = ref(false)

async function diagnose(refresh = false): Promise<void> {
  loading.value = true
  error.value = ''
  expanded.value = true
  try {
    report.value = await api.watchdogDiagnose(refresh)
  } catch (reason) {
    error.value = errorText(reason)
  } finally {
    loading.value = false
  }
}

function severityStyle(sev: 'ok' | 'warning' | 'critical'): { label: string; cls: string } {
  if (sev === 'ok') {
    return {
      label: 'Ổn định',
      cls: 'border-cyan-400/35 bg-cyan-500/12 text-cyan-300',
    }
  }
  if (sev === 'warning') {
    return {
      label: 'Cảnh báo',
      cls: 'border-amber-400/35 bg-amber-500/12 text-amber-300',
    }
  }
  return {
    label: 'Nghiêm trọng',
    cls: 'border-rose-400/35 bg-rose-500/12 text-rose-300',
  }
}

const layerLabels: Record<string, string> = {
  logs: 'Lớp 1 · Nhật ký lỗi',
  requests: 'Lớp 2 · Lưu lượng & HTTP',
  accounts: 'Lớp 3 · Hồ sơ tài khoản',
  runtime: 'Lớp 4 · MITM & Runtime',
}
</script>

<template>
  <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
    <div class="flex flex-wrap items-center justify-between gap-2 border-b border-line pb-3">
      <div class="flex items-center gap-2.5">
        <span
          class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-sky-400/35 bg-sky-500/15 text-sky-300"
        >
          <UiIcon name="security" :size="15" />
        </span>
        <div>
          <h3 class="text-sm font-semibold text-white">Chẩn đoán hệ thống (4 lớp)</h3>
          <p class="text-[11px] text-gray-400">
            Quét nhanh nhật ký, tỉ lệ lỗi request, pool tài khoản và trạng thái MITM/Camoufox.
          </p>
        </div>
      </div>

      <div class="flex items-center gap-2">
        <span
          v-if="report"
          class="rounded-full border px-2.5 py-0.5 font-mono text-[11px] font-semibold"
          :class="severityStyle(report.severity).cls"
        >
          {{ severityStyle(report.severity).label }}
        </span>
        <button
          type="button"
          class="glass-btn flex h-8 items-center gap-1.5 rounded-lg px-3 text-xs font-medium text-cyan-200 transition hover:text-white disabled:opacity-50"
          :disabled="loading"
          @click="diagnose(Boolean(report))"
        >
          <UiIcon :name="loading ? 'spinner' : 'refresh'" :size="12" />
          {{ report ? 'Chẩn đoán lại' : 'Chẩn đoán hệ thống (4 lớp)' }}
        </button>
      </div>
    </div>

    <div v-if="expanded" class="mt-3 flex flex-col gap-3 text-xs">
      <div
        v-if="error"
        class="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-rose-200"
      >
        {{ error }}
      </div>

      <div v-else-if="loading && !report" class="flex items-center gap-2 py-4 text-gray-400">
        <UiIcon name="spinner" :size="14" />
        Đang phân tích 4 lớp sức khỏe hệ thống...
      </div>

      <template v-else-if="report">
        <div
          class="glass-sub flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line px-3 py-2.5"
        >
          <div>
            <p class="font-medium text-white">{{ report.title }}</p>
            <p class="mt-0.5 text-gray-300">{{ report.summary }}</p>
          </div>
          <div class="flex items-center gap-2 font-mono text-[11px] text-gray-400">
            <span>Lỗi log: {{ report.metrics.logErrors }}</span>
            <span>·</span>
            <span>Tỉ lệ lỗi: {{ report.metrics.errorRatePct.toFixed(1) }}%</span>
            <span>·</span>
            <span>{{ formatTime(report.generatedAt) }}</span>
          </div>
        </div>

        <div
          v-if="report.issues.length === 0"
          class="rounded-lg border border-cyan-400/30 bg-cyan-500/10 px-3 py-2 text-cyan-200"
        >
          Không phát hiện sự cố nào trên cả 4 lớp.
        </div>

        <div v-else class="grid gap-2.5 md:grid-cols-2">
          <div
            v-for="(issue, idx) in report.issues"
            :key="`${issue.layer}-${idx}`"
            class="glass-sub flex flex-col gap-1.5 rounded-lg border p-3"
            :class="issue.severity === 'critical' ? 'border-rose-400/40' : 'border-amber-400/35'"
          >
            <div class="flex items-center justify-between gap-2">
              <span class="font-mono text-[10px] text-indigo-200">
                {{ layerLabels[issue.layer] ?? issue.layer }}
              </span>
              <span
                class="rounded-full border px-2 py-0.5 font-mono text-[10px] font-semibold"
                :class="severityStyle(issue.severity).cls"
              >
                {{ severityStyle(issue.severity).label }}
              </span>
            </div>
            <p class="font-semibold text-white">{{ issue.title }}</p>
            <p class="text-gray-300">
              <span class="text-gray-400">Nguyên nhân:</span> {{ issue.rootCause }}
            </p>
            <ul
              v-if="issue.evidence.length > 0"
              class="list-disc space-y-0.5 pl-4 font-mono text-[11px] text-gray-400"
            >
              <li v-for="(ev, i) in issue.evidence" :key="i">{{ ev }}</li>
            </ul>
            <p class="rounded border border-cyan-400/25 bg-cyan-500/10 px-2.5 py-1.5 text-cyan-200">
              <span class="font-semibold">Khuyến nghị:</span> {{ issue.suggestedFix }}
            </p>
          </div>
        </div>
      </template>
    </div>
  </article>
</template>
