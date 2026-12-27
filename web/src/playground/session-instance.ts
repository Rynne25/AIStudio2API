import { computed, effectScope, reactive, ref, toRaw, watch, type ComputedRef } from 'vue'
import { api, ApiError } from '@/api'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import { truncateCodePoints } from '@/text'
import type { Model, PromptInput, SavedPrompt } from '@/types'
import {
  localAttachment,
  revokeAttachmentURL,
  revokeTurnURLs,
  uploadAttachment,
} from './attachment'
import { Capability, hasCode, isAgent, toolCodes, toolCompatible, type Tool } from './catalog'
import { countVideoFrames } from './drive'
import { generate, protocolsFor } from './protocols'
import {
  agentFields,
  apiKey,
  apiPart,
  appendParts,
  buildRequest,
  contextTurns,
  continuation,
  countTokens,
  countTokensDetailed,
  failureText,
  hydratePart,
  hydrateRequestTurns,
  upscaleRequest,
  type TokenCountResult,
} from './request'
import {
  answered,
  attachmentCounts,
  cloneData,
  compatibleTools,
  defaultSettings,
  draftCountDelay,
  framedVideo,
  modelDefaults,
  models,
  newTurnID,
  originals,
  persistLocalMedia,
  rawInlineMarks,
  renewUploads,
  startSettings,
  uploadedVideo,
  type SaveState,
  type SessionLinks,
} from './session-helpers'
import { groundingTools } from './shell/preferences'
import { requestTitle } from './title'
import type { PaneData, Part, PromptData, RunSettings, Turn } from './types'
import type { ImageUpscale } from './upscale'
import type { ZeroStarter } from './zero-configs'

export type WhenReadyFn = (
  targets: readonly {
    session: { settings: { model: string } }
    currentModel: ComputedRef<Model | undefined>
  }[],
  send: () => void,
) => void

// createSession 创建一个对话实例，temporary 为真时不单独写入对话库
export function createSession(
  whenReady: WhenReadyFn,
  temporary = false,
  links: SessionLinks = {},
  initial?: PaneData,
) {
  const session = reactive({
    id: null as string | null,
    title: '',
    description: '',
    settings: initial ? cloneData(initial.settings) : defaultSettings(undefined),
    turns: initial ? cloneData(initial.turns) : ([] as Turn[]),
    draft: '',
    attachments: [] as Part[],
    running: false,
    started: 0,
    temporary,
    rawMode: false,
    promptTokens: null as number | null,
    draftTokens: 0,
    systemTokens: null as number | null,
    saveState: 'idle' as SaveState,
    loadError: '',
    loading: false,
  })

  let controller: AbortController | undefined
  const saveTimer = ref(0)
  // opened 是 open 装入的运行设置，换入它引起的设置变化不触发保存
  let opened: RunSettings | undefined
  let tokenController: AbortController | undefined
  // writing 是正在执行的写入请求，pendingSaves 按对话 ID 合并排队中的最新快照，persistedIds 记录已落盘到服务端的对话 ID
  let writing: Promise<unknown> = Promise.resolve()
  let draining = false
  let savingId: string | null = null
  const pendingSaves = new Map<string, PromptInput<PromptData>>()
  const persistedIds = new Set<string>()
  // staleTokens 表示最近一次保存写入时对话的 token 统计尚未返回，统计返回后再保存一次
  let staleTokens = false
  let draftController: AbortController | undefined
  let draftTimer = 0
  let tokenTimer = 0
  // opening 是对话读取的序号，每次丢弃读取时递增，读取返回时序号已变则丢弃结果
  let opening = 0
  // drafts 按对话 ID 保存离开对话时输入框中未发送的内容，新对话为空字符串；draftOwner 是输入框当前内容所属的对话
  const drafts = new Map<string, { draft: string; attachments: Part[] }>()
  let draftOwner = ''
  // undoNotice 是撤销删除消息的提示，离开对话时关闭
  let undoNotice = -1
  // lastRun 是对话末尾模型轮次那次运行的输入与输出 token 数，取自生成用量或整段统计的逐轮明细
  const lastRun = ref<{ id: string; input: number; output: number } | null>(null)
  const scope = effectScope(true)

  const currentModel = scope.run(() =>
    computed(() => models().find((model) => model.id === session.settings.model)),
  )!

  const draftSource = () =>
    links.draft ? links.draft() : { text: session.draft, attachments: session.attachments }

  // usage 是标题栏显示的 token 用量：总数为对话、输入框文本与输入框附件之和；输入框为空且末尾是模型轮次时，输入与输出取那次运行，否则全部记为下一次运行的输入
  const usage = scope.run(() =>
    computed(() => {
      const pending =
        session.draftTokens +
        draftSource().attachments.reduce((sum, part) => sum + (part.tokenCount ?? 0), 0)
      const total = (session.promptTokens ?? 0) + pending
      const last = session.turns.at(-1)
      const run =
        pending === 0 && last !== undefined && lastRun.value?.id === last.id ? lastRun.value : null
      return {
        total,
        input: run ? run.input : total,
        output: run ? run.output : 0,
        cached: run ? (last?.cachedTokens ?? 0) : 0,
      }
    }),
  )!

  // switchDraft 把输入框未发送的内容留给原对话，换入 id 对话上次留下的内容
  function switchDraft(id: string): void {
    if (draftOwner === id) return
    const { draft, attachments } = session
    if (draft.trim() !== '' || attachments.length > 0)
      drafts.set(draftOwner, { draft, attachments })
    Object.assign(session, drafts.get(id) ?? { draft: '', attachments: [] })
    drafts.delete(id)
    draftOwner = id
  }

  function newChat(systemInstruction = ''): void {
    cancelOpen()
    discard()
    revokeTurnURLs(session.turns)
    if (draftOwner === '') {
      for (const part of session.attachments) revokeAttachmentURL(part)
      Object.assign(session, { draft: '', attachments: [] })
    } else switchDraft('')
    Object.assign(session, {
      id: null,
      title: '',
      description: '',
      settings: startSettings(systemInstruction),
      turns: [],
      running: false,
      promptTokens: null,
      draftTokens: 0,
      systemTokens: null,
      saveState: 'idle',
      loadError: '',
      rawMode: false,
    })
    lastRun.value = null
    if (systemInstruction.trim() !== '') scheduleTokens()
  }

  function ensureModel(): void {
    if (session.settings.model === '' && models().length > 0)
      session.settings = startSettings(session.settings.systemInstruction)
  }

  function selectModel(id: string): void {
    const model = models().find((item) => item.id === id)
    Object.assign(session.settings, modelDefaults(model))
    // 空白对话重新取上次开启的搜索与地图工具，原模型不能开启的随新模型打开
    const blank = session.turns.length === 0 && !isAgent(model)
    session.settings.tools = compatibleTools(model, [
      ...session.settings.tools,
      ...(blank ? groundingTools.value : []),
    ])
    const protocols = protocolsFor(model)
    if (!protocols.some((item) => item.value === session.settings.protocol))
      session.settings.protocol = protocols[0]!.value
  }

  // open 从对话库读取指定对话，返回读取结果（已显示、读取期间切换或失败时返回 undefined）：
  // - loaded 可传入预读内容；replacing 在确认仍为最新选择且替换当前对话前调用，在此之前当前对话照常生成与保存
  // - 读取失败时重置为空白对话并记录 loadError
  async function open(
    id: string,
    loaded?: SavedPrompt<PromptData>,
    replacing?: () => void,
  ): Promise<SavedPrompt<PromptData> | undefined> {
    if (session.id === id) {
      cancelOpen()
      switchDraft(id)
      return undefined
    }
    cancelOpen()
    switchDraft(id)
    const current = opening
    session.loading = true
    session.loadError = ''
    try {
      const prompt = loaded ?? (await api.prompt<PromptData>(id))
      if (current !== opening) return undefined
      replacing?.()
      if (!Array.isArray(prompt.data?.turns)) {
        newChat()
        session.loadError = 'not_chat'
        return undefined
      }
      discard()
      revokeTurnURLs(session.turns)
      Object.assign(session, {
        id,
        title: prompt.title,
        description: prompt.description,
        settings: { ...defaultSettings(undefined), ...prompt.data.settings },
        turns: rawInlineMarks(prompt.data.turns),
        running: false,
        temporary: false,
        promptTokens: null,
        draftTokens: 0,
        systemTokens: null,
        saveState: 'saved',
      })
      lastRun.value = null
      opened = session.settings
      persistedIds.add(id)
      // 打开对话后在下一个任务统计 token，构造整段对话的请求不并入渲染对话的任务
      scheduleTokens()
      return prompt
    } catch (error) {
      if (current !== opening) return undefined
      replacing?.()
      newChat()
      session.loadError =
        error instanceof ApiError && error.status === 404 ? 'not_found' : useI18n().errorText(error)
      return undefined
    } finally {
      if (current === opening) session.loading = false
    }
  }

  // cancelOpen 丢弃进行中的对话读取，读取结果返回后不再写入对话
  function cancelOpen(): void {
    opening++
    session.loading = false
  }

  function promptTitle(): string {
    const first = session.turns.find((turn) => turn.role === 'user')
    const text =
      first?.parts
        .find((part) => part.text)
        ?.text?.trim()
        .split('\n')[0] ?? ''
    return truncateCodePoints(text, 60, '…')
  }

  function clearSave(): void {
    window.clearTimeout(saveTimer.value)
    saveTimer.value = 0
  }

  // kept 返回要保存的轮次与 token 数：重新运行的回答没有生成完时为原来的对话
  function kept(): { turns: Turn[]; tokens: number | null } {
    const { turns, promptTokens: tokens } = session
    const original = originals.get(turns)
    return original?.finished === false ? original : { turns, tokens }
  }

  // save 将对话连同对比模式右侧窗格写入对话库（右侧窗格委托主对话保存，临时对话跳过）
  // 写入按序排队，仅由最后一次写入向仍在显示的同一对话回写 saveState
  async function save(): Promise<void> {
    clearSave()
    if (links.save) return links.save()
    if (
      session.temporary ||
      (session.id === null &&
        session.turns.length === 0 &&
        session.settings.systemInstruction.trim() === '')
    )
      return
    session.id ??= newTurnID()
    const id = session.id
    if (draftOwner === '') draftOwner = id
    const compare = links.compare?.()
    const { tokens, ...whole } = kept()
    const turns = answered(whole.turns)
    const prompt: PromptInput<PromptData> = {
      title: session.title,
      model: session.settings.model,
      description: session.description,
      turns: turns.length,
      ...(tokens !== null && { tokens }),
      data: cloneData({
        settings: session.settings,
        turns,
        ...(compare && { compare: { ...compare, turns: answered(compare.turns) } }),
      }),
    }
    staleTokens = tokenTimer !== 0 || tokenController !== undefined
    pendingSaves.set(id, prompt)
    session.saveState = 'saving'
    if (draining) {
      await writing
      return
    }
    draining = true
    writing = (async () => {
      try {
        while (pendingSaves.size > 0) {
          const entry = pendingSaves.entries().next().value
          if (!entry) break
          const [nextId, nextPrompt] = entry
          pendingSaves.delete(nextId)
          savingId = nextId
          try {
            const live = session.id === nextId
            await persistLocalMedia(nextPrompt.data.turns, live ? kept().turns : undefined)
            if (nextPrompt.data.compare)
              await persistLocalMedia(
                nextPrompt.data.compare.turns,
                live ? links.compare?.()?.turns : undefined,
              )
            await api.savePrompt<PromptData>(nextId, nextPrompt)
            persistedIds.add(nextId)
            if (!pendingSaves.has(nextId) && session.id === nextId) session.saveState = 'saved'
          } catch {
            if (!pendingSaves.has(nextId) && session.id === nextId) session.saveState = 'error'
          } finally {
            savingId = null
          }
        }
      } finally {
        draining = false
      }
    })()
    await writing
  }

  // cancelSave 丢弃指定对话尚未发出的保存并等待该对话在途写入结束，返回该对话是否已在服务端存在
  async function cancelSave(id: string): Promise<boolean> {
    drafts.delete(id)
    pendingSaves.delete(id)
    if (savingId === id) await writing
    const existed = persistedIds.has(id)
    persistedIds.delete(id)
    return existed
  }

  // scheduleSave 在对话变化后合并保存，生成中到时的保存由生成结束时的保存代替
  function scheduleSave(): void {
    if (session.saveState === 'saved') session.saveState = 'idle'
    clearSave()
    saveTimer.value = window.setTimeout(() => {
      saveTimer.value = 0
      if (!session.running) void save()
    }, 600)
  }

  function pending(): boolean {
    return saveTimer.value !== 0 || session.running
  }

  // unsent 表示有对话的输入框留有未发送的内容
  function unsent(): boolean {
    return session.draft.trim() !== '' || session.attachments.length > 0 || drafts.size > 0
  }

  // discard 在离开对话前停止生成与统计，重新运行没有生成完时换回原来的对话
  function discard(): void {
    settle(originals.get(session.turns)?.finished === false)
    useConsole().closeNotice(undoNotice)
    clearSave()
    staleTokens = false
    window.clearTimeout(tokenTimer)
    window.clearTimeout(draftTimer)
    tokenTimer = draftTimer = 0
    tokenController?.abort()
    draftController?.abort()
    tokenController = draftController = undefined
    controller?.abort()
  }

  function hasSystemInput(): boolean {
    return (
      session.settings.systemInstruction.trim() !== '' &&
      hasCode(currentModel.value, Capability.SystemInstruction)
    )
  }

  // countPrompt 与官网一致统计若干轮次与系统指令的输入 token：已按抽帧计数的视频取其 token 数，其余内容用 countTokens 统计，turns 为实际统计的轮次
  async function countPrompt(
    model: Model,
    source: Turn[],
    hasSystem: boolean,
    signal: AbortSignal,
  ) {
    source = contextTurns(source)
    const framed = source.flatMap((turn) => turn.parts.filter(framedVideo))
    const turns = source
      .map((turn) => ({ ...turn, parts: turn.parts.filter((part) => !framedVideo(part)) }))
      .filter((turn) => turn.parts.length > 0)
    const counted: TokenCountResult =
      turns.length === 0 && !hasSystem
        ? { totalTokens: 0 }
        : await countTokensDetailed(
            model.id,
            apiKey(),
            buildRequest(session.settings, model, await hydrateRequestTurns(turns, signal)),
            signal,
          )
    const count = framed.reduce((sum, part) => sum + part.tokenCount!, counted.totalTokens)
    return { count, counted, turns }
  }

  // refreshTokens 统计当前对话与系统指令的输入 token，系统指令与末尾模型轮次的 token 取统计的逐轮明细；统计返回前有保存写入时，返回后再保存一次
  async function refreshTokens(prehydrated?: Turn[]): Promise<void> {
    window.clearTimeout(tokenTimer)
    tokenTimer = 0
    tokenController?.abort()
    tokenController = undefined
    const model = currentModel.value
    const hasSystem = hasSystemInput()
    if (!hasSystem) session.systemTokens = null
    if (model === undefined || (session.turns.length === 0 && !hasSystem)) {
      session.promptTokens = null
      return
    }
    const counter = new AbortController()
    tokenController = counter
    try {
      const { count, counted, turns } = await countPrompt(
        model,
        prehydrated ?? session.turns,
        hasSystem,
        counter.signal,
      )
      if (tokenController !== counter) return
      tokenController = undefined
      session.promptTokens = count
      session.systemTokens = hasSystem ? (counted.systemTokens ?? null) : null
      const last = session.turns.at(-1)
      // tail 是末尾模型轮次正文的 token 数，CountTokens 不给逐轮明细时取该轮生成用量中思考以外的部分
      const tail =
        counted.contentTokens?.at(-1) ??
        (last?.tokens === undefined ? undefined : last.tokens - (last.thoughtTokens ?? 0))
      if (last?.role === 'model' && turns.at(-1)?.id === last.id && tail !== undefined)
        lastRun.value = { id: last.id, input: count - tail, output: last.tokens ?? tail }
      else if (last?.role !== 'model') lastRun.value = null
      if (staleTokens) scheduleSave()
    } catch {
      // 统计失败时保留上一次的数字
      if (tokenController === counter) tokenController = undefined
    }
  }

  // scheduleTokens 在 delay 毫秒后重新统计对话与系统指令，到时前的多次调用合并为一次
  function scheduleTokens(delay = 0): void {
    window.clearTimeout(tokenTimer)
    tokenTimer = window.setTimeout(() => {
      tokenTimer = 0
      if (!session.running) void refreshTokens()
    }, delay)
  }

  // scheduleDraftTokens 与官网一致：输入框文本停止变化 500 ms 后只统计输入框文本，文本清空时立即归零
  function scheduleDraftTokens(): void {
    window.clearTimeout(draftTimer)
    draftTimer = 0
    draftController?.abort()
    draftController = undefined
    const text = draftSource().text
    const model = currentModel.value
    if (text.trim() === '' || model === undefined) {
      session.draftTokens = 0
      return
    }
    draftTimer = window.setTimeout(async () => {
      draftTimer = 0
      const counter = new AbortController()
      draftController = counter
      try {
        const count = await countTokens(
          model.id,
          apiKey(),
          { contents: [{ role: 'user', parts: [{ text }] }], generationConfig: {} },
          counter.signal,
        )
        if (draftController === counter) session.draftTokens = count
      } catch {
        // 统计失败时保留上一次的数字
      }
    }, draftCountDelay)
  }

  // countAttachment 与官网一致：附件加入时单独统计它的 token 数，写入片段的 tokenCount；已上传 Drive 的视频按视频设置抽帧计数
  async function countAttachment(part: Part): Promise<void> {
    const model = currentModel.value
    if (model === undefined) return
    const request = {}
    attachmentCounts.set(toRaw(part), request)
    try {
      if (uploadedVideo(part)) {
        await renewUploads([{ id: '', role: 'user', parts: [part], created: 0 }])
      }
      const count = uploadedVideo(part)
        ? await countVideoFrames(model.id, part.fileData!.fileUri, part.videoMetadata)
        : await countTokens(
            model.id,
            apiKey(),
            {
              contents: [{ role: 'user', parts: [apiPart(await hydratePart(part))] }],
              generationConfig: {},
            },
            new AbortController().signal,
          )
      if (attachmentCounts.get(toRaw(part)) === request) part.tokenCount = count
    } catch {
      // 统计失败时附件不显示 token 数
    }
  }

  function append(): boolean {
    const text = session.draft.trim()
    if (text === '' && session.attachments.length === 0) return false
    const parts: Part[] = [...session.attachments]
    if (text !== '') parts.push({ text: session.draft })
    session.turns.push({ id: newTurnID(), role: 'user', parts, created: Date.now() })
    session.draft = ''
    session.attachments = []
    settle(false)
    scheduleSave()
    return true
  }

  function submit(): void {
    whenReady([{ session, currentModel }], () => {
      if (append() || session.turns.at(-1)?.role === 'user') void run()
    })
  }

  async function run(): Promise<void> {
    const model = currentModel.value
    if (model === undefined || session.running) return
    const target = session.turns.at(-1)
    const upscale = target?.upscale
    // protocol 是本次请求的协议，提高分辨率以 Gemini 接口的图片任务发出
    const protocol = upscale ? 'gemini' : session.settings.protocol
    const input = upscale
      ? { previous: undefined, turns: [target!] }
      : continuation(protocol, contextTurns(session.turns))
    // sent 是本次发送的轮次，不含随后加入的模型轮次
    const sent = [...input.turns]
    const turn = reactive<Turn>({
      id: newTurnID(),
      role: 'model',
      parts: [],
      created: Date.now(),
      ...(session.settings.tools.includes('code_execution') && { agent: true }),
    })
    // owner 是本次生成所属对话的轮次，打开其他对话或开始新对话时被整体替换
    const owner = session.turns
    owner.push(turn)
    session.running = true
    session.started = performance.now()
    const active = new AbortController()
    controller = active
    const signal = active.signal
    let failed = false
    if (originals.has(owner)) offerUndo('pg.laterTurnsRemoved', 'success')
    if (session.id === null && !session.temporary) void save()
    try {
      const lastUser =
        protocol === 'openai-images'
          ? [...sent].reverse().find((item) => item.role === 'user')
          : undefined
      const toSend = lastUser ? [lastUser] : sent
      await renewUploads(toSend, signal)
      const hydrated = await hydrateRequestTurns(toSend, signal)
      if (controller !== active || signal.aborted || session.turns !== owner) return
      void refreshTokens(
        input.previous === undefined && !lastUser && !upscale ? hydrated : undefined,
      )
      await generate({
        protocol,
        stream: session.settings.stream,
        model,
        modelID: model.id,
        apiKey: apiKey(),
        request: upscale
          ? upscaleRequest(hydrated, upscale)
          : buildRequest(session.settings, model, hydrated),
        images: {
          count: session.settings.imageCount,
          size: session.settings.openAISize,
          quality: session.settings.imageQuality,
        },
        agent: agentFields(session.settings, model),
        previous: input.previous,
        signal,
        onUpdate: (update) => {
          const elapsed = Math.round(performance.now() - session.started)
          if (update.parts.length > 0) {
            if (turn.latency === undefined) {
              turn.latency = elapsed
              turn.outputChunks = 1
              if (update.parts.some((part) => part.thought)) turn.reasoningChunks = 1
              if (update.tokens !== undefined) {
                turn.firstOutputTokens = update.tokens
              }
            } else {
              const gap = elapsed - (turn.lastOutput ?? turn.latency)
              if (gap >= 1) {
                turn.outputChunks = (turn.outputChunks ?? 1) + 1
                if (gap > (turn.maxChunkGap ?? 0)) turn.maxChunkGap = gap
              }
              if (
                update.parts.some((part) => part.thought) &&
                (gap >= 1 || !turn.reasoningChunks)
              ) {
                turn.reasoningChunks = (turn.reasoningChunks ?? 0) + 1
              }
            }
            turn.lastOutput = elapsed
          }
          if (
            turn.thinking === undefined &&
            turn.parts.some((part) => part.thought) &&
            update.parts.some(
              (part) => !part.thought && !(part.text === '' && part.thoughtSignature),
            )
          )
            turn.thinking = elapsed
          appendParts(turn.parts, update.parts)
          if (update.interactionId) turn.interactionId = update.interactionId
          if (update.environmentId)
            Object.assign(session.settings.environment, {
              type: 'existing',
              id: update.environmentId,
              produced: update.environmentId,
            })
          if (update.finishReason) turn.finishReason = update.finishReason
          if (update.tokens !== undefined) turn.tokens = update.tokens
          if (update.thoughtTokens !== undefined) turn.thoughtTokens = update.thoughtTokens
          if (update.cachedTokens !== undefined) turn.cachedTokens = update.cachedTokens
          if (update.promptTokens !== undefined) {
            tokenController?.abort()
            tokenController = undefined
            session.promptTokens = update.promptTokens + (turn.tokens ?? 0)
            lastRun.value = { id: turn.id, input: update.promptTokens, output: turn.tokens ?? 0 }
          }
          if (update.sources) turn.sources = update.sources
          if (update.supports) turn.supports = update.supports
          if (update.searchQueries) turn.searchQueries = update.searchQueries
        },
      })
    } catch (error) {
      if (!signal.aborted) {
        failed = true
        turn.error = failureText(error, useI18n().t('pg.chatUnreachable'))
        if (!originals.has(owner))
          useConsole().showNotice(useI18n().t('pg.generateFailed'), 'error')
      }
    } finally {
      turn.duration = Math.round(performance.now() - session.started)
      if (turn.thinking === undefined && turn.parts.some((part) => part.thought))
        turn.thinking = turn.duration
      const index = session.turns.indexOf(turn)
      if (
        index !== -1 &&
        turn.parts.length === 0 &&
        turn.error === undefined &&
        turn.finishReason === undefined
      )
        session.turns.splice(index, 1)
      const original = originals.get(owner)
      if (original && (failed || signal.aborted || !owner.includes(turn)))
        offerUndo('pg.rerunUnfinished', failed ? 'error' : 'info')
      else if (original?.notice) original.finished = true
      else if (original) settle(false)
      if (controller === active) {
        session.running = false
        controller = undefined
      }
      if (!links.save && session.title === '' && session.turns.includes(turn))
        void generateTitle(model.id)
      if (session.turns === owner) void save()
    }
  }

  // generateTitle 与官网一样在对话未命名时以最后一轮用户文本与模型回答生成标题，失败时保持未命名
  async function generateTitle(model: string): Promise<void> {
    const turns = session.turns
    const text = (role: Turn['role']) =>
      turns
        .filter((turn) => turn.role === role)
        .at(-1)
        ?.parts.filter((part) => part.text && !part.thought)
        .map((part) => part.text)
        .join('') ?? ''
    const title = await requestTitle(model, text('user'), text('model'), () => ({
      owner: session.turns,
      title: session.title,
    }))
    if (title === '') return
    session.title = title
    scheduleSave()
  }

  function stop(): void {
    controller?.abort()
    tokenController?.abort()
    tokenController = undefined
  }

  // offerUndo 提示可以撤销重新运行，没有生成完时提示保留到用户处理；生成中提示消失后仍可撤销，没有生成完时再次提示
  function offerUndo(
    key: 'pg.laterTurnsRemoved' | 'pg.rerunUnfinished',
    tone: 'success' | 'info' | 'error',
  ): void {
    const { turns } = session
    const { notice, showNotice, closeNotice } = useConsole()
    const original = originals.get(turns)!
    closeNotice(original.notice)
    const removed = original.turns.filter((turn) => !turns.includes(turn))
    // 只移除一轮的回答时，生成中不提示
    if (key === 'pg.laterTurnsRemoved' && !removed.some((turn) => turn.role === 'user')) return
    showNotice(useI18n().t(key).replace('{count}', String(removed.length)), tone, {
      keep: key === 'pg.rerunUnfinished',
      undo: () => {
        stop()
        settle(true)
        scheduleSave()
        scheduleTokens()
      },
      done: (closing) => {
        original.notice = 0
        if (closing || session.running || originals.get(turns) !== original) return
        settle(false)
        if (!original.finished) scheduleSave()
      },
    })
    original.notice = notice.id
  }

  // settle 结束重新运行的撤销：restore 为真时换回原来的整份对话，否则以页面上的轮次为准
  function settle(restore: boolean): void {
    const { turns } = session
    const original = originals.get(turns)
    if (original === undefined) return
    originals.delete(turns)
    useConsole().closeNotice(original.notice)
    const left = restore ? turns.splice(0, turns.length, ...original.turns) : original.turns
    revokeTurnURLs(left.filter((turn) => !turns.includes(turn)))
    if (restore) session.promptTokens = original.tokens
  }

  // amend 把一次改动同时作用到页面上的轮次与重新运行之前的轮次，change 返回这份轮次有没有变化
  function amend(change: (turns: Turn[]) => boolean): void {
    change(session.turns)
    const original = originals.get(session.turns)
    if (original !== undefined && change(original.turns)) original.tokens = null
    scheduleSave()
    scheduleTokens()
  }

  // rerun 重新生成一轮的回答，随之移除的轮次可以撤销
  function rerun(index: number): void {
    const turn = session.turns[index]!
    whenReady([{ session, currentModel }], () => {
      const { turns } = session
      if (session.running || !turns.includes(turn)) return
      const at = turns.indexOf(turn) + (turn.role === 'model' ? 0 : 1)
      const source = turns[at - 1]
      if (source?.upscale && source.parts.some((part) => part.deletedMedia !== undefined)) {
        const { t } = useI18n()
        useConsole().showNotice(t('pg.upscaleSourceDeleted'), 'error')
        return
      }
      if (originals.get(turns)?.finished) settle(false)
      const whole = { turns: [...turns], tokens: session.promptTokens, notice: 0, finished: false }
      const removed = turns.splice(at)
      const worth = removed.some((item) => item.role === 'user' || item.parts.length > 0)
      // 上一次没有生成完时，原来的对话仍是最初的那份
      if (worth && !originals.has(turns)) originals.set(turns, whole)
      else revokeTurnURLs(removed.filter((item) => !originals.get(turns)?.turns.includes(item)))
      void run()
    })
  }

  // upscale 以只含原图的一轮请求提高图片分辨率，输入框内容不变
  function upscale(part: Part, size: ImageUpscale): void {
    whenReady([{ session, currentModel }], () => {
      if (session.running) return
      settle(false)
      const { thoughtSignature: _signature, ...image } = cloneData(part)
      session.turns.push({
        id: newTurnID(),
        role: 'user',
        parts: [image],
        created: Date.now(),
        upscale: size,
      })
      void run()
    })
  }

  // respond 以用户填写的函数响应继续生成：响应为 JSON 对象时原样发送，否则作为 result 字段发送
  function respond(call: NonNullable<Part['functionCall']>, text: string): void {
    let response: Record<string, unknown>
    try {
      const value: unknown = JSON.parse(text)
      response =
        typeof value === 'object' && value !== null && !Array.isArray(value)
          ? (value as Record<string, unknown>)
          : { result: value }
    } catch {
      response = { result: text }
    }
    settle(false)
    session.turns.push({
      id: newTurnID(),
      role: 'user',
      parts: [
        { functionResponse: { name: call.name, response, ...(call.id ? { id: call.id } : {}) } },
      ],
      created: Date.now(),
    })
    whenReady([{ session, currentModel }], () => void run())
  }

  // forgetInteractions 去掉 turn 与其后各模型轮的交互 ID 与缓存命中数：这些交互的上游上下文含有被修改的轮次，之后不从它们续接；turns 中没有 turn 时返回假
  function forgetInteractions(turns: Turn[], turn: Turn): boolean {
    if (!turns.includes(turn)) return false
    for (const item of turns.slice(turns.indexOf(turn))) {
      delete item.interactionId
      delete item.cachedTokens
    }
    return true
  }

  // editTurn 用新文本替换某一轮的正文：新文本放在首个正文片段的位置，其他片段保持原有顺序；文本有变化时其后的交互不再用于续接，模型轮次的生成用量失效，重新统计 token
  function editTurn(index: number, text: string): void {
    const turn = session.turns[index]!
    const body = (part: Part) => part.text !== undefined && !part.thought
    const current = turn.parts
      .filter(body)
      .map((part) => part.text)
      .join('')
    const first = turn.parts.findIndex(body)
    turn.parts = turn.parts.flatMap((part, at) =>
      !body(part) ? [part] : at === first && text !== '' ? [{ text }] : [],
    )
    if (first === -1 && text !== '') turn.parts.push({ text })
    if (text === current) return scheduleSave()
    delete turn.tokens
    delete turn.thoughtTokens
    amend((turns) => forgetInteractions(turns, turn))
  }

  function deleteTurn(index: number): void {
    const turn = session.turns[index]!
    const before = session.turns.slice(0, index)
    const added = !kept().turns.includes(turn)
    amend((turns) => forgetInteractions(turns, turn) && turns.splice(index, 1).length > 0)
    // 没有生成完的新回答不在原来的对话中，删除后仍以撤销重新运行还原
    if (added) return revokeTurnURLs([turn])
    const { notice, showNotice } = useConsole()
    showNotice(useI18n().t('pg.turnDeleted'), 'success', {
      // 放回到它前面的轮次都还在的那份对话
      undo: () =>
        amend((turns) => {
          const fits = before.every((item) => turns.includes(item))
          if (fits) turns.splice(index, 0, turn)
          return fits
        }),
      done: () => revokeTurnURLs([turn]),
    })
    undoNotice = notice.id
  }

  // branch 以当前对话前 index+1 轮与运行设置创建新对话并返回 ID
  // 包含全部轮次时复用当前 promptTokens，否则重算这些轮次与系统指令的输入 token（失败则省略）
  async function branch(
    index: number,
    titleKey: 'pg.branchOf' | 'pg.copyOf' = 'pg.branchOf',
  ): Promise<string> {
    const id = newTurnID()
    const turns = session.turns.slice(0, index + 1)
    const model = currentModel.value
    const prompt = {
      title: useI18n()
        .t(titleKey)
        .replace('{title}', session.title || promptTitle()),
      model: session.settings.model,
      description: session.description,
      turns: index + 1,
      data: cloneData({ settings: session.settings, turns }),
    }
    const tokens =
      index === session.turns.length - 1
        ? session.promptTokens
        : model === undefined
          ? null
          : await countPrompt(model, turns, hasSystemInput(), new AbortController().signal).then(
              (result) => result.count,
              () => null,
            )
    await persistLocalMedia(prompt.data.turns)
    await api.savePrompt<PromptData>(id, { ...prompt, ...(tokens !== null && { tokens }) })
    return id
  }

  async function copyPrompt(): Promise<string> {
    return branch(session.turns.length - 1, 'pg.copyOf')
  }

  // applyStarter 按官网空态示例填写输入框：提示词、参考图片与搜索、代码执行开关，模型支持时思考档位设为 HIGH
  async function applyStarter(item: ZeroStarter): Promise<void> {
    const model = currentModel.value
    if (model?.thinking_levels?.includes('HIGH')) session.settings.thinkingLevel = 'HIGH'
    const enable = (tool: Tool) => {
      if (hasCode(model, toolCodes[tool]) && toolCompatible(model, tool, session.settings.tools))
        session.settings.tools = [...new Set([...session.settings.tools, tool])]
    }
    if (item.search) enable('google_search')
    if (item.codeExecution) enable('code_execution')
    session.draft = item.prompt
    for (const part of session.attachments) revokeAttachmentURL(part)
    session.attachments = []
    try {
      for (const url of item.images ?? []) {
        const response = await fetch(url)
        if (!response.ok) throw new Error(`${response.status} ${url}`)
        const blob = await response.blob()
        const mimeType = blob.type || 'image/png'
        session.attachments.push(
          session.temporary
            ? localAttachment(blob, mimeType)
            : await uploadAttachment(blob, mimeType),
        )
        void countAttachment(session.attachments.at(-1)!)
      }
    } catch (error) {
      const failed = useI18n().t('pg.sampleImageFailed')
      useConsole().showNotice(failureText(error, failed, failed), 'error')
    }
  }

  function rename(title: string, description: string): void {
    session.title = title.trim()
    session.description = description.trim()
    scheduleSave()
  }

  function dispose(): void {
    discard()
    revokeTurnURLs(session.turns)
    session.turns = []
    for (const part of session.attachments) revokeAttachmentURL(part)
    scope.stop()
  }

  scope.run(() => {
    watch(
      () => [session.settings, session.temporary] as const,
      ([settings], [previous]) => {
        if (settings !== previous && settings === opened) return
        if (
          (session.id !== null || session.turns.length > 0 || links.canSave?.()) &&
          !session.running
        )
          scheduleSave()
      },
      { deep: true },
    )
    watch(
      () => currentModel.value?.id,
      () => {
        scheduleTokens()
        scheduleDraftTokens()
      },
      { immediate: true },
    )
    watch(() => draftSource().text, scheduleDraftTokens)
    watch(
      () => [session.settings, session.settings.systemInstruction] as const,
      ([settings], [previous]) => {
        if (settings === previous) scheduleTokens(draftCountDelay)
      },
    )
  })

  return {
    session,
    currentModel,
    usage,
    newChat,
    ensureModel,
    selectModel,
    open,
    append,
    submit,
    run,
    stop,
    rerun,
    upscale,
    respond,
    editTurn,
    deleteTurn,
    branch,
    copyPrompt,
    applyStarter,
    rename,
    save,
    cancelSave,
    scheduleSave,
    clearSave,
    pending,
    kept,
    discard,
    unsent,
    refreshTokens,
    countAttachment,
    dispose,
  }
}
