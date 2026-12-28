import { computed, reactive, ref, type Ref } from 'vue'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import type { AntigravityMITMConfig, AntigravityStatus, TokenSaverConfig } from '@/types'
import { friendlyPermissionError } from './helpers'

let cachedAntigravityStatus: AntigravityStatus | null = null

export function useAntigravityPanel(
  emitNotice: (message: string, tone: 'success' | 'error' | 'info') => void,
  modelsCard: Ref<{ reload: () => Promise<void> } | null>,
) {
  const { errorText } = useI18n()

  const status = ref<AntigravityStatus | null>(cachedAntigravityStatus)
  const loading = ref(!cachedAntigravityStatus)
  const refreshing = ref(false)
  const loadError = ref('')
  const busyAction = ref('')
  const savingMITM = ref(false)
  const savingSaver = ref(false)
  const savingPublicApi = ref(false)
  const tokenSaverPublicApi = ref(Boolean(cachedAntigravityStatus?.tokenSaverPublicApi))
  const importOverwrite = ref(false)
  const mitmReady = ref(false)
  const saverReady = ref(false)
  const showMockTokenConfirm = ref(false)

  const mitmForm = reactive<AntigravityMITMConfig>({
    enabled: true,
    listenAddr: ':443',
    dir: 'runtime/mitm',
    hostsAutoManage: true,
    failsafeEnabled: true,
    failsafeOn429: false,
    bypassMode: false,
    hideNativeModels: false,
    insecureUpstream: false,
    overrideIdeVersion: false,
    holdOnRestartMs: 4000,
  })

  const saverForm = reactive<TokenSaverConfig>({
    enabled: true,
    rtkEnabled: true,
    jsonPruneEnabled: true,
    toonEnabled: true,
    toolSchemaCompactEnabled: true,
    compactEnabled: true,
    toolDedupEnabled: true,
    toolDedupMode: 'cache-safe',
    ponytailEnabled: false,
    ponytailLevel: 'full',
    shortCallSkipEnabled: false,
    shortCallMinChars: 1500,
    epochThresholdTokens: 120000,
    keepRecentTurns: 4,
    keepThoughtTurns: 2,
    keepRecentMediaTurns: 2,
    mediaInlineLimitBytes: 5500000,
    mediaTargetBytes: 4000000,
    compactStrategy: 'hybrid',
    eventsPath: '',
    injectCodemodeHint: false,
  })

  const gatewayRunning = computed(() => Boolean(status.value?.gateway.running))
  const autoUpdateInfo = computed(() => status.value?.system?.autoUpdate)
  const autoStartInfo = computed(() => status.value?.system?.autoStart)
  const recentEvents = computed(() => (status.value?.events ?? []).slice(0, 20))

  function syncMITMForm(cfg: AntigravityMITMConfig): void {
    Object.assign(mitmForm, cfg)
    mitmReady.value = true
  }

  function syncSaverForm(cfg: TokenSaverConfig): void {
    Object.assign(saverForm, cfg)
    saverReady.value = true
  }

  function applyStatus(next: AntigravityStatus, resetForms = false): void {
    cachedAntigravityStatus = next
    status.value = next
    tokenSaverPublicApi.value = Boolean(next.tokenSaverPublicApi)
    if (resetForms || !mitmReady.value) syncMITMForm(next.mitm)
    if (resetForms || !saverReady.value) syncSaverForm(next.tokenSaver)
  }

  function formatAntigravityError(reason: unknown): string {
    return friendlyPermissionError(errorText(reason), mitmForm.listenAddr)
  }

  let inFlightRefresh: Promise<void> | null = null

  async function refresh(resetForms = false): Promise<void> {
    if (inFlightRefresh) return inFlightRefresh
    if (!status.value) {
      loading.value = true
    } else {
      refreshing.value = true
    }
    loadError.value = ''
    const task = (async () => {
      try {
        applyStatus(await api.antigravityStatus(), resetForms)
      } catch (reason) {
        loadError.value = errorText(reason)
      } finally {
        loading.value = false
        refreshing.value = false
        inFlightRefresh = null
      }
    })()
    inFlightRefresh = task
    return task
  }

  async function runAction(
    name: string,
    fn: () => Promise<string>,
    mode: 'none' | 'refresh' = 'refresh',
  ): Promise<void> {
    busyAction.value = name
    try {
      const message = await fn()
      emitNotice(message, 'success')
      if (mode === 'refresh') await refresh(false)
    } catch (reason) {
      emitNotice(formatAntigravityError(reason), 'error')
    } finally {
      busyAction.value = ''
    }
  }

  const startMITM = () =>
    runAction(
      'start',
      async () => {
        applyStatus(await api.startAntigravityMITM(), false)
        return 'Đã khởi động cổng MITM.'
      },
      'none',
    )

  const stopMITM = () =>
    runAction(
      'stop',
      async () => {
        applyStatus(await api.stopAntigravityMITM(), false)
        return 'Đã dừng cổng MITM.'
      },
      'none',
    )

  const reloadMITM = () =>
    runAction('reload', async () => {
      await api.reloadAntigravityMITM()
      void modelsCard.value?.reload()
      return 'Đã tải lại ánh xạ mô hình.'
    })

  const clearMITMError = () =>
    runAction(
      'clearError',
      async () => {
        applyStatus(await api.clearAntigravityMITMError(), false)
        return 'Đã xóa thông báo lỗi cổng MITM.'
      },
      'none',
    )

  const importFrom9Router = () =>
    runAction('import', async () => {
      const res = await api.importAntigravity9Router(importOverwrite.value)
      return `Đã nhập từ 9Router: chép ${res.copied.length}, bỏ qua ${res.skipped.length}, thiếu ${res.missing.length}.`
    })

  const applyHosts = () =>
    runAction('hostsApply', async () => {
      const res = await api.applyAntigravityHosts(false)
      if (res.externalEntries && !res.managedActive) {
        return 'Phát hiện mục hosts của 9Router bên ngoài, giữ nguyên để tránh xung đột.'
      }
      return 'Đã áp dụng cấu hình hosts.'
    })

  const removeHosts = () =>
    runAction('hostsRemove', async () => {
      await api.removeAntigravityHosts()
      return 'Đã gỡ mục hosts do AIStudio2API quản lý.'
    })

  const trustCA = () =>
    runAction('trustCA', async () => {
      await api.trustAntigravityCA()
      return 'Đã tin cậy chứng chỉ gốc Root CA.'
    })

  const injectAuthBypass = () => {
    showMockTokenConfirm.value = false
    return runAction('authBypassInject', async () => {
      const res = await api.injectAntigravityAuthBypass()
      applyStatus(res, false)
      return 'Đã ghi token giả lập vào Unified OS Keyring, state.vscdb và bật giả lập OAuth qua MITM. Hãy bật cổng MITM + áp dụng hosts trước khi mở Antigravity.'
    })
  }

  const removeAuthBypass = () =>
    runAction('authBypassRemove', async () => {
      const res = await api.removeAntigravityAuthBypass()
      applyStatus(res, false)
      return 'Đã gỡ bỏ phiên đăng nhập giả lập.'
    })

  async function saveMITM(): Promise<void> {
    savingMITM.value = true
    try {
      const next = await api.updateAntigravityMITM({ ...mitmForm })
      applyStatus(next, true)
      emitNotice('Đã lưu cấu hình cổng MITM.', 'success')
    } catch (reason) {
      emitNotice(formatAntigravityError(reason), 'error')
    } finally {
      savingMITM.value = false
    }
  }

  async function toggleHideNativeModels(enabled: boolean): Promise<void> {
    mitmForm.hideNativeModels = enabled
    busyAction.value = 'hideNative'
    try {
      const next = await api.updateAntigravityMITM({ ...mitmForm })
      applyStatus(next, true)
      emitNotice(
        enabled
          ? 'Đã ẩn mô hình gốc Antigravity. Nhấn nút làm mới danh sách trong Antigravity để áp dụng.'
          : 'Đã hiện lại mô hình gốc Antigravity.',
        'success',
      )
    } catch (reason) {
      mitmForm.hideNativeModels = !enabled
      emitNotice(errorText(reason), 'error')
    } finally {
      busyAction.value = ''
    }
  }

  async function toggleAutoUpdate(enabled: boolean): Promise<void> {
    busyAction.value = 'autoUpdate'
    try {
      const res = await api.setAntigravityAutoUpdate(enabled)
      if (status.value?.system) status.value.system.autoUpdate = res
      emitNotice(
        enabled ? 'Đã bật tự động cập nhật Blue-Green.' : 'Đã tạm tắt tự động cập nhật.',
        'success',
      )
    } catch (reason) {
      emitNotice(formatAntigravityError(reason), 'error')
    } finally {
      busyAction.value = ''
    }
  }

  async function triggerDeploy(): Promise<void> {
    busyAction.value = 'deploy'
    try {
      const res = await api.triggerAntigravityDeploy()
      if (status.value?.system) status.value.system.autoUpdate = res
      emitNotice(
        `Đã chuyển đổi không gián đoạn sang slot ${res.activeSlot?.toUpperCase() || ''}.`,
        'success',
      )
    } catch (reason) {
      emitNotice(formatAntigravityError(reason), 'error')
    } finally {
      busyAction.value = ''
    }
  }

  async function toggleAutoStart(enabled: boolean): Promise<void> {
    busyAction.value = 'autoStart'
    try {
      const res = await api.setAntigravityAutoStart(enabled)
      if (status.value?.system) status.value.system.autoStart = res
      emitNotice(
        enabled ? 'Đã bật tự chạy khi mở Windows với quyền Admin.' : 'Đã tắt tự chạy cùng Windows.',
        'success',
      )
    } catch (reason) {
      emitNotice(formatAntigravityError(reason), 'error')
    } finally {
      busyAction.value = ''
    }
  }

  async function saveTokenSaver(): Promise<void> {
    savingSaver.value = true
    try {
      const next = await api.updateTokenSaverConfig({ ...saverForm })
      syncSaverForm(next)
      if (status.value) status.value.tokenSaver = next
      emitNotice('Đã lưu cấu hình nén Token Saver.', 'success')
    } catch (reason) {
      emitNotice(formatAntigravityError(reason), 'error')
    } finally {
      savingSaver.value = false
    }
  }

  async function toggleTokenSaverPublicApi(enabled: boolean): Promise<void> {
    savingPublicApi.value = true
    try {
      const res = await api.setTokenSaverPublicApi(enabled)
      tokenSaverPublicApi.value = res.tokenSaverPublicApi
      if (status.value) status.value.tokenSaverPublicApi = res.tokenSaverPublicApi
      emitNotice(
        res.tokenSaverPublicApi
          ? 'Đã bật Token Saver cho Public API.'
          : 'Đã tắt Token Saver cho Public API.',
        'success',
      )
    } catch (reason) {
      emitNotice(formatAntigravityError(reason), 'error')
    } finally {
      savingPublicApi.value = false
    }
  }

  function initFromCache(): void {
    if (cachedAntigravityStatus) {
      syncMITMForm(cachedAntigravityStatus.mitm)
      syncSaverForm(cachedAntigravityStatus.tokenSaver)
      void refresh(false)
    } else {
      void refresh(true)
    }
  }

  return {
    status,
    loading,
    refreshing,
    loadError,
    busyAction,
    savingMITM,
    savingSaver,
    savingPublicApi,
    tokenSaverPublicApi,
    importOverwrite,
    showMockTokenConfirm,
    mitmForm,
    saverForm,
    gatewayRunning,
    autoUpdateInfo,
    autoStartInfo,
    recentEvents,
    refresh,
    startMITM,
    stopMITM,
    reloadMITM,
    clearMITMError,
    importFrom9Router,
    applyHosts,
    removeHosts,
    trustCA,
    injectAuthBypass,
    removeAuthBypass,
    saveMITM,
    toggleHideNativeModels,
    toggleAutoUpdate,
    triggerDeploy,
    toggleAutoStart,
    saveTokenSaver,
    toggleTokenSaverPublicApi,
    initFromCache,
  }
}
