<script setup lang="ts">
defineProps<{ adminUsername?: string }>()
const emit = defineEmits<{ logout: [] }>()
import {
  computed,
  defineAsyncComponent,
  h,
  nextTick,
  onActivated,
  onDeactivated,
  onMounted,
  onUnmounted,
  ref,
  useTemplateRef,
  watch,
} from 'vue'
import type { AsyncComponentLoader } from 'vue'
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuTrigger,
} from 'reka-ui'
import { waitsForCamoufox } from '@/camoufox'
import { useConsole } from '@/console'
import { useI18n, type TranslationKey } from '@/i18n'
import { elapsedText, serverTime, useSecondClock } from '@/elapsed'
import type { ServiceTransition, TabID } from '@/types'
import AutoDismissRow from '@/components/AutoDismissRow.vue'
import CamoufoxBanner from '@/components/CamoufoxBanner.vue'
import UiDisclosure from '@/components/UiDisclosure.vue'
import LogsPanel from '@/components/LogsPanel.vue'
import PageBoundary from '@/components/PageBoundary.vue'
import UiIcon from '@/components/UiIcon.vue'
import { useNoticeClamp } from '@/clamp'
import { editable } from '@/keyboard'
import { cachedLoader } from '@/lazy'
import { useHorizontalNavFade, useRevealCurrent } from '@/navScroll'
import {
  libraryPageLoader,
  periodicTableLoader,
  prefetchStudioEntry,
  studioLayoutLoader,
} from '@/playground/preload'
import { preference } from '@/preference'
import { triggerTabCascade } from '@/tabCascade'
import { useTabParam } from '@/url'
import { pauseWarmup, schedulePrefetchQueue } from '@/warmup'
import { useRoute, useRouter } from 'vue-router'
import type { IconName } from '@/icons'

const { availableLocales, locale, setLocale, t, logText } = useI18n()
function lazyPanel(loader: AsyncComponentLoader) {
  return defineAsyncComponent({
    loader,
    delay: 150,
    loadingComponent: {
      render: () =>
        h('p', { class: 'p-8 text-sm text-gray-500', role: 'status' }, t('app.panelLoading')),
    },
    errorComponent: {
      render: () =>
        h('p', { class: 'p-8 text-sm text-red-300', role: 'alert' }, t('app.panelFailed')),
    },
  })
}
// panelModules 是按需加载的各页面模块加载器，预取完成后切换页面不再追加宏任务延迟
const panelModules = {
  accounts: cachedLoader(() => import('@/components/AccountsPanel.vue')),
  access: cachedLoader(() => import('@/components/AccessPanel.vue')),
  models: cachedLoader(() => import('@/components/ModelsTable.vue')),
  requests: cachedLoader(() => import('@/components/RequestsPanel.vue')),
  usage: cachedLoader(() => import('@/components/UsagePanel.vue')),
  antigravity: cachedLoader(() => import('@/components/AntigravityPanel.vue')),
  settings: cachedLoader(() => import('@/components/SettingsPanel.vue')),
  version: cachedLoader(() => import('@/components/VersionPanel.vue')),
}
type NavID = TabID | 'library'

const StudioLayout = defineAsyncComponent(studioLayoutLoader.load)

const prefetchedTabs = new Set<NavID>()

// prefetchTab 在悬停、键盘聚焦或空闲预热时预取对应页面代码，失败时允许下次重试
function prefetchTab(tab: NavID): void {
  if (prefetchedTabs.has(tab)) return
  const task =
    tab === 'playground'
      ? prefetchStudioEntry
      : tab === 'library'
        ? () => Promise.all([prefetchStudioEntry(), libraryPageLoader.prefetch()])
        : tab in panelModules
          ? panelModules[tab as keyof typeof panelModules].prefetch
          : undefined
  if (task === undefined) return
  prefetchedTabs.add(tab)
  void task().catch(() => {
    prefetchedTabs.delete(tab)
  })
}

const UsagePanel = lazyPanel(panelModules.usage.load)
const AntigravityPanel = lazyPanel(panelModules.antigravity.load)
const VersionPanel = lazyPanel(panelModules.version.load)
const AccessPanel = lazyPanel(panelModules.access.load)
const AccountsPanel = lazyPanel(panelModules.accounts.load)
const ModelsTable = lazyPanel(panelModules.models.load)
const RequestsPanel = lazyPanel(panelModules.requests.load)
const SettingsPanel = lazyPanel(panelModules.settings.load)
const validTabs: TabID[] = [
  'logs',
  'accounts',
  'access',
  'models',
  'requests',
  'usage',
  'antigravity',
  'settings',
  'version',
]
const { tab: currentTab, select: selectTab } = useTabParam(validTabs, 'logs')
const router = useRouter()
const route = useRoute()
// currentTab 在从试用页返回时同步目标管理页面
watch(
  () => route.fullPath,
  () => {
    if (route.name === 'console') {
      const tab = route.query.tab as TabID
      currentTab.value = validTabs.includes(tab) ? tab : 'logs'
    }
  },
)

// panelNames 是各页面组件的名称，KeepAlive 按名称缓存页面，页面出错时按名称移出缓存
const panelNames: Record<string, string> = {
  logs: 'LogsPanel',
  accounts: 'AccountsPanel',
  access: 'AccessPanel',
  models: 'ModelsTable',
  requests: 'RequestsPanel',
  usage: 'UsagePanel',
  antigravity: 'AntigravityPanel',
  settings: 'SettingsPanel',
  version: 'VersionPanel',
}
const cachedPanels = Object.values(panelNames).join(',')

const activeNav = computed<NavID>(() =>
  route.meta.studio
    ? route.path.startsWith('/library')
      ? 'library'
      : 'playground'
    : currentTab.value,
)

// openTab 切换页面，API 试用与历史记录在同一持久侧栏壳内切换路由
function openTab(tab: NavID): void {
  pauseWarmup(450)
  // Move sliding glass pill on the exact click frame (0ms latency) before route/chunk completes
  measureNavPill(tab)
  if (tab === 'playground') {
    if (!route.meta.studio || route.path.startsWith('/library'))
      void router.push('/prompts/new_chat')
    return
  }
  if (tab === 'library') {
    if (!route.path.startsWith('/library')) void router.push('/library')
    return
  }
  if (route.meta.studio) {
    currentTab.value = tab
    void router.push(tab === 'logs' ? '/' : { path: '/', query: { tab } })
    return
  }
  selectTab(tab)
}
const navigationBar = ref<HTMLElement | null>(null)
const navFadeRight = useHorizontalNavFade(navigationBar)
const mainEl = useTemplateRef<HTMLElement>('mainEl')
const consoleShellEl = useTemplateRef<HTMLElement>('consoleShellEl')

useRevealCurrent(navigationBar, activeNav)

const navPill = ref({ x: 0, y: 0, w: 0, h: 0, ready: false, vertical: true, gliding: false })
let navPillObserver: ResizeObserver | null = null
let navPillRaf = 0
let navGlideTimer = 0

function measureNavPill(targetId: NavID = activeNav.value): void {
  const nav = navigationBar.value
  if (!nav) return
  const vertical = window.matchMedia('(width >= 48rem)').matches
  const scope = vertical ? '[data-nav-primary]' : '[data-nav-mobile]'
  const activeEl = nav.querySelector<HTMLElement>(`${scope}[data-nav-id="${targetId}"]`)
  if (!activeEl || activeEl.offsetWidth === 0 || activeEl.offsetHeight === 0) {
    window.clearTimeout(navGlideTimer)
    navPill.value.ready = false
    navPill.value.gliding = false
    return
  }
  const nextX = activeEl.offsetLeft
  const nextY = activeEl.offsetTop
  const nextW = activeEl.offsetWidth
  const nextH = activeEl.offsetHeight
  const prev = navPill.value
  if (
    prev.ready &&
    prev.x === nextX &&
    prev.y === nextY &&
    prev.w === nextW &&
    prev.h === nextH &&
    prev.vertical === vertical
  ) {
    return
  }
  const dist = Math.hypot(nextX - prev.x, nextY - prev.y)
  const shouldGlide = prev.ready && dist > 64
  navPill.value = {
    x: nextX,
    y: nextY,
    w: nextW,
    h: nextH,
    ready: true,
    vertical,
    gliding: shouldGlide ? true : prev.gliding,
  }
  if (shouldGlide) {
    window.clearTimeout(navGlideTimer)
    navGlideTimer = window.setTimeout(() => {
      navPill.value.gliding = false
    }, 240)
  }
}

function scheduleMeasureNavPill(): void {
  if (navPillRaf !== 0) return
  navPillRaf = window.requestAnimationFrame(() => {
    navPillRaf = 0
    measureNavPill()
  })
}

watch(activeNav, (id) => {
  measureNavPill(id)
  if (!route.meta.studio) {
    void nextTick(() => {
      window.requestAnimationFrame(() => triggerTabCascade(consoleShellEl.value))
    })
  }
})

const shortVersion = computed(() => {
  const v = status.value?.version?.trim()
  if (!v) return '—'
  const match = v.match(/^v?(\d+\.\d+\.\d+)/i)
  if (!match) return v
  const suffix = v.match(/-(v\d+)$/i)
  return suffix ? `v${match[1]} · ${suffix[1]}` : `v${match[1]}`
})

// defaultSidebarWidth 是宽屏侧栏的默认宽度，双击拖动条恢复
const defaultSidebarWidth = 256
const minSidebarWidth = 176
const maxSidebarWidth = 360
const sidebarWidth = preference(
  'app.sidebarWidth',
  defaultSidebarWidth,
  (value) => typeof value === 'number',
)
const resizingSidebar = ref(false)
let sidebarResizeStartX = 0
let sidebarResizeStartWidth = 0

function clampSidebarWidth(value: number): number {
  return Math.round(Math.min(maxSidebarWidth, Math.max(minSidebarWidth, value)))
}
sidebarWidth.value = clampSidebarWidth(sidebarWidth.value)

function startSidebarResize(event: PointerEvent): void {
  if (event.button !== 0) return
  const handle = event.currentTarget as HTMLElement
  handle.setPointerCapture(event.pointerId)
  sidebarResizeStartX = event.clientX
  sidebarResizeStartWidth = sidebarWidth.value
  resizingSidebar.value = true
  event.preventDefault()
}

function moveSidebarResize(event: PointerEvent): void {
  if (!resizingSidebar.value) return
  sidebarWidth.value = clampSidebarWidth(
    sidebarResizeStartWidth + event.clientX - sidebarResizeStartX,
  )
}

function resizeSidebarWithKeyboard(event: KeyboardEvent): void {
  if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
  event.preventDefault()
  sidebarWidth.value = clampSidebarWidth(
    sidebarWidth.value + (event.key === 'ArrowRight' ? 16 : -16),
  )
}
const {
  status,
  logs,
  accounts,
  accountTasks,
  visibleAccounts,
  models,
  catalogModels,
  callableCatalog,
  cooldowns,
  requests,
  config,
  update,
  loading,
  errors,
  notice,
  noticeAction,
  floatBottomOffset,
  settingsUnsaved,
  disconnected,
  pendingDelete,
  serviceState,
  startPending,
  stopPending,
  showNotice,
  closeNotice,
  loadAccountData,
  loadRequestData,
  refreshingRequests,
  updateAccount,
  deleteAccounts,
  undoDelete,
  commitDelete,
  startService,
  stopService,
  retryCamoufox,
  clearLogs,
  waitForRestart,
  restartStalled,
} = useConsole()

// noticeText 是按界面语言显示的提示正文，服务文案翻译表到达后随之更新
const noticeText = computed(() => logText(notice.message))
// deletedNotice 是撤销提示的正文：删除一个账户时写账户名，批量删除时写数量
const deletedNotice = computed(() => {
  const accounts = pendingDelete.value?.accounts ?? []
  return accounts.length === 1
    ? t('accounts.deletedNamed').replace('{name}', accounts[0]!.label)
    : t('accounts.deletedCount').replace('{count}', String(accounts.length))
})
const noticeBody = useTemplateRef<HTMLElement>('noticeBody')
// noticeOpen、noticeClamped、noticeClipped 管理提示正文的展开收起与三行超行判定
const {
  open: noticeOpen,
  clamped: noticeClamped,
  clipped: noticeClipped,
} = useNoticeClamp(noticeBody, noticeText)

const primaryNavigation: { id: NavID; label: TranslationKey; icon: IconName }[] = [
  { id: 'logs', label: 'nav.logs', icon: 'logs' },
  { id: 'accounts', label: 'nav.accounts', icon: 'accounts' },
  { id: 'models', label: 'nav.models', icon: 'models' },
  { id: 'requests', label: 'nav.requests', icon: 'requests' },
  { id: 'usage', label: 'nav.usage', icon: 'usage' },
  { id: 'antigravity', label: 'nav.antigravity', icon: 'security' },
  { id: 'settings', label: 'nav.settings', icon: 'settings' },
]

const secondaryNavigation: {
  id: NavID
  label: TranslationKey
  shortLabel?: string
  icon: IconName
}[] = [
  { id: 'access', label: 'nav.access', icon: 'access' },
  { id: 'playground', label: 'nav.playground', shortLabel: 'Playground', icon: 'playground' },
  { id: 'library', label: 'pg.history', icon: 'history' },
  { id: 'version', label: 'nav.version', icon: 'version' },
]

const navigation = [...primaryNavigation, ...secondaryNavigation]

// camoufoxInTask 表示账户页的浏览器登录任务行正在显示 Camoufox 下载进度，此时不再单独显示下载卡片
const camoufoxInTask = computed(
  () =>
    !route.meta.studio &&
    currentTab.value === 'accounts' &&
    accountTasks.value.some((task) => waitsForCamoufox(task, status.value?.camoufox)),
)

const switching = computed(
  () => serviceState.value === 'launching' || serviceState.value === 'stopping',
)
const statusColor = computed(() => {
  if (disconnected.value) return 'bg-amber-400 animate-pulse'
  if (serviceState.value === 'running') return 'status-dot-live'
  if (switching.value) return 'bg-sky-400 animate-pulse'
  return 'bg-gray-600'
})
const statusTextColor = computed(() => {
  if (disconnected.value) return 'text-amber-300'
  if (serviceState.value === 'running') return 'text-cyan-300'
  if (switching.value) return 'text-sky-300'
  return 'text-gray-500'
})
const serviceStateLabel = computed(() =>
  disconnected.value ? t('app.reconnecting') : t(`state.${serviceState.value}`),
)
// serviceStates 是状态区可能显示的服务状态，各状态文案叠放在同一格，宽度取最长的一项
const serviceStates = ['running', 'launching', 'stopping', 'stopped', 'unavailable'] as const
const transitionLabels: Record<ServiceTransition, TranslationKey> = {
  probe_proxies: 'app.stepProbeProxies',
  wait_camoufox: 'app.stepWaitCamoufox',
  wait_catalog: 'app.stepWaitCatalog',
  start_prewarm: 'app.stepStartPrewarm',
  cancel_requests: 'app.stepCancelRequests',
  wait_catalog_stop: 'app.stepWaitCatalogStop',
  close_workers: 'app.stepCloseWorkers',
}
// now 是生成服务处于启动或停止步骤时每秒更新的当前时间
const now = useSecondClock(() => status.value?.transition_since !== undefined)

const transitionStep = computed(() => {
  const transition = status.value?.transition
  return transition === undefined ? '' : t(transitionLabels[transition])
})

const transitionElapsed = computed(() => {
  const since = status.value?.transition_since
  return elapsedText(since === undefined ? now.value : serverTime(since), now.value, locale.value)
})

// handleStartService 在 0 账户时引导前往账户页，其余情况启动生成服务
function handleStartService(): void {
  if (!loading.accounts && visibleAccounts.value.length === 0) {
    openTab('accounts')
    showNotice(logText('请先添加一个可用账户'), 'info')
    return
  }
  void startService()
}

// 首次载入账户后没有账户且地址未指定页面时，首屏从日志换成账户页
watch(
  () => loading.accounts,
  () => {
    if (route.name !== 'console' || window.location.search !== '' || errors.accounts !== '') return
    if (accounts.value.length === 0) selectTab('accounts')
  },
  { once: true },
)

// logout 交由根组件在确认未保存设置后提交待删账户并退出登录
function logout(): void {
  emit('logout')
}

// updateTitle 随当前页面与界面语言更新浏览器标签页标题，与 API 试用页保持同一分隔符
function updateTitle(): void {
  if (route.meta.studio || route.name !== 'console') return
  const item = navigation.find((entry) => entry.id === currentTab.value)
  document.title = item ? `${t(item.label)} | AIStudio2API` : 'AIStudio2API'
}
watch([currentTab, locale, () => route.name, () => route.meta.studio], updateTitle, {
  immediate: true,
  flush: 'post',
})

// onGlobalKeydown 在非输入态且无弹窗打开时按 / 聚焦当前页的搜索框
function onGlobalKeydown(event: KeyboardEvent): void {
  if (route.meta.studio || route.name !== 'console') return
  if (event.key !== '/' || event.ctrlKey || event.metaKey || event.altKey || event.isComposing)
    return
  if (editable(event.target)) return
  if (document.querySelector('[role="dialog"], [role="alertdialog"], .modal-overlay') !== null)
    return
  const input = mainEl.value?.querySelector<HTMLInputElement>('input[type="search"]')
  if (!input || input.disabled || input.offsetParent === null) return
  event.preventDefault()
  input.focus()
  input.select()
}

let cancelStudioWarmup: (() => void) | undefined

onMounted(() => {
  window.addEventListener('keydown', onGlobalKeydown)
  void nextTick(() => {
    measureNavPill()
    if (!route.meta.studio) {
      window.requestAnimationFrame(() => triggerTabCascade(consoleShellEl.value))
    }
    if (typeof ResizeObserver !== 'undefined' && navigationBar.value) {
      navPillObserver = new ResizeObserver(scheduleMeasureNavPill)
      navPillObserver.observe(navigationBar.value)
    }
  })
  window.addEventListener('resize', scheduleMeasureNavPill, { passive: true })
  // 首屏可交互后的空闲时段预热 API 试用页入口、字体与周期表分块，输入时自动让出，保持首屏与首次进试用页均不退化
  cancelStudioWarmup = schedulePrefetchQueue([prefetchStudioEntry, periodicTableLoader.prefetch], {
    initialDelay: 40,
    stepDelay: 40,
  })
})
onActivated(() => {
  updateTitle()
  window.addEventListener('keydown', onGlobalKeydown)
})
onDeactivated(() => {
  window.removeEventListener('keydown', onGlobalKeydown)
  void commitDelete()
})
onUnmounted(() => {
  cancelStudioWarmup?.()
  window.removeEventListener('keydown', onGlobalKeydown)
  window.removeEventListener('resize', scheduleMeasureNavPill)
  if (navPillRaf !== 0) window.cancelAnimationFrame(navPillRaf)
  window.clearTimeout(navGlideTimer)
  navPillObserver?.disconnect()
  navPillObserver = null
})
</script>

<template>
  <div class="flex h-full w-full flex-col md:flex-row">
    <aside
      class="app-sidebar glass-sidebar relative grid w-full min-w-0 shrink-0 border-b border-line md:border-r md:border-b-0"
      :style="{ '--sidebar-width': `${sidebarWidth}px` }"
    >
      <div class="flex min-w-0 flex-col gap-2 border-b border-line px-4 py-3 [grid-area:brand]">
        <div class="flex min-w-0 items-center gap-2.5">
          <div
            v-tooltip="`${t('app.status')}: ${serviceStateLabel}`"
            class="relative flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-blue-400/40 bg-blue-500/20 shadow-[0_0_20px_-4px_rgba(99,102,241,0.55)]"
          >
            <svg
              class="h-5 w-5 text-cyan-300"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              stroke-width="2"
              aria-hidden="true"
            >
              <path
                stroke-linecap="round"
                stroke-linejoin="round"
                d="M12 3L20 7.5V16.5L12 21L4 16.5V7.5L12 3Z"
              />
              <path
                stroke-linecap="round"
                stroke-linejoin="round"
                d="M12 12L20 7.5M12 12V21M12 12L4 7.5"
              />
            </svg>
          </div>
          <div class="min-w-0 flex-1">
            <h1 class="kpi-accent-gradient truncate text-sm leading-tight font-bold tracking-tight">
              AIStudio2API
            </h1>
            <p class="truncate text-xs leading-tight text-gray-400">Antigravity 2.0</p>
          </div>
          <div class="flex shrink-0 items-center gap-1">
            <DropdownMenuRoot :modal="false">
              <DropdownMenuTrigger
                v-tooltip="t('app.language')"
                :aria-label="t('app.language')"
                class="flex h-7 w-7 shrink-0 items-center justify-center rounded-md border border-line bg-white/5 text-gray-400 transition hover:border-line-strong hover:bg-white/10 hover:text-white data-[state=open]:border-blue-400/50 data-[state=open]:text-white"
              >
                <UiIcon name="language" :size="13" />
              </DropdownMenuTrigger>
              <DropdownMenuPortal>
                <DropdownMenuContent
                  align="end"
                  :side-offset="6"
                  class="glass-popover z-[80] max-h-[var(--reka-dropdown-menu-content-available-height)] overflow-y-auto rounded-lg p-1"
                >
                  <DropdownMenuItem
                    v-for="item in availableLocales"
                    :key="item.code"
                    class="flex w-full cursor-pointer items-center justify-between gap-4 rounded-md px-3 py-1.5 text-left text-xs whitespace-nowrap text-gray-200 outline-none data-[highlighted]:bg-blue-500/30 data-[highlighted]:text-white"
                    @select="setLocale(item.code)"
                  >
                    {{ item.label }}
                    <UiIcon
                      v-if="item.code === locale"
                      name="check"
                      :size="12"
                      class="text-cyan-300"
                    />
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenuPortal>
            </DropdownMenuRoot>
          </div>
        </div>
        <div
          class="hidden w-full items-center gap-2 rounded-full border border-white/10 bg-white/5 px-2.5 py-1 md:flex"
          :title="`${t('app.status')}: ${serviceStateLabel}`"
        >
          <span class="h-2 w-2 shrink-0 rounded-full" :class="statusColor"></span>
          <span class="min-w-0 truncate text-xs text-gray-300 tabular-nums">
            {{ serviceStateLabel }}
            <template v-if="!loading.accounts && visibleAccounts.length > 0">
              · {{ visibleAccounts.length }}
            </template>
          </span>
        </div>
      </div>

      <div
        v-if="adminUsername"
        class="flex min-w-0 items-center gap-1 border-b border-line pr-4 [grid-area:controls] md:border-t md:border-b-0 md:px-3 md:py-2"
      >
        <span
          v-tooltip.overflow="adminUsername"
          class="hidden min-w-0 flex-1 truncate text-xs text-gray-400 md:block"
          >{{ adminUsername }}</span
        >
        <button
          v-tooltip="t('auth.logout')"
          type="button"
          :aria-label="`${adminUsername} · ${t('auth.logout')}`"
          class="flex h-6 w-6 shrink-0 items-center justify-center rounded border border-gray-700 text-gray-500 transition hover:text-white"
          @click="logout"
        >
          <UiIcon name="login" :size="13" />
        </button>
      </div>

      <nav
        ref="navigationBar"
        class="nav-scroll-x relative flex w-full min-w-0 gap-1 overflow-x-auto p-2 [grid-area:nav] md:flex-col md:overflow-x-hidden md:overflow-y-auto"
        :class="{ 'nav-fade-right': navFadeRight }"
      >
        <div
          v-show="navPill.ready"
          class="nav-sliding-pill pointer-events-none"
          :class="[
            navPill.vertical ? 'is-vertical' : 'is-horizontal',
            { 'is-gliding': navPill.gliding },
          ]"
          :style="{
            width: `${navPill.w}px`,
            height: `${navPill.h}px`,
            transform: `translate3d(${navPill.x}px, ${navPill.y}px, 0)`,
          }"
          aria-hidden="true"
        >
          <span class="nav-sliding-indicator" aria-hidden="true"></span>
        </div>
        <!-- Desktop: 7 primary vertical tabs + compact 2x2 utility tray -->
        <button
          v-for="item in primaryNavigation"
          :key="item.id"
          data-nav-primary
          :data-nav-id="item.id"
          :class="[
            'relative z-[1] hidden w-full items-center gap-2 rounded-lg border border-transparent px-3 py-2 text-left whitespace-nowrap transition-colors duration-180 md:flex',
            activeNav === item.id
              ? 'font-medium text-white'
              : 'text-gray-400 hover:bg-raised/60 hover:text-gray-100',
          ]"
          type="button"
          :aria-current="activeNav === item.id ? 'page' : undefined"
          @pointerenter="prefetchTab(item.id)"
          @focus="prefetchTab(item.id)"
          @click="openTab(item.id)"
        >
          <UiIcon
            :name="item.icon"
            :size="16"
            class="shrink-0 transition-colors duration-180"
            :class="activeNav === item.id ? 'text-cyan-300' : ''"
          />
          <span v-tooltip.overflow="t(item.label)" class="min-w-0 truncate md:whitespace-normal">{{
            t(item.label)
          }}</span>
          <span
            v-if="item.id === 'settings' && settingsUnsaved"
            v-tooltip="t('settings.unsavedBar')"
            class="ml-auto size-2 shrink-0 rounded-full bg-amber-400"
            ><span class="sr-only">{{ t('settings.unsavedBar') }}</span></span
          >
        </button>

        <div class="relative z-[1] mt-2 hidden border-t border-white/8 pt-2.5 md:block">
          <p class="mb-1.5 px-1 text-[10px] font-medium tracking-wider text-gray-500 uppercase">
            Tiện ích
          </p>
          <div class="grid grid-cols-2 gap-1.5">
            <button
              v-for="item in secondaryNavigation"
              :key="item.id"
              v-tooltip="t(item.label)"
              type="button"
              :aria-current="activeNav === item.id ? 'page' : undefined"
              :class="[
                'relative flex h-8 min-w-0 items-center gap-1.5 rounded-lg border px-2 text-[11px] font-medium transition-[color,background-color,border-color,box-shadow] duration-180',
                activeNav === item.id
                  ? 'border-cyan-400/40 bg-gradient-to-br from-indigo-500/28 to-cyan-500/18 text-white shadow-[0_0_14px_rgba(34,211,238,0.16)]'
                  : 'border-white/8 bg-white/[0.03] text-gray-400 hover:border-indigo-300/25 hover:bg-raised/70 hover:text-gray-100',
              ]"
              @pointerenter="prefetchTab(item.id)"
              @focus="prefetchTab(item.id)"
              @click="openTab(item.id)"
            >
              <UiIcon
                :name="item.icon"
                :size="13"
                class="shrink-0"
                :class="activeNav === item.id ? 'text-cyan-300' : ''"
              />
              <span class="min-w-0 truncate">{{ item.shortLabel ?? t(item.label) }}</span>
              <span
                v-if="item.id === 'version' && update?.available"
                class="ml-auto size-1.5 shrink-0 rounded-full bg-amber-400 shadow-[0_0_6px_rgba(251,191,36,0.8)]"
                ><span class="sr-only">{{
                  t('version.available').replace('{version}', update.latest!)
                }}</span></span
              >
            </button>
          </div>
        </div>

        <!-- Mobile: horizontal scrollable strip with all tabs -->
        <button
          v-for="item in navigation"
          :key="`m-${item.id}`"
          data-nav-mobile
          :data-nav-id="item.id"
          :class="[
            'relative z-[1] flex w-auto shrink-0 items-center gap-2 rounded-lg border border-transparent px-3 py-2 text-left whitespace-nowrap transition-colors duration-180 md:hidden',
            activeNav === item.id
              ? 'font-medium text-white'
              : 'text-gray-400 hover:bg-raised/60 hover:text-gray-100',
          ]"
          type="button"
          :aria-current="activeNav === item.id ? 'page' : undefined"
          @pointerenter="prefetchTab(item.id)"
          @focus="prefetchTab(item.id)"
          @click="openTab(item.id)"
        >
          <UiIcon
            :name="item.icon"
            :size="16"
            class="shrink-0 transition-colors duration-180"
            :class="activeNav === item.id ? 'text-cyan-300' : ''"
          />
          <span class="min-w-0 truncate">{{ t(item.label) }}</span>
          <span
            v-if="item.id === 'version' && update?.available"
            class="size-2 shrink-0 rounded-full bg-amber-400"
          ></span>
          <span
            v-else-if="item.id === 'settings' && settingsUnsaved"
            class="size-2 shrink-0 rounded-full bg-amber-400"
          ></span>
        </button>
      </nav>

      <div class="min-w-0 overflow-hidden border-t border-line p-2 [grid-area:status] md:p-3">
        <div
          class="status-glass-card flex flex-col gap-2.5 rounded-xl border border-indigo-200/15 p-2.5 md:p-3"
        >
          <div class="flex min-h-6 items-center justify-between gap-2">
            <div
              v-if="disconnected"
              class="flex min-w-0 flex-1 items-center gap-2 text-xs font-medium text-amber-300"
              role="status"
            >
              <span
                class="size-2 shrink-0 rounded-full bg-amber-400 animate-pulse"
                aria-hidden="true"
              ></span>
              <span v-tooltip.overflow="t('app.reconnecting')" class="truncate">{{
                t('app.reconnecting')
              }}</span>
            </div>
            <div
              v-else-if="transitionStep"
              class="flex min-w-0 flex-1 items-center justify-between gap-2 text-xs"
              :class="statusTextColor"
            >
              <div class="flex min-w-0 items-center gap-2">
                <span
                  class="size-2 shrink-0 rounded-full"
                  :class="statusColor"
                  aria-hidden="true"
                ></span>
                <span v-tooltip.overflow="transitionStep" class="truncate font-medium">{{
                  transitionStep
                }}</span>
              </div>
              <span class="shrink-0 font-mono text-[11px] text-gray-400 tabular-nums">{{
                transitionElapsed
              }}</span>
            </div>
            <div
              v-else
              class="flex min-w-0 flex-1 items-center justify-between gap-2 overflow-hidden"
            >
              <div class="flex min-w-0 shrink-0 items-center gap-2">
                <span
                  class="size-2 shrink-0 rounded-full"
                  :class="statusColor"
                  aria-hidden="true"
                ></span>
                <span
                  class="grid shrink-0 text-[11px] font-semibold tracking-wider whitespace-nowrap uppercase"
                  :class="statusTextColor"
                >
                  <span
                    v-for="state in serviceStates"
                    :key="state"
                    class="[grid-area:1/1]"
                    :class="{ invisible: loading.status || state !== serviceState }"
                    >{{ t(`state.${state}`) }}</span
                  >
                </span>
              </div>
              <span
                v-if="!loading.status"
                v-tooltip="status?.version"
                class="min-w-0 truncate whitespace-nowrap rounded-md border border-indigo-300/20 bg-indigo-500/12 px-1.5 py-0.5 font-mono text-[10px] font-medium text-indigo-200/90"
              >
                {{ shortVersion }}
              </span>
            </div>
            <button
              v-if="serviceState === 'stopped' || serviceState === 'unavailable' || disconnected"
              :class="{ invisible: serviceState === 'unavailable' || disconnected }"
              class="glass-btn-primary flex shrink-0 items-center gap-1.5 rounded-lg px-3 py-1 text-xs font-semibold text-white disabled:opacity-50 md:hidden"
              type="button"
              :disabled="startPending || stopPending || disconnected"
              @click="handleStartService"
            >
              <UiIcon :name="startPending ? 'spinner' : 'play'" :size="13" />
              {{ t('app.start') }}
            </button>
            <button
              v-else
              class="glass-btn-danger flex shrink-0 items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium disabled:opacity-50 md:hidden"
              type="button"
              :disabled="stopPending || serviceState === 'stopping'"
              @click="stopService"
            >
              <UiIcon
                :name="stopPending || serviceState === 'stopping' ? 'spinner' : 'service'"
                :size="13"
              />
              {{ t('app.stop') }}
            </button>
          </div>
          <button
            v-if="serviceState === 'stopped' || serviceState === 'unavailable' || disconnected"
            :class="{ invisible: serviceState === 'unavailable' || disconnected }"
            class="glass-btn-primary hidden w-full items-center justify-center gap-2 rounded-lg py-2 text-sm font-semibold text-white disabled:opacity-50 md:flex"
            type="button"
            :disabled="startPending || stopPending || disconnected"
            @click="handleStartService"
          >
            <UiIcon :name="startPending ? 'spinner' : 'play'" :size="15" />
            {{ t('app.start') }}
          </button>
          <button
            v-else
            class="glass-btn-danger hidden w-full items-center justify-center gap-2 rounded-xl py-2.5 text-[13px] font-semibold tracking-wide disabled:opacity-50 md:flex"
            type="button"
            :disabled="stopPending || serviceState === 'stopping'"
            @click="stopService"
          >
            <UiIcon
              :name="stopPending || serviceState === 'stopping' ? 'spinner' : 'service'"
              :size="15"
              class="text-rose-200"
            />
            <span>{{ t('app.stop') }}</span>
          </button>
        </div>
      </div>
      <div
        class="sidebar-resizer"
        :class="{ 'is-resizing': resizingSidebar }"
        role="separator"
        tabindex="0"
        aria-orientation="vertical"
        :aria-label="t('app.resizeSidebar')"
        :aria-valuemin="minSidebarWidth"
        :aria-valuemax="maxSidebarWidth"
        :aria-valuenow="sidebarWidth"
        @pointerdown="startSidebarResize"
        @pointermove="moveSidebarResize"
        @pointerup="resizingSidebar = false"
        @pointercancel="resizingSidebar = false"
        @dblclick="sidebarWidth = defaultSidebarWidth"
        @keydown="resizeSidebarWithKeyboard"
      ></div>
    </aside>

    <main ref="mainEl" class="@container aurora-main flex min-h-0 min-w-0 flex-1 flex-col">
      <Transition name="page-switch">
        <KeepAlive v-if="route.meta.studio" key="studio-shell">
          <StudioLayout
            embedded
            class="min-h-0 flex-1"
            :admin-username="adminUsername ?? ''"
            @logout="logout"
          />
        </KeepAlive>
        <div
          v-else
          ref="consoleShellEl"
          key="console-shell"
          class="flex min-h-0 min-w-0 flex-1 flex-col"
        >
          <div
            v-if="config?.reserved_listen_addr"
            role="alert"
            class="page-x overflow-hidden border-b border-amber-500/30 bg-amber-500/10 py-2.5 text-sm break-words text-amber-200 [scrollbar-gutter:stable]"
          >
            {{
              t('app.listenReserved')
                .replace('{reserved}', config.reserved_listen_addr)
                .replace('{active}', config.active_listen_addr)
            }}
          </div>
          <div
            v-if="config?.invalid.length"
            role="alert"
            class="page-x overflow-hidden border-b border-amber-500/30 bg-amber-500/10 py-2.5 text-sm break-words text-amber-200 [scrollbar-gutter:stable]"
          >
            <p>{{ t('app.invalidConfig') }}</p>
            <p v-for="item in config.invalid" :key="item.key" class="mt-1 font-mono text-xs">
              {{ item.value ? `${item.key}=${item.value}` : item.key }} · {{ logText(item.reason) }}
            </p>
          </div>
          <PageBoundary v-slot="{ error: pageError }" :page="currentTab">
            <KeepAlive :include="cachedPanels" :exclude="pageError ? panelNames[currentTab]! : ''">
              <div v-if="pageError" role="alert" class="page-x py-8">
                <div class="rounded border border-red-500/40 bg-red-500/10 p-4 text-red-300">
                  <p>{{ t('app.panelCrashed') }}</p>
                  <p
                    v-tooltip.overflow="pageError.message"
                    class="mt-2 truncate font-mono text-xs text-red-300/80"
                  >
                    {{ pageError.message }}
                  </p>
                </div>
              </div>
              <LogsPanel v-else-if="currentTab === 'logs'" :logs="logs" @clear="clearLogs" />
              <AccountsPanel
                v-else-if="currentTab === 'accounts'"
                :accounts="visibleAccounts"
                :tasks="accountTasks"
                :loading="loading.accounts"
                :error="errors.accounts"
                :chrome-import="status?.chrome_import ?? false"
                :camoufox="status?.camoufox"
                :models="catalogModels"
                :cooldowns="cooldowns"
                @refresh="loadAccountData"
                @updated="updateAccount"
                @notice="showNotice"
                @delete="deleteAccounts"
              />
              <AccessPanel
                v-else-if="currentTab === 'access'"
                :config="config"
                :models="models"
                @settings="openTab('settings')"
              />
              <ModelsTable
                v-else-if="currentTab === 'models'"
                :models="catalogModels"
                :loading="loading.models"
                :error="errors.models"
                :config="config"
                :accounts="accounts"
                @saved="config = $event"
                @notice="showNotice"
              />
              <RequestsPanel
                v-else-if="currentTab === 'requests'"
                :accounts="accounts"
                :cooldowns="cooldowns"
                :requests="requests"
                :loading="loading.requests || loading.cooldowns"
                :refreshing="refreshingRequests"
                :cooldown-error="errors.cooldowns"
                :request-error="errors.requests"
                @refresh="loadRequestData"
                @notice="showNotice"
              />
              <UsagePanel
                v-else-if="currentTab === 'usage'"
                :models="catalogModels"
                :accounts="accounts"
                :cooldowns="cooldowns"
              />
              <AntigravityPanel v-else-if="currentTab === 'antigravity'" @notice="showNotice" />
              <SettingsPanel
                v-else-if="currentTab === 'settings'"
                :config="config"
                :accounts="accounts"
                :models="callableCatalog"
                :loading="loading.config || loading.accounts"
                :error="errors.config"
                @saved="config = $event"
                @notice="showNotice"
              />
              <VersionPanel
                v-else-if="currentTab === 'version'"
                :status="update"
                :active-requests="status?.active_requests ?? 0"
                :restart-stalled="restartStalled"
                @status="update = $event"
                @restarting="waitForRestart"
              />
            </KeepAlive>
          </PageBoundary>
        </div>
      </Transition>
      <div
        id="app-float-stack"
        class="pointer-events-none fixed right-5 bottom-5 left-5 z-50 flex flex-col items-end gap-2 transition-transform duration-150 ease-out sm:left-auto sm:max-w-md"
        :style="
          floatBottomOffset > 0
            ? { transform: `translateY(${20 - floatBottomOffset}px)` }
            : undefined
        "
      >
        <CamoufoxBanner
          v-if="status && !camoufoxInTask"
          :camoufox="status.camoufox"
          @retry="retryCamoufox"
        />
        <Transition name="notice">
          <AutoDismissRow
            v-if="!route.meta.studio && notice.message && !noticeAction?.keep"
            tag="div"
            :active="notice.tone !== 'error'"
            :duration="3200"
            :bar="false"
            :reset-key="notice.id"
            role="status"
            class="glass-popover pointer-events-auto flex max-w-full items-start gap-2 rounded-lg py-3 pr-2 pl-4 text-sm"
            :class="
              notice.tone === 'error'
                ? '!border-red-500/50 text-red-300'
                : notice.tone === 'info'
                  ? 'border-line-strong text-gray-200'
                  : '!border-cyan-400/45 text-cyan-200'
            "
            @dismiss="closeNotice(notice.id)"
          >
            <UiDisclosure v-if="noticeClipped" v-model="noticeOpen" />
            <p
              ref="noticeBody"
              class="min-w-0 flex-1 break-words"
              :class="noticeClamped ? 'line-clamp-3' : 'max-h-[40vh] overflow-y-auto'"
            >
              {{ noticeText }}
            </p>
            <button
              v-tooltip="t('common.close')"
              type="button"
              class="-my-1 shrink-0 rounded p-1 text-gray-500 transition hover:bg-raised hover:text-gray-200"
              :aria-label="t('common.close')"
              @click="closeNotice()"
            >
              <UiIcon name="close" :size="14" />
            </button>
          </AutoDismissRow>
        </Transition>
        <Transition name="notice">
          <AutoDismissRow
            v-if="pendingDelete"
            tag="div"
            :active="true"
            :duration="6000"
            :reset-key="pendingDelete.id"
            class="glass-popover pointer-events-auto flex max-w-full items-center gap-2 overflow-hidden rounded-lg py-3 pr-2 pl-4 text-sm text-gray-200"
            role="status"
            @dismiss="commitDelete(false, pendingDelete.id)"
          >
            <span v-tooltip.overflow="deletedNotice" class="mr-2 min-w-0 truncate">{{
              deletedNotice
            }}</span>
            <button
              type="button"
              class="flex shrink-0 items-center gap-1.5 rounded px-2 py-1 font-medium text-blue-400 hover:bg-raised"
              @click="undoDelete"
            >
              <UiIcon name="undo" :size="14" />
              {{ t('common.undo') }}
            </button>
            <button
              v-tooltip="t('common.close')"
              type="button"
              class="shrink-0 rounded p-1 text-gray-500 transition hover:bg-raised hover:text-gray-200"
              :aria-label="t('common.close')"
              @click="commitDelete()"
            >
              <UiIcon name="close" :size="14" />
            </button>
          </AutoDismissRow>
        </Transition>
      </div>
    </main>
  </div>
</template>

<style scoped>
.app-sidebar {
  grid-template-columns: minmax(0, 1fr) auto;
  grid-template-areas:
    'brand controls'
    'nav nav'
    'status status';
}

@media (width >= 48rem) {
  .app-sidebar {
    width: var(--sidebar-width);
    grid-template-rows: auto minmax(0, 1fr) auto auto;
    grid-template-columns: minmax(0, 1fr);
    grid-template-areas:
      'brand'
      'nav'
      'controls'
      'status';
  }
}

.sidebar-resizer {
  display: none;
  position: absolute;
  z-index: 20;
  top: 0;
  right: -0.375rem;
  bottom: 0;
  width: 0.75rem;
  cursor: col-resize;
  touch-action: none;
  user-select: none;
}

.sidebar-resizer::after {
  position: absolute;
  top: 0;
  bottom: 0;
  left: calc(50% - 1px);
  width: 2px;
  background: transparent;
  content: '';
  transition: background-color 150ms ease;
}

.sidebar-resizer:hover::after,
.sidebar-resizer:focus-visible::after,
.sidebar-resizer.is-resizing::after {
  background: var(--color-blue-500);
}

.sidebar-resizer:focus-visible {
  outline: none;
}

@media (width >= 48rem) {
  .sidebar-resizer {
    display: block;
  }
}
</style>
