import { getBuiltinProviders, getBuiltinModels } from '@earendil-works/pi-ai/providers/all'
import { getSupportedThinkingLevels } from '@earendil-works/pi-ai/models'

const wireAPIs = new Set(['openai-responses', 'openai-completions', 'anthropic-messages', 'google-generative-ai'])
const levelOrder = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']
const aliases = {
  openai: ['openai', 'openai-codex'], anthropic: ['anthropic'], claude: ['anthropic'],
  google: ['google', 'google-vertex'], gemini: ['google', 'google-vertex'], antigravity: ['google', 'anthropic'],
  grok: ['xai'], xai: ['xai'], kimi: ['moonshotai', 'moonshotai-cn', 'kimi-coding'],
  moonshot: ['moonshotai', 'moonshotai-cn', 'kimi-coding'], minimax: ['minimax', 'minimax-cn'],
  qwen: ['qwen-token-plan', 'qwen-token-plan-cn'], bailian: ['qwen-token-plan-cn', 'qwen-token-plan'],
  zhipu: ['zai', 'zai-coding-cn'], zai: ['zai', 'zai-coding-cn'], xiaomi: ['xiaomi'],
}
const tail = id => id.toLowerCase().split(/[/:]/).at(-1)
const normalized = id => tail(id).replace(/[^a-z0-9]/g, '')
const providers = getBuiltinProviders()
const exact = new Map()
const byTail = new Map()
for (const provider of providers) {
  for (const model of getBuiltinModels(provider)) {
    for (const [index, id] of [[exact, model.id], [byTail, normalized(model.id)]]) {
      const models = index.get(id) || []
      models.push(model)
      index.set(id, models)
    }
  }
}

function inferProvider(entry) {
  const id = tail(entry.id)
  if (/^(gpt-|o[1-9][-.]|codex-)/.test(id)) return 'openai'
  if (id.startsWith('claude')) return 'anthropic'
  if (/^gem(ini|ma)/.test(id)) return 'google'
  if (id.startsWith('grok')) return 'xai'
  if (id.startsWith('kimi')) return id.startsWith('kimi-coding') ? 'kimi-coding' : 'moonshotai'
  if (id.startsWith('glm')) return 'zai'
  if (id.startsWith('mimo')) return 'xiaomi'
  if (/^(mistral|codestral|devstral|pixtral|ministral)/.test(id)) return 'mistral'
  return ['deepseek', 'qwen', 'minimax'].find(provider => id.startsWith(provider))
}

function referenceFor(entry) {
  const platform = (entry.model_platform || entry.platform || '').toLowerCase()
  const inferred = inferProvider(entry)
  const group = [entry.provider, ...(aliases[platform] || [platform])].filter(Boolean)
  const preferred = [...group, inferred, ...Object.values(aliases).flat()].filter(Boolean)
  const sameID = exact.get(entry.id) || []
  const matches = byTail.get(normalized(entry.id)) || []
  const find = (candidates, names) => names.map(name => candidates.find(model => model.provider === name)).find(Boolean)
  return find(sameID, group) ?? find(sameID, preferred) ?? find(matches, preferred) ?? sameID[0] ?? matches[0]
}

function transport(entry, reference, provider) {
  if (wireAPIs.has(entry.api) && entry.api_source !== 'catalog') return entry.api
  if (wireAPIs.has(reference?.api)) return reference.api
  if (reference?.api === 'openai-codex-responses' || reference?.api === 'azure-openai-responses') return 'openai-responses'
  if (reference?.api === 'google-vertex' || ['google', 'google-vertex'].includes(provider)) return 'google-generative-ai'
  if (provider === 'anthropic' || inferProvider(entry) === 'anthropic') return 'anthropic-messages'
  if (provider === 'openai' && entry.platform === 'openai') return 'openai-responses'
  if (wireAPIs.has(entry.api)) return entry.api
  return 'openai-completions'
}

const priceKeys = {
  input_price: 'input', output_price: 'output', cache_read_price: 'cacheRead',
  cache_write_price: 'cacheWrite', cache_write_1h_price: 'cacheWrite1h',
}

export function describeModel(entry) {
  const reference = referenceFor(entry)
  const platform = (entry.model_platform || entry.platform || '').toLowerCase()
  const inferred = inferProvider(entry)
  const platformProviders = aliases[platform] || [platform]
  const provider = entry.provider || (platformProviders.includes(reference?.provider) ? reference.provider : inferred || reference?.provider)
    || aliases[platform]?.[0] || platform || 'unknown'
  // An aggregator can identify a model's size and input support without
  // supplying the wire settings for the platform hosting this group.
  const wireReference = reference?.provider === provider ? reference : undefined
  const api = transport(entry, wireReference, provider)
  const listed = entry.thinking_levels?.map(level => level === 'none' ? 'off' : level).filter(level => levelOrder.includes(level)) || []
  const reasoning = entry.reasoning ?? (listed.length ? listed.some(level => level !== 'off')
    : reference?.reasoning ?? /^(o[1-9](?:$|[.-])|gpt-[5-9](?:$|[.-])|deepseek-(?:r1|reasoner|v4)|gemini-(?:2\.5|[3-9])|claude-(?:3[-.]7|(?:opus|sonnet|haiku)[-.][4-9]))/.test(tail(entry.id)))
  const thinkingLevelMap = { ...reference?.thinkingLevelMap, ...entry.thinking_level_map }
  for (const level of ['xhigh', 'max']) {
    if (!reference && listed.includes(level) && thinkingLevelMap[level] === undefined) thinkingLevelMap[level] = level
  }
  const supported = reasoning ? getSupportedThinkingLevels({reasoning, thinkingLevelMap}) : []
  const ceiling = levelOrder.indexOf(entry.max_reasoning_effort === 'none' ? 'off' : entry.max_reasoning_effort)
  const thinking = ['omit', ...supported.filter(level => {
    const mapped = levelOrder.indexOf(thinkingLevelMap[level])
    return (!entry.thinking_levels?.length || listed.includes(level)) &&
      (ceiling < 0 || Math.max(mapped, levelOrder.indexOf(level)) <= ceiling)
  })]
  // Keep adapter clamping in step with the levels exposed to the workbench.
  for (const level of levelOrder) {
    if (reasoning && !thinking.includes(level)) thinkingLevelMap[level] = null
  }
  const nativeCompat = api === wireReference?.api ? wireReference.compat : undefined
  const compat = {
    ...(api === 'openai-completions' && !nativeCompat ? {supportsStore:false, maxTokensField:'max_tokens'} : {}),
    ...(api === 'openai-completions' && provider === 'deepseek'
      ? {thinkingFormat:'deepseek', requiresReasoningContentOnAssistantMessages:true, supportsReasoningEffort:true} : {}),
    ...nativeCompat, ...entry.compat,
  }
  const thinkingProtocol = entry.thinking_protocol ?? (api === 'anthropic-messages' && reasoning
    ? ((compat.forceAdaptiveThinking ?? /^claude-(?:opus|sonnet)[-.](?:[5-9]|4[-.][6-9])/.test(tail(entry.id))) ? 'adaptive' : 'legacy') : undefined)
  if (api === 'anthropic-messages' && ['adaptive','legacy','budget'].includes(thinkingProtocol)) compat.forceAdaptiveThinking = thinkingProtocol === 'adaptive'
  const pricing = { ...entry.default_pricing }
  for (const [key, native] of Object.entries(priceKeys)) {
    if (pricing[key] == null && Number.isFinite(reference?.cost[native])) pricing[key] = reference.cost[native] / 1e6
  }
  if (pricing.found === undefined && reference) pricing.found = true
  return {
    ...entry, api, provider, reasoning, thinking_levels: thinking, thinking_level_map: thinkingLevelMap,
    thinking_protocol: thinkingProtocol, interleaved: entry.interleaved ?? reference?.interleaved,
    compat, default_pricing: Object.keys(pricing).length ? pricing : undefined,
    context_source: entry.context_source || (entry.context_length || entry.max_input_tokens ? 'catalog' : reference?.contextWindow ? 'pi' : 'default'),
    output_source: entry.output_source || (entry.max_output_tokens ? 'catalog' : reference?.maxTokens ? 'pi' : 'default'),
    input: entry.input?.length ? entry.input : (reference?.input || ['text']),
    input_limits: entry.input_limits ?? reference?.inputLimits,
    prompt_cache: entry.prompt_cache ?? reference?.promptCache,
    context_length: entry.context_length || entry.max_input_tokens || reference?.contextWindow || 128000,
    max_output_tokens: entry.max_output_tokens || reference?.maxTokens || 16384,
  }
}

export function protocolBase(origin, api) {
  if (api === 'anthropic-messages') return origin
  return origin + (api === 'google-generative-ai' ? '/v1beta' : '/v1')
}

export function supportsNativeWebSearch(info) {
  return info?.api === 'anthropic-messages' || info?.api === 'openai-responses' || info?.api === 'google-generative-ai'
    || (info?.api === 'openai-completions' && info.provider === 'openai')
}

export function piModel(entry, baseUrl) {
  const info = describeModel(entry)
  const reference = referenceFor(entry)
  const rate = info.user_rate_multiplier ?? info.rate_multiplier ?? 1
  const cost = {}
  for (const [key, native] of Object.entries(priceKeys)) {
    const value = info.default_pricing?.[key]
    if (Number.isFinite(value) || native !== 'cacheWrite1h') cost[native] = (Number.isFinite(value) ? value * 1e6 : 0) * rate
  }
  return {
    id: info.id, name: info.name || info.id, input: info.input.filter(value => value === 'text' || value === 'image'),
    api: info.api, provider: info.provider, baseUrl: baseUrl ?? (info.api === reference?.api && info.provider === reference?.provider ? reference.baseUrl : ''),
    reasoning: info.reasoning, thinkingLevelMap: info.thinking_level_map,
    inputLimits: info.input_limits, promptCache: info.prompt_cache, compat: info.compat,
    contextWindow: info.context_length, maxTokens: Math.min(info.max_output_tokens, info.context_length), cost,
  }
}

export function responsesPayload(body, info, settings) {
  const out = { ...body, model: info.id, store: false }
  if (settings.thinking === 'omit' || !info.thinking_levels?.includes(settings.thinking)) delete out.reasoning
  else {
    const mapped = info.thinking_level_map?.[settings.thinking]
    const effort = mapped ?? (settings.thinking === 'off' ? 'none' : settings.thinking)
    out.reasoning = { ...body.reasoning, effort }
  }
  return out
}
