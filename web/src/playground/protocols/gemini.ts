import { streamUpdate, type GenerateRequest, type StreamUpdate } from '../request'
import type { Part, Source, Support } from '../types'
import {
  callID,
  finishReason,
  parseArguments,
  record,
  requestTools,
  stringOf,
  systemText,
  type Decoder,
} from './shared'

export function geminiDecoder(): Decoder {
  return {
    event: (value) => streamUpdate(value),
    done: () => false,
  }
}

const interactionToolSteps: Record<string, [string, string]> = {
  GOOGLE_SEARCH_WEB: ['google_search_call', 'google_search_result'],
  GOOGLE_SEARCH_IMAGE: ['google_search_call', 'google_search_result'],
  URL_CONTEXT: ['url_context_call', 'url_context_result'],
  GOOGLE_MAPS: ['google_maps_call', 'google_maps_result'],
  FILE_SEARCH: ['file_search_call', 'file_search_result'],
  MEDIA_PROCESSING: ['processing_call', 'processing_result'],
}

// interactionMedia 把附件写为 Interactions 内容：图片、音频、视频之外为 document，内联数据带 data，文件引用带 uri
function interactionMedia(
  mimeType: string,
  source: { data: string } | { uri: string },
): Record<string, unknown> {
  const kind = mimeType.split('/')[0]!
  const type = ['image', 'audio', 'video'].includes(kind) ? kind : 'document'
  return { type, ...(mimeType !== '' && { mime_type: mimeType }), ...source }
}

// interactionToolResult 把服务端工具结果写为 Interactions 结果数组：网址读取为网址与状态，地图为地点，搜索为搜索建议
function interactionToolResult(toolType: string, response: Record<string, unknown>): unknown[] {
  if (toolType === 'URL_CONTEXT')
    return ((response.url_metadata as unknown[] | undefined) ?? []).map((raw) => {
      const item = record(raw)
      return {
        url: stringOf(item.retrieved_url),
        status: stringOf(item.url_retrieval_status)
          .replace('URL_RETRIEVAL_STATUS_', '')
          .toLowerCase(),
      }
    })
  if (toolType === 'GOOGLE_MAPS')
    return [
      {
        places: ((response.places as unknown[] | undefined) ?? []).map((raw) => {
          const place = record(raw)
          return { place_id: place.place_id, name: place.title, url: place.uri }
        }),
        ...(typeof response.widget_context_token === 'string' && {
          widget_context_token: response.widget_context_token,
        }),
      },
    ]
  return [
    typeof response.search_suggestions === 'string'
      ? { search_suggestions: response.search_suggestions }
      : {},
  ]
}

// interactionToolResponse 把 Interactions 结果数组还原为服务端工具结果，写法与 Gemini API 的 toolResponse.response 相同
function interactionToolResponse(toolType: string, result: unknown): Record<string, unknown> {
  const items = (Array.isArray(result) ? result : []).map(record)
  if (toolType === 'URL_CONTEXT')
    return {
      url_metadata: items.map((item) => ({
        retrieved_url: stringOf(item.url),
        url_retrieval_status: `URL_RETRIEVAL_STATUS_${stringOf(item.status).toUpperCase()}`,
      })),
    }
  if (toolType === 'GOOGLE_MAPS')
    return {
      places: items.flatMap((item) =>
        ((item.places as unknown[] | undefined) ?? []).map((raw) => {
          const place = record(raw)
          return { place_id: place.place_id, title: place.name, uri: place.url }
        }),
      ),
    }
  const suggestions = items.find((item) => typeof item.search_suggestions === 'string')
  return suggestions ? { search_suggestions: suggestions.search_suggestions } : {}
}

// interactionsInput 将 contents 转为 Interactions 输入步骤：
// - 正文与附件归入 user_input / model_output，思考签名独立为前置 thought 步骤，思考正文不发送
// - 函数调用与结果、代码执行及服务端工具转为各自对应的步骤对象
function interactionsInput(request: GenerateRequest): Record<string, unknown>[] {
  const steps: Record<string, unknown>[] = []
  let code = ''
  request.contents.forEach((content, turn) => {
    let output: Record<string, unknown>[] | undefined
    // step 写入独立步骤，其后的正文另起内容步骤
    const step = (value: Record<string, unknown>) => {
      output = undefined
      steps.push(value)
    }
    // write 把一项正文或附件并入当前内容步骤
    const write = (value: Record<string, unknown>) => {
      if (output === undefined) {
        output = []
        steps.push({
          type: content.role === 'user' ? 'user_input' : 'model_output',
          content: output,
        })
      }
      output.push(value)
    }
    content.parts.forEach((part, index) => {
      if (part.thoughtSignature) step({ type: 'thought', signature: part.thoughtSignature })
      if (part.thought) return
      if (part.text) write({ type: 'text', text: part.text })
      else if (part.inlineData)
        write(interactionMedia(part.inlineData.mimeType, { data: part.inlineData.data }))
      else if (part.fileData)
        write(interactionMedia(part.fileData.mimeType ?? '', { uri: part.fileData.fileUri }))
      else if (part.functionCall)
        step({
          type: 'function_call',
          id: callID(part.functionCall),
          name: part.functionCall.name,
          arguments: part.functionCall.args ?? {},
        })
      else if (part.functionResponse)
        step({
          type: 'function_result',
          call_id: callID(part.functionResponse),
          name: part.functionResponse.name,
          result: part.functionResponse.response,
        })
      else if (part.executableCode) {
        code = `code_${turn}_${index}`
        step({
          type: 'code_execution_call',
          id: code,
          arguments: {
            code: part.executableCode.code,
            language: part.executableCode.language.toLowerCase(),
          },
        })
      } else if (part.codeExecutionResult)
        step({
          type: 'code_execution_result',
          call_id: code,
          result: part.codeExecutionResult.output ?? '',
          ...(part.codeExecutionResult.outcome !== 'OUTCOME_OK' && { is_error: true }),
        })
      else if (part.toolCall) {
        const names = interactionToolSteps[part.toolCall.toolType ?? '']
        if (names)
          step({
            type: names[0],
            id: part.toolCall.id ?? '',
            arguments: part.toolCall.args ?? {},
            ...(part.toolCall.toolType === 'GOOGLE_SEARCH_IMAGE' && {
              search_type: 'image_search',
            }),
          })
      } else if (part.toolResponse) {
        const toolType = part.toolResponse.toolType ?? ''
        const names = interactionToolSteps[toolType]
        if (names)
          step({
            type: names[1],
            call_id: part.toolResponse.id ?? '',
            result: interactionToolResult(toolType, part.toolResponse.response ?? {}),
          })
      }
    })
  })
  return steps
}

// interactionsRequest 组合 Interactions 创建请求（agent 名称、输入步骤、续接 ID、系统指令与 agent 配置）
// 工具顺序与官网一致；全部工具关闭时显式发送空数组，表示不使用工具
export function interactionsRequest(
  modelID: string,
  request: GenerateRequest,
  agentFields: Record<string, unknown> | undefined,
  previous: string | undefined,
  stream: boolean,
): Record<string, unknown> {
  const { builtin, functions } = requestTools(request)
  const search = ['googleSearch', 'imageSearch'].filter((name) => builtin.includes(name))
  const tools = [
    ...(builtin.includes('codeExecution') ? [{ type: 'code_execution' }] : []),
    ...functions.map((declaration) => ({
      type: 'function',
      name: declaration.name,
      ...(declaration.description !== undefined && { description: declaration.description }),
      ...(declaration.parameters !== undefined && { parameters: declaration.parameters }),
    })),
    ...(search.length > 0
      ? [
          {
            type: 'google_search',
            ...(search.includes('imageSearch') && {
              search_types: search.map((name) =>
                name === 'imageSearch' ? 'image_search' : 'web_search',
              ),
            }),
          },
        ]
      : []),
    ...(builtin.includes('urlContext') ? [{ type: 'url_context' }] : []),
    ...(builtin.includes('googleMaps') ? [{ type: 'google_maps' }] : []),
  ]
  const system = systemText(request)
  return {
    agent: modelID,
    input: interactionsInput(request),
    ...(previous !== undefined && { previous_interaction_id: previous }),
    ...(system !== '' && { system_instruction: system }),
    tools,
    ...agentFields,
    stream,
  }
}

function interactionToolParts(step: Record<string, unknown>): Part[] {
  const type = stringOf(step.type)
  const args = record(step.arguments)
  if (type === 'function_call')
    return [{ functionCall: { name: stringOf(step.name), args, id: stringOf(step.id) } }]
  if (type === 'code_execution_call')
    return [
      {
        executableCode: {
          language: (stringOf(args.language) || 'python').toUpperCase(),
          code: stringOf(args.code),
        },
      },
    ]
  if (type === 'code_execution_result') {
    const output = stringOf(step.result)
    const outcome = step.is_error === true ? 'OUTCOME_FAILED' : 'OUTCOME_OK'
    return [{ codeExecutionResult: output === '' ? { outcome } : { outcome, output } }]
  }
  const entry = Object.entries(interactionToolSteps).find(([, names]) => names.includes(type))
  if (entry === undefined) return []
  const toolType = step.search_type === 'image_search' ? 'GOOGLE_SEARCH_IMAGE' : entry[0]
  if (type === entry[1][0]) return [{ toolCall: { toolType, args, id: stringOf(step.id) } }]
  return [
    {
      toolResponse: {
        toolType,
        response: interactionToolResponse(toolType, step.result),
        id: stringOf(step.call_id),
      },
    },
  ]
}

function interactionContentPart(raw: unknown, thought: boolean): Part | undefined {
  const content = record(raw)
  const flag = thought ? { thought: true } : {}
  if (content.type === 'text') return { text: stringOf(content.text), ...flag }
  const mimeType = stringOf(content.mime_type)
  if (typeof content.data === 'string')
    return { inlineData: { mimeType, data: content.data }, ...flag }
  if (typeof content.uri === 'string') return { fileData: { mimeType, fileUri: content.uri } }
  return undefined
}

// interactionsDecoder 解析 Interactions 流式事件与完整响应：
// - 流式按步骤开始/增量/结束提取正文、思考摘要、签名、引用、媒体与工具步骤，完成事件带用量与状态
// - 完整响应依次解析全部步骤；待用思考签名附到首个非思考片段，引用下标换算为回答正文总字节偏移
export function interactionsDecoder(): Decoder {
  const encoder = new TextEncoder()
  const sources: Source[] = []
  const supports: Support[] = []
  let kind = ''
  let signature = ''
  let answerBytes = 0
  let textStart = 0
  let inText = false
  let pendingCall:
    | { name: string; id: string; args: Record<string, unknown>; argsText: string }
    | undefined
  // flushCall 把流式累加完成的 function_call 步骤写出为单个片段，避免参数丢失或重复卡片
  const flushCall = (update: StreamUpdate) => {
    if (pendingCall === undefined) return
    const args =
      pendingCall.argsText !== '' ? parseArguments(pendingCall.argsText) : pendingCall.args
    emit(update, { functionCall: { name: pendingCall.name, args, id: pendingCall.id } })
    pendingCall = undefined
  }
  // emit 写入一个片段：待用的思考签名附到非思考片段，回答正文计入字节位置
  const emit = (update: StreamUpdate, part: Part) => {
    if (signature !== '' && !part.thought) {
      part.thoughtSignature = signature
      signature = ''
    }
    if (part.text !== undefined && !part.thought) answerBytes += encoder.encode(part.text).length
    update.parts.push(part)
  }
  // cite 把一段回答正文的 url_citation 注释写为来源与支撑，base 为该段在回答正文中的起始字节
  const cite = (update: StreamUpdate, annotations: unknown, base: number) => {
    for (const raw of Array.isArray(annotations) ? annotations : []) {
      const annotation = record(raw)
      if (annotation.type !== 'url_citation' || typeof annotation.end_index !== 'number') continue
      const uri = stringOf(annotation.url)
      let index = sources.findIndex((source) => source.uri === uri)
      if (index === -1) {
        index = sources.length
        sources.push({ uri, title: stringOf(annotation.title) || uri })
      }
      supports.push({ end: base + annotation.end_index, chunks: [index] })
    }
    update.sources = [...sources]
    update.supports = [...supports]
  }
  // finish 写入交互 ID、用量与结束原因，仍待用的思考签名附到最后一个片段
  const finish = (update: StreamUpdate, interaction: Record<string, unknown>) => {
    if (signature !== '') update.parts.push({ text: '', thoughtSignature: signature })
    signature = ''
    if (typeof interaction.id === 'string') update.interactionId = interaction.id
    if (typeof interaction.environment_id === 'string')
      update.environmentId = interaction.environment_id
    const usage = record(interaction.usage)
    const { total_output_tokens: output, total_thought_tokens: thoughts } = usage
    if (typeof output === 'number' || typeof thoughts === 'number')
      update.tokens = Number(output ?? 0) + Number(thoughts ?? 0)
    if (typeof thoughts === 'number') update.thoughtTokens = thoughts
    if (typeof usage.total_input_tokens === 'number') update.promptTokens = usage.total_input_tokens
    if (typeof usage.total_cached_tokens === 'number')
      update.cachedTokens = usage.total_cached_tokens
    if (typeof interaction.status === 'string')
      update.finishReason = finishReason(interaction.status)
  }
  const step = (update: StreamUpdate, value: Record<string, unknown>) => {
    if (value.type === 'thought') {
      for (const content of (value.summary as unknown[] | undefined) ?? []) {
        const part = interactionContentPart(content, true)
        if (part) emit(update, part)
      }
      if (typeof value.signature === 'string') signature = value.signature
    } else if (value.type === 'model_output') {
      for (const content of (value.content as unknown[] | undefined) ?? []) {
        const base = answerBytes
        const part = interactionContentPart(content, false)
        if (part) emit(update, part)
        cite(update, record(content).annotations, base)
      }
    } else for (const part of interactionToolParts(value)) emit(update, part)
  }
  return {
    event(value) {
      const update: StreamUpdate = { parts: [] }
      switch (value.event_type) {
        case 'step.start': {
          flushCall(update)
          const start = record(value.step)
          kind = stringOf(start.type)
          inText = false
          if (kind === 'function_call') {
            pendingCall = {
              name: stringOf(start.name),
              id: stringOf(start.id),
              args: record(start.arguments),
              argsText: typeof start.arguments === 'string' ? start.arguments : '',
            }
          } else if (kind !== 'thought' && kind !== 'model_output') {
            for (const part of interactionToolParts(start)) emit(update, part)
          }
          break
        }
        case 'step.delta': {
          const delta = record(value.delta)
          if (delta.type === 'thought_signature') signature = stringOf(delta.signature)
          else if (delta.type === 'thought_summary') {
            const part = interactionContentPart(delta.content, true)
            if (part) emit(update, part)
          } else if (delta.type === 'text_annotation_delta')
            cite(update, delta.annotations, textStart)
          else if (delta.type === 'arguments_delta' && pendingCall !== undefined) {
            if (typeof delta.arguments === 'string') pendingCall.argsText += delta.arguments
            else if (delta.arguments && typeof delta.arguments === 'object')
              pendingCall.args = { ...pendingCall.args, ...record(delta.arguments) }
          } else if (kind === 'model_output') {
            if (delta.type === 'text' && !inText) textStart = answerBytes
            inText = delta.type === 'text'
            const part = interactionContentPart(delta, false)
            if (part) emit(update, part)
          } else if (typeof delta.signature === 'string')
            update.parts.push({ text: '', thoughtSignature: delta.signature })
          break
        }
        case 'step.stop':
          flushCall(update)
          break
        case 'interaction.completed':
          flushCall(update)
          finish(update, record(value.interaction))
          break
        case undefined:
          if (value.object !== 'interaction') break
          for (const item of (value.steps as unknown[] | undefined) ?? [])
            step(update, record(item))
          finish(update, value)
          break
      }
      return update
    },
    done: (value) => value.event_type === 'interaction.completed',
  }
}
