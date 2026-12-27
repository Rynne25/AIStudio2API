import type { Model } from '@/types'
import { isAgent } from '../catalog'
import type { GenerateRequest, StreamUpdate } from '../request'
import type { Part } from '../types'

export type Protocol =
  | 'gemini'
  | 'openai-chat'
  | 'openai-responses'
  | 'anthropic'
  | 'openai-images'
  | 'interactions'

// protocolOptions 是协议下拉的选项，Gemini API 与官网一致为默认，OpenAI Images 只用于图片模型，Gemini Interactions 只用于 agent
export const protocolOptions: { value: Protocol; label: string }[] = [
  { value: 'gemini', label: 'Gemini API' },
  { value: 'openai-chat', label: 'OpenAI Chat' },
  { value: 'openai-responses', label: 'OpenAI Responses' },
  { value: 'anthropic', label: 'Anthropic Messages' },
  { value: 'openai-images', label: 'OpenAI Images' },
  { value: 'interactions', label: 'Gemini Interactions' },
]

// protocolsFor 返回模型可用的协议选项：agent 与官网一样只经 Interactions 调用
export function protocolsFor(model: Model | undefined): typeof protocolOptions {
  if (isAgent(model)) return protocolOptions.filter((item) => item.value === 'interactions')
  return protocolOptions.filter(
    (item) =>
      item.value !== 'interactions' &&
      (item.value !== 'openai-images' || model?.capabilities?.image_route === true),
  )
}

export type ProtocolSetting =
  | 'topK'
  | 'stopSequences'
  | 'safety'
  | 'mediaResolution'
  | 'structuredOutput'
  | 'thinkingBudget'
  | 'videoSettings'

const unsupported: Record<Protocol, readonly ProtocolSetting[]> = {
  gemini: [],
  'openai-chat': ['topK', 'safety', 'mediaResolution', 'videoSettings'],
  'openai-responses': [
    'topK',
    'stopSequences',
    'safety',
    'mediaResolution',
    'thinkingBudget',
    'videoSettings',
  ],
  anthropic: ['safety', 'mediaResolution', 'structuredOutput', 'videoSettings'],
  'openai-images': [
    'topK',
    'stopSequences',
    'safety',
    'mediaResolution',
    'structuredOutput',
    'thinkingBudget',
    'videoSettings',
  ],
  interactions: [
    'topK',
    'stopSequences',
    'safety',
    'mediaResolution',
    'structuredOutput',
    'thinkingBudget',
    'videoSettings',
  ],
}

export function protocolSupports(protocol: Protocol, setting: ProtocolSetting): boolean {
  return !unsupported[protocol].includes(setting)
}

// builtinTools 是 Gemini 内置工具在 OpenAI 与 Anthropic 协议中的写法
export const builtinTools: Record<
  string,
  { openai: string; anthropic: { type: string; name: string } }
> = {
  googleSearch: {
    openai: 'web_search',
    anthropic: { type: 'web_search_20250305', name: 'web_search' },
  },
  codeExecution: {
    openai: 'code_interpreter',
    anthropic: { type: 'code_execution_20250825', name: 'code_execution' },
  },
  urlContext: {
    openai: 'url_context',
    anthropic: { type: 'web_fetch_20250910', name: 'web_fetch' },
  },
  googleMaps: { openai: 'google_maps', anthropic: { type: 'google_maps', name: 'google_maps' } },
  imageSearch: {
    openai: 'image_search',
    anthropic: { type: 'image_search', name: 'image_search' },
  },
}

export interface FunctionDeclaration {
  name: string
  description?: string
  parameters?: unknown
}

export function requestTools(request: GenerateRequest): {
  builtin: string[]
  functions: FunctionDeclaration[]
} {
  const builtin: string[] = []
  const functions: FunctionDeclaration[] = []
  for (const tool of request.tools ?? []) {
    const declarations = tool.functionDeclarations as FunctionDeclaration[] | undefined
    if (declarations) functions.push(...declarations)
    else if ('googleSearch' in tool) builtin.push(...searchTools(record(tool.googleSearch)))
    else builtin.push(...Object.keys(tool).filter((key) => key in builtinTools))
  }
  return { builtin, functions }
}

// searchTools 按 searchTypes 返回 Google 搜索对应的 web 与图片搜索工具，未指定时为 web 搜索
function searchTools(search: Record<string, unknown>): string[] {
  const types = record(search.searchTypes)
  if (!('imageSearch' in types)) return ['googleSearch']
  return 'webSearch' in types ? ['googleSearch', 'imageSearch'] : ['imageSearch']
}

export function systemText(request: GenerateRequest): string {
  return request.systemInstruction?.parts.map((part) => part.text).join('') ?? ''
}

export function dataURL(data: { mimeType: string; data: string }): string {
  return `data:${data.mimeType};base64,${data.data}`
}

export function fileName(mimeType: string, index: number): string {
  return `file_${index}.${mimeType.split('/')[1]?.split(';')[0] ?? 'bin'}`
}

export function callID(part: { id?: string; name: string }): string {
  return part.id ?? part.name
}

export function thinkingEffort(request: GenerateRequest): string | undefined {
  const level = (request.generationConfig.thinkingConfig as { thinkingLevel?: string } | undefined)
    ?.thinkingLevel
  return level?.toLowerCase()
}

export function thinkingBudget(request: GenerateRequest): number | undefined {
  return (request.generationConfig.thinkingConfig as { thinkingBudget?: number } | undefined)
    ?.thinkingBudget
}

export function responseSchema(request: GenerateRequest): unknown {
  const config = request.generationConfig
  if (config.responseMimeType !== 'application/json') return undefined
  return config.responseSchema ?? {}
}

const finishReasons: Record<string, string> = {
  stop: 'STOP',
  end_turn: 'STOP',
  stop_sequence: 'STOP',
  tool_calls: 'STOP',
  tool_use: 'STOP',
  pause_turn: 'STOP',
  completed: 'STOP',
  requires_action: 'STOP',
  length: 'MAX_TOKENS',
  max_tokens: 'MAX_TOKENS',
  max_output_tokens: 'MAX_TOKENS',
  content_filter: 'SAFETY',
  refusal: 'SAFETY',
}

export function finishReason(reason: string): string {
  return finishReasons[reason] ?? reason.toUpperCase()
}

// parseArguments 解析函数调用参数，无法解析时保留原文
export function parseArguments(text: string): Record<string, unknown> {
  if (text.trim() === '') return {}
  try {
    return JSON.parse(text) as Record<string, unknown>
  } catch {
    return { arguments: text }
  }
}

export function record(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === 'object' ? (value as Record<string, unknown>) : {}
}

export function stringOf(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

export function errorOf(value: Record<string, unknown>): string | undefined {
  const error = value.error ?? record(value.response).error
  if (error === undefined || error === null) return undefined
  const message = record(error).message
  return typeof message === 'string' ? message : JSON.stringify(error)
}

export interface Decoder {
  event: (value: Record<string, unknown>) => StreamUpdate
  done: (value: Record<string, unknown>) => boolean
}

export interface ImageOptions {
  count: number
  size: string
  quality: string
}

// urlContextStep 返回一次网址读取的调用与结果片段，结果写法与 Gemini API 的 url_metadata 相同
export function urlContextStep(id: string, url: string, retrieved: boolean): Part[] {
  return [
    { toolCall: { toolType: 'URL_CONTEXT', args: { urls: [url] }, id } },
    {
      toolResponse: {
        toolType: 'URL_CONTEXT',
        response: {
          url_metadata: [
            {
              retrieved_url: url,
              url_retrieval_status: retrieved
                ? 'URL_RETRIEVAL_STATUS_SUCCESS'
                : 'URL_RETRIEVAL_STATUS_ERROR',
            },
          ],
        },
        id,
      },
    },
  ]
}
