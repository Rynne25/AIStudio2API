<script setup lang="ts">
import { ref, watch } from 'vue'
import { FocusScope } from 'reka-ui'
import { api } from '@/api'
import { useConsole } from '@/console'
import { elapsedText, useSecondClock } from '@/elapsed'
import { useI18n } from '@/i18n'
import { useImportCandidates } from '@/importCandidates'
import { tapTooltip } from '@/tooltip'
import type { CookieBrowser } from '@/types'
import DisclosureChevron from '../DisclosureChevron.vue'
import ImportFilterBar, { isProTier, tierBadgeClass } from '../ImportFilterBar.vue'
import LinkedText from '../LinkedText.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'
import { dismissOverlay, pressOverlay } from './modalHelpers'

const props = defineProps<{
  open: boolean
  accountEnvironment: { proxy: string; locale: string; timezone: string }
  pendingAction: string
  runAction: (key: string, action: () => Promise<void>) => Promise<void>
  clearPendingAction: () => void
  onActionError: (error: unknown) => void
  restoreModalFocus: (event: Event) => void
}>()

const emit = defineEmits<{
  close: []
  switchToCookie: []
  'update:proxy': [value: string]
}>()

const { t, locale, logText } = useI18n()
const { commitDelete } = useConsole()

const moreSettingsOpen = ref(false)
const cookieBrowsers = ref<CookieBrowser[]>([])
const scanningBrowsers = ref(false)
const browserLookupStartedAt = ref(0)
const selectedBrowsers = ref<string[]>([])

const now = useSecondClock(() => scanningBrowsers.value)

function elapsedSince(start: number): string {
  return elapsedText(start, now.value, locale.value)
}

function browserKey(browser: CookieBrowser): string {
  return `${browser.address}#${browser.auth_user}`
}

function browserSummary(browser: CookieBrowser): string {
  if (browser.signed_out) return t('accounts.browserSignedOut')
  return (
    browser.error ||
    [
      browser.browser,
      browser.address,
      browser.email || browser.restricted ? `u/${browser.auth_user}` : '',
    ]
      .filter(Boolean)
      .join(' · ')
  )
}

const {
  search: browserSearch,
  filter: browserFilter,
  counts: browserFilterCounts,
  filtered: filteredCookieBrowsers,
  visibleSelectable: visibleImportableBrowsers,
  allSelected: allBrowsersSelected,
  toggleAll: toggleAllBrowsers,
  reset: resetBrowserFilter,
} = useImportCandidates(cookieBrowsers, selectedBrowsers, {
  key: browserKey,
  matches: (item, needle) =>
    item.email.toLowerCase().includes(needle) ||
    item.browser.toLowerCase().includes(needle) ||
    item.address.toLowerCase().includes(needle),
  imported: (item) => item.imported,
  pro: (item) => isProTier(item.benefit_tier),
  selectable: (item) => item.email !== '' && item.error === '' && item.restricted === '',
})

async function scanBrowsers(): Promise<void> {
  browserLookupStartedAt.value = Date.now()
  scanningBrowsers.value = true
  try {
    await commitDelete()
    cookieBrowsers.value = await api.cookieBrowsers(props.accountEnvironment.proxy)
    selectedBrowsers.value = cookieBrowsers.value
      .filter(
        (browser) =>
          browser.email !== '' &&
          (!browser.imported || browser.sign_in_required) &&
          browser.error === '' &&
          browser.restricted === '',
      )
      .map((browser) => browserKey(browser))
  } catch (error) {
    props.onActionError(error)
  } finally {
    scanningBrowsers.value = false
  }
}

function resetState(): void {
  cookieBrowsers.value = []
  selectedBrowsers.value = []
  resetBrowserFilter()
  moreSettingsOpen.value = false
}

function handleClose(): void {
  if (props.pendingAction === 'browser-import') return
  resetState()
  emit('close')
}

function switchToCookiePaste(): void {
  if (props.pendingAction === 'browser-import') return
  resetState()
  emit('switchToCookie')
}

// importBrowserAccounts 仅传入代理，语言与时区留空按出口位置填写
function importBrowserAccounts(): Promise<void> {
  return props.runAction('browser-import', async () => {
    const chosen = new Set(selectedBrowsers.value)
    await api.importCookieAccounts({
      items: cookieBrowsers.value
        .filter((browser) => chosen.has(browserKey(browser)))
        .map((browser) => ({
          email: browser.email,
          cookies: '',
          cdp: browser.address,
          auth_user: browser.auth_user,
        })),
      proxy: props.accountEnvironment.proxy,
      locale: '',
      timezone: '',
    })
    props.clearPendingAction()
    resetState()
    emit('close')
  })
}

watch(
  () => props.open,
  (open) => {
    if (open) {
      moreSettingsOpen.value = false
      void scanBrowsers()
    } else {
      resetState()
    }
  },
)
</script>

<template>
  <div
    v-if="open"
    class="glass-overlay modal-overlay"
    @pointerdown="pressOverlay"
    @click="dismissOverlay($event, handleClose)"
  >
    <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
      <form
        class="glass-modal mx-4 max-h-[calc(100dvh-2rem)] w-full max-w-lg overflow-y-auto rounded-xl p-6 focus:outline-none"
        role="dialog"
        aria-modal="true"
        aria-labelledby="browser-import-title"
        tabindex="-1"
        @submit.prevent="importBrowserAccounts"
      >
        <div class="mb-2 flex items-center justify-between">
          <h3 id="browser-import-title" class="text-lg font-bold text-white">
            {{ t('accounts.readBrowser') }}
          </h3>
          <button
            v-tooltip="t('common.close')"
            class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'browser-import'"
            :aria-label="t('common.close')"
            @click="handleClose"
          >
            <UiIcon name="close" :size="15" />
          </button>
        </div>
        <div class="mb-4 flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
          <p class="flex-1 basis-64 text-sm leading-6 text-gray-300">
            {{ t('accounts.browserHint') }}
          </p>
          <button
            class="inline-flex shrink-0 items-center gap-1.5 rounded px-2 py-1 text-sm text-blue-400 transition hover:bg-line hover:text-blue-300 disabled:opacity-50"
            type="button"
            :disabled="scanningBrowsers || pendingAction === 'browser-import'"
            @click="scanBrowsers"
          >
            <UiIcon name="refresh" :size="14" :class="{ 'animate-spin': scanningBrowsers }" />
            <span class="tabular-nums">{{
              scanningBrowsers
                ? `${t('accounts.browserScanning')} ${elapsedSince(browserLookupStartedAt)}`
                : t('accounts.rescan')
            }}</span>
          </button>
        </div>
        <p class="-mt-2 mb-4 text-xs leading-5 text-gray-400">
          <template
            v-for="(part, position) in t('accounts.browserEverydayHint').split('{paste}')"
            :key="position"
          >
            <button
              v-if="position > 0"
              type="button"
              class="text-blue-400 hover:underline disabled:opacity-50"
              :disabled="pendingAction === 'browser-import'"
              @click="switchToCookiePaste"
            >
              {{ t('accounts.pasteCookie') }}</button
            >{{ part }}
          </template>
        </p>
        <div
          v-if="scanningBrowsers && cookieBrowsers.length === 0"
          class="py-8 text-center text-sm text-gray-400"
        >
          {{ t('accounts.browserScanning') }}
        </div>
        <div v-else-if="cookieBrowsers.length === 0" class="py-8 text-center text-sm text-gray-400">
          {{ t('accounts.browserEmpty') }}
        </div>
        <div v-else class="space-y-2">
          <div class="flex items-center justify-between">
            <span class="text-xs font-medium text-gray-400 tabular-nums">
              {{ t('accounts.browserAccounts') }} ({{ cookieBrowsers.length }})
            </span>
            <button
              class="text-xs text-blue-400 transition hover:text-blue-300 disabled:opacity-50"
              type="button"
              :disabled="visibleImportableBrowsers.length === 0"
              @click="toggleAllBrowsers"
            >
              {{ allBrowsersSelected ? t('accounts.deselectAll') : t('accounts.selectAll') }}
            </button>
          </div>
          <ImportFilterBar
            v-model:search="browserSearch"
            v-model:filter="browserFilter"
            :placeholder="t('accounts.importSearchBrowser')"
            :counts="browserFilterCounts"
          />
          <div
            v-if="filteredCookieBrowsers.length === 0"
            class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] py-6 text-center text-xs text-gray-500"
          >
            {{ t('accounts.importNoMatches') }}
          </div>
          <div v-else class="max-h-[45vh] space-y-2 overflow-auto">
            <label
              v-for="browser in filteredCookieBrowsers"
              :key="browserKey(browser)"
              class="flex items-center gap-3 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] p-3 transition"
              :class="
                browser.email && !browser.error && !browser.restricted
                  ? 'cursor-pointer hover:border-gray-600'
                  : 'opacity-70'
              "
            >
              <input
                v-model="selectedBrowsers"
                class="h-4 w-4 shrink-0 accent-blue-600"
                type="checkbox"
                :value="browserKey(browser)"
                :disabled="!browser.email || browser.error !== '' || browser.restricted !== ''"
              />
              <span class="min-w-0 flex-1">
                <span
                  v-tooltip.overflow="browser.email || browser.browser || browser.address"
                  class="block truncate text-sm font-medium text-white"
                  >{{ browser.email || browser.browser || browser.address }}</span
                >
                <span class="flex min-w-0 items-center gap-1.5">
                  <span
                    v-tooltip.overflow="browserSummary(browser)"
                    class="truncate text-xs text-gray-400"
                    >{{ browserSummary(browser) }}</span
                  >
                  <span
                    v-if="browser.device_bound"
                    v-tooltip="t('accounts.deviceBound')"
                    class="shrink-0 rounded border border-amber-500/35 bg-amber-500/10 px-1.5 text-xs text-amber-300"
                    @click="tapTooltip"
                    >{{ t('accounts.deviceBoundShort') }}</span
                  >
                </span>
                <span
                  v-if="browser.sign_in_required"
                  class="mt-1 block text-xs leading-5 text-gray-400"
                  >{{ t('accounts.signInUpdates') }}</span
                >
                <span
                  v-if="browser.restricted"
                  class="mt-1 block text-xs leading-5 [overflow-wrap:anywhere] text-red-300"
                  >{{ t('state.restricted') }} ·
                  <LinkedText :text="logText(browser.restricted)" compact
                /></span>
              </span>
              <span class="flex shrink-0 items-center gap-1.5">
                <span v-if="browser.imported" class="text-xs text-gray-400">{{
                  t('accounts.alreadyImported')
                }}</span>
                <span
                  v-if="browser.benefit_tier"
                  class="rounded border px-1.5 text-xs font-medium"
                  :class="tierBadgeClass(browser.benefit_tier)"
                  >{{ browser.benefit_tier }}</span
                >
              </span>
            </label>
          </div>
        </div>
        <div class="mt-4 rounded border border-line">
          <button
            type="button"
            class="flex w-full items-center gap-2 px-3 py-2 text-sm text-gray-300 hover:text-white"
            :aria-expanded="moreSettingsOpen"
            @click="moreSettingsOpen = !moreSettingsOpen"
          >
            <DisclosureChevron :open="moreSettingsOpen"
              ><UiIcon name="chevronRight" :size="14"
            /></DisclosureChevron>
            {{ t('accounts.moreSettings') }}
          </button>
          <UiCollapse :open="moreSettingsOpen">
            <div class="space-y-4 border-t border-line p-3">
              <label class="block">
                <span class="mb-1 block text-sm font-medium text-gray-300">{{
                  t('accounts.proxy')
                }}</span>
                <input
                  :value="accountEnvironment.proxy"
                  class="w-full rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-2 text-white transition focus:border-cyan-400/60 focus:outline-none"
                  placeholder="socks5://127.0.0.1:1080"
                  @input="emit('update:proxy', ($event.target as HTMLInputElement).value.trim())"
                />
              </label>
            </div>
          </UiCollapse>
        </div>
        <div class="mt-6 flex gap-2">
          <button
            class="glass-btn flex-1 rounded-lg py-2 text-sm text-gray-200 transition hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'browser-import'"
            @click="handleClose"
          >
            {{ t('common.cancel') }}
          </button>
          <button
            class="glass-btn-primary flex-1 rounded-lg py-2 text-sm font-medium text-white tabular-nums transition disabled:opacity-50"
            type="submit"
            :disabled="selectedBrowsers.length === 0 || pendingAction !== ''"
            :aria-busy="pendingAction === 'browser-import'"
          >
            {{
              selectedBrowsers.length > 0
                ? t('accounts.importSelectedCount').replace(
                    '{count}',
                    String(selectedBrowsers.length),
                  )
                : t('accounts.importSelected')
            }}
          </button>
        </div>
      </form>
    </FocusScope>
  </div>
</template>
