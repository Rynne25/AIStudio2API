<script setup lang="ts">
import { PopoverClose, PopoverContent, PopoverPortal, PopoverRoot, PopoverTrigger } from 'reka-ui'
import { computed } from 'vue'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import UiIcon from '@/playground/ui/UiIcon.vue'

const props = defineProps<{ adminUsername: string }>()
const emit = defineEmits<{ logout: [] }>()
const { t } = useI18n()
const { status, serviceState, startPending, stopPending, startService, stopService } = useConsole()
const version = computed(() => status.value?.version || '—')
const stateLabel = computed(() => t(`state.${serviceState.value}`))
// serviceStates 是标题栏徽标可能显示的服务状态，各状态文案叠放在同一格，徽标宽度取最长的一项
const serviceStates = ['running', 'launching', 'stopping', 'stopped', 'unavailable'] as const
// avatarPalette 是 Google 账户默认头像的底色
const avatarPalette = ['#4f46e5', '#0891b2', '#6366f1', '#e11d48', '#7c3aed', '#db2777', '#0284c7']
const name = computed(() => props.adminUsername || 'AIStudio2API')
const avatar = computed(() => ({
  letter: name.value.charAt(0).toUpperCase(),
  color: avatarPalette[name.value.charCodeAt(0) % avatarPalette.length],
}))
</script>

<template>
  <PopoverRoot>
    <PopoverTrigger
      v-tooltip="`${t('app.status')}: ${stateLabel}`"
      ms-button
      class="account-switcher-button ms-button-primary"
      :aria-label="`${t('app.status')}: ${stateLabel}`"
    >
      <span
        v-if="adminUsername"
        class="avatar"
        :style="{ backgroundColor: avatar.color }"
        aria-hidden="true"
        >{{ avatar.letter }}</span
      >
      <img v-else src="/favicon.svg" alt="" class="avatar-icon" aria-hidden="true" />
      <span class="account-switcher-labels">
        <span
          v-if="adminUsername"
          v-tooltip.overflow="adminUsername"
          class="account-switcher-text"
          >{{ adminUsername }}</span
        >
        <span class="navbar-badge"
          ><span class="status-dot" :class="serviceState"></span
          ><span class="badge-labels"
            ><span
              v-for="state in serviceStates"
              :key="state"
              :class="{ inactive: state !== serviceState }"
              >{{ t(`state.${state}`) }}</span
            ></span
          ></span
        >
      </span>
    </PopoverTrigger>
    <PopoverPortal>
      <PopoverContent side="top" align="start" :side-offset="8" class="account-panel">
        <div class="panel-top">
          <span class="panel-product">AIStudio2API</span>
          <PopoverClose
            ms-button
            class="panel-close ms-button-borderless ms-button-icon"
            :aria-label="t('common.close')"
          >
            <UiIcon name="close" :size="20" />
          </PopoverClose>
        </div>
        <div class="panel-header">
          <span
            v-if="adminUsername"
            class="avatar large"
            :style="{ backgroundColor: avatar.color }"
            aria-hidden="true"
            >{{ avatar.letter }}</span
          >
          <img v-else src="/favicon.svg" alt="" class="avatar-icon large" aria-hidden="true" />
          <div class="panel-title">
            <div class="panel-name">{{ name }}</div>
            <div class="panel-detail">{{ version }} · {{ stateLabel }}</div>
          </div>
        </div>
        <button
          v-if="serviceState === 'stopped'"
          type="button"
          ms-button
          class="ms-button-as ms-button-large ms-button-secondary"
          :disabled="startPending || stopPending"
          @click="startService"
        >
          <UiIcon v-if="startPending" name="spinner" :size="18" />
          {{ t('app.start') }}
        </button>
        <button
          v-else-if="serviceState !== 'unavailable'"
          type="button"
          ms-button
          class="ms-button-as ms-button-large ms-button-primary"
          :disabled="stopPending || serviceState === 'stopping'"
          @click="stopService"
        >
          <UiIcon v-if="stopPending || serviceState === 'stopping'" name="spinner" :size="18" />
          {{ t('app.stop') }}
        </button>
        <button
          v-if="adminUsername"
          type="button"
          ms-button
          class="ms-button-as ms-button-large ms-button-primary"
          @click="emit('logout')"
        >
          {{ t('auth.logout') }}
        </button>
      </PopoverContent>
    </PopoverPortal>
  </PopoverRoot>
</template>

<style scoped>
.account-switcher-button {
  display: flex;
  align-items: center;
  justify-content: start;
  gap: 8px;
  width: 100%;
  height: auto;
  margin-top: 2px;
  padding: 8px 10px;
  border: 1px solid rgba(199, 210, 254, 0.14);
  border-radius: 12px;
  background: rgba(255, 255, 255, 0.04);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08);
  color: var(--color-v3-text);
}

.account-switcher-button:hover {
  border-color: rgba(165, 180, 252, 0.3);
  background: rgba(165, 180, 252, 0.1);
}

.account-switcher-labels {
  display: flex;
  flex: 1;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 8px;
  min-width: 0;
}

.account-switcher-text {
  display: block;
  min-width: 0;
  max-width: 100%;
  overflow: hidden;
  color: var(--color-v3-text-var);
  font-size: 12px;
  font-weight: 400;
  line-height: 26px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.navbar-badge {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  gap: 6px;
  margin-left: auto;
  padding: 3px 8px;
  border: 1px solid rgba(199, 210, 254, 0.14);
  border-radius: 9999px;
  background: rgba(8, 11, 24, 0.56);
  color: var(--color-v3-text);
  font-size: 11px;
  font-weight: 500;
  line-height: 16px;
  text-transform: uppercase;
}

.badge-labels {
  display: grid;
}

.badge-labels > span {
  grid-area: 1 / 1;
}

.badge-labels > .inactive {
  visibility: hidden;
}

.avatar {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  width: 24px;
  height: 24px;
  border-radius: 50%;
  color: #fff;
  font-size: 13px;
  font-weight: 500;
  line-height: 1;
}

.avatar.large {
  width: 40px;
  height: 40px;
  font-size: 18px;
}

.avatar-icon {
  flex-shrink: 0;
  width: 24px;
  height: 24px;
}

.avatar-icon.large {
  width: 40px;
  height: 40px;
}

.status-dot {
  flex-shrink: 0;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background-color: var(--color-v3-text-disable);
}

.status-dot.running {
  background-color: var(--color-v3-accent-4);
  box-shadow: 0 0 8px rgba(34, 211, 238, 0.85);
  animation: status-pulse 2s ease-in-out infinite;
}

.status-dot.launching,
.status-dot.stopping {
  background-color: var(--color-v3-accent-1);
  animation: status-pulse 1.2s ease-in-out infinite;
}

.status-dot.unavailable {
  background-color: var(--color-v3-accent-3);
}

@keyframes status-pulse {
  50% {
    opacity: 0.4;
  }
}

.panel-top {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  height: 32px;
}

.panel-product {
  font-family: var(--font-heading);
  font-size: 20px;
  font-weight: 500;
  line-height: 28px;
  letter-spacing: -0.2px;
}

.panel-close {
  position: absolute;
  right: -8px;
  color: var(--color-v3-text-var);
}

.panel-header {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 4px 0 8px;
}

.panel-name {
  font-size: 14px;
  font-weight: 500;
}

.panel-detail {
  color: var(--color-v3-text-var);
  font-size: 12px;
  letter-spacing: 0.2px;
  line-height: 18px;
}

.account-panel [ms-button].ms-button-as {
  width: 100%;
  border-radius: 9999px;
}

.account-panel [ms-button].ms-button-as.ms-button-primary {
  border: 1px solid rgba(199, 210, 254, 0.2);
  background: rgba(255, 255, 255, 0.06);
  color: var(--color-v3-text-on-button);
}

.account-panel [ms-button].ms-button-as.ms-button-primary:hover {
  border-color: rgba(165, 180, 252, 0.36);
  background: rgba(255, 255, 255, 0.12);
}

.account-panel [ms-button].ms-button-as.ms-button-secondary {
  border: 1px solid rgba(199, 210, 254, 0.36);
  background: linear-gradient(135deg, rgba(99, 102, 241, 0.92) 0%, rgba(56, 189, 248, 0.88) 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.28),
    0 0 20px -6px rgba(99, 102, 241, 0.6);
  color: #f8fafc;
}

.account-panel [ms-button].ms-button-as.ms-button-secondary:hover {
  filter: brightness(1.08);
}
</style>

<style>
.account-panel {
  position: relative;
  z-index: 1000;
  display: flex;
  flex-direction: column;
  gap: 10px;
  width: 295px;
  padding: 16px 20px 20px;
  border: 1px solid rgba(199, 210, 254, 0.2);
  border-radius: 20px;
  background: var(--aurora-glass-modal, rgba(13, 17, 34, 0.94));
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.16),
    0 24px 56px -12px rgba(2, 4, 12, 0.88);
  backdrop-filter: blur(28px) saturate(145%);
  -webkit-backdrop-filter: blur(28px) saturate(145%);
  transform-origin: bottom left;
  animation: account-switcher-open 0.2s cubic-bezier(0.22, 1, 0.36, 1) forwards;
}

@keyframes account-switcher-open {
  from {
    opacity: 0;
    transform: scale(0.95) translateY(-4px);
  }

  to {
    opacity: 1;
    transform: scale(1) translateY(0);
  }
}
</style>
