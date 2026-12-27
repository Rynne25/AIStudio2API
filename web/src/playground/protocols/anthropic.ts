import type { Model } from '@/types'
import type { GenerateRequest, StreamUpdate } from '../request'
import type { Part } from '../types'
import {
  builtinTools,
  callID,
  finishReason,
  parseArguments,
  record,
  requestTools,
  stringOf,
  systemText,
  thinkingBudget,
  thinkingEffort,
  urlContextStep,
  type Decoder,
} from './shared'

function anthropicContent(parts: readonly Part[]): Record<string, unknown>[] {
  return parts.flatMap((part): Record<string, unknown>[] => {
    if (part.text !== undefined && !part.thought) return [{ type: 'text', text: part.text }]
    const inline = part.inlineData
    if (inline)
      return [
        {
          type: inline.mimeType.startsWith('image/') ? 'image' : 'document',
          source: { type: 'base64', media_type: inline.mimeType, data: inline.data },
          ...(inline.displayName !== undefined && !inline.mimeType.startsWith('image/')
            ? { title: inline.displayName }
            : {}),
        },
      ]
    if (part.fileData)
      return [{ type: 'image', source: { type: 'url', url: part.fileData.fileUri } }]
    if (part.functionCall)
      return [
        {
          type: 'tool_use',
          id: callID(part.functionCall),
          name: part.functionCall.name,
          input: part.functionCall.args ?? {},
        },
      ]
    if (part.functionResponse)
      return [
        {
          type: 'tool_result',
          tool_use_id: callID(part.functionResponse),
          content: JSON.stringify(part.functionResponse.response),
        },
      ]
    return []
  })
}

// anthropicRequest 把 Gemini 请求换为 Messages 请求，max_tokens 未设置时取模型输出上限
export function anthropicRequest(
  model: Model | undefined,
  modelID: string,
  request: GenerateRequest,
  stream: boolean,
): Record<string, unknown> {
  const config = request.generationConfig
  const messages = request.contents
    .map((content) => ({
      role: content.role === 'model' ? 'assistant' : 'user',
      content: anthropicContent(content.parts),
    }))
    .filter((message) => message.content.length > 0)
  const body: Record<string, unknown> = {
    model: modelID,
    max_tokens: config.maxOutputTokens ?? model?.output_token_limit ?? 8192,
    messages,
    stream,
  }
  const system = systemText(request)
  if (system !== '') body.system = system
  if (config.temperature !== undefined) body.temperature = config.temperature
  if (config.topP !== undefined) body.top_p = config.topP
  if (config.topK !== undefined) body.top_k = config.topK
  if (config.stopSequences !== undefined) body.stop_sequences = config.stopSequences
  if (config.thinkingConfig !== undefined) {
    const budget = thinkingBudget(request)
    if (budget === 0) body.thinking = { type: 'disabled' }
    else if (budget !== undefined) body.thinking = { type: 'enabled', budget_tokens: budget }
    else body.thinking = { type: 'adaptive' }
    const effort = thinkingEffort(request)
    if (effort) body.output_config = { effort }
  }
  const { builtin, functions } = requestTools(request)
  const tools = [
    ...builtin.map((name) => builtinTools[name]!.anthropic),
    ...functions.map((declaration) => ({
      name: declaration.name,
      description: declaration.description,
      input_schema: declaration.parameters ?? { type: 'object', properties: {} },
    })),
  ]
  if (tools.length > 0) body.tools = tools
  return body
}

// anthropicServerTool 把服务端工具调用块换为步骤：代码执行为可执行代码，网页搜索为搜索调用，网页读取为网址读取调用
function anthropicServerTool(name: string, id: string, input: Record<string, unknown>): Part[] {
  if (name === 'code_execution')
    return [{ executableCode: { language: 'PYTHON', code: stringOf(input.code) } }]
  if (name === 'web_search')
    return [{ toolCall: { toolType: 'GOOGLE_SEARCH_WEB', args: { queries: [input.query] }, id } }]
  if (name === 'web_fetch')
    return [{ toolCall: { toolType: 'URL_CONTEXT', args: { urls: [stringOf(input.url)] }, id } }]
  return []
}

// anthropicCodeResult 把代码执行结果块换为代码执行结果：返回码非零为失败并取 stderr，执行超时错误为超时
function anthropicCodeResult(
  content: Record<string, unknown>,
): NonNullable<Part['codeExecutionResult']> {
  if (content.type === 'code_execution_tool_result_error')
    return {
      outcome:
        content.error_code === 'execution_time_exceeded'
          ? 'OUTCOME_DEADLINE_EXCEEDED'
          : 'OUTCOME_FAILED',
    }
  const ok = content.return_code === 0
  const output = stringOf(ok ? content.stdout : content.stderr)
  const outcome = ok ? 'OUTCOME_OK' : 'OUTCOME_FAILED'
  return output === '' ? { outcome } : { outcome, output }
}

// anthropicDecoder 解析 Messages：按内容块拼接正文、思考、工具输入与服务端工具步骤
export function anthropicDecoder(): Decoder {
  const blocks = new Map<number, { type: string; name: string; id: string; input: string }>()
  // fetches 是网页读取调用的网址，读取失败的结果块只带调用 ID
  const fetches = new Map<string, string>()
  let promptTokens: number | undefined
  let cachedTokens: number | undefined
  const serverTool = (name: string, id: string, input: Record<string, unknown>): Part[] => {
    if (name === 'web_fetch') fetches.set(id, stringOf(input.url))
    return anthropicServerTool(name, id, input)
  }
  const block = (raw: unknown): Part[] => {
    const value = record(raw)
    if (value.type === 'text' && typeof value.text === 'string' && value.text !== '')
      return [{ text: value.text }]
    if (value.type === 'thinking' && typeof value.thinking === 'string' && value.thinking !== '')
      return [{ text: value.thinking, thought: true }]
    if (value.type === 'tool_use')
      return [
        {
          functionCall: {
            name: stringOf(value.name),
            args: record(value.input),
            id: stringOf(value.id),
          },
        },
      ]
    if (value.type === 'server_tool_use')
      return serverTool(stringOf(value.name), stringOf(value.id), record(value.input))
    if (value.type === 'code_execution_tool_result')
      return [{ codeExecutionResult: anthropicCodeResult(record(value.content)) }]
    if (value.type === 'web_search_tool_result') {
      const sources = ((value.content as unknown[] | undefined) ?? []).map((result) => ({
        uri: stringOf(record(result).url),
        title: stringOf(record(result).title),
      }))
      const id = stringOf(value.tool_use_id)
      return [{ toolResponse: { toolType: 'GOOGLE_SEARCH_WEB', response: { sources }, id } }]
    }
    if (value.type === 'web_fetch_tool_result') {
      const id = stringOf(value.tool_use_id)
      const content = record(value.content)
      const retrieved = content.type === 'web_fetch_result'
      const url = retrieved ? stringOf(content.url) : (fetches.get(id) ?? '')
      return urlContextStep(id, url, retrieved).slice(1)
    }
    return []
  }
  return {
    event(value) {
      const update: StreamUpdate = { parts: [] }
      const usage = record(value.usage ?? record(value.message).usage)
      if (typeof usage.cache_read_input_tokens === 'number')
        cachedTokens = usage.cache_read_input_tokens
      if (typeof usage.input_tokens === 'number')
        promptTokens = usage.input_tokens + (cachedTokens ?? 0)
      if (promptTokens !== undefined) update.promptTokens = promptTokens
      if (cachedTokens !== undefined) update.cachedTokens = cachedTokens
      if (typeof usage.output_tokens === 'number') update.tokens = usage.output_tokens
      switch (value.type) {
        case 'content_block_start': {
          const start = record(value.content_block)
          const input = record(start.input)
          if (start.type === 'tool_use' || start.type === 'server_tool_use')
            blocks.set(Number(value.index), {
              type: start.type,
              name: stringOf(start.name),
              id: stringOf(start.id),
              input: Object.keys(input).length > 0 ? JSON.stringify(input) : '',
            })
          else update.parts.push(...block(start))
          break
        }
        case 'content_block_delta': {
          const delta = record(value.delta)
          if (delta.type === 'text_delta') update.parts.push({ text: stringOf(delta.text) })
          if (delta.type === 'thinking_delta')
            update.parts.push({ text: stringOf(delta.thinking), thought: true })
          if (delta.type === 'input_json_delta') {
            const tool = blocks.get(Number(value.index))
            if (tool) tool.input += stringOf(delta.partial_json)
          }
          break
        }
        case 'content_block_stop': {
          const tool = blocks.get(Number(value.index))
          if (tool?.type === 'server_tool_use')
            update.parts.push(...serverTool(tool.name, tool.id, parseArguments(tool.input)))
          else if (tool)
            update.parts.push({
              functionCall: { name: tool.name, args: parseArguments(tool.input), id: tool.id },
            })
          blocks.delete(Number(value.index))
          break
        }
        case 'message_delta': {
          const reason = record(value.delta).stop_reason
          if (typeof reason === 'string') update.finishReason = finishReason(reason)
          break
        }
        case 'message': {
          for (const item of (value.content as unknown[] | undefined) ?? [])
            update.parts.push(...block(item))
          if (typeof value.stop_reason === 'string')
            update.finishReason = finishReason(value.stop_reason)
          break
        }
      }
      return update
    },
    done: (value) => value.type === 'message_stop',
  }
}
