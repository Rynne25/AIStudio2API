<script setup lang="ts">
import { computed, onActivated, onDeactivated, onUnmounted, reactive, ref, watch } from 'vue'
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuTrigger,
} from 'reka-ui'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useSecondClock } from '@/elapsed'
import { useI18n, type TranslationKey } from '@/i18n'
import type {
  Account,
  AccountDraft,
  AccountRefresh,
  AccountTask,
  AccountTaskItem,
  PreparationStatus,
  Cooldown,
  Model,
} from '@/types'
import type { IconName } from '@/icons'
import AccountFilterBar from './accounts/AccountFilterBar.vue'
import AccountListToolbar from './accounts/AccountListToolbar.vue'
import AccountModalsGroup from './accounts/AccountModalsGroup.vue'
import AccountModelsDialog from './AccountModelsDialog.vue'
import AccountTasksOverlay from './accounts/AccountTasksOverlay.vue'
import { useAccountFilters } from './accounts/useAccountFilters'
import { useAccountTaskHelpers } from './accounts/useAccountTaskHelpers'
import AccountExits from './AccountExits.vue'
import AccountRow from './AccountRow.vue'
import type { AccountReason } from './accounts/accountReason'
import DetailDialog from './DetailDialog.vue'
import LinkedText from './LinkedText.vue'
import LoginViewer from './LoginViewer.vue'
import PageHeader from './PageHeader.vue'
import RemoteSyncModal from './RemoteSyncModal.vue'
import VaultImportModal from './accounts/VaultImportModal.vue'
import StagedRefreshIcon from './StagedRefreshIcon.vue'
import UiIcon from './UiIcon.vue'
import UiPager from './UiPager.vue'

const props = defineProps<{
  accounts: Account[]
  tasks: AccountTask[]
  loading: boolean
  error: string
  // chromeImport 表示服务所在平台能从 Chrome 导入账户
  chromeImport: boolean
  // camoufox 是 Camoufox 的准备状态，浏览器登录等待下载时在任务行显示进度
  camoufox: PreparationStatus | undefined
  models: Model[]
  cooldowns: Cooldown[]
}>()

const emit = defineEmits<{
  refresh: []
  updated: [account: Account]
  notice: [message: string, tone: 'success' | 'error']
  delete: [accounts: Account[]]
}>()

const { t, errorText, logText } = useI18n()
const { commitDelete } = useConsole()
const defaultAccountLocale = navigator.language
const showEditor = ref(false)
const showBrowserLogin = ref(false)
const showChromeImport = ref(false)
const showCookieImport = ref(false)
const showBrowserImport = ref(false)
const showVaultImport = ref(false)
const editingAccountID = ref('')
const pendingAction = ref('')
const showPairingDialog = ref(false)
const showRemoteSyncModal = ref(false)
const isRemoteSyncReceiver = ref(false)
// refreshingOne 是单独立即刷新中的账户
const refreshingOne = reactive(new Set<string>())
const refreshTasks = computed(() =>
  props.tasks.filter((task) => task.kind === 'refresh' && task.state === 'running'),
)
function refreshTaskAccounts(state: AccountTaskItem['state']): string[] {
  return refreshTasks.value.flatMap((task) =>
    task.items.filter((item) => item.state === state).map((item) => item.label),
  )
}
const refreshing = computed(() => new Set([...refreshingOne, ...refreshTaskAccounts('running')]))
// submitted 是已提交刷新、服务端任务还没有经事件流送达的账户
const submitted = reactive(new Set<string>())
const queued = computed(() => new Set([...submitted, ...refreshTaskAccounts('pending')]))
const refreshErrors = reactive(new Map<string, string>())
const refreshTotal = computed(() =>
  refreshTasks.value.reduce((sum, task) => sum + task.items.length, 0),
)
const refreshDone = computed(() =>
  refreshTasks.value.reduce((sum, task) => sum + taskFinished(task), 0),
)
const refreshAllProgress = computed(() =>
  t('accounts.refreshingAll')
    .replace('{done}', String(refreshDone.value))
    .replace('{total}', String(refreshTotal.value)),
)
const toggling = reactive(new Set<string>())
const addMenuOpen = ref(false)

onUnmounted(() => {
  window.removeEventListener('keydown', closeDialogOnEscape)
})
// accountEnvironment 是添加账户时的代理、语言与时区，语言与时区留空时按出口位置填写
const accountEnvironment = reactive({
  proxy: '',
  locale: '',
  timezone: '',
})
const draft = reactive<AccountDraft>({
  label: '',
  note: '',
  enabled: true,
  proxy: '',
  locale: defaultAccountLocale,
  timezone: '',
})

const now = useSecondClock(
  () =>
    pendingAction.value.startsWith('edit:') || props.tasks.some((task) => task.state === 'running'),
)

const modelsAccountID = ref('')
const modelsTrigger = ref<HTMLElement | null>(null)
const modelsAccount = computed(() =>
  props.accounts.find((account) => account.id === modelsAccountID.value),
)

function openModels(account: Account, event: MouseEvent): void {
  modelsTrigger.value = event.currentTarget as HTMLElement
  modelsAccountID.value = account.id
}

const {
  search,
  selectedState,
  selectedTier,
  selectedEgress,
  states,
  tiers,
  egresses,
  sortKeys,
  sort,
  sortLabels,
  toggleSort,
  sortDirectionKey,
  visibleAccounts,
  accountPage,
  accountPages,
  pagedAccounts,
  clearFilters,
} = useAccountFilters(computed(() => props.accounts))
const selected = reactive(new Set<string>())
const selectedAccounts = computed(() =>
  visibleAccounts.value.filter((account) => selected.has(account.id)),
)
const allSelected = computed(
  () =>
    selectedAccounts.value.length > 0 &&
    selectedAccounts.value.length === visibleAccounts.value.length,
)
const someSelected = computed(() => selectedAccounts.value.length > 0 && !allSelected.value)

function toggleAccountSelected(accountID: string): void {
  if (selected.has(accountID)) selected.delete(accountID)
  else selected.add(accountID)
}

function toggleAllSelected(): void {
  if (allSelected.value) for (const account of visibleAccounts.value) selected.delete(account.id)
  else for (const account of visibleAccounts.value) selected.add(account.id)
}

function bulkDisabled(enabled: boolean): boolean {
  return selectedAccounts.value.every((account) => account.enabled === enabled)
}

async function bulkSetEnabled(enabled: boolean): Promise<void> {
  const targets = selectedAccounts.value.filter((account) => account.enabled !== enabled)
  selected.clear()
  const results = await Promise.allSettled(
    targets.map((account) => updateEnabled(account, enabled)),
  )
  const failed = results.filter((result) => result.status === 'rejected').length
  emit('refresh')
  emit(
    'notice',
    t(enabled ? 'accounts.bulkEnabled' : 'accounts.bulkDisabled')
      .replace('{count}', String(targets.length - failed))
      .replace('{failed}', String(failed)),
    failed === 0 ? 'success' : 'error',
  )
}

function bulkRefresh(): void {
  void refreshAccounts(selectedAccounts.value.filter((account) => account.enabled))
  selected.clear()
}

function bulkDelete(): void {
  emit('delete', [...selectedAccounts.value])
  selected.clear()
}

// reason 是悬窗中显示的账户或任务的原因
const reason = ref<AccountReason | null>(null)

function actionError(error: unknown): void {
  emit('notice', errorText(error), 'error')
}

async function runAction(key: string, action: () => Promise<void>): Promise<void> {
  pendingAction.value = key
  try {
    await action()
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// addMenuTrigger 与 modalTrigger 记录打开自写弹窗的触发按钮，关闭弹窗后把焦点放回原按钮
let addMenuTrigger: HTMLElement | null = null
let modalTrigger: HTMLElement | null = null

function rememberAddTrigger(event: Event): void {
  if (event.currentTarget instanceof HTMLElement) addMenuTrigger = event.currentTarget
}

function openEmptyAddMenu(event: MouseEvent): void {
  rememberAddTrigger(event)
  addMenuOpen.value = true
}

function anyModalOpen(): boolean {
  return (
    showEditor.value ||
    showBrowserLogin.value ||
    showChromeImport.value ||
    showCookieImport.value ||
    showBrowserImport.value ||
    showVaultImport.value ||
    showPairingDialog.value ||
    showRemoteSyncModal.value
  )
}

// captureAddModalTrigger 在经添加菜单打开弹窗时记下菜单触发按钮（弹窗之间切换时保留原触发按钮）
function captureAddModalTrigger(): void {
  if (modalTrigger === null) {
    modalTrigger =
      addMenuTrigger ??
      (document.activeElement instanceof HTMLElement ? document.activeElement : null)
  }
}

// restoreModalFocus 仅在全部自写弹窗关闭后恢复焦点，弹窗间直接切换时不归还
function restoreModalFocus(event: Event): void {
  if (anyModalOpen()) {
    event.preventDefault()
    return
  }
  const target = modalTrigger
  modalTrigger = null
  if (target?.isConnected) {
    event.preventDefault()
    target.focus()
  }
}

function beginEdit(account: Account, event?: MouseEvent): void {
  modalTrigger =
    event?.currentTarget instanceof HTMLElement
      ? event.currentTarget
      : document.activeElement instanceof HTMLElement
        ? document.activeElement
        : null
  editingAccountID.value = account.id
  draft.label = account.label
  draft.note = account.note ?? ''
  draft.enabled = account.enabled
  draft.proxy = account.proxy
  draft.locale = account.locale
  draft.timezone = account.timezone
  showEditor.value = true
}

function closeDialogOnEscape(event: KeyboardEvent): void {
  if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return
  if (showEditor.value) closeEditor()
  else if (showBrowserLogin.value) closeBrowserLogin()
  else if (showChromeImport.value) closeChromeImport()
  else if (showCookieImport.value) closeCookieImport()
  else if (showBrowserImport.value) closeBrowserImport()
  else if (showPairingDialog.value) closePairing()
  else if (showRemoteSyncModal.value) showRemoteSyncModal.value = false
}
// panelActive 表示当前位于账户页，切到其他页时隐藏传送到浮层栈的任务列表
const panelActive = ref(true)
async function checkRemoteSyncRole(): Promise<void> {
  try {
    const status = await api.remoteSyncStatus()
    isRemoteSyncReceiver.value = Boolean(status.isReceiver && !status.hidden)
    if (!isRemoteSyncReceiver.value) showRemoteSyncModal.value = false
  } catch {
    isRemoteSyncReceiver.value = false
  }
}

onActivated(() => {
  panelActive.value = true
  window.addEventListener('keydown', closeDialogOnEscape)
  void checkRemoteSyncRole()
})
onDeactivated(() => {
  panelActive.value = false
  window.removeEventListener('keydown', closeDialogOnEscape)
})

function closeEditor(): void {
  saveController?.abort()
  showEditor.value = false
  editingAccountID.value = ''
}

async function openBrowserLogin(): Promise<void> {
  captureAddModalTrigger()
  await commitDelete()
  showBrowserLogin.value = true
}

function closeBrowserLogin(): void {
  if (pendingAction.value === 'browser-login') return
  showBrowserLogin.value = false
}

const {
  camoufoxPercent,
  camoufoxSize,
  taskTitles,
  taskStates,
  taskStatus,
  listedTasks,
  taskStep,
  taskElapsed,
  taskFinished,
  taskError,
  showTaskError,
  showTaskNote,
  dismissTask,
  downloadingRelogins,
  downloadingVerifications,
  reloggingAccounts,
  verifyingAccounts,
} = useAccountTaskHelpers(
  computed(() => props.tasks),
  computed(() => props.camoufox),
  now,
  actionError,
  errorText,
  (value) => {
    reason.value = value
  },
)
// 任务结束后刷新账户、模型与服务状态
watch(
  () => props.tasks.filter((task) => task.state !== 'running').map((task) => task.id),
  (finished, previous) => {
    if (finished.some((id) => !previous.includes(id))) emit('refresh')
  },
)

const viewerTaskID = ref('')
const viewerTask = computed(() => props.tasks.find((task) => task.id === viewerTaskID.value))

// 登录窗口显示的任务被关闭或登录完成时关闭登录窗口，登录失败时窗口显示原因
watch(viewerTask, (task) => {
  if (task === undefined || task.state === 'done') viewerTaskID.value = ''
})

function newViewID(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) =>
    byte.toString(16).padStart(2, '0'),
  ).join('')
}

function openViewer(task: AccountTask): void {
  if (task.view) viewerTaskID.value = task.id
}

function cancelViewerTask(): void {
  void dismissTask(viewerTask.value!)
  viewerTaskID.value = ''
}

function viewerUnavailable(): void {
  cancelViewerTask()
  emit('notice', t('accounts.liveUnavailable'), 'error')
}

function beginBrowserLogin(): Promise<void> {
  return runAction('browser-login', async () => {
    openViewer(await api.createAccount({ ...accountEnvironment }, newViewID()))
    showBrowserLogin.value = false
  })
}

function openPairing(): void {
  captureAddModalTrigger()
  showPairingDialog.value = true
}

function closePairing(): void {
  showPairingDialog.value = false
}

function openChromeImport(): void {
  captureAddModalTrigger()
  showChromeImport.value = true
}

function closeChromeImport(): void {
  if (pendingAction.value === 'chrome-import') return
  showChromeImport.value = false
}

async function openCookieImport(): Promise<void> {
  captureAddModalTrigger()
  await commitDelete()
  showCookieImport.value = true
}

function closeCookieImport(): void {
  if (pendingAction.value === 'cookie-import') return
  showCookieImport.value = false
}

async function openBrowserImport(): Promise<void> {
  captureAddModalTrigger()
  await commitDelete()
  showBrowserImport.value = true
}

function closeBrowserImport(): void {
  if (pendingAction.value === 'browser-import') return
  showBrowserImport.value = false
}

async function openVaultImport(): Promise<void> {
  captureAddModalTrigger()
  await commitDelete()
  showVaultImport.value = true
}

function closeVaultImport(): void {
  if (pendingAction.value === 'vault-import') return
  showVaultImport.value = false
}

function switchToCookiePaste(): void {
  closeBrowserImport()
  void openCookieImport()
}

// addMethods 按常用程度排列添加账户的导入方式
const addMethods = computed<
  {
    label: TranslationKey
    help: TranslationKey
    icon: IconName
    disabled?: boolean
    action: () => void
  }[]
>(() => [
  {
    label: 'accounts.browserLogin',
    help: 'accounts.browserLoginHelp',
    icon: 'login',
    action: () => void openBrowserLogin(),
  },
  {
    label: 'accounts.importChrome',
    help: props.chromeImport ? 'accounts.importChromeHelp' : 'accounts.importChromeUnavailable',
    icon: 'importAccounts',
    disabled: !props.chromeImport,
    action: () => void openChromeImport(),
  },
  {
    label: 'accounts.pasteCookie',
    help: 'accounts.pasteCookieHelp',
    icon: 'cookie',
    action: () => void openCookieImport(),
  },
  {
    label: 'accounts.readBrowser',
    help: 'accounts.readBrowserHelp',
    icon: 'fingerprint',
    action: () => void openBrowserImport(),
  },
  {
    label: 'accounts.importVault',
    help: 'accounts.importVaultHelp',
    icon: 'importAccounts',
    action: () => void openVaultImport(),
  },
  {
    label: 'accounts.remoteAdd',
    help: 'accounts.remoteAddHelp',
    icon: 'remote',
    action: () => void openPairing(),
  },
])

const reasonCopy = computed(() =>
  [reason.value?.text, reason.value?.syncError].filter(Boolean).join('\n\n'),
)

let saveController: AbortController | undefined

async function saveAccount(): Promise<void> {
  pendingAction.value = `edit:${editingAccountID.value}`
  const controller = new AbortController()
  saveController = controller
  try {
    await api.updateAccount(editingAccountID.value, { ...draft }, controller.signal)
    saveController = undefined
    closeEditor()
    emit('refresh')
    emit('notice', t('accounts.saved'), 'success')
  } catch (error) {
    if (!controller.signal.aborted) actionError(error)
  } finally {
    if (saveController === controller) saveController = undefined
    pendingAction.value = ''
  }
}

async function updateEnabled(account: Account, enabled: boolean): Promise<void> {
  toggling.add(account.id)
  try {
    await api.updateAccount(account.id, {
      label: account.label,
      note: account.note ?? '',
      enabled,
      proxy: account.proxy,
      locale: account.locale,
      timezone: account.timezone,
    })
  } finally {
    toggling.delete(account.id)
  }
}

// changeState 把账户改为就绪或停用：就绪会启用停用的账户并清除服务受限、冷却与需要登录的标记，收尾在后台进行并显示在账户状态上
async function changeState(account: Account, state: 'ready' | 'disabled'): Promise<void> {
  toggling.add(account.id)
  try {
    await api.setAccountState(account.id, state)
    emit('refresh')
  } catch (error) {
    actionError(error)
  } finally {
    toggling.delete(account.id)
  }
}

function loginAccount(account: Account): Promise<void> {
  return runAction(`login:${account.id}`, async () => {
    openViewer(await api.loginAccount(account.id, newViewID()))
  })
}

// verifyAccount 在账户任务中打开浏览器停在验证页完成账户验证
function verifyAccount(account: Account): Promise<void> {
  return runAction(`verify:${account.id}`, async () => {
    openViewer(await api.verifyAccount(account.id, newViewID()))
  })
}

function refreshNotice(result: AccountRefresh, previous: Account['state']): string {
  const state = result.account.state
  if (state === 'restricted') {
    return t('accounts.refreshedRestricted').replace('{name}', result.account.label)
  }
  const change = (before: string, after: string) =>
    before === after ? after : `${before} → ${after}`
  const tier = (value: string) => (value === 'Unknown' ? t('accounts.tierUnknown') : value)
  const unrestricted = previous === 'restricted' && (state === 'ready' || state === 'busy')
  return t(unrestricted ? 'accounts.refreshedUnrestricted' : 'accounts.refreshed')
    .replace('{name}', result.account.label)
    .replace('{tier}', change(tier(result.previous_tier), tier(result.tier)))
    .replace('{models}', change(String(result.previous_models), String(result.models)))
}

async function refreshOne(id: string): Promise<AccountRefresh> {
  refreshingOne.add(id)
  refreshErrors.delete(id)
  try {
    const result = await api.refreshAccount(id)
    emit('updated', result.account)
    return result
  } catch (error) {
    refreshErrors.set(id, errorText(error))
    throw error
  } finally {
    refreshingOne.delete(id)
  }
}

// refreshAccount 立即刷新一个账户，执行期间只禁用该账户的按钮
async function refreshAccount(account: Account): Promise<void> {
  try {
    const result = await refreshOne(account.id)
    emit('refresh')
    emit(
      'notice',
      refreshNotice(result, account.state),
      result.account.state === 'restricted' ? 'error' : 'success',
    )
  } catch (error) {
    actionError(error)
  }
}

async function refreshAccounts(accounts: Account[]): Promise<void> {
  const ids = accounts
    .map((account) => account.id)
    .filter((id) => !refreshing.value.has(id) && !queued.value.has(id))
  if (ids.length === 0) return
  for (const id of ids) submitted.add(id)
  try {
    await api.refreshAccounts(ids)
  } catch (error) {
    for (const id of ids) submitted.delete(id)
    actionError(error)
  }
}

// finishedRefreshes 去重已提示结果的刷新任务，避免关闭前重复弹通知
const finishedRefreshes = new Set<string>()

// 服务端刷新任务经事件流送达后清除本地 submitted 占位，同步各行错误并在任务结束时通知并关闭
watch(
  () => props.tasks.filter((task) => task.kind === 'refresh'),
  (tasks) => {
    for (const task of tasks) {
      for (const item of task.items) {
        submitted.delete(item.label)
        if (item.state === 'running' || item.state === 'done') refreshErrors.delete(item.label)
        if (item.state === 'failed') refreshErrors.set(item.label, taskError(item))
      }
      if (task.state === 'running' || finishedRefreshes.has(task.id)) continue
      finishedRefreshes.add(task.id)
      const failed = task.items.filter((item) => item.state === 'failed').length
      const count = task.items.length - failed
      emit(
        'notice',
        t(count === 1 ? 'accounts.refreshedAllOne' : 'accounts.refreshedAll')
          .replace('{count}', String(count))
          .replace('{failed}', String(failed)),
        failed === 0 ? 'success' : 'error',
      )
      api.dismissAccountTask(task.id).catch(() => undefined)
    }
  },
  { immediate: true },
)
</script>

<template>
  <section
    class="flex min-h-0 flex-1 flex-col overflow-auto max-md:[scrollbar-gutter:stable] md:overflow-hidden"
  >
    <PageHeader
      :title="t('section.accounts.title')"
      :description="t('section.accounts.description')"
      icon="accounts"
    >
      <template #actions>
        <button
          v-if="isRemoteSyncReceiver"
          class="glass-btn flex items-center gap-2 rounded-lg px-3.5 py-2 text-sm font-medium text-cyan-200 transition hover:text-white"
          type="button"
          @click="showRemoteSyncModal = true"
        >
          <UiIcon name="network" :size="15" />
          Đồng bộ từ xa
        </button>
        <button
          v-tooltip="refreshTotal > 0 ? refreshAllProgress : undefined"
          class="glass-btn relative isolate flex items-center gap-2 overflow-hidden rounded-lg px-4 py-2 text-sm font-medium text-gray-200 transition hover:text-white disabled:opacity-50"
          type="button"
          :disabled="refreshTotal > 0 || accounts.length === 0"
          :aria-busy="refreshTotal > 0"
          :aria-describedby="refreshTotal > 0 ? 'refresh-all-progress' : undefined"
          @click="refreshAccounts(accounts.filter((account) => account.enabled))"
        >
          <span
            v-if="refreshTotal > 0"
            class="absolute inset-0 -z-10 origin-left bg-line transition-transform duration-300 motion-reduce:transition-none"
            :style="{ transform: `scaleX(${refreshDone / refreshTotal})` }"
            aria-hidden="true"
          ></span>
          <StagedRefreshIcon v-if="refreshTotal > 0" />
          <UiIcon v-else name="refresh" :size="15" />
          {{ t('accounts.refreshAll') }}
        </button>
        <span v-if="refreshTotal > 0" id="refresh-all-progress" class="sr-only">{{
          refreshAllProgress
        }}</span>
        <DropdownMenuRoot v-model:open="addMenuOpen" :modal="false">
          <DropdownMenuTrigger
            class="glass-btn-primary flex items-center gap-2 rounded-lg px-4 py-2 text-sm font-medium text-white transition disabled:opacity-50"
            :disabled="pendingAction !== ''"
            @pointerdown="rememberAddTrigger"
            @keydown="rememberAddTrigger"
          >
            <UiIcon name="add" :size="15" />
            {{ t('accounts.add') }}
            <UiIcon name="chevronDown" :size="14" />
          </DropdownMenuTrigger>
          <DropdownMenuPortal>
            <DropdownMenuContent
              align="end"
              :side-offset="6"
              class="glass-popover z-[60] max-h-[var(--reka-dropdown-menu-content-available-height)] w-72 max-w-[calc(100vw-2rem)] overflow-y-auto rounded-xl p-1 shadow-xl"
            >
              <DropdownMenuItem
                v-for="item in addMethods"
                :key="item.label"
                :disabled="item.disabled ?? false"
                class="group flex cursor-pointer items-start gap-3 rounded-md px-3 py-2.5 text-left outline-none data-[disabled]:cursor-default data-[highlighted]:bg-raised"
                @select="item.action"
              >
                <UiIcon
                  :name="item.icon"
                  :size="15"
                  class="mt-0.5 shrink-0 text-gray-400 group-data-[disabled]:opacity-50"
                />
                <span class="min-w-0">
                  <span class="block text-sm text-gray-200 group-data-[disabled]:opacity-50">{{
                    t(item.label)
                  }}</span>
                  <span class="block text-xs text-gray-500">{{ t(item.help) }}</span>
                </span>
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenuPortal>
        </DropdownMenuRoot>
      </template>
    </PageHeader>
    <div
      class="page-x flex min-h-0 flex-1 flex-col py-3 md:overflow-hidden md:py-4 md:[scrollbar-gutter:stable]"
    >
      <Teleport defer to="#app-float-stack">
        <AccountTasksOverlay
          :panel-active="panelActive"
          :listed-tasks="listedTasks"
          :task-titles="taskTitles"
          :task-status="taskStatus"
          :task-elapsed="taskElapsed"
          :task-finished="taskFinished"
          :task-step="taskStep"
          :task-states="taskStates"
          :task-error="taskError"
          :camoufox-size="camoufoxSize"
          :camoufox-percent="camoufoxPercent"
          :camoufox="camoufox"
          @open-viewer="openViewer"
          @dismiss-task="dismissTask"
          @show-task-error="showTaskError"
          @show-task-note="showTaskNote"
        />
      </Teleport>
      <AccountFilterBar
        :search="search"
        :selected-state="selectedState"
        :selected-tier="selectedTier"
        :selected-egress="selectedEgress"
        :states="states"
        :tiers="tiers"
        :egresses="egresses"
        @update:search="search = $event"
        @update:selected-state="selectedState = $event"
        @update:selected-tier="selectedTier = $event"
        @update:selected-egress="selectedEgress = $event"
      />
      <AccountExits v-if="accounts.length > 0" :accounts="accounts" />
      <p v-if="error" class="flex items-center gap-2 text-sm text-red-300">
        <UiIcon name="warning" :size="15" class="shrink-0" />{{ error }}
      </p>
      <div v-else-if="loading" class="py-12 text-center text-gray-500">
        {{ t('common.loading') }}
      </div>
      <div
        v-else-if="accounts.length === 0"
        class="rounded-xl border border-line bg-panel py-10 text-center text-gray-500"
      >
        <p class="mb-2">{{ t('accounts.empty') }}</p>
        <p class="text-xs">{{ t('accounts.emptyHint') }}</p>
        <button
          type="button"
          class="glass-btn-primary mt-4 inline-flex items-center gap-2 rounded-lg px-4 py-2 text-sm font-medium text-white transition disabled:opacity-50"
          :disabled="pendingAction !== ''"
          @click.stop="openEmptyAddMenu"
        >
          <UiIcon name="add" :size="15" />
          {{ t('accounts.add') }}
        </button>
      </div>
      <div
        v-else-if="visibleAccounts.length === 0"
        class="rounded-xl border border-line bg-panel py-10 text-center text-sm text-gray-500"
      >
        <p>{{ t('accounts.noMatches') }}</p>
        <button
          type="button"
          class="glass-btn mt-4 rounded-lg px-3 py-1.5 text-xs text-gray-200 hover:text-white"
          @click="clearFilters"
        >
          {{ t('usage.filtersClear') }}
        </button>
      </div>
      <div
        v-else
        class="flex min-h-0 flex-1 flex-col overflow-hidden rounded-xl border border-line bg-panel max-md:max-h-[70vh] max-md:shrink-0 max-md:basis-auto"
      >
        <AccountListToolbar
          :all-selected="allSelected"
          :some-selected="someSelected"
          :selected-count="selectedAccounts.length"
          :visible-count="visibleAccounts.length"
          :refresh-total="refreshTotal"
          :bulk-disabled="bulkDisabled"
          :sort-keys="sortKeys"
          :sort="sort"
          :sort-labels="sortLabels"
          :sort-direction-key="sortDirectionKey"
          @toggle-all="toggleAllSelected"
          @bulk-set-enabled="bulkSetEnabled"
          @bulk-refresh="bulkRefresh"
          @bulk-delete="bulkDelete"
          @toggle-sort="toggleSort"
        />
        <div
          ref="accountList"
          class="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable] @5xl:grid @5xl:grid-cols-[minmax(18rem,1fr)_auto_auto_auto] @5xl:content-start"
        >
          <AccountRow
            v-for="account in pagedAccounts"
            :key="account.id"
            :account="account"
            :selected="selected.has(account.id)"
            :added="sort.key === 'added'"
            :pending="pendingAction !== ''"
            :refreshing="refreshing.has(account.id)"
            :queued="queued.has(account.id)"
            :toggling="toggling.has(account.id)"
            :relogging="
              pendingAction === `login:${account.id}` || reloggingAccounts.has(account.id)
            "
            :verifying="
              pendingAction === `verify:${account.id}` || verifyingAccounts.has(account.id)
            "
            :download="
              downloadingRelogins.has(account.id) || downloadingVerifications.has(account.id)
                ? { size: camoufoxSize, percent: camoufoxPercent }
                : undefined
            "
            :failure="refreshErrors.get(account.id)"
            @toggle="toggleAccountSelected(account.id)"
            @models="openModels(account, $event)"
            @state="changeState(account, $event)"
            @reason="reason = $event"
            @login="loginAccount(account)"
            @verify="verifyAccount(account)"
            @refresh="refreshAccount(account)"
            @edit="beginEdit(account, $event)"
            @delete="emit('delete', [account])"
          />
        </div>
        <UiPager v-model="accountPage" :pages="accountPages" />
      </div>

      <AccountModelsDialog
        :account="panelActive ? modelsAccount : undefined"
        :catalog="models"
        :cooldowns="cooldowns"
        :trigger="modelsTrigger"
        @close="modelsAccountID = ''"
      />

      <DetailDialog
        :open="panelActive && reason !== null"
        :title="reason?.title ?? ''"
        :description="reason?.kind ?? ''"
        :copy-text="reasonCopy"
        @close="reason = null"
      >
        <pre
          v-if="reason"
          class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] p-3 font-mono text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-red-300"
        ><LinkedText :text="logText(reason.text)" /></pre>
        <p v-if="reason?.verificationRequired" class="mt-3 text-xs text-gray-400">
          {{ t('accounts.verificationHint') }}
        </p>
        <p v-else-if="reason?.restricted" class="mt-3 text-xs text-gray-400">
          {{ t('accounts.restrictedHint') }}
        </p>
        <template v-if="reason?.syncError">
          <p class="mt-4 mb-1.5 text-xs text-gray-400">{{ t('accounts.syncFailed') }}</p>
          <pre
            class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] p-3 font-mono text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-red-300"
          ><LinkedText :text="logText(reason.syncError)" /></pre>
        </template>
      </DetailDialog>

      <LoginViewer
        v-if="viewerTask?.view"
        :key="viewerTask.view"
        :view="viewerTask.view"
        :mode="viewerTask.kind === 'verify' ? 'verify' : 'login'"
        :error="viewerTask.state === 'failed' ? taskError(viewerTask.items[0]!) : ''"
        :camoufox="camoufox"
        @unavailable="viewerUnavailable"
        @cancel="cancelViewerTask"
        @hide="viewerTaskID = ''"
        @close="viewerTaskID = ''"
      />

      <AccountModalsGroup
        :panel-active="panelActive"
        :show-editor="showEditor"
        :show-browser-login="showBrowserLogin"
        :show-chrome-import="showChromeImport"
        :show-cookie-import="showCookieImport"
        :show-browser-import="showBrowserImport"
        :show-pairing-dialog="showPairingDialog"
        :draft="draft"
        :accounts="accounts"
        :editing-account-i-d="editingAccountID"
        :pending-action="pendingAction"
        :now="now"
        :account-environment="accountEnvironment"
        :run-action="runAction"
        :clear-pending-action="() => (pendingAction = '')"
        :on-action-error="actionError"
        :restore-modal-focus="restoreModalFocus"
        @close-editor="closeEditor"
        @save-account="saveAccount"
        @close-browser-login="closeBrowserLogin"
        @begin-browser-login="beginBrowserLogin"
        @close-chrome-import="closeChromeImport"
        @close-cookie-import="closeCookieImport"
        @close-browser-import="closeBrowserImport"
        @switch-to-cookie="switchToCookiePaste"
        @close-pairing="closePairing"
        @update:enabled="draft.enabled = $event"
        @update:note="draft.note = $event"
        @update:proxy="accountEnvironment.proxy = $event"
      />
      <RemoteSyncModal
        v-if="isRemoteSyncReceiver"
        :open="showRemoteSyncModal"
        @close="showRemoteSyncModal = false"
        @notice="(msg, tone) => emit('notice', msg, tone)"
        @imported="emit('refresh')"
      />
      <VaultImportModal
        :open="showVaultImport"
        :account-environment="accountEnvironment"
        :pending-action="pendingAction"
        :run-action="runAction"
        :clear-pending-action="() => (pendingAction = '')"
        :on-action-error="actionError"
        :restore-modal-focus="restoreModalFocus"
        @close="closeVaultImport"
      />
    </div>
  </section>
</template>
