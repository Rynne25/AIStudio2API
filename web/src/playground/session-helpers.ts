import { markRaw, toRaw } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import type { Model } from '@/types'
import {
  copyAttachmentBlob,
  hasCachedAttachmentBlob,
  hasSameAttachmentBlob,
  loadAttachmentBlob,
  revokeAttachmentURL,
} from './attachment'
import {
  agentTools,
  Capability,
  defaultChatModel,
  defaultOn,
  hasCode,
  isAgent,
  isChatModel,
  toolCodes,
  toolCompatible,
  type Tool,
} from './catalog'
import { driveFileExists, uploadDriveFile } from './drive'
import { groundingTools, lastChatModel } from './shell/preferences'
import type { CompareData, Part, RunSettings, SafetyCategory, SafetyThreshold, Turn } from './types'

// safetyCategories 是官网安全设置对话框的类别顺序
export const safetyCategories: SafetyCategory[] = [
  'HARM_CATEGORY_HARASSMENT',
  'HARM_CATEGORY_HATE_SPEECH',
  'HARM_CATEGORY_SEXUALLY_EXPLICIT',
  'HARM_CATEGORY_DANGEROUS_CONTENT',
]

// safetyThresholds 是安全设置滑块从关闭到最严格的五档
export const safetyThresholds: SafetyThreshold[] = [
  'OFF',
  'BLOCK_NONE',
  'BLOCK_ONLY_HIGH',
  'BLOCK_MEDIUM_AND_ABOVE',
  'BLOCK_LOW_AND_ABOVE',
]

// researchDefaults 是 Deep Research 的思考摘要、可视化与协作规划默认值，与官网一样取模型目录 field 82 默认开启的能力码
function researchDefaults(model: Model | undefined) {
  return {
    thinkingSummaries: defaultOn(model, Capability.ThinkingSummaries),
    visualization: defaultOn(model, Capability.Visualization),
    collaborativePlanning: defaultOn(model, Capability.CollaborativePlanning),
  }
}

// modelDefaults 返回随模型变化的运行设置默认值，官网面板隐藏的采样参数默认不发送，agent 打开官网默认的工具
export function modelDefaults(model: Model | undefined): Partial<RunSettings> {
  return {
    ...(isAgent(model) && { tools: agentTools(model!) }),
    model: model?.id ?? '',
    temperature: hasCode(model, Capability.Temperature) ? (model?.temperature ?? null) : null,
    topP: hasCode(model, Capability.TopP) ? (model?.top_p ?? null) : null,
    topK: hasCode(model, Capability.TopK) ? (model?.top_k ?? null) : null,
    maxOutputTokens: model?.output_token_limit ?? null,
    thinkingLevel: model?.default_thinking_level ?? null,
    thinkingBudget: -1,
    aspectRatio: '',
    imageSize: defaultImageSize(model),
    imageBackground: '',
    videoAspectRatio: '',
    videoDuration: null,
    videoResolution: model?.capability_options?.video_output_resolutions?.[0] ?? '',
    videoTask: '',
    ...researchDefaults(model),
  }
}

// defaultImageSize 与官网一致：模型可选分辨率中有 1K 时默认 1K，否则为第一项
function defaultImageSize(model: Model | undefined): string {
  const sizes = model?.capability_options?.image_output_resolutions ?? []
  return sizes.includes('1K') ? '1K' : (sizes[0] ?? '')
}

// defaultSettings 返回新对话的运行设置：模型默认参数、安全设置全部关闭，agent 之外的模型工具全部关闭
export function defaultSettings(model: Model | undefined): RunSettings {
  return {
    model: '',
    protocol: 'gemini',
    stream: true,
    systemInstruction: '',
    temperature: null,
    topP: null,
    topK: null,
    maxOutputTokens: null,
    stopSequences: [],
    thinkingLevel: null,
    thinkingBudget: -1,
    mediaResolution: '',
    safety: Object.fromEntries(
      safetyCategories.map((category) => [category, 'OFF']),
    ) as RunSettings['safety'],
    tools: [],
    responseSchema: '',
    functionDeclarations: '',
    imageOutput: 'IMAGE_TEXT',
    aspectRatio: '',
    imageSize: '',
    imageBackground: '',
    videoAspectRatio: '',
    videoDuration: null,
    videoResolution: '',
    videoTask: '',
    imageCount: 1,
    openAISize: 'auto',
    imageQuality: 'auto',
    agentModel: '',
    maxTotalTokens: null,
    environment: { type: 'new', id: '', sources: [], rules: [] },
    ...researchDefaults(undefined),
    ...modelDefaults(model),
  }
}

// startModel 返回新对话的模型：上次选用的模型还在目录中时沿用它，否则为目录默认模型
export function startModel(): Model | undefined {
  const list = models()
  return (
    list.find((model) => model.id === lastChatModel.value && isChatModel(model)) ??
    defaultChatModel(list)
  )
}

// compatibleTools 从 tools 中依次取模型支持且能与已取的工具同时开启的
export function compatibleTools(model: Model | undefined, tools: readonly Tool[]): Tool[] {
  const enabled: Tool[] = []
  for (const tool of tools)
    if (
      !enabled.includes(tool) &&
      hasCode(model, toolCodes[tool]) &&
      toolCompatible(model, tool, enabled)
    )
      enabled.push(tool)
  return enabled
}

// startSettings 返回新对话的运行设置，与官网一样沿用上次开启的搜索与地图工具，agent 使用它自己的默认工具
export function startSettings(systemInstruction: string): RunSettings {
  const model = startModel()
  const settings = { ...defaultSettings(model), systemInstruction }
  if (!isAgent(model)) settings.tools = compatibleTools(model, groundingTools.value)
  return settings
}

export function newTurnID(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) =>
    byte.toString(16).padStart(2, '0'),
  )
    .join('')
    .toUpperCase()
}

export type SaveState = 'idle' | 'saving' | 'saved' | 'error'

// uploadedVideo 表示片段是附件加入时已上传 Drive 的视频，与官网一样以抽帧统计 token 数
export function uploadedVideo(part: Part): boolean {
  return part.fileData !== undefined && part.inlineData?.mimeType.startsWith('video/') === true
}

// renewUploads 在发送前并行检查各视频的 Files API 上传文件，已到期或已不存在的按顺序以原视频重新上传；signal 中止时检查与上传随之中止
export async function renewUploads(
  turns: readonly Turn[],
  signal: AbortSignal | null = null,
): Promise<void> {
  const videos = turns.flatMap((turn) => turn.parts).filter(uploadedVideo)
  const missing = (
    await Promise.all(
      videos.map(async (part) =>
        Date.now() < part.fileExpires! && (await driveFileExists(part.fileData!.fileUri, signal))
          ? null
          : part,
      ),
    )
  ).filter((part): part is Part => part !== null)
  for (const part of missing) {
    const uploaded = await uploadDriveFile(
      await loadAttachmentBlob(part, signal),
      part.fileName!,
      signal,
    )
    part.fileData = { mimeType: uploaded.mimeType, fileUri: uploaded.uri }
    part.fileExpires = Date.parse(uploaded.expirationTime)
  }
}

// persistLocalMedia 把尚未落盘的本地 Blob 与内联 Base64 媒体上传到对话媒体库并写入 mediaId
export async function persistLocalMedia(
  turns: readonly Turn[],
  live?: readonly Turn[],
): Promise<void> {
  for (let ti = 0; ti < turns.length; ti++) {
    const turn = turns[ti]!
    const liveTurn = live?.[ti]?.id === turn.id ? live[ti] : undefined
    for (let pi = 0; pi < turn.parts.length; pi++) {
      const part = turn.parts[pi]!
      const inline = part.inlineData
      if (!inline || inline.mediaId || (inline.data === '' && !hasCachedAttachmentBlob(inline)))
        continue
      const blob = await loadAttachmentBlob(part)
      const mediaId = await api.uploadPromptMedia(blob, inline.mimeType)
      revokeAttachmentURL(part)
      const persisted = markRaw({
        mimeType: inline.mimeType,
        data: '',
        mediaId,
        ...(inline.displayName !== undefined && { displayName: inline.displayName }),
      })
      part.inlineData = persisted
      const livePart = liveTurn?.parts[pi]
      if (
        livePart?.inlineData &&
        !livePart.inlineData.mediaId &&
        (hasSameAttachmentBlob(livePart.inlineData, blob) ||
          (inline.data !== '' && livePart.inlineData.data === inline.data))
      ) {
        revokeAttachmentURL(livePart)
        livePart.inlineData = persisted
      }
    }
  }
}

// rawInlineMarks 把对话轮次中的内联媒体标记为非响应式对象
export function rawInlineMarks(turns: Turn[]): Turn[] {
  for (const turn of turns) {
    for (const part of turn.parts) {
      if (part.inlineData) part.inlineData = markRaw(toRaw(part.inlineData))
    }
  }
  return turns
}

// answered 去掉末尾还没有任何输出的模型轮次，生成中保存的对话再次打开时停在用户的最后一条消息
export function answered(turns: Turn[]): Turn[] {
  const last = turns.at(-1)
  const empty =
    last?.role === 'model' &&
    last.parts.length === 0 &&
    last.error === undefined &&
    last.finishReason === undefined
  return empty ? turns.slice(0, -1) : turns
}

// framedVideo 表示片段是已按抽帧统计过 token 数的视频
export function framedVideo(part: Part): boolean {
  return uploadedVideo(part) && part.tokenCount !== undefined
}

// attachmentCounts 记录每个附件最近一次 token 计数请求，只接收最近一次请求的结果
export const attachmentCounts = new WeakMap<Part, object>()

// cloneData 复制对话数据为普通对象，内联附件复用原 Base64 字符串与缓存的 Blob
export function cloneData<T>(value: T): T {
  const raw = toRaw(value)
  if (raw === null || typeof raw !== 'object') return raw
  if (Array.isArray(raw)) return raw.map((item) => cloneData(item)) as T
  const copy: Record<string, unknown> = {}
  for (const [key, item] of Object.entries(raw as Record<string, unknown>)) {
    if (key === 'inlineData' && item !== null && typeof item === 'object') {
      const source = toRaw(item) as NonNullable<Part['inlineData']>
      const target = markRaw({ ...source })
      copyAttachmentBlob(source, target)
      copy[key] = target
    } else {
      copy[key] = cloneData(item)
    }
  }
  return copy as T
}

export function models(): Model[] {
  return useConsole().models.value
}

// SessionLinks 描述对话实例与页面其他窗格的关联：
// compare 提供随主对话保存的右侧窗格，save 委托保存页面对话，draft 共享对比模式输入框
export interface SessionLinks {
  compare?: () => CompareData | undefined
  save?: () => Promise<void>
  canSave?: () => boolean
  draft?: () => { text: string; attachments: Part[] }
}

// draftCountDelay 与官网一致：输入框停止输入 500 ms 后才统计输入框文本的 token
export const draftCountDelay = 500

// originals 以页面上的轮次数组为键，存放重新运行之前的整份对话与 token 数：新回答生成完之前保存的是它，继续发送或关闭提示后以页面上的轮次为准
// notice 是撤销提示的编号，提示不在时为 0，finished 表示新回答已生成完
export const originals = new WeakMap<
  Turn[],
  { turns: Turn[]; tokens: number | null; notice: number; finished: boolean }
>()
