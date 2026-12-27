<script setup lang="ts">
import { computed, onUnmounted, ref, useTemplateRef, watch } from 'vue'
import { FocusScope } from 'reka-ui'
import { api } from '@/api'
import { elapsedText, useSecondClock } from '@/elapsed'
import { useI18n, type TranslationKey } from '@/i18n'
import { useImportCandidates } from '@/importCandidates'
import { tapTooltip } from '@/tooltip'
import type { CookieBrowser } from '@/types'
import AccountEnvironmentFields from '../AccountEnvironmentFields.vue'
import DisclosureChevron from '../DisclosureChevron.vue'
import ImportFilterBar, { isProTier, tierBadgeClass } from '../ImportFilterBar.vue'
import LinkedText from '../LinkedText.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'
import { dismissOverlay, pressOverlay } from './modalHelpers'

// CookieCandidate 是 Cookie 中识别出的账户，source 为所在 Cookie 来源的序号
type CookieCandidate = CookieBrowser & { source: number }

const props = defineProps<{
  open: boolean
  accountEnvironment: { proxy: string; locale: string; timezone: string }
  pendingAction: string
  runAction: (key: string, action: () => Promise<void>) => Promise<void>
  clearPendingAction: () => void
  restoreModalFocus: (event: Event) => void
}>()

const emit = defineEmits<{
  close: []
}>()

const { t, locale, errorText, logText } = useI18n()

const cookieText = ref('')
// cookieFiles 是粘贴 Cookie 对话框中选择的 Cookie 文件，选择后代替粘贴的文本，每个文件单独识别与导入
const cookieFiles = ref<{ name: string; text: string }[]>([])
const cookieFileInput = useTemplateRef<HTMLInputElement>('cookieFileInput')
const cookieCandidates = ref<CookieCandidate[]>([])
const selectedCookieUsers = ref<string[]>([])
const discoveringCookies = ref(false)
const cookieLookupStartedAt = ref(0)
// cookieDiscoveryError 是最近一次识别失败的原因，来自文件时以文件名开头
const cookieDiscoveryError = ref('')
// cookieDiscovery 是识别的序号，Cookie 变化后较早开始的识别结果被丢弃
let cookieDiscovery = 0
let cookieDiscoveryTimer: number | undefined
const moreSettingsOpen = ref(false)

const now = useSecondClock(() => discoveringCookies.value)

function elapsedSince(start: number): string {
  return elapsedText(start, now.value, locale.value)
}

const pasteSteps: TranslationKey[] = ['accounts.pasteStep1', 'accounts.pasteStep2']

function cookieKey(candidate: CookieCandidate): string {
  return `${candidate.source}:${candidate.auth_user}`
}

const importableCookieCandidates = computed(() =>
  cookieCandidates.value.filter((item) => item.restricted === ''),
)

// defaultCookieUsers 优先默认勾选未导入或需重新登录的账户，全部已导入时全选以便直接更新 Cookie
const defaultCookieUsers = computed(() => {
  const unimported = importableCookieCandidates.value
    .filter((item) => !item.imported || item.sign_in_required)
    .map(cookieKey)
  return unimported.length > 0 ? unimported : importableCookieCandidates.value.map(cookieKey)
})

const {
  search: cookieSearch,
  filter: cookieFilter,
  counts: cookieFilterCounts,
  filtered: filteredCookieCandidates,
  visibleSelectable: visibleImportableCookieCandidates,
  allSelected: allCookieCandidatesSelected,
  toggleAll: toggleAllCookieCandidates,
  reset: resetCookieFilter,
} = useImportCandidates(cookieCandidates, selectedCookieUsers, {
  key: cookieKey,
  matches: (item, needle) =>
    item.email.toLowerCase().includes(needle) ||
    (cookieFiles.value[item.source]?.name ?? '').toLowerCase().includes(needle),
  imported: (item) => item.imported,
  pro: (item) => isProTier(item.benefit_tier),
  selectable: (item) => item.restricted === '',
})

function resetCookieDiscovery(): void {
  cookieDiscovery++
  window.clearTimeout(cookieDiscoveryTimer)
  discoveringCookies.value = false
  cookieDiscoveryError.value = ''
  cookieCandidates.value = []
  selectedCookieUsers.value = []
  resetCookieFilter()
}

function scheduleCookieDiscovery(): void {
  resetCookieDiscovery()
  cookieDiscoveryTimer = window.setTimeout(() => void discoverCookieAccounts(), 400)
}

function cookieSources(): { name: string; text: string }[] {
  return cookieFiles.value.length > 0 ? cookieFiles.value : [{ name: '', text: cookieText.value }]
}

async function readCookieFiles(event: Event): Promise<void> {
  const input = event.target as HTMLInputElement
  cookieFiles.value = await Promise.all(
    [...input.files!].map(async (file) => ({ name: file.name, text: await file.text() })),
  )
  input.value = ''
  void discoverCookieAccounts()
}

function clearCookieFiles(): void {
  cookieFiles.value = []
  scheduleCookieDiscovery()
}

async function discoverCookieAccounts(): Promise<void> {
  resetCookieDiscovery()
  const sequence = cookieDiscovery
  const sources = cookieSources()
  if (sources.every((source) => source.text.trim() === '')) return
  cookieLookupStartedAt.value = Date.now()
  discoveringCookies.value = true
  let failed = ''
  try {
    const found: CookieCandidate[] = []
    for (const [source, item] of sources.entries()) {
      failed = item.name
      const discovered = await api.discoverCookieAccounts({
        cookies: item.text,
        proxy: props.accountEnvironment.proxy,
      })
      found.push(...discovered.map((candidate) => ({ ...candidate, source })))
    }
    if (sequence !== cookieDiscovery) return
    cookieCandidates.value = found
    selectedCookieUsers.value = defaultCookieUsers.value
  } catch (error) {
    if (sequence === cookieDiscovery)
      cookieDiscoveryError.value =
        failed === '' ? errorText(error) : `${failed}: ${errorText(error)}`
  } finally {
    if (sequence === cookieDiscovery) discoveringCookies.value = false
  }
}

function resetState(): void {
  resetCookieDiscovery()
  cookieText.value = ''
  cookieFiles.value = []
  moreSettingsOpen.value = false
}

function handleClose(): void {
  if (props.pendingAction === 'cookie-import') return
  resetState()
  emit('close')
}

// importCookieAccounts 在账户任务中按来源与会话序号导入勾选的账户并关闭对话框，尚未识别时先识别
async function importCookieAccounts(): Promise<void> {
  if (cookieCandidates.value.length === 0) {
    await discoverCookieAccounts()
    return
  }
  await props.runAction('cookie-import', async () => {
    const sources = cookieSources()
    const chosen = new Set(selectedCookieUsers.value)
    await api.importCookieAccounts({
      items: cookieCandidates.value
        .filter((item) => chosen.has(cookieKey(item)))
        .map((item) => ({
          email: item.email,
          cookies: sources[item.source]!.text,
          cdp: '',
          auth_user: item.auth_user,
        })),
      ...props.accountEnvironment,
    })
    props.clearPendingAction()
    resetState()
    emit('close')
  })
}

watch(
  () => props.open,
  (open) => {
    if (open) moreSettingsOpen.value = false
    else resetState()
  },
)

onUnmounted(() => {
  window.clearTimeout(cookieDiscoveryTimer)
})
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
        aria-labelledby="cookie-import-title"
        tabindex="-1"
        @submit.prevent="importCookieAccounts"
      >
        <div class="mb-4 flex items-center justify-between">
          <h3 id="cookie-import-title" class="text-lg font-bold text-white">
            {{ t('accounts.pasteCookie') }}
          </h3>
          <button
            v-tooltip="t('common.close')"
            class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'cookie-import'"
            :aria-label="t('common.close')"
            @click="handleClose"
          >
            <UiIcon name="close" :size="15" />
          </button>
        </div>
        <ol class="mb-5 list-decimal space-y-1 pl-5 text-sm leading-6 text-gray-300">
          <li v-for="step in pasteSteps" :key="step">{{ t(step) }}</li>
        </ol>
        <div class="space-y-4">
          <div>
            <div class="mb-1 flex items-center justify-between gap-3">
              <label for="cookie-text" class="text-sm font-medium text-gray-300">{{
                t('accounts.cookies')
              }}</label>
              <button
                class="inline-flex shrink-0 items-center gap-1.5 rounded px-2 py-1 text-sm text-blue-400 transition hover:bg-line hover:text-blue-300 disabled:opacity-50"
                type="button"
                :disabled="pendingAction !== ''"
                @click="cookieFiles.length > 0 ? clearCookieFiles() : cookieFileInput!.click()"
              >
                <UiIcon :name="cookieFiles.length > 0 ? 'edit' : 'chooseFiles'" :size="14" />
                {{
                  cookieFiles.length > 0
                    ? t('accounts.pasteCookieText')
                    : t('accounts.chooseCookieFiles')
                }}
              </button>
              <input
                ref="cookieFileInput"
                class="hidden"
                type="file"
                multiple
                accept=".json,.txt,application/json,text/plain"
                @change="readCookieFiles"
              />
            </div>
            <ul
              v-if="cookieFiles.length > 0"
              class="max-h-36 space-y-1 overflow-auto rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-2"
            >
              <li
                v-for="(file, index) in cookieFiles"
                :key="index"
                v-tooltip.overflow="file.name"
                class="truncate font-mono text-xs text-white"
              >
                {{ file.name }}
              </li>
            </ul>
            <textarea
              v-else
              id="cookie-text"
              v-model="cookieText"
              class="h-36 w-full resize-y rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-2 font-mono text-xs text-white transition focus:border-cyan-400/60 focus:outline-none"
              spellcheck="false"
              autocomplete="off"
              :placeholder="t('accounts.cookiePlaceholder')"
              :readonly="pendingAction === 'cookie-import'"
              required
              @input="scheduleCookieDiscovery"
            />
            <p
              v-if="discoveringCookies"
              class="mt-2 flex items-center gap-2 text-xs text-gray-400"
              aria-live="polite"
            >
              <UiIcon name="spinner" :size="13" />
              {{ t('accounts.cookieDiscovering') }} ·
              {{ elapsedSince(cookieLookupStartedAt) }}
            </p>
            <p
              v-else-if="cookieDiscoveryError"
              class="mt-2 max-h-24 overflow-y-auto text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-red-300"
              role="alert"
            >
              {{ cookieDiscoveryError }}
            </p>
          </div>

          <div v-if="cookieCandidates.length > 0" class="space-y-2">
            <div class="flex items-center justify-between">
              <span class="text-xs font-medium text-gray-400 tabular-nums">
                {{ t('accounts.cookieAccounts') }} ({{ cookieCandidates.length }})
              </span>
              <button
                class="text-xs text-blue-400 transition hover:text-blue-300 disabled:opacity-50"
                type="button"
                :disabled="visibleImportableCookieCandidates.length === 0"
                @click="toggleAllCookieCandidates"
              >
                {{
                  allCookieCandidatesSelected ? t('accounts.deselectAll') : t('accounts.selectAll')
                }}
              </button>
            </div>
            <ImportFilterBar
              v-model:search="cookieSearch"
              v-model:filter="cookieFilter"
              :placeholder="t('accounts.search')"
              :counts="cookieFilterCounts"
            />
            <div
              v-if="filteredCookieCandidates.length === 0"
              class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] py-6 text-center text-xs text-gray-500"
            >
              {{ t('accounts.importNoMatches') }}
            </div>
            <div v-else class="max-h-[35vh] space-y-2 overflow-auto">
              <label
                v-for="candidate in filteredCookieCandidates"
                :key="cookieKey(candidate)"
                class="flex items-center gap-3 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] p-3 transition"
                :class="
                  candidate.restricted ? 'opacity-70' : 'cursor-pointer hover:border-gray-600'
                "
              >
                <input
                  v-model="selectedCookieUsers"
                  class="h-4 w-4 shrink-0 accent-blue-600"
                  type="checkbox"
                  :value="cookieKey(candidate)"
                  :disabled="candidate.restricted !== ''"
                />
                <span class="min-w-0 flex-1">
                  <strong
                    v-tooltip.overflow="candidate.email"
                    class="block truncate text-sm text-white"
                  >
                    {{ candidate.email || t('state.restricted') }}
                  </strong>
                  <span class="flex min-w-0 items-center gap-1.5">
                    <span class="truncate font-mono text-xs text-gray-400">
                      {{
                        cookieFiles.length > 0 ? `${cookieFiles[candidate.source]!.name} · ` : ''
                      }}u/{{ candidate.auth_user }}
                    </span>
                    <span
                      v-if="candidate.device_bound"
                      v-tooltip="t('accounts.deviceBound')"
                      class="shrink-0 rounded border border-amber-500/35 bg-amber-500/10 px-1.5 text-xs text-amber-300"
                      @click="tapTooltip"
                      >{{ t('accounts.deviceBoundShort') }}</span
                    >
                  </span>
                  <span
                    v-if="candidate.sign_in_required"
                    class="mt-1 block text-xs leading-5 text-gray-400"
                    >{{ t('accounts.signInUpdates') }}</span
                  >
                  <span
                    v-if="candidate.restricted"
                    class="mt-1 block text-xs leading-5 [overflow-wrap:anywhere] text-red-300"
                    ><template v-if="candidate.email">{{ t('state.restricted') }} · </template
                    ><LinkedText :text="logText(candidate.restricted)" compact
                  /></span>
                </span>
                <span class="flex shrink-0 items-center gap-1.5">
                  <span v-if="candidate.imported" class="text-xs text-gray-400">{{
                    t('accounts.alreadyImported')
                  }}</span>
                  <span
                    v-if="candidate.benefit_tier"
                    class="rounded border px-1.5 text-xs font-medium"
                    :class="tierBadgeClass(candidate.benefit_tier)"
                    >{{ candidate.benefit_tier }}</span
                  >
                </span>
              </label>
            </div>
          </div>

          <div class="rounded border border-line">
            <button
              type="button"
              class="flex w-full items-center gap-2 px-3 py-2 text-sm text-gray-400 hover:text-gray-200"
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
                <AccountEnvironmentFields :model-value="accountEnvironment" />
              </div>
            </UiCollapse>
          </div>
        </div>
        <div class="mt-6 flex gap-2">
          <button
            class="glass-btn flex-1 rounded-lg py-2 text-sm text-gray-200 transition hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'cookie-import'"
            @click="handleClose"
          >
            {{ t('common.cancel') }}
          </button>
          <button
            class="glass-btn-primary flex-1 rounded-lg py-2 text-sm font-medium text-white tabular-nums transition disabled:opacity-50"
            type="submit"
            :disabled="
              pendingAction !== '' ||
              discoveringCookies ||
              (cookieCandidates.length > 0 && selectedCookieUsers.length === 0)
            "
            :aria-busy="pendingAction === 'cookie-import' || discoveringCookies"
          >
            {{
              cookieCandidates.length > 0
                ? selectedCookieUsers.length > 0
                  ? t('accounts.importSelectedCount').replace(
                      '{count}',
                      String(selectedCookieUsers.length),
                    )
                  : t('accounts.importSelected')
                : t('accounts.import')
            }}
          </button>
        </div>
      </form>
    </FocusScope>
  </div>
</template>
