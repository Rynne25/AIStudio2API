import {
  computed,
  hasInjectionContext,
  inject,
  provide,
  ref,
  shallowReactive,
  shallowRef,
  watch,
  type InjectionKey,
} from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { keepPage } from '@/desktop'
import { useI18n } from '@/i18n'
import type { SavedPrompt } from '@/types'
import { markDeletedMedia, revokeTurnURLs } from './attachment'
import { answered, cloneData, defaultSettings, newTurnID, originals } from './session-helpers'
import { createSession, type WhenReadyFn } from './session-instance'
import type { CompareData, PaneData, PromptData } from './types'

export {
  defaultSettings,
  newTurnID,
  safetyCategories,
  safetyThresholds,
  startModel,
} from './session-helpers'
export { useInstructionPresets } from './session-presets'

export type Playground = ReturnType<typeof createSession> & {
  deletePrompt: () => Promise<void>
}

const main = createSession(whenReady, false, { compare: comparePane })

function comparePane(): CompareData | undefined {
  const right = panes[1]
  return (
    right && {
      settings: right.session.settings,
      turns: right.kept().turns,
      sync: syncInstructions.value,
    }
  )
}

// flush 在切换对话前立即保存页面对话与对比模式右侧窗格尚未写入的内容，生成中保存已收到的内容
function flush(): void {
  if (!panes.some((pane) => pane.pending())) return
  for (const pane of panes) pane.clearSave()
  void main.save()
}

function newChat(systemInstruction = ''): void {
  queued.value = undefined
  flush()
  leaveCompare()
  main.newChat(systemInstruction)
}

// open 读取对话库中的对话，读取完成且仍是最新选择时退出对比模式再换入该对话，对话带右侧窗格时恢复对比模式
async function open(
  id: string,
  loaded?: SavedPrompt<PromptData>,
): Promise<SavedPrompt<PromptData> | undefined> {
  queued.value = undefined
  if (main.session.id !== id) flush()
  const prompt = await main.open(id, loaded, () => {
    flush()
    leaveCompare()
  })
  const compare = prompt?.data.compare
  if (compare) {
    const pane = addPane({
      settings: { ...defaultSettings(undefined), ...compare.settings },
      turns: compare.turns,
    })
    pane.session.rawMode = main.session.rawMode
    syncInstructions.value = compare.sync
    void pane.refreshTokens()
  }
  return prompt
}

async function deletePrompt(): Promise<void> {
  const id = main.session.id
  leaveCompare()
  main.newChat()
  if (id !== null && (await main.cancelSave(id))) await api.deletePrompt(id)
}

function page(instance: ReturnType<typeof createSession>): Playground {
  return { ...instance, newChat, open, deletePrompt }
}

const primary = page(main)

const panes = shallowReactive<Playground[]>([primary])

const comparing = computed(() => panes.length > 1)

// 关闭桌面窗口时，生成、待写入、写入中或写入失败的对话与未发送的输入保留页面
keepPage(() =>
  panes.some(
    ({ session, pending, unsent }) =>
      pending() || session.saveState === 'saving' || session.saveState === 'error' || unsent(),
  ),
)

// syncInstructions 与官网一致表示对比模式两侧的系统指令同步，进入对比模式时开启
const syncInstructions = ref(false)

watch(
  () => panes.map((pane) => pane.session.settings.systemInstruction),
  (values, previous) => {
    if (!comparing.value || !syncInstructions.value) return
    const changed = values.findIndex((value, index) => value !== previous[index])
    const text = values[changed]
    if (text === undefined) return
    for (const pane of panes) pane.session.settings.systemInstruction = text
  },
)

// setSync 与官网一致切换系统指令同步并保存页面对话，开启时把 index 窗格的系统指令写入右侧窗格
function setSync(index: number, value: boolean): void {
  syncInstructions.value = value
  if (!main.session.temporary && (main.session.id !== null || main.session.turns.length > 0))
    main.scheduleSave()
  if (!value) return
  const text = panes[index]!.session.settings.systemInstruction
  for (const pane of panes.slice(1)) pane.session.settings.systemInstruction = text
}

// queued 是按下运行时模型目录或对话还没载入而等待执行的发送，停止或改动输入框时取消
const queued = shallowRef<() => void>()
// queuedNotice 是等待发送的提示，发送或取消后随之关闭
let queuedNotice = -1
watch(queued, (send) => {
  if (send === undefined) useConsole().closeNotice(queuedNotice)
})

// running 表示有窗格正在生成，或有发送在等模型目录
const running = computed(
  () => queued.value !== undefined || panes.some((pane) => pane.session.running),
)

const loaded = () => useConsole().models.value.length > 0 && !main.session.loading

// whenReady 在各窗格的模型可用时执行 send：模型目录或对话还没载入时等载入后执行，服务没有运行、没有账户或模型不在目录中时说明原因
// 没有账户时服务无法启动，状态同为 stopped，先说明没有账户
function whenReady(targets: Parameters<WhenReadyFn>[0], send: Parameters<WhenReadyFn>[1]): void {
  const { accounts, loading, notice, serviceState, showNotice } = useConsole()
  const { t } = useI18n()
  if (!loaded()) {
    const missing =
      !loading.accounts && accounts.value.length === 0
        ? 'pg.sendNoAccounts'
        : serviceState.value === 'stopped'
          ? 'pg.sendServiceStopped'
          : undefined
    if (missing === undefined) queued.value = () => whenReady(targets, send)
    showNotice(t(missing ?? 'pg.sendQueued'), missing === undefined ? 'info' : 'error')
    if (missing === undefined) queuedNotice = notice.id
    return
  }
  const missing = targets.find((pane) => pane.currentModel.value === undefined)
  if (missing === undefined) send()
  else
    showNotice(t('pg.sendModelMissing').replace('{model}', missing.session.settings.model), 'error')
}

watch(
  loaded,
  (value) => {
    const send = queued.value
    if (!value || send === undefined) return
    queued.value = undefined
    send()
  },
  // 页面在目录到达后才选定默认模型与地址中的模型，发送排在它们之后
  { flush: 'post' },
)
watch(
  () => [main.session.draft, main.session.attachments.length],
  () => (queued.value = undefined),
)

function addPane(data: PaneData): Playground {
  const pane = page(
    createSession(
      whenReady,
      true,
      {
        save: main.save,
        canSave: () =>
          !main.session.temporary && (main.session.id !== null || main.session.turns.length > 0),
        draft: () => ({ text: main.session.draft, attachments: main.session.attachments }),
      },
      data,
    ),
  )
  panes.push(pane)
  return pane
}

function enterCompare(): void {
  if (comparing.value) return
  const pane = addPane({
    settings: main.session.settings,
    turns: main.session.turns.map((turn) => ({ ...turn, id: newTurnID() })),
  })
  pane.session.promptTokens = main.session.promptTokens
  pane.session.systemTokens = main.session.systemTokens
  pane.session.rawMode = main.session.rawMode
  syncInstructions.value = true
  if (!main.session.temporary && (main.session.id !== null || main.session.turns.length > 0))
    void main.save()
}

function leaveCompare(): void {
  for (const pane of panes.splice(1)) pane.dispose()
}

// closePane 关闭一个窗格：关闭左侧时右侧的对话与运行设置成为页面对话
function closePane(index: number): void {
  const right = panes[1]!
  if (index === 0) {
    main.discard()
    right.discard()
    revokeTurnURLs(main.session.turns)
    Object.assign(main.session, {
      settings: right.session.settings,
      turns: answered(right.session.turns),
      promptTokens: right.session.promptTokens,
    })
    right.session.turns = []
  }
  leaveCompare()
  if (main.session.id !== null) void main.save()
}

function shareDraft(): void {
  for (const pane of panes.slice(1)) {
    pane.session.draft = main.session.draft
    pane.session.attachments = cloneData(main.session.attachments)
  }
}

function submitAll(): void {
  whenReady(panes, () => {
    shareDraft()
    for (const pane of panes) pane.submit()
  })
}

function appendAll(): void {
  shareDraft()
  for (const pane of panes) pane.append()
}

function stopAll(): void {
  queued.value = undefined
  for (const pane of panes) pane.stop()
}

// forgetImage 把打开的对话中模型生成的这张图片换成已删除标记
export function forgetImage(mediaId: string): void {
  for (const { session } of panes)
    for (const turn of [...session.turns, ...(originals.get(session.turns)?.turns ?? [])])
      if (turn.role === 'model' || turn.upscale !== undefined)
        for (const part of turn.parts)
          if (part.inlineData?.mediaId === mediaId) markDeletedMedia(part)
}

function toggleRaw(): void {
  const raw = !main.session.rawMode
  for (const pane of panes) pane.session.rawMode = raw
}

const playgroundKey: InjectionKey<Playground> = Symbol('playground')

export function providePlayground(instance: Playground): void {
  provide(playgroundKey, instance)
}

// usePlayground 返回所在窗格的对话与操作，窗格外为页面对话
export function usePlayground(): Playground {
  return hasInjectionContext() ? inject(playgroundKey, primary) : primary
}

export function useCompare() {
  return {
    panes,
    comparing,
    running,
    enterCompare,
    closePane,
    syncInstructions,
    setSync,
    submitAll,
    appendAll,
    stopAll,
    flush,
    toggleRaw,
  }
}
