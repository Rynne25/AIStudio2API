<script setup lang="ts">
import { computed, onUnmounted, reactive, ref, watch } from 'vue'
import { FocusScope } from 'reka-ui'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import { useImportCandidates } from '@/importCandidates'
import type { ChromeImportProfile } from '@/types'
import AccountEnvironmentFields from '../AccountEnvironmentFields.vue'
import ImportFilterBar, {
  isProTier,
  tierBadgeClass,
  type ImportFilterKind,
} from '../ImportFilterBar.vue'
import LinkedText from '../LinkedText.vue'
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
}>()

const { t, errorText, logText } = useI18n()
const { commitDelete } = useConsole()

const loadingChromeProfiles = ref(false)
const chromeLoadError = ref('')
let chromeLoadSeq = 0
const chromeProfiles = ref<ChromeImportProfile[]>([])
const selectedChromeProfiles = ref<string[]>([])
const chromeTiers = reactive(
  new Map<string, { tier?: string; restricted?: string; error?: string }>(),
)
const chromeCheckingIDs = reactive(new Set<string>())
const probingChromeTiers = ref(false)
const chromeTierDone = ref(0)
const chromeTierTotal = ref(0)
let chromeTierController: AbortController | undefined

function chromeTierOf(profile: ChromeImportProfile): string {
  return chromeTiers.get(profile.id)?.tier ?? profile.benefit_tier ?? ''
}

function chromeRestrictedOf(profile: ChromeImportProfile): string {
  return profile.restricted || chromeTiers.get(profile.id)?.restricted || ''
}

function chromeProfileLabel(profile: ChromeImportProfile): string {
  const parts = [profile.display_name.trim(), profile.profile.trim()].filter(Boolean)
  return [...new Set(parts)].join(' · ')
}

const {
  search: chromeSearch,
  filter: chromeFilter,
  counts: chromeFilterCounts,
  filtered: filteredChromeProfiles,
  visibleSelectable: visibleImportableChromeProfiles,
  allSelected: allChromeProfilesSelected,
  toggleAll: toggleAllChromeProfiles,
  reset: resetChromeFilter,
} = useImportCandidates(chromeProfiles, selectedChromeProfiles, {
  key: (profile) => profile.id,
  matches: (profile, needle) =>
    profile.email.toLowerCase().includes(needle) ||
    profile.display_name.toLowerCase().includes(needle) ||
    profile.profile.toLowerCase().includes(needle),
  imported: (profile) => Boolean(profile.imported),
  pro: (profile) => isProTier(chromeTierOf(profile)),
  selectable: (profile) => chromeRestrictedOf(profile) === '',
})

const hasUncheckedChromeTiers = computed(() =>
  chromeProfiles.value.some(
    (profile) =>
      chromeRestrictedOf(profile) === '' &&
      chromeTierOf(profile) === '' &&
      !chromeTiers.get(profile.id)?.error,
  ),
)

// probeChromeTiers 按需并发流式检测 Chrome 候选行的 AI Studio 权益，forceAll 为真时在全部已检时重新检测
async function probeChromeTiers(forceAll = false): Promise<void> {
  if (probingChromeTiers.value) return
  let targets = chromeProfiles.value.filter(
    (profile) =>
      chromeRestrictedOf(profile) === '' &&
      chromeTierOf(profile) === '' &&
      !chromeTiers.get(profile.id)?.error,
  )
  if (targets.length === 0 && forceAll) {
    targets = chromeProfiles.value.filter((profile) => chromeRestrictedOf(profile) === '')
    for (const target of targets) chromeTiers.delete(target.id)
  }
  if (targets.length === 0) return
  chromeTierController?.abort()
  const controller = new AbortController()
  chromeTierController = controller
  probingChromeTiers.value = true
  chromeTierDone.value = 0
  chromeTierTotal.value = targets.length
  chromeCheckingIDs.clear()
  for (const target of targets) chromeCheckingIDs.add(target.id)
  try {
    await api.checkChromeImportTiers(
      targets.map((target) => target.id),
      props.accountEnvironment.proxy,
      (item) => {
        chromeCheckingIDs.delete(item.id)
        chromeTierDone.value++
        chromeTiers.set(item.id, {
          ...(item.benefit_tier ? { tier: item.benefit_tier } : {}),
          ...(item.restricted ? { restricted: item.restricted } : {}),
          ...(item.error ? { error: item.error } : {}),
        })
        if (item.restricted) {
          selectedChromeProfiles.value = selectedChromeProfiles.value.filter((id) => id !== item.id)
        }
      },
      controller.signal,
    )
  } catch (error) {
    if (!controller.signal.aborted) props.onActionError(error)
  } finally {
    if (chromeTierController === controller) {
      chromeTierController = undefined
      probingChromeTiers.value = false
      chromeCheckingIDs.clear()
    }
  }
}

function setChromeFilter(next: ImportFilterKind): void {
  chromeFilter.value = next
  if (next === 'pro' && hasUncheckedChromeTiers.value && !probingChromeTiers.value) {
    void probeChromeTiers(false)
  }
}

async function loadChromeProfiles(): Promise<void> {
  const sequence = ++chromeLoadSeq
  chromeProfiles.value = []
  selectedChromeProfiles.value = []
  chromeLoadError.value = ''
  loadingChromeProfiles.value = true
  try {
    await commitDelete()
    const profiles = await api.chromeImportProfiles()
    if (sequence !== chromeLoadSeq || !props.open) return
    chromeProfiles.value = profiles
  } catch (error) {
    if (sequence === chromeLoadSeq && props.open) chromeLoadError.value = errorText(error)
  } finally {
    if (sequence === chromeLoadSeq) loadingChromeProfiles.value = false
  }
}

function resetState(): void {
  chromeLoadSeq++
  loadingChromeProfiles.value = false
  chromeLoadError.value = ''
  chromeTierController?.abort()
  chromeTierController = undefined
  probingChromeTiers.value = false
  chromeCheckingIDs.clear()
  chromeTiers.clear()
  resetChromeFilter()
  chromeProfiles.value = []
  selectedChromeProfiles.value = []
}

function handleClose(): void {
  if (props.pendingAction === 'chrome-import') return
  resetState()
  emit('close')
}

function importChromeAccounts(): Promise<void> {
  return props.runAction('chrome-import', async () => {
    const chosen = new Set(selectedChromeProfiles.value)
    await api.importChromeAccounts({
      accounts: chromeProfiles.value
        .filter((profile) => chosen.has(profile.id))
        .map(({ id, email }) => ({ id, email })),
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
    if (open) void loadChromeProfiles()
    else resetState()
  },
)

onUnmounted(() => {
  chromeTierController?.abort()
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
        class="glass-modal mx-4 flex max-h-[calc(100dvh-2rem)] w-full max-w-lg flex-col rounded-xl p-6 focus:outline-none"
        role="dialog"
        aria-modal="true"
        aria-labelledby="chrome-import-title"
        tabindex="-1"
        @submit.prevent="importChromeAccounts"
      >
        <div class="mb-4 flex items-center justify-between">
          <h3 id="chrome-import-title" class="text-lg font-bold text-white">
            {{ t('accounts.chromeTitle') }}
          </h3>
          <button
            v-tooltip="t('common.close')"
            class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'chrome-import'"
            :aria-label="t('common.close')"
            @click="handleClose"
          >
            <UiIcon name="close" :size="15" />
          </button>
        </div>
        <div class="mb-4 space-y-4">
          <AccountEnvironmentFields :model-value="accountEnvironment" />
        </div>
        <div
          v-if="loadingChromeProfiles"
          role="status"
          class="flex items-center justify-center gap-2 py-8 text-sm text-gray-400"
        >
          <UiIcon name="spinner" :size="15" />
          <span>{{ t('common.loading') }}</span>
        </div>
        <div
          v-else-if="chromeLoadError"
          role="alert"
          class="flex items-center gap-3 rounded border border-red-500/40 bg-red-500/10 px-4 py-3 text-sm text-red-300"
        >
          <UiIcon name="warning" :size="15" class="shrink-0" />
          <span class="min-w-0 flex-1 break-words">{{ chromeLoadError }}</span>
          <button
            type="button"
            class="shrink-0 rounded border border-red-500/40 px-2.5 py-1 text-xs hover:bg-red-500/10"
            @click="loadChromeProfiles"
          >
            {{ t('usage.retry') }}
          </button>
        </div>
        <div v-else-if="chromeProfiles.length === 0" class="py-8 text-center text-sm text-gray-500">
          {{ t('accounts.chromeEmpty') }}
        </div>
        <template v-else>
          <div class="mb-2 flex flex-wrap items-center justify-between gap-2">
            <span class="text-xs font-medium text-gray-400 tabular-nums">
              {{ t('accounts.chromeAccounts') }} ({{ chromeProfiles.length }})
            </span>
            <div class="flex items-center gap-2.5">
              <button
                class="glass-btn inline-flex items-center gap-1.5 rounded-lg px-2 py-0.5 text-xs text-gray-200 tabular-nums transition hover:text-white disabled:opacity-50"
                type="button"
                :disabled="probingChromeTiers || pendingAction === 'chrome-import'"
                :aria-busy="probingChromeTiers"
                @click="probeChromeTiers(true)"
              >
                <UiIcon
                  :name="probingChromeTiers ? 'spinner' : 'refresh'"
                  :size="12"
                  class="shrink-0"
                />
                {{
                  probingChromeTiers
                    ? t('accounts.checkingTiers')
                        .replace('{done}', String(chromeTierDone))
                        .replace('{total}', String(chromeTierTotal))
                    : t('accounts.checkTiers')
                }}
              </button>
              <button
                class="text-xs text-blue-400 transition hover:text-blue-300 disabled:opacity-50"
                type="button"
                :disabled="visibleImportableChromeProfiles.length === 0"
                @click="toggleAllChromeProfiles"
              >
                {{
                  allChromeProfilesSelected ? t('accounts.deselectAll') : t('accounts.selectAll')
                }}
              </button>
            </div>
          </div>
          <ImportFilterBar
            v-model:search="chromeSearch"
            :filter="chromeFilter"
            :placeholder="t('accounts.importSearchChrome')"
            :counts="chromeFilterCounts"
            class="mb-2"
            @update:filter="setChromeFilter"
          />
          <div
            v-if="filteredChromeProfiles.length === 0"
            class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] py-6 text-center text-xs text-gray-500"
          >
            {{
              chromeFilter === 'pro' && probingChromeTiers
                ? t('accounts.tierChecking')
                : t('accounts.importNoMatches')
            }}
          </div>
          <div v-else class="min-h-0 flex-1 space-y-2 overflow-auto">
            <label
              v-for="profile in filteredChromeProfiles"
              :key="profile.id"
              class="flex items-center gap-3 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] p-3 transition"
              :class="
                chromeRestrictedOf(profile) ? 'opacity-70' : 'cursor-pointer hover:border-gray-600'
              "
            >
              <input
                v-model="selectedChromeProfiles"
                class="h-4 w-4 shrink-0 accent-blue-600"
                type="checkbox"
                :value="profile.id"
                :disabled="chromeRestrictedOf(profile) !== ''"
              />
              <span class="min-w-0 flex-1">
                <strong
                  v-tooltip.overflow="profile.email"
                  class="block truncate text-sm text-white"
                  >{{ profile.email }}</strong
                >
                <span
                  v-if="chromeProfileLabel(profile)"
                  v-tooltip.overflow="chromeProfileLabel(profile)"
                  class="block truncate text-xs text-gray-400"
                  >{{ chromeProfileLabel(profile) }}</span
                >
                <span
                  v-if="chromeRestrictedOf(profile)"
                  class="mt-1 block text-xs leading-5 [overflow-wrap:anywhere] text-red-300"
                  >{{ t('state.restricted') }} ·
                  <LinkedText :text="logText(chromeRestrictedOf(profile))" compact
                /></span>
              </span>
              <span class="flex shrink-0 items-center gap-1.5">
                <span v-if="profile.imported" class="text-xs text-gray-400">{{
                  t('accounts.alreadyImported')
                }}</span>
                <span
                  v-if="chromeTierOf(profile)"
                  class="rounded border px-1.5 text-xs font-medium"
                  :class="tierBadgeClass(chromeTierOf(profile))"
                  >{{ chromeTierOf(profile) }}</span
                >
                <span v-else-if="chromeCheckingIDs.has(profile.id)" class="text-xs text-gray-400">{{
                  t('accounts.tierChecking')
                }}</span>
              </span>
            </label>
          </div>
        </template>
        <div class="mt-6 flex gap-2">
          <button
            class="glass-btn flex-1 rounded-lg py-2 text-sm text-gray-200 transition hover:text-white disabled:opacity-50"
            type="button"
            :disabled="pendingAction === 'chrome-import'"
            @click="handleClose"
          >
            {{ t('common.cancel') }}
          </button>
          <button
            class="glass-btn-primary flex-1 rounded-lg py-2 text-sm font-medium text-white tabular-nums transition disabled:opacity-50"
            type="submit"
            :disabled="pendingAction !== '' || selectedChromeProfiles.length === 0"
            :aria-busy="pendingAction === 'chrome-import'"
          >
            {{
              selectedChromeProfiles.length > 0
                ? t('accounts.importSelectedCount').replace(
                    '{count}',
                    String(selectedChromeProfiles.length),
                  )
                : t('accounts.importSelected')
            }}
          </button>
        </div>
      </form>
    </FocusScope>
  </div>
</template>
