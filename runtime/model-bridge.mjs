import { responsesPayload } from './coding-models.mjs'

const routes = {
  'v1/responses': 'openai-responses',
  'v1/chat/completions': 'openai-completions',
  'v1/messages': 'anthropic-messages',
}
const geminiAction = /^v1beta\/models\/[^?#]+:(generateContent|streamGenerateContent)$/
const budgets = { minimal: 1024, low: 2048, medium: 8192, high: 16384, xhigh: 24576, max: 32768 }

export function bridgeRoute(path) {
  return Object.hasOwn(routes,path) ? routes[path] : geminiAction.test(path) ? 'google-generative-ai' : undefined
}

export function bridgeRequest(path, query, headers, body, request, state) {
  const info = state.model
  const rules = [request.rules && 'Follow these instructions from the selected project when working in it.\n\n' + request.rules,
    request.guidance].filter(Boolean).join('\n\n')
  const auth = { 'Content-Type': 'application/json' }
  const level = info.reasoning && info.thinking_levels.includes(state.thinking) ? state.thinking : 'omit'
  const effort = info.thinking_level_map?.[level] ?? level
  const out = { ...body, model: info.id }
  if (path === 'v1/responses') {
    auth.Authorization = `Bearer ${request.key}`
    if (rules) out.instructions = [out.instructions, rules].filter(Boolean).join('\n\n')
    return { path, headers: auth, body: responsesPayload(out, info, state) }
  }
  if (path === 'v1/chat/completions') {
    auth.Authorization = `Bearer ${request.key}`
    if (rules) {
      const messages = [...(body.messages || [])]
      const index = messages.findIndex(message => ['system', 'developer'].includes(message.role))
      if (index < 0) messages.unshift({ role: 'system', content: rules })
      else {
        const message = messages[index]
        messages[index] = { ...message, content: Array.isArray(message.content)
          ? [...message.content, { type: 'text', text: rules }]
          : [message.content, rules].filter(Boolean).join('\n\n') }
      }
      out.messages = messages
    }
    const compat = info.compat || {}
    if (level === 'omit') {
      for (const field of ['thinking', 'reasoning', 'reasoning_effort', 'enable_thinking']) delete out[field]
      if (out.chat_template_kwargs) {
        out.chat_template_kwargs = {...out.chat_template_kwargs}
        for (const field of ['thinking', 'reasoning_effort', 'enable_thinking']) delete out.chat_template_kwargs[field]
        if (!Object.keys(out.chat_template_kwargs).length) delete out.chat_template_kwargs
      }
      if (compat.thinkingTokenBudgetField) delete out[compat.thinkingTokenBudgetField]
    } else if (compat.thinkingFormat === 'deepseek') {
      out.thinking = { type: level === 'off' ? 'disabled' : 'enabled' }
      if (compat.supportsReasoningEffort && level !== 'off') out.reasoning_effort = effort
      else delete out.reasoning_effort
    } else if ((!compat.thinkingFormat || compat.thinkingFormat === 'openai') && compat.supportsReasoningEffort !== false) {
      out.reasoning_effort = level === 'off' && effort === 'off' ? 'none' : effort
    }
    return { path, headers: auth, body: out }
  }
  if (path === 'v1/messages') {
    auth['x-api-key'] = request.key
    auth['anthropic-version'] = headers['anthropic-version'] || '2023-06-01'
    const betas = headers['anthropic-beta']?.split(',').filter(beta =>
      (level !== 'omit' && info.interleaved !== false) || !beta.trim().startsWith('interleaved-thinking-'))
    if (betas?.length) auth['anthropic-beta'] = betas.join(',')
    if (rules) out.system = [...(Array.isArray(body.system) ? body.system : body.system ? [{type:'text', text:body.system}] : []), {type:'text', text:rules}]
    if (level === 'omit' || level === 'off' || info.thinking_protocol !== 'adaptive') {
      if (out.output_config?.effort !== undefined) {
        const { effort: _, ...config } = out.output_config
        if (Object.keys(config).length) out.output_config = config
        else delete out.output_config
      }
    }
    if (level === 'omit') delete out.thinking
    else if (level === 'off') out.thinking = { type: 'disabled' }
    else if (info.thinking_protocol === 'adaptive') {
      out.thinking = { type: 'adaptive', display: body.thinking?.display || 'summarized' }
      out.output_config = {...out.output_config, effort: effort === 'minimal' ? 'low' : effort}
    } else if (body.thinking?.type !== 'enabled' && out.max_tokens > 1024) {
      out.thinking = { type: 'enabled', budget_tokens: Math.min(budgets[level], out.max_tokens - 1) }
    }
    return { path, headers: auth, body: out }
  }
  auth['x-goog-api-key'] = request.key
  delete out.model
  const [, action] = geminiAction.exec(path)
  path = (info.platform === 'antigravity' ? 'antigravity/' : '') + 'v1beta/models/' + encodeURIComponent(info.id.replace(/^models\//, '')) + ':' + action
  const params = new URLSearchParams(query)
  if (params.get('alt') === 'sse') path += '?alt=sse'
  if (rules) {
    out.systemInstruction = { ...body.systemInstruction, parts: [...(body.systemInstruction?.parts || []), {text:rules}] }
  }
  if (level === 'omit' && out.generationConfig?.thinkingConfig) {
    const { thinkingConfig: _, ...config } = out.generationConfig
    out.generationConfig = config
  } else if (level !== 'omit' && !out.generationConfig?.thinkingConfig) {
    out.generationConfig = {...out.generationConfig, thinkingConfig: level === 'off'
      ? {thinkingBudget:0} : {includeThoughts:true, thinkingBudget:budgets[level]}}
  }
  return { path, headers: auth, body: out }
}

export function hasTextDelta(api, event) {
  const data = event.split(/\r?\n/).filter(line => line.startsWith('data:')).map(line => line.slice(5).trimStart()).join('\n')
  let value
  try { value = JSON.parse(data) } catch { return false }
  if (!value || typeof value !== 'object') return false
  if (api === 'openai-responses') return value.type === 'response.output_text.delta' && !!value.delta
  if (api === 'openai-completions') return Array.isArray(value.choices) && value.choices.some(choice => !!choice?.delta?.content)
  if (api === 'anthropic-messages') return value.delta?.type === 'text_delta' && !!value.delta.text
    || value.content_block?.type === 'text' && !!value.content_block.text
  return Array.isArray(value.candidates) && value.candidates.some(candidate => {
    const parts = candidate?.content?.parts
    return Array.isArray(parts) && parts.some(part => part && !part.thought && !!part.text)
  })
}
