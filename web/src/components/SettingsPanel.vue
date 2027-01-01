<script setup lang="ts">
import {
  computed,
  nextTick,
  onActivated,
  onDeactivated,
  onMounted,
  onUnmounted,
  reactive,
  ref,
  useTemplateRef,
  watch,
} from 'vue'
import { useRouter } from 'vue-router'
import { parseAccountBindings } from '@/accountBindings'
import { api } from '@/api'
import { splitKeys } from '@/apikey'
import { useConsole } from '@/console'
import { desktopPlatform, keepPage, sendDesktop } from '@/desktop'
import { useI18n, type TranslationKey } from '@/i18n'
import type { IconName } from '@/icons'
import { useHorizontalNavFade, useRevealCurrent } from '@/navScroll'
import type { Account, FirstEventLatency, Model, ServiceConfig } from '@/types'
import { useQueryParam } from '@/url'
import DetailDialog from './DetailDialog.vue'
import PageHeader from './PageHeader.vue'
import UiIcon from './UiIcon.vue'
import { provideSettingsContext } from './settings/context'
import SettingsAdvancedSection from './settings/SettingsAdvancedSection.vue'
import SettingsCapacitySection from './settings/SettingsCapacitySection.vue'
import SettingsModelsSection from './settings/SettingsModelsSection.vue'
import SettingsNetworkSection from './settings/SettingsNetworkSection.vue'
import SettingsRuntimeSection from './settings/SettingsRuntimeSection.vue'
import SettingsSecuritySection from './settings/SettingsSecuritySection.vue'
import SettingsServiceSection from './settings/SettingsServiceSection.vue'
import SettingsSillyTavernSection from './settings/SettingsSillyTavernSection.vue'

const props = defineProps<{
  config: ServiceConfig | null
  accounts: Account[]
  models: Model[]
  loading: boolean
  error: string
}>()

const emit = defineEmits<{
  saved: [config: ServiceConfig]
  notice: [message: string, tone: 'success' | 'error']
}>()

const { t, errorText } = useI18n()
const saving = ref(false)
const revealKey = ref(false)
const adminPassword = ref('')
const adminPasswordError = ref('')
const adminPasswordInput = ref<HTMLInputElement | null>(null)
// form 是编辑中的配置，读到 props.config 后由 resetForm 填入，表单只在读到配置后显示
const form = reactive({} as ServiceConfig)

type SectionID =
  | 'service'
  | 'capacity'
  | 'runtime'
  | 'models'
  | 'sillytavern'
  | 'network'
  | 'security'
  | 'advanced'

const sections: {
  id: SectionID
  label: TranslationKey
  icon: IconName
  fields: (keyof ServiceConfig)[]
}[] = [
  {
    id: 'service',
    label: 'settings.section.service',
    icon: 'service',
    fields: [
      'auto_start',
      'hide_dock_icon',
      'listen_addr',
      'preview_listen_addr',
      'proxy_api_key',
      'api_key_accounts',
      'auth_states',
      'media_output',
      'media_base_url',
      'file_sharing',
      'file_sharing_uploads',
      'file_sharing_videos',
    ],
  },
  {
    id: 'capacity',
    label: 'settings.section.capacity',
    icon: 'capacity',
    fields: [
      'warm_worker_limit',
      'max_active_workers',
      'warm_startup_concurrency',
      'per_account_concurrency',
      'routing_strategy',
      'account_order',
      'max_account_switches',
      'max_quota_switches',
      'max_high_demand_switches',
      'account_switch_interval',
    ],
  },
  {
    id: 'runtime',
    label: 'settings.section.runtime',
    icon: 'channel',
    fields: [
      'waa_backend',
      'upstream_channels',
      'build_native_nonstream',
      'build_chat_models',
      'build_chat_protocol',
      'build_chat_accounts',
      'generate_content_accounts',
      'init_timeout',
      'request_timeout',
      'first_event_timeout',
      'first_event_hedge',
      'first_event_hedge_models',
    ],
  },
  {
    id: 'models',
    label: 'settings.section.models',
    icon: 'boxes',
    fields: [
      'model_mapping',
      'model_groups',
      'model_channels',
      'model_accounts',
      'nonstream_keepalive',
      'fake_stream',
      'output_continuation_step',
      'youtube_links',
      'youtube_links_processing',
      'search_model_aliases',
      'discover_hidden_models',
      'google_search',
      'continuation_rewrite',
      'continuation_prompt',
      'strip_thought_signatures',
    ],
  },
  {
    id: 'sillytavern',
    label: 'settings.section.sillytavern',
    icon: 'playground',
    fields: ['sillytavern_api_keys', 'reply_tool', 'thinking_guard', 'user_message_rewrite'],
  },
  {
    id: 'network',
    label: 'settings.section.network',
    icon: 'network',
    fields: ['proxy'],
  },
  {
    id: 'security',
    label: 'settings.section.security',
    icon: 'security',
    fields: [
      'admin_auth_enabled',
      'admin_username',
      'request_body_log',
      'log_file',
      'log_max_total_mb',
    ],
  },
  {
    id: 'advanced',
    label: 'settings.section.advanced',
    icon: 'settings',
    fields: ['camoufox_headed', 'camoufox_browser_mode', 'camoufox_path', 'camoufox_version'],
  },
]
const section = useQueryParam<SectionID>(
  'section',
  sections.map((item) => item.id),
  'service',
)
const current = computed(() => sections.find((item) => item.id === section.value)!)

const inputClass =
  'w-full rounded-lg border border-line bg-[rgba(8,11,24,0.62)] px-3 py-2 text-sm text-white transition focus:border-cyan-400/60 focus:outline-none'

function finiteNumber(value: unknown, fallback: number): number {
  return typeof value === 'number' && Number.isFinite(value) ? value : fallback
}

const effectiveWarmWorkerLimit = computed(() =>
  finiteNumber(form.warm_worker_limit, props.config?.warm_worker_limit ?? 0),
)
const effectiveMaxActiveWorkers = computed(() =>
  finiteNumber(form.max_active_workers, props.config?.max_active_workers ?? 1),
)
const effectiveWarmStartupConcurrency = computed(() =>
  finiteNumber(form.warm_startup_concurrency, props.config?.warm_startup_concurrency ?? 1),
)
const effectivePerAccountConcurrency = computed(() =>
  finiteNumber(form.per_account_concurrency, props.config?.per_account_concurrency ?? 1),
)

const changedFields = computed(() => {
  const saved = props.config
  if (saved === null) return new Set<keyof ServiceConfig>()
  const fields = sections.flatMap((item) => item.fields)
  return new Set(
    fields.filter((field) => JSON.stringify(form[field]) !== JSON.stringify(saved[field])),
  )
})
const changedCount = computed(() => changedFields.value.size + (adminPassword.value ? 1 : 0))
const formEl = ref<HTMLFormElement>()
const contentEl = ref<HTMLElement>()
const sectionNav = useTemplateRef<HTMLElement>('sectionNav')
const navFadeRight = useHorizontalNavFade(sectionNav)
useRevealCurrent(sectionNav, section)
// contentFits 表示内容列不加底部留白时放得下滚动区域，放得下时不留底部留白
const contentFits = ref(true)

function measureFit(): void {
  const padding = parseFloat(getComputedStyle(contentEl.value!).paddingBottom)
  contentFits.value = formEl.value!.scrollHeight - padding <= formEl.value!.clientHeight
}

watch(contentEl, (content, _, onCleanup) => {
  if (!content) return
  const observer = new ResizeObserver(measureFit)
  observer.observe(formEl.value!)
  observer.observe(content)
  onCleanup(() => observer.disconnect())
})

function sectionChanged(item: (typeof sections)[number]): boolean {
  if (item.id === 'security' && adminPassword.value) return true
  return item.fields.some((field) => changedFields.value.has(field))
}

// latencies 是各模型与通道近期原请求首事件等待的 p95
const latencies = ref<FirstEventLatency[]>([])

// environmentKey 返回决定该字段的进程环境变量名，字段不由环境变量决定时为 undefined
function environmentKey(field: keyof ServiceConfig): string | undefined {
  const key = field === 'auth_states' ? 'AISTUDIO_AUTH_STATES' : field.toUpperCase()
  return props.config?.environment.includes(key) ? key : undefined
}

const apiKeyList = computed(() => splitKeys(form.proxy_api_key ?? ''))

function writeKeyAccounts(bindings: Map<string, string[]>): void {
  form.api_key_accounts = apiKeyList.value
    .filter((key) => bindings.has(key))
    .map((key) => `${key}:${bindings.get(key)!.join('|')}`)
    .join(',')
}

async function focusKeyInput(): Promise<void> {
  section.value = 'service'
  await nextTick()
  const input = document.getElementById('setting-api-key')
  input?.scrollIntoView({ block: 'center' })
  input?.focus({ preventScroll: true })
}

const sillyTavernKeys = computed(() =>
  splitKeys(form.sillytavern_api_keys ?? '').filter((key) => apiKeyList.value.includes(key)),
)

watch(apiKeyList, () => {
  if (form.api_key_accounts !== undefined)
    writeKeyAccounts(parseAccountBindings(form.api_key_accounts))
  if (form.sillytavern_api_keys !== undefined)
    form.sillytavern_api_keys = sillyTavernKeys.value.join(',')
})

provideSettingsContext({
  form,
  config: computed(() => props.config!),
  accounts: computed(() => props.accounts),
  models: computed(() => props.models),
  changedFields,
  environmentKey,
  inputClass,
  revealKey,
  apiKeyList,
  focusKeyInput,
  adminPassword,
  adminPasswordError,
  adminPasswordInput,
})

const {
  status,
  serviceState,
  floatBottomOffset,
  settingsUnsaved,
  registerSettingsDiscard,
  requestUnsavedLeave,
} = useConsole()
// unsavedBar 是底部的未保存修改栏，显示期间把右下浮层栈抬到它上方
const unsavedBar = useTemplateRef<HTMLElement>('unsavedBar')
const panelActive = ref(true)
// syncFloatOffset 按未保存栏的实际高度计算浮层栈底距（底边 16 px 加间距 12 px）
function syncFloatOffset(): void {
  const el = unsavedBar.value
  if (!panelActive.value || el === null) {
    floatBottomOffset.value = 0
    return
  }
  const height = Math.ceil(el.getBoundingClientRect().height)
  floatBottomOffset.value = height > 0 ? height + 28 : 0
}
const unsavedBarResize = new ResizeObserver(syncFloatOffset)
watch(
  [unsavedBar, panelActive],
  ([el, active]) => {
    unsavedBarResize.disconnect()
    if (active && el !== null) unsavedBarResize.observe(el)
    syncFloatOffset()
  },
  { flush: 'post', immediate: true },
)
onActivated(() => (panelActive.value = true))
onDeactivated(() => (panelActive.value = false))
// restartPending 表示已保存的 WAA 后端或账户状态目录要在生成服务重启后生效，生成服务停止后清除
const restartPending = ref(false)
watch(
  () => props.config,
  (config) => (restartPending.value = config?.service_restart_required === true),
  { immediate: true },
)
watch(serviceState, (state) => {
  if (state === 'stopping' || state === 'stopped') restartPending.value = false
})
const restartDialog = ref(false)
const restarting = ref(false)
const activeRequests = computed(() => status.value?.active_requests ?? 0)
const restartImpact = computed(() => {
  if (activeRequests.value === 0) return t('settings.restartNoRequests')
  return t(
    activeRequests.value === 1 ? 'settings.restartInterruptsOne' : 'settings.restartInterrupts',
  ).replace('{count}', String(activeRequests.value))
})

// restartService 以已保存的配置重启生成服务，进行中的请求随之中断
async function restartService(): Promise<void> {
  restartDialog.value = false
  restarting.value = true
  try {
    status.value = await api.restartService()
    if (status.value.state === 'RUNNING') emit('notice', t('settings.serviceRestarted'), 'success')
    else
      emit(
        'notice',
        t('settings.serviceRestartState').replace(
          '{state}',
          t(status.value.state === 'LAUNCHING' ? 'state.launching' : 'state.stopped'),
        ),
        'error',
      )
  } catch (error) {
    emit('notice', errorText(error), 'error')
  } finally {
    restarting.value = false
  }
}

const editableFields = new Set<keyof ServiceConfig>(sections.flatMap((item) => item.fields))

function resetForm(config: ServiceConfig): void {
  Object.assign(form, JSON.parse(JSON.stringify(config)) as ServiceConfig)
  adminPassword.value = ''
  adminPasswordError.value = ''
}

// syncConfig 在外部保存配置（如模型目录切换开关）时只同步用户未改动的字段，保留未保存修改
function syncConfig(next: ServiceConfig, previous: ServiceConfig | null | undefined): void {
  if (previous === null || previous === undefined) {
    resetForm(next)
    return
  }
  const cloned = JSON.parse(JSON.stringify(next)) as ServiceConfig
  for (const key of Object.keys(cloned) as (keyof ServiceConfig)[]) {
    if (editableFields.has(key) && JSON.stringify(form[key]) !== JSON.stringify(previous[key])) {
      continue
    }
    ;(form as Record<string, unknown>)[key] = cloned[key]
  }
}

watch(
  () => props.config,
  (next, previous) => {
    if (next !== null) syncConfig(next, previous)
  },
  { immediate: true },
)

watch(changedCount, (count) => (settingsUnsaved.value = count > 0), { immediate: true })
watch([() => form.admin_auth_enabled, adminPassword], () => {
  if (!form.admin_auth_enabled || adminPassword.value.trim() !== '') adminPasswordError.value = ''
})

function warnUnsaved(event: BeforeUnloadEvent): void {
  if (changedCount.value > 0) event.preventDefault()
}

// releasePage 撤销关闭桌面窗口时为未保存修改保留页面的登记
const releasePage = keepPage(() => changedCount.value > 0)

const router = useRouter()
let allowLeave = false

registerSettingsDiscard(() => {
  if (props.config !== null) resetForm(props.config)
})

// removeLeaveGuard 撤销离开管理端时对未保存修改的确认，拦截后由站内对话框询问
const removeLeaveGuard = router.beforeEach((to) => {
  if (allowLeave || to.name === 'console' || to.path === '/login' || changedCount.value === 0)
    return true
  const target = to.fullPath
  requestUnsavedLeave(() => {
    allowLeave = true
    void router.push(target).finally(() => {
      allowLeave = false
    })
  })
  return false
})

onMounted(() => {
  window.addEventListener('beforeunload', warnUnsaved)
  void api
    .firstEventLatency()
    .then((items) => {
      latencies.value = items
    })
    .catch(() => undefined)
})
onUnmounted(() => {
  window.removeEventListener('beforeunload', warnUnsaved)
  unsavedBarResize.disconnect()
  floatBottomOffset.value = 0
  settingsUnsaved.value = false
  registerSettingsDiscard(null)
  releasePage()
  removeLeaveGuard()
})

async function saveConfig(): Promise<void> {
  if (form.admin_auth_enabled && !form.admin_password_set && adminPassword.value.trim() === '') {
    adminPasswordError.value = t('settings.adminPasswordRequired')
    section.value = 'security'
    await nextTick()
    adminPasswordInput.value?.focus()
    return
  }
  adminPasswordError.value = ''
  saving.value = true
  const restartFields =
    changedFields.value.has('waa_backend') || changedFields.value.has('auth_states')
  const sessionFields =
    changedFields.value.has('admin_auth_enabled') ||
    changedFields.value.has('admin_username') ||
    adminPassword.value !== ''
  try {
    const saved = await api.saveConfig({
      ...form,
      max_active_workers: effectiveMaxActiveWorkers.value,
      warm_worker_limit: Math.min(effectiveWarmWorkerLimit.value, effectiveMaxActiveWorkers.value),
      warm_startup_concurrency: Math.min(
        effectiveWarmStartupConcurrency.value,
        effectiveMaxActiveWorkers.value,
      ),
      per_account_concurrency: effectivePerAccountConcurrency.value,
      ...(adminPassword.value ? { admin_password: adminPassword.value } : {}),
    })
    resetForm(saved)
    emit('saved', saved)
    if (desktopPlatform === 'darwin') sendDesktop(`dock:${saved.hide_dock_icon ? 'hide' : 'show'}`)
    if (sessionFields) window.dispatchEvent(new Event('admin-session-changed'))
    emit(
      'notice',
      t(saved.management_restart_required ? 'settings.savedManagement' : 'settings.saved'),
      'success',
    )
    if (restartFields && saved.service_restart_required) restartDialog.value = true
  } catch (error) {
    emit('notice', errorText(error), 'error')
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <section class="flex min-h-0 flex-1 flex-col">
    <PageHeader
      :title="t('section.settings.title')"
      :description="t('section.settings.description')"
      icon="settings"
      :badge="changedCount > 0 ? `${changedCount} thay đổi chưa lưu` : undefined"
      badge-tone="amber"
      :pulse="changedCount > 0"
    />

    <div v-if="error" class="page-x overflow-hidden py-4 [scrollbar-gutter:stable] md:py-8">
      <div class="rounded-md border border-red-500/40 bg-red-500/10 p-4 text-red-300">
        {{ error }}
      </div>
    </div>
    <div v-else-if="loading || config === null" class="py-16 text-center text-gray-500">
      <UiIcon name="spinner" :size="18" class="mx-auto mb-2" />
      {{ t('common.loading') }}
    </div>
    <form
      v-else
      ref="formEl"
      class="min-h-0 flex-1 overflow-auto [scrollbar-gutter:stable]"
      novalidate
      @submit.prevent="saveConfig"
    >
      <div class="page-x flex flex-col gap-4 py-2 @max-3xl:px-0 @3xl:flex-row @3xl:gap-6">
        <div
          class="sticky top-0 z-10 shrink-0 rounded-xl border border-line glass-subnav p-2 @max-3xl:mx-4 @3xl:top-2 @3xl:w-56 @3xl:self-start"
        >
          <nav
            ref="sectionNav"
            class="nav-scroll-x flex gap-1 overflow-x-auto px-1 py-1 @3xl:flex-col @3xl:px-0 @3xl:py-0"
            :class="{ 'nav-fade-right': navFadeRight }"
            :aria-label="t('section.settings.title')"
          >
            <button
              v-for="item in sections"
              :key="item.id"
              type="button"
              class="relative flex shrink-0 items-center gap-2 rounded-lg border px-3 py-2 text-left text-sm whitespace-nowrap transition-all @3xl:whitespace-normal"
              :class="
                section === item.id
                  ? 'border-indigo-400/35 bg-gradient-to-r from-indigo-500/24 to-cyan-500/14 text-white shadow-[inset_0_1px_0_rgba(255,255,255,0.16)]'
                  : 'border-transparent text-gray-400 hover:bg-raised/60 hover:text-gray-100'
              "
              :aria-current="section === item.id ? 'page' : undefined"
              @click="section = item.id"
            >
              <UiIcon :name="item.icon" :size="15" />
              <span class="flex-1">{{ t(item.label) }}</span>
              <span
                v-if="sectionChanged(item)"
                v-tooltip="t('settings.unsavedSection')"
                class="h-1.5 w-1.5 rounded-full bg-gray-400"
                ><span class="sr-only">{{ t('settings.unsavedSection') }}</span></span
              >
            </button>
          </nav>
        </div>

        <div
          ref="contentEl"
          class="min-w-0 flex-1 px-4 pt-2 @3xl:pt-2 @3xl:pr-0 @3xl:pl-8"
          :class="changedCount > 0 ? 'pb-28' : contentFits ? '' : 'pb-8'"
        >
          <div
            v-if="restartPending"
            role="status"
            class="mb-3 flex flex-wrap items-center gap-x-4 gap-y-2 rounded-md border border-blue-500/30 bg-blue-500/10 px-4 py-2.5 text-sm text-blue-200"
          >
            <p class="min-w-0 flex-1">
              {{ t('settings.pendingService') }}
              <span class="text-blue-300/80">{{ restartImpact }}</span>
            </p>
            <button
              type="button"
              class="flex shrink-0 items-center gap-1.5 rounded border border-blue-500/40 px-3 py-1 text-xs font-medium text-blue-100 transition hover:bg-blue-500/20 disabled:opacity-50"
              :disabled="restarting"
              @click="restartService"
            >
              <UiIcon v-if="restarting" name="spinner" :size="13" />
              {{ t('settings.restartService') }}
            </button>
          </div>
          <div
            v-if="config.management_restart_required"
            class="mb-3 rounded-md border border-amber-500/30 bg-amber-500/10 px-4 py-2.5 text-sm text-amber-200"
          >
            {{ t('settings.pendingManagement') }}
          </div>

          <h3 class="mb-2 text-base font-semibold text-white">{{ t(current.label) }}</h3>

          <SettingsServiceSection v-if="section === 'service'" />
          <SettingsCapacitySection v-else-if="section === 'capacity'" />
          <SettingsRuntimeSection v-else-if="section === 'runtime'" :latencies="latencies" />
          <SettingsModelsSection v-else-if="section === 'models'" />
          <SettingsSillyTavernSection v-else-if="section === 'sillytavern'" />
          <SettingsNetworkSection v-else-if="section === 'network'" />
          <SettingsSecuritySection v-else-if="section === 'security'" />
          <SettingsAdvancedSection v-else />
        </div>
      </div>

      <Transition name="notice">
        <div
          v-if="changedCount > 0"
          ref="unsavedBar"
          class="glass-popover fixed right-4 bottom-4 left-4 z-40 flex items-center gap-3 rounded-xl px-4 py-3 shadow-2xl md:left-auto md:min-w-[26rem]"
          role="region"
          :aria-label="t('settings.unsavedBar')"
        >
          <span class="flex-1 text-sm text-gray-300">
            {{
              t(changedCount === 1 ? 'settings.unsavedCountOne' : 'settings.unsavedCount').replace(
                '{count}',
                String(changedCount),
              )
            }}
          </span>
          <button
            type="button"
            class="rounded-md px-3 py-1.5 text-sm text-gray-400 transition hover:bg-raised hover:text-white"
            :disabled="saving"
            @click="resetForm(config)"
          >
            {{ t('settings.discard') }}
          </button>
          <button
            class="glass-btn-primary flex items-center gap-2 rounded-lg px-4 py-1.5 text-sm font-medium text-white transition disabled:opacity-50"
            type="submit"
            :disabled="saving"
          >
            <UiIcon v-if="saving" name="spinner" :size="14" />
            {{ t('common.save') }}
          </button>
        </div>
      </Transition>
    </form>
    <DetailDialog
      :open="restartDialog"
      :title="t('settings.restartTitle')"
      narrow
      @close="restartDialog = false"
    >
      <p class="leading-6 text-gray-300">{{ t('settings.pendingService') }}</p>
      <p
        class="mt-2 leading-6"
        :class="activeRequests > 0 ? 'text-amber-300' : 'text-gray-400'"
        data-restart-impact
      >
        {{ restartImpact }}
      </p>
      <div class="mt-5 flex items-center justify-end gap-2">
        <button
          type="button"
          class="glass-btn rounded-lg px-3 py-1.5 text-sm text-gray-200 transition hover:text-white"
          @click="restartDialog = false"
        >
          {{ t('settings.restartLater') }}
        </button>
        <button
          type="button"
          class="glass-btn-primary rounded-lg px-3 py-1.5 text-sm font-medium text-white transition"
          @click="restartService"
        >
          {{ t('settings.restartService') }}
        </button>
      </div>
    </DetailDialog>
  </section>
</template>
