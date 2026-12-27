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
  thinkingEffort,
  urlContextStep,
  type Decoder,
} from './shared'

function responsesInput(request: GenerateRequest): Record<string, unknown>[] {
  const items: Record<string, unknown>[] = []
  for (const content of request.contents) {
    if (content.role === 'user') {
      const blocks = content.parts.flatMap((part, index): Record<string, unknown>[] => {
        if (part.text !== undefined && !part.thought)
          return [{ type: 'input_text', text: part.text }]
        const inline = part.inlineData
        if (inline?.mimeType.startsWith('image/'))
          return [{ type: 'input_image', image_url: dataURL(inline) }]
        if (inline)
          return [
            {
              type: 'input_file',
              file_data: dataURL(inline),
              filename: inline.displayName ?? fileName(inline.mimeType, index),
            },
          ]
        if (part.fileData) return [{ type: 'input_image', image_url: part.fileData.fileUri }]
        return []
      })
      if (blocks.length > 0) items.push({ role: 'user', content: blocks })
    } else {
      const text = content.parts
        .filter((part) => part.text !== undefined && !part.thought)
        .map((part) => part.text)
        .join('')
      if (text !== '') items.push({ role: 'assistant', content: [{ type: 'output_text', text }] })
    }
    for (const part of content.parts) {
      if (part.functionCall)
        items.push({
          type: 'function_call',
          call_id: callID(part.functionCall),
          name: part.functionCall.name,
          arguments: JSON.stringify(part.functionCall.args ?? {}),
        })
      if (part.functionResponse)
        items.push({
          type: 'function_call_output',
          call_id: callID(part.functionResponse),
          output: JSON.stringify(part.functionResponse.response),
        })
    }
  }
  return items
}

// responsesRequest 把 Gemini 请求换为 Responses 请求，思考摘要随请求开启
export function responsesRequest(
  model: string,
  request: GenerateRequest,
  stream: boolean,
): Record<string, unknown> {
  const config = request.generationConfig
  const body: Record<string, unknown> = { model, input: responsesInput(request), stream }
  const system = systemText(request)
  if (system !== '') body.instructions = system
  if (config.temperature !== undefined) body.temperature = config.temperature
  if (config.topP !== undefined) body.top_p = config.topP
  if (config.maxOutputTokens !== undefined) body.max_output_tokens = config.maxOutputTokens
  if (config.thinkingConfig !== undefined) {
    const effort = thinkingEffort(request)
    body.reasoning = { ...(effort ? { effort } : {}), summary: 'auto' }
  }
  const schema = responseSchema(request)
  if (schema !== undefined)
    body.text = { format: { type: 'json_schema', name: 'response', schema } }
  const { builtin, functions } = requestTools(request)
  const tools = [
    ...builtin.map((name) => ({ type: builtinTools[name]!.openai })),
    ...functions.map((declaration) => ({ type: 'function', ...declaration })),
  ]
  if (tools.length > 0) body.tools = tools
  return body
}

function responsesItem(item: Record<string, unknown>): Part[] {
  if (item.type === 'function_call')
    return [
      {
        functionCall: {
          name: stringOf(item.name),
          args: parseArguments(stringOf(item.arguments)),
          id: stringOf(item.call_id ?? item.id),
        },
      },
    ]
  if (item.type === 'reasoning')
    return ((item.summary as unknown[] | undefined) ?? [])
      .map((summary) => record(summary).text)
      .filter((text): text is string => typeof text === 'string' && text !== '')
      .map((text) => ({ text, thought: true }))
  if (item.type === 'message')
    return ((item.content as unknown[] | undefined) ?? [])
      .map((content) => record(content).text)
      .filter((text): text is string => typeof text === 'string' && text !== '')
      .map((text) => ({ text }))
  if (item.type === 'image_generation_call' && typeof item.result === 'string')
    return [{ inlineData: { mimeType: 'image/png', data: item.result } }]
  if (item.type === 'code_interpreter_call')
    return [
      { executableCode: { language: 'PYTHON', code: stringOf(item.code) } },
      ...responsesCodeResult(item),
    ]
  if (item.type === 'web_search_call') {
    const action = record(item.action)
    const id = stringOf(item.id)
    if (action.type === 'open_page')
      return urlContextStep(id, stringOf(action.url), item.status === 'completed')
    const queries = Array.isArray(action.queries) ? action.queries : [action.query]
    return [
      { toolCall: { toolType: 'GOOGLE_SEARCH_WEB', args: { queries }, id } },
      { toolResponse: { toolType: 'GOOGLE_SEARCH_WEB', response: {}, id } },
    ]
  }
  return []
}

// responsesCodeResult 把代码解释器调用的状态与日志换为代码执行结果，调用未结束时没有结果
function responsesCodeResult(item: Record<string, unknown>): Part[] {
  if (item.status !== 'completed' && item.status !== 'failed') return []
  const output = ((item.outputs as unknown[] | undefined) ?? [])
    .map((entry) => stringOf(record(entry).logs))
    .join('')
  const outcome = item.status === 'completed' ? 'OUTCOME_OK' : 'OUTCOME_FAILED'
  return [{ codeExecutionResult: output === '' ? { outcome } : { outcome, output } }]
}

function responsesUsage(response: Record<string, unknown>, update: StreamUpdate): void {
  const usage = record(response.usage)
  if (typeof usage.output_tokens === 'number') update.tokens = usage.output_tokens
  const reasoning = record(usage.output_tokens_details).reasoning_tokens
  if (typeof reasoning === 'number') update.thoughtTokens = reasoning
  if (typeof usage.input_tokens === 'number') update.promptTokens = usage.input_tokens
  const cached = record(usage.input_tokens_details).cached_tokens
  if (typeof cached === 'number') update.cachedTokens = cached
  const incomplete = record(response.incomplete_details).reason
  update.finishReason =
    typeof incomplete === 'string'
      ? finishReason(incomplete)
      : finishReason(String(response.status))
}

// responsesDecoder 解析 Responses：流式取正文与思考增量、写完的代码与完成的输出项，完整响应读取全部输出项
export function responsesDecoder(): Decoder {
  return {
    event(value) {
      const update: StreamUpdate = { parts: [] }
      const type = typeof value.type === 'string' ? value.type : ''
      const delta = typeof value.delta === 'string' ? value.delta : ''
      if (type === 'response.output_text.delta') update.parts.push({ text: delta })
      else if (type === 'response.reasoning_summary_text.delta')
        update.parts.push({ text: delta, thought: true })
      else if (type === 'response.code_interpreter_call_code.done')
        update.parts.push({ executableCode: { language: 'PYTHON', code: stringOf(value.code) } })
      else if (type === 'response.output_item.done') {
        const item = record(value.item)
        if (item.type === 'code_interpreter_call') update.parts.push(...responsesCodeResult(item))
        else if (
          item.type === 'function_call' ||
          item.type === 'image_generation_call' ||
          item.type === 'web_search_call'
        )
          update.parts.push(...responsesItem(item))
      } else if (type === 'response.completed' || type === 'response.incomplete')
        responsesUsage(record(value.response), update)
      else if (type === '') {
        for (const item of (value.output as unknown[] | undefined) ?? [])
          update.parts.push(...responsesItem(record(item)))
        responsesUsage(value, update)
      }
      return update
    },
    done: (value) => value.type === 'response.completed' || value.type === 'response.incomplete',
  }
}
