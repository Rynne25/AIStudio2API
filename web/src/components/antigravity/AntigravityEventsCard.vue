<script setup lang="ts">
import type { TokenSaverEvent } from '@/types'
import { formatCompact, formatPct, formatTime } from './helpers'

defineProps<{
  events: TokenSaverEvent[]
}>()
</script>

<template>
  <article class="aurora-enter rounded-xl border border-line bg-panel p-5 backdrop-blur-xl">
    <div class="flex items-center justify-between border-b border-line pb-3">
      <h3 class="text-sm font-semibold text-white">Nhật ký nén gần đây</h3>
      <span class="font-mono text-xs text-gray-400 tabular-nums">{{ events.length }} dòng</span>
    </div>

    <div class="table-scroll mt-3 max-h-96">
      <table class="w-full text-left text-xs">
        <thead
          class="sticky top-0 border-b border-line bg-overlay/90 text-gray-400 backdrop-blur-md"
        >
          <tr>
            <th class="py-2 pr-3 font-medium">Thời gian</th>
            <th class="px-2 py-2 font-medium">Mô hình</th>
            <th class="px-2 py-2 text-right font-medium">Trước</th>
            <th class="px-2 py-2 text-right font-medium">Sau</th>
            <th class="px-2 py-2 text-right font-medium">Tiết kiệm</th>
            <th class="px-2 py-2 text-right font-medium">Tỉ lệ</th>
            <th class="px-2 py-2 font-medium">Tầng áp dụng</th>
            <th class="py-2 pl-2 text-right font-medium">Độ trễ</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-line font-mono tabular-nums">
          <tr v-if="events.length === 0">
            <td colspan="8" class="py-6 text-center font-sans text-gray-400">
              Chưa có request nào đi qua Token Saver.
            </td>
          </tr>
          <tr v-for="ev in events" :key="ev.eventId" class="transition hover:bg-indigo-500/[0.06]">
            <td class="py-2 pr-3 whitespace-nowrap text-gray-400">{{ formatTime(ev.ts) }}</td>
            <td class="px-2 py-2 whitespace-nowrap text-gray-200">{{ ev.model }}</td>
            <td class="px-2 py-2 text-right text-gray-400">
              {{ formatCompact(ev.tokensBeforeEst) }}
            </td>
            <td class="px-2 py-2 text-right text-gray-200">
              {{ formatCompact(ev.tokensAfterEst) }}
            </td>
            <td class="px-2 py-2 text-right text-cyan-300">
              {{ formatCompact(ev.tokensSaved) }}
            </td>
            <td class="px-2 py-2 text-right text-sky-300">{{ formatPct(ev.savedPct) }}</td>
            <td class="px-2 py-2 whitespace-nowrap text-indigo-200">
              {{ ev.layers.join(', ') || '—' }}
            </td>
            <td class="py-2 pl-2 text-right text-gray-400">{{ Math.round(ev.compressMs) }} ms</td>
          </tr>
        </tbody>
      </table>
    </div>
  </article>
</template>
