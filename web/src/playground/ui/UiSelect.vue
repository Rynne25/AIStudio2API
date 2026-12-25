<script setup lang="ts">
import { keepPrimarySelect, useSelectOptions } from '@/components/UiSelect.vue'
import {
  SelectContent,
  SelectItem,
  SelectItemText,
  SelectPortal,
  SelectRoot,
  SelectTrigger,
  SelectViewport,
} from 'reka-ui'
import { ref } from 'vue'
import type { IconName } from './icons'
import UiIcon from './UiIcon.vue'

defineOptions({ inheritAttrs: false })

const model = defineModel<string | number>()
defineProps<{ disabled?: boolean; icon?: IconName }>()
const { options, selectedLabel, selectedKey } = useSelectOptions(model)
// primed 在触发器首次获得焦点或首次打开后为真，此前不挂载选项列表
const primed = ref(false)
</script>

<template>
  <SelectRoot v-model="selectedKey" :disabled="disabled" @update:open="primed = true">
    <SelectTrigger v-bind="$attrs" class="ms-select-trigger" @focus="primed = true">
      <UiIcon v-if="icon" :name="icon" :size="18" />
      <span class="ms-select-value">{{ selectedLabel }}</span>
      <UiIcon name="chevronDown" :size="20" class="ms-select-arrow" />
    </SelectTrigger>
    <SelectPortal v-if="primed">
      <SelectContent position="popper" :side-offset="0" class="ms-select-panel">
        <SelectViewport @pointerup.capture="keepPrimarySelect">
          <SelectItem
            v-for="(option, index) in options"
            :key="`${index}:${option.value}`"
            v-tooltip.left="option.title"
            :value="String(index)"
            :disabled="option.disabled"
            class="ms-select-option"
          >
            <SelectItemText v-tooltip.overflow="option.label" class="ms-select-option-text">{{
              option.label
            }}</SelectItemText>
          </SelectItem>
        </SelectViewport>
      </SelectContent>
    </SelectPortal>
  </SelectRoot>
</template>

<style>
.ms-select-trigger {
  display: flex;
  align-items: center;
  gap: 6px;
  height: 32px;
  min-width: 0;
  padding: 0 6px 0 10px;
  border: 1px solid rgba(199, 210, 254, 0.16);
  border-radius: 10px;
  background: rgba(18, 22, 42, 0.62);
  backdrop-filter: blur(18px);
  -webkit-backdrop-filter: blur(18px);
  color: var(--color-on-surface);
  cursor: pointer;
  font-size: 14px;
  font-weight: 400;
  line-height: 21px;
  text-align: left;
  transition:
    border-color 0.16s ease,
    box-shadow 0.16s ease,
    background-color 0.16s ease;
}

.ms-select-trigger:hover {
  border-color: rgba(165, 180, 252, 0.34);
  background: rgba(24, 30, 56, 0.76);
}

.ms-select-trigger[data-state='open'],
.ms-select-trigger:focus-visible {
  border-color: rgba(129, 140, 248, 0.65);
  box-shadow: 0 0 0 1px rgba(129, 140, 248, 0.32);
  outline: none;
}

.ms-select-trigger[data-disabled] {
  border-color: var(--color-v3-text-disable);
  background-color: var(--color-v3-surface-container);
  color: color-mix(in srgb, var(--color-on-surface) 38%, transparent);
  cursor: default;
}

.ms-select-value {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.ms-select-arrow {
  flex-shrink: 0;
  color: var(--color-v3-text-var);
  transition: transform 140ms cubic-bezier(0.22, 1, 0.36, 1);
}

.ms-select-trigger[data-state='open'] .ms-select-arrow {
  color: #67e8f9;
  transform: rotate(180deg);
}

.ms-select-panel {
  position: relative;
  z-index: 1000;
  box-sizing: border-box;
  min-width: var(--reka-select-trigger-width);
  max-width: var(--reka-select-content-available-width);
  max-height: min(275px, var(--reka-select-content-available-height));
  overflow: hidden;
  margin-top: 4px;
  padding: 4px;
  border: 1px solid rgba(199, 210, 254, 0.2);
  border-radius: 12px;
  background: var(--aurora-glass-popover, rgba(15, 19, 38, 0.95));
  backdrop-filter: blur(28px) saturate(145%);
  -webkit-backdrop-filter: blur(28px) saturate(145%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.14),
    0 20px 48px -10px rgba(2, 4, 12, 0.88);
  color: var(--color-v3-text);
  transform-origin: top center;
  animation: ms-select-enter 140ms cubic-bezier(0.22, 1, 0.36, 1) forwards;
}

.ms-select-panel[data-side='top'] {
  margin-top: 0;
  margin-bottom: 4px;
  transform-origin: bottom center;
}

@keyframes ms-select-enter {
  from {
    opacity: 0;
    transform: translateY(-4px) scale(0.97);
  }

  to {
    opacity: 1;
    transform: none;
  }
}

.ms-select-option {
  display: flex;
  align-items: center;
  min-height: 36px;
  margin: 2px 0;
  padding: 6px 10px;
  border-radius: 8px;
  color: rgb(0 0 0 / 87%);
  font-size: 14px;
  font-weight: 500;
  line-height: 21px;
  white-space: nowrap;
  cursor: pointer;
  outline: none;
  user-select: none;
  transition:
    background 0.12s ease,
    color 0.12s ease;
}

:root[data-theme='dark'] .ms-select-option {
  color: #e2e8f0;
}

.ms-select-option[data-highlighted] {
  background: rgba(165, 180, 252, 0.14);
  color: #f8fafc;
}

.ms-select-option[data-state='checked'] {
  background: linear-gradient(90deg, rgba(99, 102, 241, 0.26) 0%, rgba(34, 211, 238, 0.14) 100%);
  color: #67e8f9;
}

.ms-select-option[data-disabled] {
  color: var(--color-v3-text-disable);
  cursor: default;
}

.ms-select-option-text {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
}
</style>
