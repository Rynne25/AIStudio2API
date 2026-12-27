import { computed, type ComputedRef, type Ref } from 'vue'
import { api, ApiError } from '@/api'
import { useDownloadProgress, waitsForCamoufox } from '@/camoufox'
import { elapsedText, serverTime } from '@/elapsed'
import { useI18n, type TranslationKey } from '@/i18n'
import type { AccountTask, AccountTaskItem, PreparationStatus } from '@/types'
import type { AccountReason } from './accountReason'

export function useAccountTaskHelpers(
  tasks: ComputedRef<AccountTask[]>,
  camoufox: ComputedRef<PreparationStatus | undefined>,
  now: Readonly<Ref<number>>,
  actionError: (error: unknown) => void,
  errorText: (error: ApiError) => string,
  setReason: (value: AccountReason) => void,
) {
  const { t, locale } = useI18n()

  function elapsedSince(start: number): string {
    return elapsedText(start, now.value, locale.value)
  }

  const { percent: camoufoxPercent, sizeText: camoufoxSize } = useDownloadProgress(
    () => camoufox.value,
  )

  function taskStatus(task: AccountTask): string {
    if (waitsForCamoufox(task, camoufox.value)) {
      if (!camoufoxSize.value) return t('accounts.downloadingBrowser')
      return camoufoxPercent.value === null
        ? camoufoxSize.value
        : `${camoufoxSize.value} · ${camoufoxPercent.value}%`
    }
    const step = task.items.length === 1 ? taskStep(task.items[0]!) : ''
    return [step, taskElapsed(task)].filter(Boolean).join(' · ')
  }

  // listedTasks 是任务列表显示的账户任务，刷新任务的进度显示在刷新全部按钮与账户行
  const listedTasks = computed(() => tasks.value.filter((task) => task.kind !== 'refresh'))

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
    setReason({
      title: item.label || t(taskTitles[task.kind]),
      kind: `${t(taskTitles[task.kind])} · ${t('accounts.taskFailed')}`,
      text: taskError(item),
    })
  }

  // showTaskNote 显示进行中的账户最近一次核对验证状态没有成功的原因与可以做的操作
  function showTaskNote(task: AccountTask, item: AccountTaskItem): void {
    setReason({
      title: item.label || t(taskTitles[task.kind]),
      kind: `${t(taskTitles[task.kind])} · ${t('accounts.verifyCheckFailed')}`,
      text: `${errorText(new ApiError(item.note ?? '', 0, ''))}\n\n${t('accounts.verifyCheckNext')}`,
    })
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
        tasks.value
          .filter((task) => task.kind === 'relogin' && waitsForCamoufox(task, camoufox.value))
          .map((task) => task.items[0]!.label),
      ),
  )

  const downloadingVerifications = computed(
    () =>
      new Set(
        tasks.value
          .filter((task) => task.kind === 'verify' && waitsForCamoufox(task, camoufox.value))
          .map((task) => task.items[0]!.label),
      ),
  )

  const reloggingAccounts = computed(
    () =>
      new Set(
        tasks.value
          .filter((task) => task.kind === 'relogin' && task.state === 'running')
          .map((task) => task.items[0]!.label),
      ),
  )

  const verifyingAccounts = computed(
    () =>
      new Set(
        tasks.value
          .filter((task) => task.kind === 'verify' && task.state === 'running')
          .map((task) => task.items[0]!.label),
      ),
  )

  return {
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
  }
}
