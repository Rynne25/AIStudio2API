<script setup lang="ts">
import type { AntigravityAutoStartStatus, AntigravityAutoUpdateStatus } from '@/types'
import UiSwitch from '../UiSwitch.vue'
import { formatTime } from './helpers'

defineProps<{
  autoUpdateInfo?: AntigravityAutoUpdateStatus | undefined
  autoStartInfo?: AntigravityAutoStartStatus | undefined
  hideNativeModels: boolean
  busyAction: string
}>()

const emit = defineEmits<{
  toggleAutoUpdate: [enabled: boolean]
  toggleAutoStart: [enabled: boolean]
  toggleHideNativeModels: [enabled: boolean]
}>()
</script>

<template>
  <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
    <div class="flex flex-wrap items-center justify-between gap-2 border-b border-line pb-3">
      <div>
        <h3 class="text-sm font-semibold text-white">Tự động hóa &amp; hiển thị mô hình</h3>
        <p class="mt-0.5 text-xs text-gray-400">
          Cập nhật không rớt chat, khởi động cùng Windows quyền Admin và làm gọn danh sách mô hình.
        </p>
      </div>
      <span
        v-if="autoUpdateInfo?.activeSlot"
        class="rounded-full border border-indigo-400/35 bg-indigo-500/15 px-2.5 py-0.5 font-mono text-[11px] text-indigo-200"
      >
        Đang chạy Slot {{ autoUpdateInfo.activeSlot.toUpperCase() }}
      </span>
    </div>

    <div class="mt-4 grid gap-3 md:grid-cols-3">
      <div
        class="glass-sub flex items-start justify-between gap-3 rounded-lg border border-line p-3.5"
      >
        <div class="min-w-0">
          <label for="ag-sys-autoupdate" class="block text-sm font-medium text-white">
            Tự động cập nhật Blue-Green
          </label>
          <p class="mt-1 text-xs text-gray-400">
            {{
              autoUpdateInfo?.supported
                ? `Đang canh bản build mới · Slot ${autoUpdateInfo.activeSlot?.toUpperCase() || '?'}`
                : 'Không kết nối được aistudio-switch (:2049)'
            }}
          </p>
          <p v-if="autoUpdateInfo?.lastDeployAt" class="mt-1 font-mono text-[11px] text-gray-500">
            Lần cuối: {{ formatTime(autoUpdateInfo.lastDeployAt) }}
          </p>
        </div>
        <UiSwitch
          id="ag-sys-autoupdate"
          :model-value="Boolean(autoUpdateInfo?.enabled)"
          :disabled="busyAction !== ''"
          @update:model-value="emit('toggleAutoUpdate', $event)"
        />
      </div>

      <div
        class="glass-sub flex items-start justify-between gap-3 rounded-lg border border-line p-3.5"
      >
        <div class="min-w-0">
          <label for="ag-sys-autostart" class="block text-sm font-medium text-white">
            Tự chạy cùng Windows (Admin)
          </label>
          <p class="mt-1 text-xs text-gray-400">
            {{
              autoStartInfo?.supported
                ? autoStartInfo.elevated
                  ? `Task ${autoStartInfo.taskName} · RunLevel Highest`
                  : `Task ${autoStartInfo.taskName} · Sẽ cấp quyền Admin`
                : 'Chỉ hỗ trợ trên Windows'
            }}
          </p>
          <p v-if="autoStartInfo?.error" class="mt-1 text-[11px] text-amber-300">
            {{ autoStartInfo.error }}
          </p>
        </div>
        <UiSwitch
          id="ag-sys-autostart"
          :model-value="Boolean(autoStartInfo?.enabled)"
          :disabled="busyAction !== '' || !autoStartInfo?.supported"
          @update:model-value="emit('toggleAutoStart', $event)"
        />
      </div>

      <div
        class="glass-sub flex items-start justify-between gap-3 rounded-lg border border-line p-3.5"
      >
        <div class="min-w-0">
          <label for="ag-sys-hidenative" class="block text-sm font-medium text-white">
            Ẩn model gốc Antigravity
          </label>
          <p class="mt-1 text-xs text-gray-400">
            Chỉ giữ lại các model có nhãn AIStudio trong menu chọn mô hình cho gọn.
          </p>
        </div>
        <UiSwitch
          id="ag-sys-hidenative"
          :model-value="hideNativeModels"
          :disabled="busyAction !== ''"
          @update:model-value="emit('toggleHideNativeModels', $event)"
        />
      </div>
    </div>
  </article>
</template>
