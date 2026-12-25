<script setup lang="ts">
import { RouterLink, useRoute, type RouteLocationRaw } from 'vue-router'
import type { TranslationKey } from '@/i18n'
import { useI18n } from '@/i18n'
import type { IconName } from '@/playground/ui/icons'
import UiIcon from '@/playground/ui/UiIcon.vue'
import AccountButton from '@/playground/shell/AccountButton.vue'
import SettingsMenu from '@/playground/shell/SettingsMenu.vue'
import { useConsole } from '@/console'

defineProps<{ expanded: boolean; narrow: boolean; adminUsername: string }>()
const emit = defineEmits<{ toggle: []; navigate: []; logout: [] }>()
const { t } = useI18n()
const route = useRoute()
const { update } = useConsole()

// NavEntry 为导航中的一项，tab 为管理端主页面的页签，playground 与 history 为试用页
interface NavEntry {
  tab: string
  label: TranslationKey
  icon: IconName
}

// entries 为导航，条目与顺序和管理端主页面一致
const entries: NavEntry[] = [
  { tab: 'logs', label: 'nav.logs', icon: 'logs' },
  { tab: 'accounts', label: 'nav.accounts', icon: 'accounts' },
  { tab: 'access', label: 'nav.access', icon: 'access' },
  { tab: 'models', label: 'nav.models', icon: 'models' },
  { tab: 'requests', label: 'nav.requests', icon: 'requests' },
  { tab: 'usage', label: 'nav.usage', icon: 'usage' },
  { tab: 'antigravity', label: 'nav.antigravity', icon: 'verified' },
  { tab: 'settings', label: 'nav.settings', icon: 'settings' },
  { tab: 'playground', label: 'nav.playground', icon: 'playground' },
  { tab: 'history', label: 'pg.history', icon: 'history' },
  { tab: 'version', label: 'nav.version', icon: 'version' },
]

// playgroundRoutes 是导航中高亮 API 试用的页面：官网高亮 Playground 的页面，音乐页不高亮
const playgroundRoutes = new Set(['prompt', 'saved', 'image', 'speech', 'live'])

function active(entry: NavEntry): boolean {
  if (entry.tab === 'history') return route.name === 'library' || route.name === 'images'
  return entry.tab === 'playground' && playgroundRoutes.has(String(route.name))
}

function target(entry: NavEntry): RouteLocationRaw {
  if (entry.tab === 'playground') return '/prompts/new_chat'
  if (entry.tab === 'history') return '/library'
  return consoleTab(entry.tab)
}

function consoleTab(tab: string): RouteLocationRaw {
  return { path: '/', query: { tab } }
}
</script>

<template>
  <div
    class="nav-content"
    :class="[expanded ? 'expanded' : 'collapsed', { narrow }]"
    :inert="!expanded && narrow"
  >
    <div class="navbar-header">
      <RouterLink
        v-tooltip="'AIStudio2API'"
        to="/prompts/new_chat"
        ms-button
        class="logo-wrapper ms-button-borderless"
        aria-label="AIStudio2API"
        @click="emit('navigate')"
      >
        <span class="logo-badge">
          <img src="/favicon.svg" alt="" class="logo-icon" />
        </span>
        <span class="logo-meta">
          <span class="logo-text">AIStudio2API</span>
          <span class="logo-subtitle">Antigravity 2.0</span>
        </span>
      </RouterLink>
      <button
        v-tooltip="t('nav.collapse')"
        type="button"
        ms-button
        class="navbar-toggle-button ms-button-borderless ms-button-icon"
        :aria-label="t('nav.collapse')"
        @click="emit('toggle')"
      >
        <UiIcon name="menuOpen" :size="20" />
      </button>
    </div>
    <nav>
      <div class="nav-items">
        <RouterLink
          v-for="entry in entries"
          :key="entry.tab"
          :to="target(entry)"
          ms-button
          class="ms-button-borderless"
          :class="{ active: active(entry) }"
          :aria-current="active(entry) ? 'page' : undefined"
          @click="emit('navigate')"
        >
          <UiIcon :name="entry.icon" :size="20" class="ms-button-icon-symbol" />
          <span class="nav-item-main-text">{{ t(entry.label) }}</span>
          <span v-if="active(entry)" class="active-dot" aria-hidden="true"></span>
        </RouterLink>
      </div>
      <div class="empty-space"></div>
      <div class="bottom-actions">
        <div class="icon-button-row">
          <div class="icon-box">
            <RouterLink
              v-tooltip="t('nav.whatsNew')"
              :to="consoleTab('version')"
              ms-button
              class="ms-button-borderless ms-button-icon"
              :aria-label="t('nav.whatsNew')"
              @click="emit('navigate')"
            >
              <UiIcon name="notifications" :size="20" />
              <span v-if="update?.available" class="status-badge" aria-hidden="true"></span>
            </RouterLink>
          </div>
          <div class="icon-box">
            <SettingsMenu :admin-username="adminUsername" @logout="emit('logout')" />
          </div>
          <div class="icon-box">
            <RouterLink
              v-tooltip="t('nav.apiKey')"
              :to="consoleTab('settings')"
              ms-button
              class="ms-button-borderless ms-button-icon"
              :aria-label="t('nav.apiKey')"
              @click="emit('navigate')"
            >
              <UiIcon name="key" :size="20" />
            </RouterLink>
          </div>
        </div>
        <AccountButton :admin-username="adminUsername" @logout="emit('logout')" />
      </div>
    </nav>
  </div>
</template>

<style scoped>
.nav-content {
  z-index: 5;
  display: flex;
  flex-direction: column;
  height: 100%;
  overflow: hidden auto;
  padding: 0 10px;
  border-right: 1px solid rgba(199, 210, 254, 0.12);
  background: linear-gradient(180deg, rgba(16, 19, 36, 0.72) 0%, rgba(10, 12, 24, 0.66) 100%);
  box-shadow: inset -1px 0 0 rgba(255, 255, 255, 0.05);
  backdrop-filter: blur(28px) saturate(145%);
  -webkit-backdrop-filter: blur(28px) saturate(145%);
  user-select: none;
  transition:
    width 0.2s cubic-bezier(0.4, 0, 0.2, 0),
    opacity 0.2s cubic-bezier(0.4, 0, 0.2, 0),
    padding 0.2s cubic-bezier(0.4, 0, 0.2, 0);
}

.nav-content.expanded {
  width: 236px;
}

.nav-content.collapsed {
  width: 0;
  padding: 0;
  border-right-color: transparent;
}

.nav-content.narrow {
  position: fixed;
  top: var(--desktop-titlebar, 0px);
  bottom: 0;
  left: 0;
  width: 236px;
  height: auto;
  padding: 0 10px;
  background: rgba(13, 17, 34, 0.94);
  backdrop-filter: blur(28px) saturate(145%);
  -webkit-backdrop-filter: blur(28px) saturate(145%);
  transform: translate(-100%);
  transition:
    transform 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    opacity 0.22s ease-out;
}

.nav-content.narrow.expanded {
  box-shadow: 16px 0 48px rgba(2, 4, 12, 0.78);
  opacity: 1;
  transform: translate(0);
}

.navbar-header {
  position: sticky;
  top: 0;
  z-index: 2;
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  padding: 14px 0 12px;
  background: transparent;
}

.logo-wrapper {
  justify-content: start;
  gap: 10px;
  width: 100%;
  height: auto;
  min-width: 0;
  padding: 4px 6px;
  border-radius: 12px;
  color: inherit;
}

.logo-wrapper:hover {
  background: rgba(165, 180, 252, 0.08);
}

.logo-badge {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  width: 30px;
  height: 30px;
  border: 1px solid rgba(165, 180, 252, 0.36);
  border-radius: 10px;
  background: linear-gradient(135deg, rgba(99, 102, 241, 0.34) 0%, rgba(34, 211, 238, 0.22) 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.24),
    0 0 18px -4px rgba(99, 102, 241, 0.55);
}

.logo-icon {
  width: 18px;
  height: 18px;
}

.logo-meta {
  display: flex;
  flex-direction: column;
  min-width: 0;
  line-height: 1.15;
}

.logo-text {
  overflow: hidden;
  background: linear-gradient(120deg, #f8fafc 0%, #c7d2fe 58%, #67e8f9 100%);
  -webkit-background-clip: text;
  background-clip: text;
  -webkit-text-fill-color: transparent;
  font-family: var(--font-heading);
  font-size: 15px;
  font-weight: 700;
  letter-spacing: -0.2px;
  text-overflow: ellipsis;
}

.logo-subtitle {
  overflow: hidden;
  color: #94a3b8;
  font-size: 10px;
  font-weight: 500;
  letter-spacing: 0.04em;
  text-overflow: ellipsis;
}

.navbar-toggle-button {
  flex-shrink: 0;
  margin-left: auto;
  color: var(--color-v3-text-var);
}

nav {
  display: flex;
  flex: 1 0;
  flex-direction: column;
  background: transparent;
}

.nav-items {
  display: flex;
  flex-direction: column;
  gap: 3px;
}

.nav-items [ms-button] {
  justify-content: start;
  gap: 8px;
  width: 100%;
  height: auto;
  min-height: 36px;
  padding: 6px 10px;
  border: 1px solid transparent;
  border-radius: 11px;
  transition:
    background 0.16s cubic-bezier(0.2, 0, 0, 1),
    border-color 0.16s cubic-bezier(0.2, 0, 0, 1),
    box-shadow 0.16s cubic-bezier(0.2, 0, 0, 1),
    color 0.16s cubic-bezier(0.2, 0, 0, 1);
}

.nav-items [ms-button] .ms-button-icon-symbol {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
}

.nav-items [ms-button]:not(.active) {
  color: var(--color-v3-text-var);
}

.nav-items [ms-button]:hover:not(.active) {
  border-color: rgba(199, 210, 254, 0.12);
  background: var(--color-nav-item-hover);
  color: var(--color-v3-text);
}

.nav-items [ms-button].active {
  border-color: rgba(129, 140, 248, 0.42);
  background: linear-gradient(90deg, rgba(99, 102, 241, 0.28) 0%, rgba(34, 211, 238, 0.16) 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.2),
    0 0 20px -6px rgba(99, 102, 241, 0.52);
  color: #f8fafc;
  font-weight: 600;
}

.nav-items [ms-button].active .ms-button-icon-symbol {
  color: #67e8f9;
}

.active-dot {
  flex-shrink: 0;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background-color: #22d3ee;
  box-shadow: 0 0 10px rgba(34, 211, 238, 0.85);
}

.nav-item-main-text {
  flex: 1;
  min-width: 0;
  text-align: left;
  white-space: normal;
  overflow-wrap: anywhere;
  word-break: auto-phrase;
}

.empty-space {
  flex: 1;
}

.bottom-actions {
  position: sticky;
  bottom: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 10px 0 14px;
  background: transparent;
}

.icon-button-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.icon-box {
  display: flex;
  flex: 1 1 0;
  align-items: center;
  justify-content: center;
  min-width: 0;
  height: 32px;
  border: 1px solid rgba(199, 210, 254, 0.14);
  border-radius: 10px;
  background: rgba(255, 255, 255, 0.04);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08);
  color: var(--color-v3-text-var);
  cursor: pointer;
  transition:
    background-color 0.16s ease,
    border-color 0.16s ease,
    color 0.16s ease;
}

.icon-box:hover {
  border-color: rgba(165, 180, 252, 0.3);
  background-color: var(--color-v3-hover);
  color: var(--color-v3-text);
}

.icon-box :deep([ms-button]) {
  position: relative;
  width: 100%;
  min-width: unset;
  height: 100%;
  padding: 0;
  border: none;
  background: none;
  box-shadow: none;
  color: inherit;
}

.status-badge {
  position: absolute;
  top: 4px;
  left: calc(50% + 3px);
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background-color: var(--color-v3-accent-4);
  box-shadow: 0 0 8px rgba(34, 211, 238, 0.8);
}
</style>
