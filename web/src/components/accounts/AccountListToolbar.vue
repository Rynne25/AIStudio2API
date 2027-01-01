<script setup lang="ts">
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from 'reka-ui'
import { useI18n, type TranslationKey } from '@/i18n'
import UiIcon from '../UiIcon.vue'

type SortKey = 'name' | 'added' | 'state' | 'tier'

defineProps<{
  allSelected: boolean
  someSelected: boolean
  selectedCount: number
  visibleCount: number
  refreshTotal: number
  bulkDisabled: (enabled: boolean) => boolean
  sortKeys: readonly SortKey[]
  sort: { key: SortKey; descending: boolean }
  sortLabels: Record<SortKey, TranslationKey>
  sortDirectionKey: (key: SortKey, descending: boolean) => TranslationKey
}>()

const emit = defineEmits<{
  toggleAll: []
  bulkSetEnabled: [enabled: boolean]
  bulkRefresh: []
  bulkDelete: []
  toggleSort: [key: SortKey]
}>()

const { t } = useI18n()
</script>

<template>
  <div
    class="flex min-h-10 flex-wrap items-center gap-x-3 gap-y-1.5 border-b border-line px-4 py-1.5 text-xs"
  >
    <label class="flex shrink-0 cursor-pointer items-center gap-3">
      <input
        class="h-4 w-4 shrink-0 accent-blue-600"
        type="checkbox"
        :checked="allSelected"
        :indeterminate.prop="someSelected"
        :aria-label="t('accounts.selectAllRows')"
        @change="emit('toggleAll')"
      />
      <span class="whitespace-nowrap text-gray-400 tabular-nums">{{
        selectedCount > 0
          ? t('accounts.selectedCount').replace('{count}', String(selectedCount))
          : t(visibleCount === 1 ? 'accounts.totalCountOne' : 'accounts.totalCount').replace(
              '{count}',
              String(visibleCount),
            )
      }}</span>
    </label>
    <DropdownMenuRoot v-if="selectedCount > 0" :modal="false">
      <DropdownMenuTrigger
        class="flex items-center gap-1 rounded bg-raised px-2 py-0.5 text-xs text-gray-200 transition hover:bg-line"
      >
        {{ t('accounts.bulk') }}
        <UiIcon name="chevronDown" :size="13" />
      </DropdownMenuTrigger>
      <DropdownMenuPortal>
        <DropdownMenuContent
          align="start"
          :side-offset="4"
          class="glass-popover z-[60] min-w-36 rounded-xl p-1 shadow-xl"
        >
          <DropdownMenuItem
            class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
            :disabled="bulkDisabled(true)"
            @select="emit('bulkSetEnabled', true)"
          >
            <UiIcon name="success" :size="15" />
            {{ t('common.enable') }}
          </DropdownMenuItem>
          <DropdownMenuItem
            class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
            :disabled="bulkDisabled(false)"
            @select="emit('bulkSetEnabled', false)"
          >
            <UiIcon name="disable" :size="15" />
            {{ t('common.disable') }}
          </DropdownMenuItem>
          <DropdownMenuItem
            class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
            :disabled="bulkDisabled(false) || refreshTotal > 0"
            @select="emit('bulkRefresh')"
          >
            <UiIcon name="refresh" :size="15" />
            {{ t('accounts.refresh') }}
          </DropdownMenuItem>
          <DropdownMenuSeparator class="my-1 h-px bg-line" />
          <DropdownMenuItem
            class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-red-400 outline-none data-[highlighted]:bg-raised"
            @select="emit('bulkDelete')"
          >
            <UiIcon name="trash" :size="15" />
            {{ t('common.delete') }}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenuPortal>
    </DropdownMenuRoot>
    <div
      class="ml-auto flex min-w-0 max-w-full flex-wrap items-center gap-x-3 gap-y-1 @max-sm:ml-0"
    >
      <span id="account-sort-label" class="whitespace-nowrap text-gray-500">{{
        t('accounts.sort')
      }}</span>
      <span class="h-3 w-px shrink-0 bg-line @max-sm:hidden" aria-hidden="true" />
      <div
        role="group"
        aria-labelledby="account-sort-label"
        class="flex flex-wrap items-center gap-x-3 gap-y-1"
      >
        <button
          v-for="key in sortKeys"
          :key="key"
          v-tooltip="
            sort.key === key
              ? t('accounts.sortClickAgain').replace(
                  '{direction}',
                  t(sortDirectionKey(key, !sort.descending)),
                )
              : t(sortDirectionKey(key, key === 'added'))
          "
          type="button"
          class="inline-flex items-center gap-1 whitespace-nowrap transition-colors hover:text-gray-200"
          :class="sort.key === key ? 'text-gray-200' : 'text-gray-500'"
          :aria-pressed="sort.key === key"
          :aria-label="
            sort.key === key
              ? `${t(sortLabels[key])} · ${t(sortDirectionKey(key, sort.descending))}`
              : t(sortLabels[key])
          "
          @click="emit('toggleSort', key)"
        >
          {{ t(sortLabels[key]) }}
          <UiIcon
            v-if="sort.key === key"
            name="chevronDown"
            :size="11"
            :class="sort.descending ? '' : 'rotate-180'"
          />
        </button>
      </div>
    </div>
  </div>
</template>
