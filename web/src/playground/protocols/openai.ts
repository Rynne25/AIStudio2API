import { base64Bytes } from '../bytes'
import type { GenerateRequest, StreamUpdate } from '../request'
import type { Part } from '../types'
import {
  builtinTools,
  callID,
  dataURL,
  fileName,
  finishReason,
  parseArguments,
  record,
  requestTools,
  responseSchema,
  stringOf,
  systemText,
  thinkingBudget,
  thinkingEffort,
  type Decoder,
  type ImageOptions,
} from './shared'

function chatContent(parts: readonly Part[]): Record<string, unknown>[] {
  return parts.flatMap((part, index): Record<string, unknown>[] => {
    if (part.text !== undefined && !part.thought) return [{ type: 'text', text: part.text }]
    const inline = part.inlineData
    if (inline?.mimeType.startsWith('image/'))
      return [{ type: 'image_url', image_url: { url: dataURL(inline) } }]
    if (inline?.mimeType.startsWith('audio/'))
      return [
        {
          type: 'input_audio',
          input_audio: { data: inline.data, format: inline.mimeType.split('/')[1] },
        },
      ]
    if (inline)
      return [
        {
          type: 'file',
          file: {
            file_data: dataURL(inline),
            filename: inline.displayName ?? fileName(inline.mimeType, index),
          },
        },
      ]
    if (part.fileData) return [{ type: 'image_url', image_url: { url: part.fileData.fileUri } }]
    return []
  })
}

export function chatRequest(
  model: string,
  request: GenerateRequest,
  stream: boolean,
): Record<string, unknown> {
  const messages: Record<string, unknown>[] = []
  const system = systemText(request)
  if (system !== '') messages.push({ role: 'system', content: system })
  for (const content of request.contents) {
    const responses = content.parts.filter((part) => part.functionResponse)
    for (const part of responses)
      messages.push({
        role: 'tool',
        tool_call_id: callID(part.functionResponse!),
        content: JSON.stringify(part.functionResponse!.response),
      })
    if (content.role === 'user') {
      const blocks = chatContent(content.parts)
      if (blocks.length === 0) continue
      const text = blocks.every((block) => block.type === 'text')
      messages.push({
        role: 'user',
        content: text ? blocks.map((block) => block.text).join('') : blocks,
      })
      continue
    }
    const text = content.parts
      .filter((part) => part.text !== undefined && !part.thought)
      .map((part) => part.text)
      .join('')
    const calls = content.parts
      .filter((part) => part.functionCall)
      .map((part) => ({
        id: callID(part.functionCall!),
        type: 'function',
        function: {
          name: part.functionCall!.name,
          arguments: JSON.stringify(part.functionCall!.args ?? {}),
        },
      }))
    if (text === '' && calls.length === 0) continue
    messages.push({
      role: 'assistant',
      content: text === '' ? null : text,
      ...(calls.length > 0 ? { tool_calls: calls } : {}),
    })
  }
  const config = request.generationConfig
  const body: Record<string, unknown> = { model, messages, stream }
  if (stream) body.stream_options = { include_usage: true }
  if (config.temperature !== undefined) body.temperature = config.temperature
  if (config.topP !== undefined) body.top_p = config.topP
  if (config.maxOutputTokens !== undefined) body.max_completion_tokens = config.maxOutputTokens
  if (config.stopSequences !== undefined) body.stop = config.stopSequences
  const effort = thinkingEffort(request)
  if (effort) body.reasoning_effort = effort
  const budget = thinkingBudget(request)
  if (budget !== undefined)
    body.extra_body = { google: { thinking_config: { thinking_budget: budget } } }
  const schema = responseSchema(request)
  if (schema !== undefined)
    body.response_format = { type: 'json_schema', json_schema: { name: 'response', schema } }
  const { builtin, functions } = requestTools(request)
  const tools = [
    ...builtin.map((name) => ({ type: builtinTools[name]!.openai })),
    ...functions.map((declaration) => ({ type: 'function', function: declaration })),
  ]
  if (tools.length > 0) body.tools = tools
  return body
}

// chatDecoder 解析 Chat Completions：正文、思考、按序号拼接的工具调用与用量
export function chatDecoder(): Decoder {
  const calls = new Map<number, { id: string; name: string; arguments: string }>()
  return {
    event(value) {
      const choice = record((value.choices as unknown[] | undefined)?.[0])
      const message = record(choice.delta ?? choice.message)
      const update: StreamUpdate = { parts: [] }
      if (typeof message.reasoning_content === 'string' && message.reasoning_content !== '')
        update.parts.push({ text: message.reasoning_content, thought: true })
      if (typeof message.content === 'string' && message.content !== '')
        update.parts.push({ text: message.content })
      for (const raw of (message.tool_calls as unknown[] | undefined) ?? []) {
        const call = record(raw)
        const index = typeof call.index === 'number' ? call.index : calls.size
        const fn = record(call.function)
        const current = calls.get(index) ?? { id: '', name: '', arguments: '' }
        if (typeof call.id === 'string') current.id = call.id
        if (typeof fn.name === 'string') current.name += fn.name
        if (typeof fn.arguments === 'string') current.arguments += fn.arguments
        calls.set(index, current)
      }
      if (typeof choice.finish_reason === 'string') {
        update.finishReason = finishReason(choice.finish_reason)
        for (const call of calls.values())
          update.parts.push({
            functionCall: {
              name: call.name,
              args: parseArguments(call.arguments),
              ...(call.id ? { id: call.id } : {}),
            },
          })
        calls.clear()
      }
      const usage = record(value.usage)
      if (typeof usage.completion_tokens === 'number') update.tokens = usage.completion_tokens
      const reasoning = record(usage.completion_tokens_details).reasoning_tokens
      if (typeof reasoning === 'number') update.thoughtTokens = reasoning
      if (typeof usage.prompt_tokens === 'number') update.promptTokens = usage.prompt_tokens
      const cached = record(usage.prompt_tokens_details).cached_tokens
      if (typeof cached === 'number') update.cachedTokens = cached
      return update
    },
    done: () => false,
  }
}

// imageMime 返回图片的 MIME 类型：有输出格式时按格式，否则按 Base64 开头识别
function imageMime(data: string, format: string): string {
  if (format !== '') return `image/${format === 'jpg' ? 'jpeg' : format}`
  if (data.startsWith('/9j/')) return 'image/jpeg'
  if (data.startsWith('UklGR')) return 'image/webp'
  return 'image/png'
}

// imagesDecoder 解析 OpenAI Images 的完整响应与 image_generation.completed、image_edit.completed 事件
export function imagesDecoder(): Decoder {
  return {
    event: (value) => {
      const update: StreamUpdate = { parts: [] }
      const images =
        typeof value.b64_json === 'string' ? [value] : ((value.data as unknown[]) ?? [])
      for (const item of images) {
        const image = record(item)
        const revised = stringOf(image.revised_prompt)
        if (revised !== '') update.parts.push({ text: revised })
        const data = stringOf(image.b64_json)
        if (data !== '')
          update.parts.push({
            inlineData: { mimeType: imageMime(data, stringOf(image.output_format)), data },
          })
      }
      return update
    },
    done: () => false,
  }
}

// imagesCall 组合 OpenAI 图片请求：取最后一个用户轮次的文字为提示词，带参考图片时以 multipart 调用编辑接口
export function imagesCall(
  modelID: string,
  request: GenerateRequest,
  options: ImageOptions,
  stream: boolean,
): { path: string; body: Record<string, unknown> | FormData } {
  const parts =
    [...request.contents].reverse().find((content) => content.role === 'user')?.parts ?? []
  const prompt = parts
    .flatMap((part) => (part.text !== undefined && !part.thought ? [part.text] : []))
    .join('\n')
  const images = parts.flatMap((part) =>
    part.inlineData?.mimeType.startsWith('image/') ? [part.inlineData] : [],
  )
  const fields = {
    model: modelID,
    prompt,
    n: options.count,
    size: options.size,
    quality: options.quality,
    response_format: 'b64_json',
    stream,
  }
  if (images.length === 0) return { path: '/v1/images/generations', body: fields }
  const form = new FormData()
  for (const [key, value] of Object.entries(fields)) form.append(key, String(value))
  images.forEach((image, index) =>
    form.append(
      'image[]',
      new Blob([base64Bytes(image.data)], {
        type: image.mimeType,
      }),
      fileName(image.mimeType, index),
    ),
  )
  return { path: '/v1/images/edits', body: form }
}
