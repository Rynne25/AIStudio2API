import type { ComputedRef } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import type { Model } from '@/types'
import {
  localAttachment,
  revokeAttachmentURL,
  revokeTurnURLs,
  uploadAttachment,
} from './attachment'
import { hasCode, toolCodes, toolCompatible, type Tool } from './catalog'
import { failureText } from './request'
import { cloneData, newTurnID, originals, persistLocalMedia } from './session-helpers'
import type { PromptData, Part, RunSettings, Turn } from './types'
import type { ImageUpscale } from './upscale'
import type { ZeroStarter } from './zero-configs'
import type { WhenReadyFn } from './session-instance'

export interface TurnActionContext {
  session: {
    id: string | null
    title: string
    description: string
    temporary: boolean
    running: boolean
    turns: Turn[]
    draft: string
    attachments: Part[]
    settings: RunSettings
    promptTokens: number | null
  }
  currentModel: ComputedRef<Model | undefined>
  whenReady: WhenReadyFn
  run: () => Promise<void>
  stop: () => void
  scheduleSave: () => void
  scheduleTokens: (delay?: number) => void
  hasSystemInput: () => boolean
  promptTitle: () => string
  kept: () => { turns: Turn[] }
  countPrompt: (
    model: Model,
    source: Turn[],
    hasSystem: boolean,
    signal: AbortSignal,
  ) => Promise<{ count: number | null }>
  countAttachment: (part: Part) => Promise<void>
  setUndoNotice: (id: number) => void
}

export function createTurnActions(ctx: TurnActionContext) {
  const {
    session,
    currentModel,
    whenReady,
    run,
    stop,
    scheduleSave,
    scheduleTokens,
    hasSystemInput,
    promptTitle,
    kept,
    countPrompt,
    countAttachment,
    setUndoNotice,
  } = ctx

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
    setUndoNotice(notice.id)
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

  return {
    offerUndo,
    settle,
    amend,
    rerun,
    upscale,
    respond,
    editTurn,
    deleteTurn,
    branch,
    copyPrompt,
    applyStarter,
  }
}
