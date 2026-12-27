<script setup lang="ts">
import { computed, onActivated, onDeactivated, onUnmounted, reactive, ref, watch } from 'vue'
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from 'reka-ui'
import { displayState, stateKeys, type DisplayAccountState } from '@/accountState'
import { api, ApiError } from '@/api'
import { useDownloadProgress, waitsForCamoufox } from '@/camoufox'
import { useConsole } from '@/console'
import { elapsedText, serverTime, useSecondClock } from '@/elapsed'
import { clearSearchOnEscape } from '@/keyboard'
import { useI18n, type TranslationKey } from '@/i18n'
import { usePaged } from '@/paging'
import { preference } from '@/preference'
import { maskedProxy } from '@/proxy'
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
import AccountModelsDialog from './AccountModelsDialog.vue'
import AccountExits from './AccountExits.vue'
import AccountRow, { reasonClass, type AccountReason } from './AccountRow.vue'
import AutoDismissRow from './AutoDismissRow.vue'
import CamoufoxProgressBar from './CamoufoxProgressBar.vue'
import DetailDialog from './DetailDialog.vue'
import LinkedText from './LinkedText.vue'
import LoginViewer from './LoginViewer.vue'
import PageHeader from './PageHeader.vue'
import RemoteSyncModal from './RemoteSyncModal.vue'
import StagedRefreshIcon from './StagedRefreshIcon.vue'
import UiIcon from './UiIcon.vue'
import UiPager from './UiPager.vue'
import UiSelect, { keepSelected } from './UiSelect.vue'
import AccountEditorModal from './accounts/AccountEditorModal.vue'
import BrowserImportModal from './accounts/BrowserImportModal.vue'
import BrowserLoginModal from './accounts/BrowserLoginModal.vue'
import ChromeImportModal from './accounts/ChromeImportModal.vue'
import CookieImportModal from './accounts/CookieImportModal.vue'
import PairingModal from './accounts/PairingModal.vue'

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

const { t, locale, errorText, logText } = useI18n()
const { commitDelete } = useConsole()
const defaultAccountLocale = navigator.language
const showEditor = ref(false)
const showBrowserLogin = ref(false)
const showChromeImport = ref(false)
const showCookieImport = ref(false)
const showBrowserImport = ref(false)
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

// elapsedSince 返回从 start 到现在的已用时间文字，start 为毫秒时间戳
function elapsedSince(start: number): string {
  return elapsedText(start, now.value, locale.value)
}

const modelsAccountID = ref('')
const modelsTrigger = ref<HTMLElement | null>(null)
const modelsAccount = computed(() =>
  props.accounts.find((account) => account.id === modelsAccountID.value),
)

function openModels(account: Account, event: MouseEvent): void {
  modelsTrigger.value = event.currentTarget as HTMLElement
  modelsAccountID.value = account.id
}

const search = ref('')
const selectedState = ref('')
const selectedTier = ref('')
const selectedEgress = ref('*')
const states = computed(() =>
  keepSelected(
    [...new Set(props.accounts.map((account) => displayState(account)))],
    selectedState.value,
    '',
  ),
)
const tiers = computed(() =>
  keepSelected(
    [...new Set(props.accounts.map((account) => account.benefit_tier))],
    selectedTier.value,
    '',
  ),
)
const egresses = computed(() =>
  keepSelected(
    [...new Set(props.accounts.map((account) => account.egress))],
    selectedEgress.value,
    '*',
  ),
)

type SortKey = 'name' | 'added' | 'state' | 'tier'

const sortKeys: SortKey[] = ['name', 'added', 'state', 'tier']

const sortLabels: Record<SortKey, TranslationKey> = {
  name: 'accounts.sortName',
  added: 'accounts.sortAdded',
  state: 'accounts.sortState',
  tier: 'accounts.sortTier',
}

const sortDirections: Record<SortKey, { asc: TranslationKey; desc: TranslationKey }> = {
  name: { asc: 'accounts.sortNameAsc', desc: 'accounts.sortNameDesc' },
  added: { asc: 'accounts.sortAddedAsc', desc: 'accounts.sortAddedDesc' },
  state: { asc: 'accounts.sortStateAsc', desc: 'accounts.sortStateDesc' },
  tier: { asc: 'accounts.sortTierAsc', desc: 'accounts.sortTierDesc' },
}

// tierRank 是按等级排序时各等级的先后，高等级在前（与后端 benefitTierPriority 顺序一致）
const tierRank: Record<string, number> = { Ultra: 0, Pro: 1, Plus: 2, Free: 3 }

// stateRank 是按状态排序时各状态的先后，需要用户处理的在前
const stateRank: Record<DisplayAccountState, number> = {
  auth_required: 0,
  verification_required: 1,
  restricted: 2,
  unavailable: 3,
  cooldown: 4,
  disabled: 5,
  busy: 6,
  ready: 7,
}

const sort = preference<{ key: SortKey; descending: boolean }>(
  'accounts.sort',
  { key: 'name', descending: false },
  (value) =>
    typeof value === 'object' &&
    value !== null &&
    sortKeys.includes((value as { key?: SortKey }).key as SortKey) &&
    typeof (value as { descending?: unknown }).descending === 'boolean',
)

function accountAddedTime(account: Account): number {
  if (!account.added_at) return 0
  const parsed = Date.parse(account.added_at)
  return Number.isNaN(parsed) ? 0 : parsed
}

function toggleSort(key: SortKey): void {
  sort.value =
    sort.value.key === key
      ? { key, descending: !sort.value.descending }
      : { key, descending: key === 'added' }
}

function sortDirectionKey(key: SortKey, descending: boolean): TranslationKey {
  return descending ? sortDirections[key].desc : sortDirections[key].asc
}

const visibleAccounts = computed(() => {
  const needle = search.value.trim().toLowerCase()
  return props.accounts.filter(
    (account) =>
      (account.label.toLowerCase().includes(needle) ||
        account.id.toLowerCase().includes(needle) ||
        (account.note ?? '').toLowerCase().includes(needle)) &&
      (selectedState.value === '' || displayState(account) === selectedState.value) &&
      (selectedTier.value === '' || account.benefit_tier === selectedTier.value) &&
      (selectedEgress.value === '*' || account.egress === selectedEgress.value),
  )
})
const sortedAccounts = computed(() => {
  const { key, descending } = sort.value
  const dir = descending ? -1 : 1
  return [...visibleAccounts.value].sort((left, right) => {
    if (key === 'added') {
      const diff = accountAddedTime(left) - accountAddedTime(right)
      return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
    }
    if (key === 'tier') {
      const leftRank = tierRank[left.benefit_tier]
      const rightRank = tierRank[right.benefit_tier]
      if (leftRank === undefined && rightRank === undefined)
        return left.label.localeCompare(right.label)
      if (leftRank === undefined) return 1
      if (rightRank === undefined) return -1
      const diff = leftRank - rightRank
      return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
    }
    if (key === 'state') {
      const diff = stateRank[displayState(left)] - stateRank[displayState(right)]
      return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
    }
    return left.label.localeCompare(right.label) * dir
  })
})
const {
  page: accountPage,
  pages: accountPages,
  paged: pagedAccounts,
} = usePaged(sortedAccounts, 50)
const accountList = ref<HTMLElement>()
watch(
  [search, selectedState, selectedTier, selectedEgress, sort],
  () => {
    accountPage.value = 1
    accountList.value?.scrollTo({ top: 0 })
  },
  { deep: true },
)
watch(accountPage, () => accountList.value?.scrollTo({ top: 0 }))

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

const { percent: camoufoxPercent, sizeText: camoufoxSize } = useDownloadProgress(
  () => props.camoufox,
)

function taskStatus(task: AccountTask): string {
  if (waitsForCamoufox(task, props.camoufox)) {
    if (!camoufoxSize.value) return t('accounts.downloadingBrowser')
    return camoufoxPercent.value === null
      ? camoufoxSize.value
      : `${camoufoxSize.value} · ${camoufoxPercent.value}%`
  }
  const step = task.items.length === 1 ? taskStep(task.items[0]!) : ''
  return [step, taskElapsed(task)].filter(Boolean).join(' · ')
}

// listedTasks 是任务列表显示的账户任务，刷新任务的进度显示在刷新全部按钮与账户行
const listedTasks = computed(() => props.tasks.filter((task) => task.kind !== 'refresh'))

const taskTitles: Record<AccountTask['kind'], TranslationKey> = {
  login: 'accounts.browserLogin',
  relogin: 'common.relogin',
  verify: 'accounts.verifyAccount',
  chrome: 'accounts.importChrome',
  cookies: 'accounts.pasteCookie',
  browser: 'accounts.readBrowser',
  refresh: 'accounts.refreshAll',
}

// taskStates 是任务中账户各状态的读屏文字
const taskStates: Record<AccountTaskItem['state'], TranslationKey> = {
  pending: 'accounts.queued',
  running: 'accounts.taskRunning',
  done: 'accounts.taskDone',
  failed: 'accounts.taskFailed',
}

const taskSteps: Record<NonNullable<AccountTaskItem['step']>, TranslationKey> = {
  login: 'accounts.liveWaiting',
  reading: 'accounts.taskReading',
  checking: 'accounts.taskChecking',
  saving: 'accounts.taskSaving',
  verifying: 'accounts.refreshVerifying',
  verify: 'accounts.liveVerifying',
}

function taskStep(item: AccountTaskItem): string {
  return item.step === undefined ? '' : t(taskSteps[item.step])
}

function taskElapsed(task: AccountTask): string {
  return elapsedSince(serverTime(task.started_at))
}

function taskFinished(task: AccountTask): number {
  return task.items.filter((item) => item.state === 'done' || item.state === 'failed').length
}

function taskError(item: AccountTaskItem): string {
  return errorText(new ApiError(item.error ?? '', 0, item.code ?? ''))
}

function showTaskError(task: AccountTask, item: AccountTaskItem): void {
  reason.value = {
    title: item.label || t(taskTitles[task.kind]),
    kind: `${t(taskTitles[task.kind])} · ${t('accounts.taskFailed')}`,
    text: taskError(item),
  }
}

// showTaskNote 显示进行中的账户最近一次核对验证状态没有成功的原因与可以做的操作
function showTaskNote(task: AccountTask, item: AccountTaskItem): void {
  reason.value = {
    title: item.label || t(taskTitles[task.kind]),
    kind: `${t(taskTitles[task.kind])} · ${t('accounts.verifyCheckFailed')}`,
    text: `${errorText(new ApiError(item.note ?? '', 0, ''))}\n\n${t('accounts.verifyCheckNext')}`,
  }
}

// dismissTask 取消进行中的任务或关闭已结束的任务
async function dismissTask(task: AccountTask): Promise<void> {
  try {
    await api.dismissAccountTask(task.id)
  } catch (error) {
    actionError(error)
  }
}

const downloadingRelogins = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'relogin' && waitsForCamoufox(task, props.camoufox))
        .map((task) => task.items[0]!.label),
    ),
)

const downloadingVerifications = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'verify' && waitsForCamoufox(task, props.camoufox))
        .map((task) => task.items[0]!.label),
    ),
)

const reloggingAccounts = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'relogin' && task.state === 'running')
        .map((task) => task.items[0]!.label),
    ),
)

const verifyingAccounts = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'verify' && task.state === 'running')
        .map((task) => task.items[0]!.label),
    ),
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

function clearFilters(): void {
  search.value = ''
  selectedState.value = ''
  selectedTier.value = ''
  selectedEgress.value = '*'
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
        <Transition name="notice">
          <ul
            v-if="listedTasks.length > 0"
            v-show="panelActive"
            class="glass-popover pointer-events-auto max-h-60 w-full divide-y divide-line/60 overflow-y-auto rounded-xl border-line-strong shadow-xl sm:w-[28rem]"
            :aria-label="t('accounts.tasks')"
          >
            <AutoDismissRow
              v-for="task in listedTasks"
              :key="task.id"
              class="px-4 py-2.5"
              :active="task.state === 'done' && task.items.every((item) => item.state === 'done')"
              @dismiss="dismissTask(task)"
            >
              <div class="flex h-7 items-center gap-2">
                <UiIcon
                  :name="
                    task.state === 'running'
                      ? 'spinner'
                      : task.state === 'done'
                        ? 'success'
                        : 'warning'
                  "
                  :size="15"
                  class="shrink-0"
                  :class="task.state === 'failed' ? 'text-red-400' : 'text-gray-400'"
                />
                <span class="shrink-0 text-sm font-medium whitespace-nowrap text-white">{{
                  t(taskTitles[task.kind])
                }}</span>
                <span
                  v-if="task.items.length > 1"
                  class="grid shrink-0 text-xs text-gray-500 tabular-nums"
                >
                  <span class="invisible [grid-area:1/1]" aria-hidden="true"
                    >{{ task.items.length }}/{{ task.items.length }}</span
                  >
                  <span class="[grid-area:1/1]"
                    >{{ taskFinished(task) }}/{{ task.items.length }}</span
                  >
                </span>
                <span
                  v-if="task.items.length > 1 && task.state === 'running'"
                  v-tooltip.overflow="taskStatus(task)"
                  class="min-w-0 truncate text-xs whitespace-nowrap text-gray-500 tabular-nums"
                  >{{ taskStatus(task) }}</span
                >
                <div class="ml-auto grid shrink-0 place-items-center">
                  <span
                    class="invisible inline-flex h-7 items-center border border-transparent px-2.5 text-xs whitespace-nowrap [grid-area:1/1]"
                    aria-hidden="true"
                    >{{ t('common.cancel') }}</span
                  >
                  <button
                    v-if="task.state === 'running'"
                    type="button"
                    class="inline-flex h-7 w-full items-center justify-center rounded border border-line bg-raised px-2.5 text-xs whitespace-nowrap text-gray-300 transition hover:bg-line [grid-area:1/1]"
                    @click="dismissTask(task)"
                  >
                    {{ t('common.cancel') }}
                  </button>
                  <button
                    v-else
                    v-tooltip="t('common.close')"
                    type="button"
                    class="flex size-7 items-center justify-center justify-self-end rounded text-gray-400 transition hover:bg-line hover:text-gray-200 [grid-area:1/1]"
                    :aria-label="t('common.close')"
                    @click="dismissTask(task)"
                  >
                    <UiIcon name="close" :size="14" />
                  </button>
                </div>
              </div>
              <div
                v-if="task.items.length === 1"
                class="mt-1 flex h-5 items-center gap-x-2 pl-[23px] text-xs"
              >
                <span
                  v-tooltip.overflow="task.items[0]!.label"
                  class="min-w-24 flex-1 basis-0 truncate text-gray-400"
                  >{{ task.items[0]!.label }}</span
                >
                <span
                  v-if="task.state === 'running'"
                  v-tooltip.overflow="taskStatus(task)"
                  class="min-w-0 truncate whitespace-nowrap text-gray-500 tabular-nums"
                  >{{ taskStatus(task) }}</span
                >
                <button
                  v-if="task.items[0]!.state === 'failed'"
                  type="button"
                  :class="reasonClass"
                  @click="showTaskError(task, task.items[0]!)"
                >
                  {{ t('accounts.reason') }}
                </button>
                <button
                  v-else-if="task.items[0]!.state === 'running' && task.items[0]!.note"
                  type="button"
                  :class="reasonClass"
                  @click="showTaskNote(task, task.items[0]!)"
                >
                  {{ t('accounts.verifyCheckFailed') }}
                </button>
                <button
                  v-if="task.state === 'running' && task.view"
                  type="button"
                  class="ml-auto inline-flex h-5 shrink-0 items-center rounded border border-line bg-raised px-2 text-xs whitespace-nowrap text-gray-300 transition hover:bg-line"
                  @click="viewerTaskID = task.id"
                >
                  {{
                    t(
                      task.kind === 'verify' || task.items[0]?.step === 'verify'
                        ? 'accounts.liveShowVerify'
                        : 'accounts.liveShow',
                    )
                  }}
                </button>
              </div>
              <CamoufoxProgressBar
                v-if="waitsForCamoufox(task, camoufox)"
                class="absolute inset-x-4 bottom-1"
                :label="t('accounts.downloadingBrowser')"
                :percent="camoufoxPercent"
                :size-text="camoufoxSize"
              />
              <ul
                v-if="task.items.length > 1"
                class="mt-2 max-h-40 space-y-1 overflow-y-auto border-t border-line/60 pt-2"
              >
                <li
                  v-for="(item, index) in task.items"
                  :key="index"
                  class="flex min-h-[1.125rem] items-center gap-2.5 text-xs"
                >
                  <UiIcon
                    v-if="item.state !== 'pending'"
                    :name="
                      item.state === 'running'
                        ? 'spinner'
                        : item.state === 'done'
                          ? 'check'
                          : 'warning'
                    "
                    :size="13"
                    class="shrink-0"
                    :class="item.state === 'failed' ? 'text-red-400' : 'text-gray-400'"
                  />
                  <span v-else class="w-[13px] shrink-0"></span>
                  <span class="sr-only">{{ t(taskStates[item.state]) }}</span>
                  <span class="flex min-w-0 flex-1 items-center gap-x-2 overflow-hidden">
                    <span
                      v-tooltip.overflow="item.label"
                      class="min-w-0 truncate"
                      :class="item.state === 'pending' ? 'text-gray-500' : 'text-gray-300'"
                      >{{ item.label }}</span
                    >
                    <span
                      v-if="item.state === 'running'"
                      class="flex min-w-0 items-center gap-x-1 text-gray-500"
                    >
                      <span
                        v-if="item.step"
                        v-tooltip.overflow="taskStep(item)"
                        class="min-w-0 truncate"
                        >{{ taskStep(item) }}</span
                      >
                      <span class="shrink-0 tabular-nums"
                        ><template v-if="item.step">· </template>{{ taskElapsed(task) }}</span
                      >
                    </span>
                  </span>
                  <button
                    v-if="item.state === 'failed'"
                    type="button"
                    :class="reasonClass"
                    @click="showTaskError(task, item)"
                  >
                    {{ t('accounts.reason') }}
                  </button>
                </li>
              </ul>
            </AutoDismissRow>
          </ul>
        </Transition>
      </Teleport>
      <div class="mb-3 flex flex-wrap items-center gap-2">
        <input
          v-model="search"
          type="search"
          :aria-label="t('accounts.searchPlaceholder')"
          :placeholder="t('accounts.searchPlaceholder')"
          class="min-w-0 flex-[1_1_12rem] rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-1.5 text-sm text-white transition focus:border-cyan-400/60 focus:outline-none"
          @keydown.esc="
            clearSearchOnEscape($event, () => {
              search = ''
            })
          "
        />
        <UiSelect
          v-model="selectedState"
          :aria-label="t('accounts.filterState')"
          class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2.5 py-1.5 text-xs text-gray-200 transition focus:border-cyan-400/60"
        >
          <option value="">{{ t('accounts.allStates') }}</option>
          <option v-for="state in states" :key="state" :value="state">
            {{ t(stateKeys[state]) }}
          </option>
        </UiSelect>
        <UiSelect
          v-model="selectedTier"
          :aria-label="t('accounts.filterTier')"
          class="rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2.5 py-1.5 text-xs text-gray-200 transition focus:border-cyan-400/60"
        >
          <option value="">{{ t('accounts.allTiers') }}</option>
          <option v-for="tier in tiers" :key="tier" :value="tier">
            {{ tier === 'Unknown' ? t('accounts.tierUnknown') : tier }}
          </option>
        </UiSelect>
        <UiSelect
          v-model="selectedEgress"
          :aria-label="t('accounts.filterEgress')"
          class="max-w-60 rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-2.5 py-1.5 text-xs text-gray-200 transition focus:border-cyan-400/60"
        >
          <option value="*">{{ t('accounts.allEgresses') }}</option>
          <option v-for="egress in egresses" :key="egress" :value="egress">
            {{ egress ? maskedProxy(egress) : t('accounts.direct') }}
          </option>
        </UiSelect>
      </div>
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
        <div
          class="flex min-h-10 flex-wrap items-center gap-x-3 gap-y-1.5 border-b border-line px-4 py-1.5 text-xs"
        >
          <label class="flex shrink-0 cursor-pointer items-center gap-3">
            <input
              class="h-4 w-4 shrink-0 accent-blue-600"
              type="checkbox"
              :checked="allSelected"
              :indeterminate.prop="someSelected"
              :aria-label="t('accounts.selectAllRows')"
              @change="toggleAllSelected"
            />
            <span class="whitespace-nowrap text-gray-400 tabular-nums">{{
              selectedAccounts.length > 0
                ? t('accounts.selectedCount').replace('{count}', String(selectedAccounts.length))
                : t(
                    visibleAccounts.length === 1 ? 'accounts.totalCountOne' : 'accounts.totalCount',
                  ).replace('{count}', String(visibleAccounts.length))
            }}</span>
          </label>
          <DropdownMenuRoot v-if="selectedAccounts.length > 0" :modal="false">
            <DropdownMenuTrigger
              class="flex items-center gap-1 rounded bg-raised px-2 py-0.5 text-xs text-gray-200 transition hover:bg-line"
            >
              {{ t('accounts.bulk') }}
              <UiIcon name="chevronDown" :size="13" />
            </DropdownMenuTrigger>
            <DropdownMenuPortal>
              <DropdownMenuContent
                align="start"
                :side-offset="4"
                class="glass-popover z-[60] min-w-36 rounded-xl p-1 shadow-xl"
              >
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                  :disabled="bulkDisabled(true)"
                  @select="bulkSetEnabled(true)"
                >
                  <UiIcon name="success" :size="15" />
                  {{ t('common.enable') }}
                </DropdownMenuItem>
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                  :disabled="bulkDisabled(false)"
                  @select="bulkSetEnabled(false)"
                >
                  <UiIcon name="disable" :size="15" />
                  {{ t('common.disable') }}
                </DropdownMenuItem>
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                  :disabled="bulkDisabled(false) || refreshTotal > 0"
                  @select="bulkRefresh"
                >
                  <UiIcon name="refresh" :size="15" />
                  {{ t('accounts.refresh') }}
                </DropdownMenuItem>
                <DropdownMenuSeparator class="my-1 h-px bg-line" />
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-red-400 outline-none data-[highlighted]:bg-raised"
                  @select="bulkDelete"
                >
                  <UiIcon name="trash" :size="15" />
                  {{ t('common.delete') }}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenuPortal>
          </DropdownMenuRoot>
          <div class="ml-auto flex flex-wrap items-center gap-x-3 gap-y-1">
            <span id="account-sort-label" class="whitespace-nowrap text-gray-500">{{
              t('accounts.sort')
            }}</span>
            <span class="h-3 w-px bg-line" aria-hidden="true" />
            <div
              role="group"
              aria-labelledby="account-sort-label"
              class="flex flex-wrap items-center gap-x-3 gap-y-1"
            >
              <button
                v-for="key in sortKeys"
                :key="key"
                v-tooltip="
                  sort.key === key
                    ? t('accounts.sortClickAgain').replace(
                        '{direction}',
                        t(sortDirectionKey(key, !sort.descending)),
                      )
                    : t(sortDirectionKey(key, key === 'added'))
                "
                type="button"
                class="inline-flex items-center gap-1 whitespace-nowrap transition-colors hover:text-gray-200"
                :class="sort.key === key ? 'text-gray-200' : 'text-gray-500'"
                :aria-pressed="sort.key === key"
                :aria-label="
                  sort.key === key
                    ? `${t(sortLabels[key])} · ${t(sortDirectionKey(key, sort.descending))}`
                    : t(sortLabels[key])
                "
                @click="toggleSort(key)"
              >
                {{ t(sortLabels[key]) }}
                <UiIcon
                  v-if="sort.key === key"
                  name="chevronDown"
                  :size="11"
                  :class="sort.descending ? '' : 'rotate-180'"
                />
              </button>
            </div>
          </div>
        </div>
        <div
          ref="accountList"
          class="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable] lg:grid lg:grid-cols-[minmax(0,1fr)_auto_auto_auto] lg:content-start"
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

      <Teleport v-if="panelActive" to="body">
        <AccountEditorModal
          :open="showEditor"
          :draft="draft"
          :accounts="accounts"
          :editing-account-i-d="editingAccountID"
          :pending-action="pendingAction"
          :now="now"
          :restore-modal-focus="restoreModalFocus"
          @close="closeEditor"
          @save="saveAccount"
          @update:enabled="draft.enabled = $event"
          @update:note="draft.note = $event"
        />
        <BrowserLoginModal
          :open="showBrowserLogin"
          :account-environment="accountEnvironment"
          :pending-action="pendingAction"
          :restore-modal-focus="restoreModalFocus"
          @close="closeBrowserLogin"
          @submit="beginBrowserLogin"
        />
        <ChromeImportModal
          :open="showChromeImport"
          :account-environment="accountEnvironment"
          :pending-action="pendingAction"
          :run-action="runAction"
          :clear-pending-action="() => (pendingAction = '')"
          :on-action-error="actionError"
          :restore-modal-focus="restoreModalFocus"
          @close="closeChromeImport"
        />
        <CookieImportModal
          :open="showCookieImport"
          :account-environment="accountEnvironment"
          :pending-action="pendingAction"
          :run-action="runAction"
          :clear-pending-action="() => (pendingAction = '')"
          :restore-modal-focus="restoreModalFocus"
          @close="closeCookieImport"
        />
        <BrowserImportModal
          :open="showBrowserImport"
          :account-environment="accountEnvironment"
          :pending-action="pendingAction"
          :run-action="runAction"
          :clear-pending-action="() => (pendingAction = '')"
          :on-action-error="actionError"
          :restore-modal-focus="restoreModalFocus"
          @close="closeBrowserImport"
          @switch-to-cookie="switchToCookiePaste"
          @update:proxy="accountEnvironment.proxy = $event"
        />
        <PairingModal
          :open="showPairingDialog"
          :pending-action="pendingAction"
          :run-action="runAction"
          :restore-modal-focus="restoreModalFocus"
          @close="closePairing"
        />
      </Teleport>
      <RemoteSyncModal
        v-if="isRemoteSyncReceiver"
        :open="showRemoteSyncModal"
        @close="showRemoteSyncModal = false"
        @notice="(msg, tone) => emit('notice', msg, tone)"
        @imported="emit('refresh')"
      />
    </div>
  </section>
</template>
