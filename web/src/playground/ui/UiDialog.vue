<script setup lang="ts">
import {
  DialogClose,
  DialogContent,
  DialogOverlay,
  DialogPortal,
  DialogRoot,
  DialogTitle,
  VisuallyHidden,
} from 'reka-ui'
import { ref, watch } from 'vue'
import { useI18n } from '@/i18n'
import UiIcon from './UiIcon.vue'

const open = defineModel<boolean>('open', { required: true })
// headerless 的对话框不显示标题栏，标题只供读屏
// scrim 的对话框以 30% 不透明的页面底色盖住整个页面
// media 的对话框供看图片与视频，窗口窄时几乎占满屏幕宽度，内容左右贴边；--dialog-max-width 是对话框的最大宽度，内容可引用
withDefaults(
  defineProps<{
    title: string
    width?: string
    closable?: boolean
    headerless?: boolean
    scrim?: boolean
    media?: boolean
  }>(),
  { width: '560px', closable: true, headerless: false, scrim: false, media: false },
)
const { t } = useI18n()
// shown 在首次打开后保持为真，对话框首次打开前不挂载浮层与内容
const shown = ref(open.value)
watch(open, (value) => (shown.value ||= value))
</script>

<template>
  <DialogRoot v-model:open="open">
    <DialogPortal v-if="shown">
      <DialogOverlay class="ms-dialog-overlay" :class="{ 'ms-dialog-scrim': scrim }" />
      <DialogContent
        class="ms-dialog"
        :class="{ 'ms-dialog-media': media }"
        :style="{ width }"
        :aria-describedby="undefined"
      >
        <VisuallyHidden v-if="headerless" as-child>
          <DialogTitle>{{ title }}</DialogTitle>
        </VisuallyHidden>
        <div v-else class="ms-dialog-header">
          <span v-if="$slots.leading" class="ms-dialog-header-leading"
            ><slot name="leading"
          /></span>
          <DialogTitle class="ms-dialog-title">{{ title }}</DialogTitle>
          <span v-if="$slots.header" class="ms-dialog-header-actions"><slot name="header" /></span>
          <DialogClose
            v-if="closable"
            type="button"
            ms-button
            class="ms-button-borderless ms-button-icon"
            :aria-label="t('common.close')"
          >
            <UiIcon name="close" :size="20" />
          </DialogClose>
        </div>
        <div class="ms-dialog-content"><slot /></div>
        <div v-if="$slots.actions" class="ms-dialog-actions"><slot name="actions" /></div>
      </DialogContent>
    </DialogPortal>
  </DialogRoot>
</template>

<style scoped>
.ms-dialog-overlay {
  position: fixed;
  z-index: 900;
  inset: 0;
  background-color: var(--aurora-glass-overlay, rgba(4, 6, 15, 0.78));
  backdrop-filter: blur(16px);
  -webkit-backdrop-filter: blur(16px);
  animation: ms-overlay-enter 160ms ease-out;
}

.ms-dialog-overlay[data-state='closed'] {
  animation: ms-overlay-exit 120ms ease-in forwards;
}

.ms-dialog-scrim {
  background-color: var(--aurora-glass-overlay, rgba(4, 6, 15, 0.82));
}

.ms-dialog {
  --dialog-max-width: 80vw;

  position: fixed;
  z-index: 901;
  top: 50%;
  left: 50%;
  display: flex;
  flex-direction: column;
  max-width: var(--dialog-max-width);
  max-height: calc(100dvh - 48px);
  border: 1px solid rgba(199, 210, 254, 0.2);
  border-radius: 16px;
  background: var(--aurora-glass-modal, rgba(13, 17, 34, 0.94));
  backdrop-filter: blur(28px) saturate(145%);
  -webkit-backdrop-filter: blur(28px) saturate(145%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.16),
    0 24px 64px -12px rgba(2, 4, 12, 0.88);
  color: var(--color-v3-text);
  transform: translate(-50%, -50%);
  animation: ms-dialog-enter 200ms cubic-bezier(0.22, 1, 0.36, 1);
}

.ms-dialog[data-state='closed'] {
  animation: ms-dialog-exit 130ms ease-in forwards;
}

@media screen and (max-width: 600px) {
  .ms-dialog {
    --dialog-max-width: calc(100vw - 32px);
  }

  .ms-dialog-media .ms-dialog-content {
    padding-inline: 0;
  }
}

.ms-dialog-media {
  --dialog-max-width: max(80vw, min(100vw - 32px, 1000px));
}

/* 媒体对话框打开时，左右滑动与放大后拖到头不触发浏览器的前进与后退 */
:global(:root:has(.ms-dialog-media)) {
  overscroll-behavior-x: none;
}

.ms-dialog-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 1px;
  padding: 20px 20px 14px;
  border-bottom: 1px solid rgba(199, 210, 254, 0.08);
  color: var(--mat-sys-on-surface);
  font-size: 16px;
  font-weight: 600;
  line-height: 24px;
}

.ms-dialog-header-leading {
  display: flex;
  margin-left: -8px;
}

.ms-dialog-header-leading + .ms-dialog-title {
  margin-right: auto;
}

.ms-dialog-header-actions {
  display: flex;
  margin-right: -8px;
  margin-left: auto;
}

.ms-dialog-title {
  margin: 0;
  font: inherit;
}

.ms-dialog-content {
  min-height: 0;
  overflow: auto;
  padding: 16px 20px 20px;
  color: var(--mat-sys-on-surface-variant);
  line-height: 19px;
}

.ms-dialog-actions {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  padding: 12px 20px 18px;
  border-top: 1px solid rgba(199, 210, 254, 0.1);
}

@keyframes ms-overlay-enter {
  from {
    opacity: 0;
  }
}

@keyframes ms-overlay-exit {
  to {
    opacity: 0;
  }
}

@keyframes ms-dialog-enter {
  from {
    opacity: 0;
    transform: translate(-50%, -48%) scale(0.95);
  }
}

@keyframes ms-dialog-exit {
  to {
    opacity: 0;
    transform: translate(-50%, -49%) scale(0.97);
  }
}
</style>
