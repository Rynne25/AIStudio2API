<script setup lang="ts">
import { computed, ref, useId } from 'vue'
import { PopoverContent, PopoverPortal, PopoverRoot, PopoverTrigger } from 'reka-ui'
import UiIcon from './UiIcon.vue'
import { selectTriggerClass } from './UiSelect.vue'

defineOptions({ inheritAttrs: false })

const props = defineProps<{
  label: string
  options: string[]
  selected: string[]
  // format 返回取值的显示与搜索文字，提供 option 插槽时只用于搜索
  format: (value: string) => string
  searchLabel: string
  emptyLabel: string
  clearLabel: string
  disabled?: boolean
  // badge 是触发器上代替选中数显示的文字，空串时不显示
  badge?: string
  // field 表示触发器使用表单下拉框的样式
  field?: boolean
}>()
const emit = defineEmits<{ change: [values: string[]] }>()

const id = useId()
const query = ref('')
const visible = computed(() => {
  const needle = query.value.trim().toLowerCase()
  const values = [...new Set([...props.selected, ...props.options])]
  return needle === ''
    ? values
    : values.filter((value) => props.format(value).toLowerCase().includes(needle))
})

function toggle(value: string, checked: boolean): void {
  emit(
    'change',
    checked ? [...props.selected, value] : props.selected.filter((item) => item !== value),
  )
}
</script>

<template>
  <PopoverRoot @update:open="(value: boolean) => value && (query = '')">
    <PopoverTrigger
      v-bind="$attrs"
      :class="
        field
          ? selectTriggerClass
          : [
              'flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs transition-colors data-[state=open]:border-cyan-400/60',
              selected.length > 0
                ? 'border-indigo-400/45 bg-indigo-500/16 text-indigo-100 shadow-[inset_0_1px_0_rgba(255,255,255,0.1)]'
                : 'border-line bg-[rgba(8,11,24,0.62)] text-gray-200 hover:border-indigo-300/35 hover:text-white',
            ]
      "
    >
      <span class="min-w-0 truncate" :class="{ 'flex-1': field }">{{ label }}</span>
      <span
        v-if="selected.length > 0 && badge !== ''"
        class="shrink-0 rounded bg-indigo-500/30 px-1 text-xs text-indigo-100 tabular-nums"
        >{{ badge ?? selected.length }}</span
      >
      <UiIcon name="chevronDown" :size="12" class="text-gray-500" />
    </PopoverTrigger>
    <PopoverPortal>
      <PopoverContent
        align="start"
        :side-offset="6"
        :collision-padding="12"
        class="ui-popover glass-popover z-[80] w-80 max-w-[var(--reka-popover-content-available-width)] min-w-[var(--reka-popover-trigger-width)] rounded-xl p-2"
      >
        <label class="relative mb-2 block">
          <span class="sr-only">{{ searchLabel }}</span>
          <UiIcon
            name="search"
            :size="13"
            class="pointer-events-none absolute top-1/2 left-2 -translate-y-1/2 text-gray-500"
          />
          <input
            v-model="query"
            type="search"
            :placeholder="searchLabel"
            class="w-full rounded-lg border border-line bg-[rgba(8,11,24,0.62)] py-1.5 pr-2 pl-7 text-xs text-white transition focus:border-cyan-400/60 focus:outline-none"
          />
        </label>
        <fieldset class="max-h-64 min-w-0 overflow-y-auto">
          <legend class="sr-only">{{ label }}</legend>
          <p v-if="visible.length === 0" class="px-2 py-3 text-center text-xs text-gray-500">
            {{ emptyLabel }}
          </p>
          <label
            v-for="(value, index) in visible"
            :key="value"
            :for="`${id}-${index}`"
            class="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-xs text-gray-300 hover:bg-raised"
          >
            <input
              :id="`${id}-${index}`"
              type="checkbox"
              :checked="selected.includes(value)"
              :disabled="disabled"
              @change="toggle(value, ($event.target as HTMLInputElement).checked)"
            />
            <slot name="option" :value="value">
              <span v-tooltip.overflow="format(value)" class="min-w-0 flex-1 truncate">{{
                format(value)
              }}</span>
            </slot>
          </label>
        </fieldset>
        <div v-if="selected.length > 0" class="mt-2 border-t border-line pt-2">
          <button
            type="button"
            class="w-full rounded px-2 py-1 text-left text-xs text-gray-400 hover:bg-raised hover:text-white"
            :disabled="disabled"
            @click="emit('change', [])"
          >
            {{ clearLabel }}
          </button>
        </div>
      </PopoverContent>
    </PopoverPortal>
  </PopoverRoot>
</template>
