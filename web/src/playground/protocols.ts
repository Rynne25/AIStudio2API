import { ParseError } from 'eventsource-parser'
import { EventSourceParserStream } from 'eventsource-parser/stream'
import { serviceFetch } from '@/base'
import type { Model } from '@/types'
import { anthropicDecoder, anthropicRequest } from './protocols/anthropic'
import { geminiDecoder, interactionsDecoder, interactionsRequest } from './protocols/gemini'
import { chatDecoder, chatRequest, imagesCall, imagesDecoder } from './protocols/openai'
import { responsesDecoder, responsesRequest } from './protocols/responses'
import { errorOf, record, type Decoder, type ImageOptions, type Protocol } from './protocols/shared'
import { errorMessage, type GenerateRequest, type StreamUpdate } from './request'

export {
  dataURL,
  protocolOptions,
  protocolsFor,
  protocolSupports,
  type ImageOptions,
  type Protocol,
  type ProtocolSetting,
} from './protocols/shared'
export { chatRequest } from './protocols/openai'
export { responsesRequest } from './protocols/responses'

interface ProtocolCall {
  path: string
  headers: Headers
  body: Record<string, unknown> | GenerateRequest | FormData
  decoder: Decoder
}

// protocolCall 按协议组合请求，previous 为 Interactions 续接的交互 ID，获取代码以同一请求生成示例
export function protocolCall(
  protocol: Protocol,
  model: Model | undefined,
  modelID: string,
  key: string,
  request: GenerateRequest,
  stream: boolean,
  images: ImageOptions,
  agent: Record<string, unknown> | undefined,
  previous: string | undefined,
): ProtocolCall {
  const headers = new Headers({ 'Content-Type': 'application/json' })
  switch (protocol) {
    case 'interactions':
      if (key !== '') headers.set('x-goog-api-key', key)
      return {
        path: '/v1beta/interactions',
        headers,
        body: interactionsRequest(modelID, request, agent, previous, stream),
        decoder: interactionsDecoder(),
      }
    case 'openai-images': {
      if (key !== '') headers.set('Authorization', `Bearer ${key}`)
      const call = imagesCall(modelID, request, images, stream)
      if (call.body instanceof FormData) headers.delete('Content-Type')
      return { ...call, headers, decoder: imagesDecoder() }
    }
    case 'openai-chat':
      if (key !== '') headers.set('Authorization', `Bearer ${key}`)
      return {
        path: '/v1/chat/completions',
        headers,
        body: chatRequest(modelID, request, stream),
        decoder: chatDecoder(),
      }
    case 'openai-responses':
      if (key !== '') headers.set('Authorization', `Bearer ${key}`)
      return {
        path: '/v1/responses',
        headers,
        body: responsesRequest(modelID, request, stream),
        decoder: responsesDecoder(),
      }
    case 'anthropic':
      if (key !== '') headers.set('x-api-key', key)
      headers.set('anthropic-version', '2023-06-01')
      return {
        path: '/v1/messages',
        headers,
        body: anthropicRequest(model, modelID, request, stream),
        decoder: anthropicDecoder(),
      }
    case 'gemini':
      if (key !== '') headers.set('x-goog-api-key', key)
      return {
        path: `/v1beta/models/${encodeURIComponent(modelID)}:${stream ? 'streamGenerateContent?alt=sse' : 'generateContent'}`,
        headers,
        body: request,
        decoder: geminiDecoder(),
      }
  }
}

interface GenerateOptions {
  protocol: Protocol
  stream: boolean
  model: Model | undefined
  modelID: string
  apiKey: string
  request: GenerateRequest
  images: ImageOptions
  agent: Record<string, unknown> | undefined
  previous: string | undefined
  signal: AbortSignal
  onUpdate: (update: StreamUpdate) => void
}

async function* streamChunks<T>(stream: ReadableStream<T>): AsyncGenerator<T> {
  const reader = stream.getReader()
  try {
    for (let next = await reader.read(); !next.done; next = await reader.read()) yield next.value
  } finally {
    await reader.cancel()
  }
}

export async function generate(options: GenerateOptions): Promise<void> {
  const call = protocolCall(
    options.protocol,
    options.model,
    options.modelID,
    options.apiKey,
    options.request,
    options.stream,
    options.images,
    options.agent,
    options.previous,
  )
  const response = await serviceFetch(call.path, {
    method: 'POST',
    headers: call.headers,
    body: call.body instanceof FormData ? call.body : JSON.stringify(call.body),
    signal: options.signal,
  })
  if (!response.ok) throw new Error(await errorMessage(response))
  if (!options.stream) {
    const text = await response.text()
    const value = record(JSON.parse(text))
    const error = errorOf(value)
    if (error !== undefined) throw new Error(error)
    options.onUpdate(call.decoder.event({ ...value, type: value.type ?? '' }))
    return
  }
  for await (const value of eventValues(response)) {
    options.onUpdate(call.decoder.event(value))
    if (call.decoder.done(value)) return
  }
}

// eventValues 依次给出 SSE 响应中的 JSON 事件，遇到错误事件时抛出上游说明
export async function* eventValues(response: Response): AsyncGenerator<Record<string, unknown>> {
  // bare 是流中不带 data: 前缀的整行 JSON，Gemini 流内错误以这种形式写出
  let bare: string | undefined
  const events = response.body!.pipeThrough(new TextDecoderStream()).pipeThrough(
    new EventSourceParserStream({
      onError: (error) => {
        if (
          error instanceof ParseError &&
          error.type === 'unknown-field' &&
          error.line?.startsWith('{')
        )
          bare = error.line
      },
    }),
  )
  for await (const { data } of streamChunks(events)) {
    if (data === '[DONE]') return
    const value = record(JSON.parse(data))
    const error = errorOf(value)
    if (error !== undefined) throw new Error(error)
    yield value
  }
  const error = bare === undefined ? undefined : errorOf(record(JSON.parse(bare)))
  if (error !== undefined) throw new Error(error)
}
