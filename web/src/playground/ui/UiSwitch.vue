<script setup lang="ts">
import { SwitchRoot, SwitchThumb } from 'reka-ui'

const model = defineModel<boolean>({ required: true })
defineProps<{ id?: string; disabled?: boolean; label?: string }>()
</script>

<template>
  <SwitchRoot
    v-bind="id === undefined ? {} : { id }"
    v-model="model"
    :disabled="disabled"
    :aria-label="label"
    class="ms-switch"
  >
    <span class="ms-switch-track" />
    <SwitchThumb class="ms-switch-handle" />
  </SwitchRoot>
</template>

<style scoped>
/* 尺寸、颜色与过渡取官网 mat-slide-toggle 与 AI Studio 主题令牌 */
.ms-switch {
  position: relative;
  display: inline-flex;
  flex-shrink: 0;
  align-items: center;
  width: 34px;
  padding: 0;
  border: none;
  background: none;
  cursor: pointer;
}

.ms-switch:disabled {
  cursor: default;
}

.ms-switch:focus-visible {
  outline: 2px solid var(--color-v3-text-link);
  outline-offset: 2px;
}

.ms-switch-track {
  position: relative;
  width: 100%;
  height: 20px;
  overflow: hidden;
  border-radius: 10px;
}

.ms-switch:disabled .ms-switch-track {
  opacity: 0.12;
}

.ms-switch-track::before,
.ms-switch-track::after {
  position: absolute;
  inset: 0;
  box-sizing: border-box;
  border: 1px solid rgba(199, 210, 254, 0.22);
  border-radius: inherit;
  content: '';
  transition:
    opacity 160ms ease,
    box-shadow 160ms ease;
}

.ms-switch-track::before {
  background: rgba(255, 255, 255, 0.08);
}

.ms-switch-track::after {
  border-color: rgba(165, 243, 252, 0.35);
  background: linear-gradient(135deg, #6366f1 0%, #22d3ee 100%);
  box-shadow: 0 0 14px -2px rgba(34, 211, 238, 0.55);
  opacity: 0;
}

.ms-switch[data-state='checked'] .ms-switch-track::before {
  opacity: 0;
}

.ms-switch[data-state='checked'] .ms-switch-track::after {
  opacity: 1;
}

.ms-switch:disabled .ms-switch-track::before,
.ms-switch:disabled .ms-switch-track::after {
  border-color: var(--mat-sys-on-surface);
}

.ms-switch:disabled .ms-switch-track::before {
  background: var(--mat-sys-surface-variant);
}

.ms-switch:disabled .ms-switch-track::after {
  background: var(--mat-sys-on-surface);
}

.ms-switch-handle {
  position: absolute;
  top: 50%;
  left: 0;
  width: 14px;
  height: 14px;
  margin: 0 3px;
  border-radius: 50%;
  background-color: #cbd5e1;
  box-shadow: 0 1px 3px rgba(2, 4, 12, 0.45);
  transform: translateY(-50%);
  transition:
    margin 180ms cubic-bezier(0.22, 1, 0.36, 1),
    background-color 160ms ease,
    box-shadow 160ms ease;
}

.ms-switch[data-state='checked'] .ms-switch-handle {
  margin: 0 17px;
  background-color: #ffffff;
  box-shadow: 0 0 8px rgba(103, 232, 249, 0.75);
}

.ms-switch:not(:disabled):active[data-state='unchecked'] .ms-switch-handle {
  background-color: var(--mat-sys-on-surface-variant);
}

.ms-switch:not(:disabled):active[data-state='checked'] .ms-switch-handle {
  background-color: var(--mat-sys-primary-container);
}

.ms-switch:disabled[data-state='unchecked'] .ms-switch-handle {
  background-color: color-mix(in srgb, var(--mat-sys-on-surface) 38%, transparent);
}

.ms-switch:disabled[data-state='checked'] .ms-switch-handle {
  background-color: var(--mat-sys-surface);
}
</style>
