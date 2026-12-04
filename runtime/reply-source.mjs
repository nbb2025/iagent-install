import { randomUUID } from 'node:crypto'
import { performance } from 'node:perf_hooks'

const prefix = 'iagent-reply:'
export const isReplyId = id => typeof id === 'string' && /^iagent-reply:[a-f0-9-]{36}$/.test(id)

export function isDuplicateReplyError(item) {
  if (item.type !== 'assistant_message' || item.messageId || !item.text.startsWith('[Error] ')) return false
  // Paseo appends this diagnostic after an already projected Pi failure.
  return isReplyId(/responseId=([^,) ]+)/.exec(item.text)?.[1])
}

export function modelSource(model) {
  return {
    model: model.id, groupId: model.group_id > 0 ? String(model.group_id) : undefined,
    groupName: model.group_name || undefined, api: model.api, provider: model.provider,
  }
}

export function nativeReplySource(message) {
  const finishReason = message.stopReason
  const status = finishReason === 'aborted' ? 'cancelled' : finishReason === 'error' ? 'failed' : 'done'
  const usage = message.usage
  // Pi initializes usage to zero before receiving a response from the gateway.
  const measured = usage && (usage.input || usage.output || usage.cacheRead || usage.cacheWrite || usage.totalTokens)
  const route = message.iagentReply?.source
  const provider = message.provider || ''
  const legacyGroup = /^iagent-(\d+)$/.exec(provider)?.[1]
  return {
    model: route?.model || message.model || undefined,
    api: route?.api || message.api || undefined,
    provider: route?.provider || (provider !== 'iagent-workspace' && !legacyGroup ? provider || undefined : undefined),
    groupId: route?.groupId || legacyGroup,
    groupName: route?.groupName,
    durationMs: route?.durationMs,
    inputTokens: measured ? usage.input : undefined,
    outputTokens: measured ? usage.output : undefined,
    finishReason,
    status,
    error: status === 'failed' ? message.errorMessage || '请求失败' : status === 'cancelled' ? '用户停止' : undefined,
  }
}

// Pi emits message_end before appending that same object to its native JSONL.
export function trackReply(source) {
  let id, started
  return event => {
    if (event.type === 'turn_start' || event.type === 'message_start' && event.message.role === 'assistant') {
      id ??= prefix + randomUUID()
      started ??= performance.now()
    }
    if (event.type === 'message_end' && event.message.role === 'assistant') {
      event.message.iagentReply = {
        id: id ?? prefix + randomUUID(),
        source: { ...source, durationMs: started === undefined ? undefined : Math.round(performance.now() - started) },
      }
      id = started = undefined
      return event.message.iagentReply.id
    }
    return id
  }
}

function failureText(message) {
  if (!['error', 'aborted'].includes(message.stopReason) || message.content.some(part => part.type === 'text' && part.text)) return
  return nativeReplySource(message).error
}

function projectedMessage(message, id, placeholder) {
  const { iagentReply, ...rest } = message
  return {
    ...rest, responseId: id,
    content: placeholder ? [...message.content, { type: 'text', text: placeholder }] : message.content,
  }
}

// Paseo 0.18 replays the native JSONL directly. Its parser retains extension
// fields, but its history mapper only uses responseId as an identity. Adapt
// that mapper at the same boundary as live RPC, leaving provider IDs intact.
export async function installPaseoReplyHistory() {
  const path = new URL('./agent/providers/pi/history-mapper.js', import.meta.resolve('@getpaseo/server'))
  const { PiHistoryMapper } = await import(path)
  const mapAssistant = PiHistoryMapper.prototype.mapAssistantMessage
  PiHistoryMapper.prototype.mapAssistantMessage = function (message) {
    const id = message.iagentReply?.id
    return mapAssistant.call(this, isReplyId(id) ? projectedMessage(message, id, failureText(message)) : message)
  }
}

// Paseo uses the RPC responseId for its live timeline and when hydrating a fork.
// Give it the same unique alias on both paths while Pi keeps the upstream ID in
// its own state and on disk for provider-specific continuation.
export function paseoReplySession(session, source) {
  return new Proxy(session, {
    get(target, key) {
      if (key === 'subscribe') return listener => {
        const track = trackReply(source)
        return target.subscribe(event => {
          const id = track(event)
          if (event.type === 'agent_end') return listener({
            ...event,
            messages: event.messages.map(message => message.iagentReply && message.stopReason === 'error'
              ? projectedMessage(message, message.iagentReply.id) : message),
          })
          if (!['message_start', 'message_end'].includes(event.type) || event.message.role !== 'assistant') return listener(event)
          const placeholder = event.type === 'message_end' && failureText(event.message)
          const message = projectedMessage(event.message, id, placeholder)
          if (placeholder) listener({
            type: 'message_update', message,
            assistantMessageEvent: { type: 'text_delta', contentIndex: message.content.length - 1, delta: placeholder, partial: message },
          })
          listener({ ...event, message })
        })
      }
      const value = Reflect.get(target, key, target)
      return typeof value === 'function' ? value.bind(target) : value
    },
  })
}
