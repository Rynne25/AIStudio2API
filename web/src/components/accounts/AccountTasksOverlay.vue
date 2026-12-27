<script setup lang="ts">
import { useI18n, type TranslationKey } from '@/i18n'
import { waitsForCamoufox } from '@/camoufox'
import type { AccountTask, AccountTaskItem, PreparationStatus } from '@/types'
import { reasonClass } from './accountReason'
import AutoDismissRow from '../AutoDismissRow.vue'
import CamoufoxProgressBar from '../CamoufoxProgressBar.vue'
import UiIcon from '../UiIcon.vue'

defineProps<{
  panelActive: boolean
  listedTasks: AccountTask[]
  taskTitles: Record<AccountTask['kind'], TranslationKey>
  taskStatus: (task: AccountTask) => string
  taskElapsed: (task: AccountTask) => string
  taskFinished: (task: AccountTask) => number
  taskStep: (item: AccountTaskItem) => string
  taskStates: Record<AccountTaskItem['state'], TranslationKey>
  taskError: (item: AccountTaskItem) => string
  camoufoxSize: string
  camoufoxPercent: number | null
  camoufox: PreparationStatus | undefined
}>()

const emit = defineEmits<{
  openViewer: [task: AccountTask]
  dismissTask: [task: AccountTask]
  showTaskError: [task: AccountTask, item: AccountTaskItem]
  showTaskNote: [task: AccountTask, item: AccountTaskItem]
}>()

const { t } = useI18n()
</script>

<template>
  <Transition name="notice">
    <ul
      v-if="listedTasks.length > 0"
      v-show="panelActive"
      class="glass-popover pointer-events-auto max-h-60 w-full divide-y divide-line/60 overflow-y-auto rounded-xl border-line-strong shadow-xl sm:w-[28rem]"
      :aria-label="t('accounts.tasks')"
    >
      <AutoDismissRow
        v-for="task in listedTasks"
        :key="task.id"
        class="px-4 py-2.5"
        :active="task.state === 'done' && task.items.every((item) => item.state === 'done')"
        @dismiss="emit('dismissTask', task)"
      >
        <div class="flex h-7 items-center gap-2">
          <UiIcon
            :name="
              task.state === 'running' ? 'spinner' : task.state === 'done' ? 'success' : 'warning'
            "
            :size="15"
            class="shrink-0"
            :class="task.state === 'failed' ? 'text-red-400' : 'text-gray-400'"
          />
          <span class="shrink-0 text-sm font-medium whitespace-nowrap text-white">{{
            t(taskTitles[task.kind])
          }}</span>
          <span
            v-if="task.items.length > 1"
            class="grid shrink-0 text-xs text-gray-500 tabular-nums"
          >
            <span class="invisible [grid-area:1/1]" aria-hidden="true"
              >{{ task.items.length }}/{{ task.items.length }}</span
            >
            <span class="[grid-area:1/1]">{{ taskFinished(task) }}/{{ task.items.length }}</span>
          </span>
          <span
            v-if="task.items.length > 1 && task.state === 'running'"
            v-tooltip.overflow="taskStatus(task)"
            class="min-w-0 truncate text-xs whitespace-nowrap text-gray-500 tabular-nums"
            >{{ taskStatus(task) }}</span
          >
          <div class="ml-auto grid shrink-0 place-items-center">
            <span
              class="invisible inline-flex h-7 items-center border border-transparent px-2.5 text-xs whitespace-nowrap [grid-area:1/1]"
              aria-hidden="true"
              >{{ t('common.cancel') }}</span
            >
            <button
              v-if="task.state === 'running'"
              type="button"
              class="inline-flex h-7 w-full items-center justify-center rounded border border-line bg-raised px-2.5 text-xs whitespace-nowrap text-gray-300 transition hover:bg-line [grid-area:1/1]"
              @click="emit('dismissTask', task)"
            >
              {{ t('common.cancel') }}
            </button>
            <button
              v-else
              v-tooltip="t('common.close')"
              type="button"
              class="flex size-7 items-center justify-center justify-self-end rounded text-gray-400 transition hover:bg-line hover:text-gray-200 [grid-area:1/1]"
              :aria-label="t('common.close')"
              @click="emit('dismissTask', task)"
            >
              <UiIcon name="close" :size="14" />
            </button>
          </div>
        </div>
        <div
          v-if="task.items.length === 1"
          class="mt-1 flex h-5 items-center gap-x-2 pl-[23px] text-xs"
        >
          <span
            v-tooltip.overflow="task.items[0]!.label"
            class="min-w-24 flex-1 basis-0 truncate text-gray-400"
            >{{ task.items[0]!.label }}</span
          >
          <span
            v-if="task.state === 'running'"
            v-tooltip.overflow="taskStatus(task)"
            class="min-w-0 truncate whitespace-nowrap text-gray-500 tabular-nums"
            >{{ taskStatus(task) }}</span
          >
          <button
            v-if="task.items[0]!.state === 'failed'"
            type="button"
            :class="reasonClass"
            @click="emit('showTaskError', task, task.items[0]!)"
          >
            {{ t('accounts.reason') }}
          </button>
          <button
            v-else-if="task.items[0]!.state === 'running' && task.items[0]!.note"
            type="button"
            :class="reasonClass"
            @click="emit('showTaskNote', task, task.items[0]!)"
          >
            {{ t('accounts.verifyCheckFailed') }}
          </button>
          <button
            v-if="task.state === 'running' && task.view"
            type="button"
            class="ml-auto inline-flex h-5 shrink-0 items-center rounded border border-line bg-raised px-2 text-xs whitespace-nowrap text-gray-300 transition hover:bg-line"
            @click="emit('openViewer', task)"
          >
            {{
              t(
                task.kind === 'verify' || task.items[0]?.step === 'verify'
                  ? 'accounts.liveShowVerify'
                  : 'accounts.liveShow',
              )
            }}
          </button>
        </div>
        <CamoufoxProgressBar
          v-if="waitsForCamoufox(task, camoufox)"
          class="absolute inset-x-4 bottom-1"
          :label="t('accounts.downloadingBrowser')"
          :percent="camoufoxPercent"
          :size-text="camoufoxSize"
        />
        <ul
          v-if="task.items.length > 1"
          class="mt-2 max-h-40 space-y-1 overflow-y-auto border-t border-line/60 pt-2"
        >
          <li
            v-for="(item, index) in task.items"
            :key="index"
            class="flex min-h-[1.125rem] items-center gap-2.5 text-xs"
          >
            <UiIcon
              v-if="item.state !== 'pending'"
              :name="
                item.state === 'running' ? 'spinner' : item.state === 'done' ? 'check' : 'warning'
              "
              :size="13"
              class="shrink-0"
              :class="item.state === 'failed' ? 'text-red-400' : 'text-gray-400'"
            />
            <span v-else class="w-[13px] shrink-0"></span>
            <span class="sr-only">{{ t(taskStates[item.state]) }}</span>
            <span class="flex min-w-0 flex-1 items-center gap-x-2 overflow-hidden">
              <span
                v-tooltip.overflow="item.label"
                class="min-w-0 truncate"
                :class="item.state === 'pending' ? 'text-gray-500' : 'text-gray-300'"
                >{{ item.label }}</span
              >
              <span
                v-if="item.state === 'running'"
                class="flex min-w-0 items-center gap-x-1 text-gray-500"
              >
                <span
                  v-if="item.step"
                  v-tooltip.overflow="taskStep(item)"
                  class="min-w-0 truncate"
                  >{{ taskStep(item) }}</span
                >
                <span class="shrink-0 tabular-nums"
                  ><template v-if="item.step">· </template>{{ taskElapsed(task) }}</span
                >
              </span>
            </span>
            <button
              v-if="item.state === 'failed'"
              type="button"
              :class="reasonClass"
              @click="emit('showTaskError', task, item)"
            >
              {{ t('accounts.reason') }}
            </button>
          </li>
        </ul>
      </AutoDismissRow>
    </ul>
  </Transition>
</template>
