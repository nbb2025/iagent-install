import { randomBytes, randomUUID, timingSafeEqual } from 'node:crypto'
import { mkdirSync, rmSync } from 'node:fs'
import { RunSettings, configFingerprint } from './run-settings.mjs'
import { installPaseoReplyHistory, isDuplicateReplyError, isReplyId, modelSource } from './reply-source.mjs'
import { createServer } from 'node:http'
import { join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { setTimeout as sleep } from 'node:timers/promises'
import { Readable, Transform } from 'node:stream'
import { StringDecoder } from 'node:string_decoder'
import { pipeline } from 'node:stream/promises'
import { fileURLToPath } from 'node:url'
import { messageAttachments } from './message-attachments.mjs'
import { createSessionManagement } from './session-management.mjs'
import { createComputerUse } from './computer-use.mjs'
import { DEFAULT_IMAGE_MODEL, generateImages, readGeneratedImage } from './image-generation.mjs'
import { allowsSubagentTool, createSubagents, orchestrationGuidance, runSubagent, SubagentError } from './subagents.mjs'

if (process.platform !== 'win32') process.umask(0o077)
const write = value => process.stdout.write(`${JSON.stringify(value)}\n`)
const startup = phase => write({ event: 'startup', value: phase })
// Report the phase before loading the Paseo and Pi SDKs.
startup('imports')
const [
  { createPaseoDaemon, createRootLogger, hashDaemonPassword },
  { createPaseoApi },
  { DaemonClient },
  { describeModel },
  { bridgeRoute, bridgeRequest, hasTextDelta },
  { executeNativeWebSearch, WebSearchError },
  { createSessionTools },
  { createDeviceExtensions },
] = await Promise.all([
  import('@getpaseo/server'),
  import('@getpaseo/client'),
  import('@getpaseo/client/internal/daemon-client'),
  import('./coding-models.mjs'),
  import('./model-bridge.mjs'),
  import('./web-search.mjs'),
  import('./session-tools.mjs'),
  import('./device-extensions.mjs'),
])

startup('bridge.setup')
const root = resolve(process.argv[2])
const api = process.argv[3]
const webOrigin = process.env.IAGENT_WEB_ORIGIN || api
const home = join(root, 'paseo')
const settings = new RunSettings(join(home, 'run-settings'))
const piHome = join(home, 'pi')
mkdirSync(piHome, { recursive: true, mode: 0o700 })
const credential = randomBytes(32).toString('hex')
const observedRuns = new Set()
function notifyActivity(chat, phase) {
  write({ event: 'session.activity', value: { chat, phase } })
}
function recordActivity(chat, phase, value = settings.get(chat)) {
  observedRuns.add(chat)
  if (value.lastRun !== phase) {
    value.lastRun = phase
    settings.save(chat, value)
  }
  notifyActivity(chat, phase)
}
const capabilities = createComputerUse(piHome, { stopTurn: chat => stopTurn(chat, 'stop') })
const requests = new Map()
const running = new Map()
const uuid = /^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i
const subagents = createSubagents({
  bridgeSecret: credential, resolveKey: refreshModelCredential,
  emit: value => write({ event: 'subagents.changed', value }),
  launch(child, prompt, report) {
    // A per-session environment stays local to the in-process Pi runtime.
    return runSubagent({
      IAGENT_PASEO_BRIDGE: bridgeOrigin, IAGENT_PASEO_CREDENTIAL: child.credential,
      IAGENT_PASEO_CHAT: child.record.item.childId, IAGENT_PASEO_PI_HOME: piHome, IAGENT_PASEO_SUBAGENT: '1',
    }, { cwd: child.request.workdir || root, prompt, signal: child.abort.signal, report })
  },
})
let notification
function changed() {
  if (!notification) notification = setTimeout(() => {
    notification = undefined
    write({ event: 'changed' })
  }, 32)
}

function reply(res, status, value) {
  res.writeHead(status, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' })
  res.end(JSON.stringify(value))
}

async function jsonBody(req) {
  let size = 0
  const chunks = []
  for await (const chunk of req) {
    size += chunk.length
    if (size > 16 * 1024 * 1024) throw new Error('请求内容过大')
    chunks.push(chunk)
  }
  return JSON.parse(Buffer.concat(chunks).toString())
}

function requestDevice(value, signal, approval) {
  const id = randomUUID()
  return new Promise((resolve,reject) => {
    const stop = () => {
      requests.delete(id)
      approval?.(id, false)
      write({ event:'tool.cancel', id })
      reject(new Error('操作已取消'))
    }
    const settle = (problem,result) => {
      signal.removeEventListener('abort', stop)
      approval?.(id, false)
      if (problem) reject(new Error(problem))
      else resolve(result)
    }
    requests.set(id, { settle, approval: pending => approval?.(id, pending) })
    if (signal.aborted) return stop()
    signal.addEventListener('abort',stop,{once:true})
    write({event:'tool',value:{...value,id}})
  })
}

function refreshModelCredential({ user, group, model, sessionToken }, signal) {
  return requestDevice({ tool: 'credentials.refresh', user, group, model, sessionToken }, signal)
}

function invalidateCredentials(request, status) {
  if (status === 401 || status === 403) {
    write({event:'tool',value:{id:randomUUID(),tool:'credentials.invalidate',user:request.user,group:request.group}})
  }
}

function allowsDeviceTools(turn) {
  return turn.state.mode === 'agent' && !turn.request.compact
}

function restrictResponsesTools(body, allowed) {
  // Responses can replay declarations from the transcript. Remove device
  // tools there too when the current turn cannot execute them.
  if (Array.isArray(body.tools)) body.tools = body.tools.filter(allowed)
  if (Array.isArray(body.input)) {
    body.input = body.input.flatMap(item => {
      if (!Array.isArray(item?.tools)) return [item]
      const tools = item.tools.filter(allowed)
      return item.type === 'additional_tools' && !tools.length ? [] : [{ ...item, tools }]
    })
  }
}

function childRunState(child) {
  const parent = settings.get(child.request.chat)
  const permissions = ['ask', 'edits', 'auto']
  const ceiling = Math.min(permissions.indexOf(parent.permission), permissions.indexOf(child.state.permission))
  const mode = child.readOnly || parent.mode === 'plan' ? 'plan' : 'agent'
  return { ...child.state, mode, permission: mode === 'plan' ? 'ask' : permissions[ceiling] || 'ask' }
}

function restrictChildTools(body, protocol, readOnly) {
  const allowed = tool => allowsSubagentTool(readOnly, tool?.name) && tool.name !== 'project.instructions'
  if (protocol === 'openai-responses') {
    restrictResponsesTools(body, tool => tool?.type === 'function' && allowed(tool))
  } else if (Array.isArray(body.tools)) {
    if (protocol === 'openai-completions') body.tools = body.tools.filter(tool => tool?.type === 'function' && allowed(tool.function))
    if (protocol === 'anthropic-messages') body.tools = body.tools.filter(tool => allowed(tool) && (!tool.type || tool.type === 'custom'))
    if (protocol === 'google-generative-ai') body.tools = body.tools.flatMap(tool => {
      const functionDeclarations = Array.isArray(tool?.functionDeclarations) ? tool.functionDeclarations.filter(allowed) : []
      return functionDeclarations.length ? [{ functionDeclarations }] : []
    })
  }
}

const bridge = createServer(async (req, res) => {
  const [pathname, query] = req.url.split('?', 2)
  const match = /^\/([^/]+)\/(.+)$/.exec(pathname)
  const protocol = match && bridgeRoute(match[2])
  const localKey = protocol === 'anthropic-messages' ? req.headers['x-api-key']
    : protocol === 'google-generative-ai' ? req.headers['x-goog-api-key'] : undefined
  const presented = localKey || req.headers.authorization?.replace(/^Bearer /, '') || ''
  const authorization = Buffer.from(presented)
  const expected = Buffer.from(credential)
  const rootAuth = authorization.length === expected.length && timingSafeEqual(authorization, expected)
  const child = rootAuth ? undefined : subagents.authenticate(presented)
  if (!rootAuth && !child) return reply(res, 401, { error: '无效的本机请求' })
  if (child && (match?.[1] !== child.record.item.childId || (!protocol && !['config', 'tool'].includes(match[2])))) {
    return reply(res, 403, { error: 'Subagent credentials are scoped to their own model and allowed project tools.' })
  }
  const turn = child || (match && running.get(match[1]))
  if (match?.[2] === 'config' && req.method === 'GET' && uuid.test(match[1])) {
    try {
      if (child) return reply(res, 200, { ...subagents.config(child), state: childRunState(child) })
      const state = settings.get(match[1])
      return reply(res, 200, { state, model: state.model, deviceTools: await capabilities.toolConfig() })
    } catch (error) { return reply(res, 500, {error:error.message}) }
  }
  if (req.method !== 'POST' || !turn || turn.abort.signal.aborted) return reply(res, 409, { error: '没有正在运行的会话轮次' })
  const webSearch = match[2] === 'web_search'
  const imageGeneration = match[2] === 'image_generate'
  const computerUse = match[2] === 'computer_use'
  const orchestration = match[2] === 'subagents'
  if ((imageGeneration || computerUse) && !allowsDeviceTools(turn)) {
    return reply(res, 403, { error: '生图和电脑操作仅在代理模式可用' })
  }
  if (webSearch && turn.state.webSearch === false) return reply(res,403,{error:'本会话已关闭联网搜索'})
  if (!webSearch && !imageGeneration && !computerUse && !orchestration && match[2] !== 'tool' && (!protocol || protocol !== turn.state.model.api)) return reply(res,404,{error:'无效的模型协议'})
  const cancellation = new AbortController()
  const cancel = () => cancellation.abort()
  res.on('close', cancel)
  const signal = AbortSignal.any([turn.abort.signal, cancellation.signal])
  try {
    const body = await jsonBody(req)
    signal.throwIfAborted()
    if (orchestration) {
      sessions.ensureOpen(match[1])
      const value = await subagents.call(turn, body?.tool, body?.args === undefined ? {} : body.args, signal)
      if (!res.destroyed) reply(res, 200, { value })
      return
    }
    const state = child ? childRunState(child) : turn.state
    if (match[2] === 'tool') {
      if ((!turn.request.project && body?.tool !== 'ask_user') || !body?.args || typeof body.tool !== 'string') return reply(res, 403, { error: '请先选择项目' })
      if (body.tool.startsWith('credentials.')) return reply(res,403,{error:'无效的项目工具'})
      if (child && !allowsSubagentTool(state.mode === 'plan', body.tool)) return reply(res, 403, { error: 'This tool is outside the subagent permission scope.' })
      // Route fields and approval attribution are set by the bridge. Only accept tool arguments here.
      const args = Object.fromEntries(['path', 'text', 'version', 'old', 'replacement', 'command', 'options', 'offset', 'limit', 'stage']
        .filter(key => Object.hasOwn(body.args, key)).map(key => [key, body.args[key]]))
      const attribution = child ? { subagent: subagents.attribution(child), turnId: turn.request.turn } : {}
      const approval = child ? (id, pending) => subagents.updateApproval(child, id, pending) : undefined
      const value = await requestDevice({ ...args, ...attribution, chat: turn.request.chat, project: turn.request.project,
        tool: body.tool, mode: state.mode, permission: state.permission }, signal, approval)
      return reply(res, 200, { value })
    }
    if (computerUse) {
      const value = await capabilities.executeTool(match[1], body, signal)
      changed()
      return reply(res, 200, { value })
    }
    if (imageGeneration) {
      const selection = capabilities.imageSelection()
      const { user, sessionToken, group } = turn.request
      const value = await generateImages({
        api, webOrigin, piHome, chat: match[1], project: turn.request.project ? turn.request.workdir : '', signal, selection,
        resolveCredentials: (model, overrideModel, imageEdit) => requestDevice({
          tool: 'credentials.image.resolve', user, sessionToken, group, imageGroupId: selection.groupId,
          model: model || DEFAULT_IMAGE_MODEL, overrideModel, imageAutomatic: !model, imageEdit,
        }, signal),
        onAuthFailure: (_status, { groupId, cacheVersion }) => requestDevice({
          tool: 'credentials.image.invalidate', user, imageGroupId: groupId, cacheVersion,
        }, signal),
      }, body)
      if (!res.destroyed) reply(res, 200, { value })
      return
    }
    const mark = (phase, at = Date.now()) => {
      if (child || turn[phase]) return
      turn[phase] = true
      write({ event: 'timing', value: { chat: turn.request.chat, turn: turn.request.turn, phase, at } })
    }
    if (turn.request.sessionToken && Date.now() - turn.request.grantCheckedAt > 120000) {
      try {
        const key = await refreshModelCredential(turn.request, signal)
        signal.throwIfAborted()
        if (typeof key !== 'string' || !key) throw new Error('无法读取模型凭据')
        turn.request.key = key
        child?.lease.secrets.add(key)
        turn.request.grantCheckedAt=Date.now()
      } catch (error) {
        if (turn.state.mode==='goal') settings.settle(turn.request.chat,'paused',error.message)
        return reply(res,403,{error:webSearch ? error.message : {message:error.message}})
      }
    }
    if (webSearch) {
      const value = await executeNativeWebSearch({ api, query: body?.query, key: turn.request.key, model: turn.state.model, signal })
      return reply(res,200,{value})
    }
    if (turn.state.mode === 'goal' && !settings.next(turn.request.chat)) {
      changed()
      return reply(res,409,{error:{message:'目标已暂停，请查看运行设置'}})
    }
    const requestedAt = Date.now()
    mark('modelRequested', requestedAt)
    const upstream = bridgeRequest(match[2], query, req.headers, body, turn.request, state)
    if (child) restrictChildTools(upstream.body, protocol, state.mode === 'plan')
    else if (protocol === 'openai-responses') restrictResponsesTools(upstream.body, tool => {
      if (tool.name === 'generate_images') return allowsDeviceTools(turn)
      if (tool.name === 'computer_use') return allowsDeviceTools(turn) && turn.deviceTools.computerUse
      return true
    })
    const response = await fetch(`${api}/${upstream.path}`, {
      method: 'POST', redirect: 'error', signal,
      headers: upstream.headers, body: JSON.stringify(upstream.body),
    })
    invalidateCredentials(turn.request, response.status)
    if (!response.ok && turn.state.mode === 'goal') settings.settle(turn.request.chat, 'paused', '模型服务返回 HTTP ' + response.status)
    res.writeHead(response.status, { 'Content-Type': response.headers.get('content-type') || 'application/json' })
    if (!response.body) return res.end()
    const stream = Readable.fromWeb(response.body)
    if (child || turn.firstToken || !response.ok || !response.headers.get('content-type')?.includes('text/event-stream')) {
      await pipeline(stream, res, { signal })
    } else {
      let tail = ''
      const decoder = new StringDecoder('utf8')
      const probe = new Transform({ transform(chunk, _, next) {
        if (!turn.firstToken) {
          const events = (tail + decoder.write(chunk)).split(/\r?\n\r?\n/)
          tail = events.pop().slice(-1024 * 1024)
          if (events.some(event => hasTextDelta(protocol, event))) {
            mark('textRequested', requestedAt)
            mark('firstToken')
          }
        }
        next(null, chunk)
      } })
      await pipeline(stream, probe, res, { signal })
    }
  } catch (error) {
    if (error instanceof WebSearchError) invalidateCredentials(turn.request, error.status)
    if (!signal.aborted && !res.headersSent) reply(res, error instanceof WebSearchError || error instanceof SubagentError ? error.status : 502, { error: error.message, errorCode: error.errorCode })
    else if (!res.writableEnded) res.destroy()
  } finally {
    res.removeListener('close', cancel)
  }
})
await new Promise((resolve, reject) => bridge.once('error', reject).listen(0, '127.0.0.1', resolve))
const bridgeOrigin = `http://127.0.0.1:${bridge.address().port}`
await installPaseoReplyHistory()
startup('daemon.create')
const disabledSpeechProvider = { provider: 'local', explicit: true, enabled: false }
const daemon = await createPaseoDaemon({
  listen: '127.0.0.1:0', paseoHome: home, agentStoragePath: join(home, 'agents'),
  staticDir: join(home, 'static'), corsAllowedOrigins: [],
  auth: { password: hashDaemonPassword(credential) }, agentClients: {}, relayEnabled: false,
  tools: { enabled: false }, mcpEnabled: false, pluginsEnabled: false,
  usageEnabled: false, browserToolsEnabled: false, mcpDebug: false,
  speech: {
    localModelsDir: join(home, 'models', 'local-speech'),
    providers: {
      dictationStt: disabledSpeechProvider,
      voiceTurnDetection: disabledSpeechProvider,
      voiceStt: disabledSpeechProvider,
      voiceTts: disabledSpeechProvider,
    },
  },
  providerOverrides: {
    claude: { enabled: false },
    codex: { enabled: false },
    copilot: { enabled: false },
    opencode: { enabled: false },
    omp: { enabled: false },
    pi: {
      command: [process.execPath, fileURLToPath(new URL('./paseo-pi.mjs', import.meta.url))],
      env: { IAGENT_PASEO_BRIDGE: bridgeOrigin, IAGENT_PASEO_CREDENTIAL: credential, IAGENT_PASEO_PI_HOME: piHome },
    },
  },
}, createRootLogger({ level: 'fatal', format: 'json' }, { paseoHome: home, file: false }), {
  // The workbench terminal is handled by the Go agent.
  lazyTerminalWorker: true,
  // pluginsEnabled gates configured plugins. The built-in loader runs independently.
  builtinPlugins: { ids: new Set(), async load() {} },
})
startup('daemon.start')
await daemon.start()
startup('driver.connect')
const target = daemon.getListenTarget()
const driver = new DaemonClient({ clientId: randomUUID(), clientType: 'cli', url: `ws://127.0.0.1:${target.port}/ws`, password: credential })
const client = createPaseoApi(driver)
await driver.connect()
const extensions = createDeviceExtensions(piHome)
const uploads = messageAttachments(piHome)
const sessions = createSessionManagement({
  daemon, driver, piHome, running,
  clearSessionFiles(chat) {
    subagents.clear(chat)
    extensions.forget(chat)
    sessionTools.forget(chat)
    uploads.forget(chat)
    rmSync(join(piHome, 'generated', chat), { recursive: true, force: true })
    observedRuns.delete(chat)
    notifyActivity(chat, 'idle')
    rmSync(settings.file(chat), { force: true })
    settings.forget(chat)
  },
})
const sessionTools = createSessionTools({piHome,daemon,driver,settings,sessions,running,changed,timelineMessage})
const reloading = new Set()
startup('sessions.recover')
await sessions.recover()
// Populate the first activity snapshot while reading the existing session
// directory. No additional settings scan or history reads on daemon startup.
function restoreActivity(record, state) {
  if (observedRuns.has(record.id)) return
  observedRuns.add(record.id)
  if (state.lastRun === 'running') recordActivity(record.id, 'failed', state)
  else if (state.lastRun === 'failed' || (!state.lastRun && (record.status === 'error' || record.attentionReason === 'error'))) notifyActivity(record.id, 'failed')
}
client.agents.subscribe(changed)

async function list() {
  const chats = []
  let cursor
  do {
    // Creation time and ID stay fixed while other clients send or rename.
    const page = await client.agents.list({ sort: [{ key: 'created_at', direction: 'desc' }], page: { limit: 200, cursor } })
    for (const { agent } of page.entries) {
      if (!uuid.test(agent.id) || agent.internal || agent.provider !== 'pi' || agent.archivedAt) continue
      const state = settings.get(agent.id)
      restoreActivity(agent, state)
      const model = state.model
      chats.push({
        id: agent.id,
        project: agent.metadata?.['iagent.project'] || '',
        cwd: agent.cwd || '',
        model: model?.id || agent.metadata?.['iagent.model'],
        group: model?.group_id ?? Number(agent.metadata?.['iagent.group'] || 0),
        title: agent.title || '新对话',
        updated: Date.parse(agent.updatedAt || agent.createdAt) || 0,
      })
    }
    cursor = page.pageInfo.nextCursor
  } while (cursor)
  return chats.sort((a, b) => b.updated - a.updated || a.id.localeCompare(b.id))
}

function timelineMessage({ item, seqStart, timestamp }, source, chat) {
  const common = { seq: seqStart, id: String(seqStart), created: Date.parse(timestamp) }
  if (item.type === 'user_message') return { ...common, role: 'user', text: uploads.presentation(chat,item), status: 'done' }
  if (item.type === 'assistant_message' || item.type === 'error') {
    if (isDuplicateReplyError(item)) return null
    const systemError = item.type === 'assistant_message' && !item.messageId && item.text.startsWith('[Error] ')
      ? item.text.slice('[Error] '.length) : undefined
    const turn = running.get(chat)
    const live = turn?.startSeq !== undefined && seqStart > turn.startSeq
    if (!source && live && (isReplyId(item.messageId) || item.type === 'error')) {
      source = { ...turn.source, status: 'streaming' }
    }
    const error = item.type === 'error' ? item.message : systemError || source?.error
    const text = item.type === 'assistant_message' && !systemError && item.text !== error ? item.text : ''
    return { ...common, role: 'assistant', text, error, model: source?.model, status: source?.status || (error ? 'failed' : 'done'), source }
  }
  if (item.type === 'tool_call') {
    const hasMeta = item.detail !== undefined || item.input !== undefined
    const payload = hasMeta
      ? {
          ...(item.detail !== undefined ? { detail: item.detail } : {}),
          ...(item.input !== undefined ? { input: item.input } : {}),
          ...(item.result !== undefined ? { result: item.result } : {}),
          ...(item.error !== undefined ? { error: item.error } : {}),
        }
      : (item.result ?? item.error ?? {})
    return {
      ...common, role: 'tool', tool: item.name, status: item.status, text: JSON.stringify(payload),
    }
  }
  return null
}

async function history(chat, before) {
  const handle = client.agents.ref(chat)
  if (!await handle.refresh()) return { messages: [], project: '', busy: running.has(chat), more: false }
  let page = await handle.timeline.refetch({ direction: 'tail', limit: 60 })
  if (before && page.startCursor) {
    page = await handle.timeline.refetch({ direction: 'before', cursor: { ...page.startCursor, seq: before }, limit: 60 })
  }
  const metadata = handle.metadata || {}
  let cursor = before || Infinity
  for (;;) {
    if (page.error) throw new Error(page.error)
    const record = await daemon.agentStorage.get(chat)
    const sources = await sessionTools.replySources(record, page.entries)
    const messages = page.entries.map(entry => timelineMessage(entry, sources.get(entry.seqStart), chat)).filter(Boolean)
    const more = Boolean(page.hasOlder && page.startCursor && page.startCursor.seq < cursor)
    if (messages.length || !more) {
      return { messages, project: metadata['iagent.project'] || '', busy: running.has(chat), more }
    }
    // A timeline page can contain only internal events, which the chat does not display.
    cursor = page.startCursor.seq
    page = await handle.timeline.refetch({ direction: 'before', cursor: page.startCursor, limit: 60 })
  }
}

async function send(q) {
  if (!uuid.test(q.turn) || typeof q.text !== 'string' || !q.text.trim() || Buffer.byteLength(q.text) > 131072) throw new Error('消息无效')
  await sessions.writable(q.chat)
  const deviceTools = await capabilities.toolConfig()
  let handle = client.agents.ref(q.chat)
  const existing = await handle.refresh()
  if (existing && (handle.metadata?.['iagent.project'] || '') !== (q.project || '')) throw new Error('此对话已关联其他项目')
  if ((q.compact || q.queued) && !existing) throw new Error('请先选择已有会话')
  if (q.queued && !sessionTools.matches(q.chat,q.turn,q.text)) throw new Error('待发消息已更改，请刷新')
  const pending = running.get(q.chat)
  if (pending) {
    if (pending.request.turn === q.turn && pending.request.text === q.text && JSON.stringify(pending.request.attachments || []) === JSON.stringify(q.attachments || []) && pending.request.model === q.model && pending.request.group === q.group && pending.request.project === q.project) return pending.accepted
    throw new Error('此会话已有回复正在生成')
  }
  if (reloading.has(q.chat)) throw new Error('正在重新载入会话')
  q.extensionsRevision = extensions.revision(q.project)
  q.guidance = !q.compact ? orchestrationGuidance(q.text) : undefined
  if (Array.isArray(q.catalog)) q.catalog = q.catalog.map(describeModel)
  sessions.ensureOpen(q.chat)
  const info = describeModel(q.modelInfo || {id:q.model, api:'openai-responses', group_id:q.group, context_length:q.context, max_output_tokens:q.maxOutput})
  settings.choose(q.chat, info)
  const state = q.compact ? {...settings.get(q.chat), mode:'agent'} : q.approvePlan ? settings.approvePlan(q.chat) : settings.begin(q.chat, q.resumeGoal)
  const fingerprint = configFingerprint(info, state, q.extensionsRevision, deviceTools)
  const turn = { depth: 0, request: q, state, deviceTools, source: modelSource(info), abort: new AbortController() }
  recordActivity(q.chat, 'running')
  running.set(q.chat, turn)
  changed()
  let subscription
  turn.accepted = (async () => {
    if (!existing) {
      handle = await client.agents.create({
        agentId: q.chat, idempotencyKey: q.chat, cwd: q.workdir || root,
        config: { provider: 'pi/iagent-workspace/' + info.id }, title: Array.from(q.text.trim()).slice(0, 40).join(''),
        env: { IAGENT_PASEO_CHAT: q.chat, IAGENT_PASEO_PROJECT: q.project || '' },
        metadata: { 'iagent.project': q.project || '', 'iagent.model': q.model, 'iagent.group':String(q.group), 'iagent.config':fingerprint },
      })
    }
    if ((handle.metadata?.['iagent.project'] || '') !== (q.project || '')) throw new Error('此对话已关联其他项目')
    if (handle.metadata?.['iagent.config'] !== fingerprint) {
      await handle.reload()
      await handle.setMetadata({ 'iagent.model':q.model, 'iagent.group':String(q.group), 'iagent.config':fingerprint })
    }
    subscription = handle.timeline.subscribe(changed)
    await subscription.ready
    const tail = await handle.timeline.refetch({direction:'tail', limit:1})
    turn.startSeq = tail.entries.at(-1)?.seqEnd ?? -1
    if (turn.stopping || turn.abort.signal.aborted) throw new Error('生成已停止')
    const media = uploads.prepare(q, info)
    await handle.send(q.text, { messageId: q.turn, ...media })
    if (q.queued) sessionTools.delivered(q.chat,q.turn)
    void follow(handle).catch(error => { turn.failed = true; pause(error.message) }).finally(finish)
    return { chat: q.chat }
  })().catch(error => { turn.failed = true; pause(error.message); finish(); throw error })
  function pause(reason) {
    if (state.mode === 'goal' && running.get(q.chat) === turn) settings.settle(q.chat,'paused',reason)
  }
  async function follow(handle) {
    // The provider runs /compact out of band. Its regular turn is already idle
    // while its summarizer still needs this turn's authenticated model bridge.
    if (q.compact) {
      const deadline = Date.now()+10*60*1000
      while (!turn.abort.signal.aborted && Date.now()<deadline) {
        const page = await handle.timeline.refetch({direction:'tail',limit:12})
        const recent = page.entries.filter(entry => entry.seqEnd > turn.startSeq)
        if (recent.some(({item}) => item.type==='assistant_message' && item.text.startsWith('[Error] Failed to compact context'))) { turn.failed = true; return }
        if (recent.some(({item}) => item.type==='compaction' && item.status==='completed')) return
        await sleep(250, undefined, {signal:turn.abort.signal})
      }
      turn.failed = !turn.abort.signal.aborted
      return
    }
    for (;;) {
      const result = await handle.waitForFinish(600000)
      if (result.status === 'timeout' && !turn.stopping && !turn.abort.signal.aborted) continue
      turn.finishedNormally = result.status === 'idle'
      turn.failed = result.status === 'error' || Boolean(result.error)
      if (!turn.stopping && !turn.abort.signal.aborted && state.mode==='plan' && result.status==='idle' && result.lastMessage?.trim()) {
        settings.planReady(q.chat, q.turn)
      }
      if (turn.stopping || turn.abort.signal.aborted || state.mode !== 'goal' || settings.get(q.chat).goal.status !== 'running') return
      if (result.status !== 'idle') return pause(result.error || '目标执行已中断')
      const evidence = /(?:^|\n)验收完成[：:]([^\n]+)\s*$/.exec(result.lastMessage || '')?.[1]?.trim()
      if (evidence) { settings.settle(q.chat,'completed','',evidence.slice(0,4000)); return }
      const goal = settings.get(q.chat).goal
      if (!goal.used || goal.used >= goal.maxTurns) return pause(goal.used ? '轮次预算已用完' : '模型未返回有效响应')
      await handle.send('继续完成当前目标。请核对验收条件，完成后报告具体的验证结果。', {messageId:randomUUID()})
    }
  }
  function finish() {
    subscription?.()
    if (running.get(q.chat) === turn) {
      running.delete(q.chat)
      recordActivity(q.chat, turn.failed && !turn.stopping && !turn.abort.signal.aborted ? 'failed' : 'idle')
    }
    if (turn.finishedNormally && !turn.stopping && !turn.abort.signal.aborted && state.mode !== 'goal' && !q.compact) {
      const next = sessionTools.next(q.chat)
      if (next) {
        // A retry keeps its message ID. Credentials never enter the on-disk outbox.
        const queued = {...q, text:next.text, turn:next.id, attachments:[], queued:true, approvePlan:false, resumeGoal:false}
        void send(queued).catch(changed)
      }
    }
    turn.abort.abort()
    turn.request.key = undefined
    turn.request.sessionToken = undefined
    changed()
  }
  return turn.accepted
}

async function stopTurn(chat, op) {
  const turn = running.get(chat)
  if (op !== 'stop' && settings.get(chat).mode !== 'goal') throw new Error('当前会话未处于目标模式')
  if (turn) turn.stopping = true
  const stopped = subagents.stop(chat)
  const value = settings.settle(chat, op === 'goal.stop' ? 'stopped' : 'paused', op === 'goal.stop' ? '用户已停止' : '用户已暂停')
  if (turn) {
    turn.stopRequest ??= (async () => {
      try {
        await turn.accepted.catch(() => {})
        if (running.get(chat) === turn) await driver.cancelAgent(chat)
      } finally { turn.abort.abort() }
    })()
    await turn.stopRequest
  }
  changed()
  return op === 'stop' ? stopped : value
}

const input = createInterface({ input: process.stdin })
input.on('line', async line => {
  let q
  try {
    q = JSON.parse(line)
    if (q.op === 'tool.result') {
      const complete = requests.get(q.id)
      requests.delete(q.id)
      complete?.settle(q.error, q.value)
      return
    }
    if (q.op === 'tool.approval') {
      if (typeof q.pending === 'boolean') requests.get(q.id)?.approval(q.pending)
      return
    }
    let value
    if (q.op === 'capabilities.get') value = await capabilities.getCapabilities()
    else if (q.op === 'capabilities.set') value = await capabilities.setCapabilities(q.capabilities)
    else if (q.op === 'computer.permission') value = await capabilities.requestPermission()
    else if (q.op === 'computer.stop') {
      if (q.chat && (typeof q.chat !== 'string' || !uuid.test(q.chat))) throw new Error('会话标识无效')
      value = await capabilities.stop(q.chat)
    } else if (q.op.startsWith('session.')) value = await sessionTools.handle(q)
    else if (q.op.startsWith('sessions.')) {
      if (reloading.has(q.chat)) throw new Error('正在重新载入会话')
      if (q.op === 'sessions.delete' || q.op === 'sessions.archive') subagents.stop(q.chat)
      value = await sessions.handle(q)
      if (q.op === 'sessions.delete' || q.op === 'sessions.archive') await capabilities.release(q.chat)
      if (q.op === 'sessions.archive') {
        observedRuns.delete(q.chat)
        notifyActivity(q.chat, 'idle')
      }
    } else if (q.op === 'extensions.reload') {
      if (!uuid.test(q.chat) || running.has(q.chat) || reloading.has(q.chat)) throw new Error('请在当前对话空闲时重新载入')
      reloading.add(q.chat)
      try {
        await sessions.writable(q.chat)
        const handle = client.agents.ref(q.chat)
        if (!await handle.refresh() || (handle.metadata?.['iagent.project'] || '') !== (q.project || '')) throw new Error('请先打开当前项目中的现有对话')
        await handle.reload()
        await handle.commands()
        value = await extensions.handle({ ...q, op: 'extensions.loaded' })
      } finally { reloading.delete(q.chat) }
    } else if (q.op.startsWith('extensions.')) value = await extensions.handle(q)
    else if (q.op === 'catalog.enrich') value = q.models.map(describeModel)
    else if (q.op === 'list') value = await list()
    else {
      if (!uuid.test(q.chat)) throw new Error('会话标识无效')
      if (q.op === 'chat.generatedImage') value = await readGeneratedImage(piHome, q.chat, q.path, { offset: q.offset, limit: q.limit })
      else if (q.op === 'chat.attachment') value = uploads.get(q.chat, q.turn, q.index)
      else if (q.op === 'run.get') value=settings.get(q.chat)
      else if (q.op === 'run.set' || q.op === 'model.choose') {
        sessions.ensureOpen(q.chat)
        if (running.has(q.chat)) throw new Error('请先暂停当前轮次，再调整运行设置')
        value=q.op === 'run.set' ? settings.configure(q.chat,q.run) : settings.choose(q.chat,describeModel(q.modelInfo))
        changed()
      } else if (q.op === 'history') value = await history(q.chat, q.before)
      else if (q.op === 'send') value = await send(q)
      else if (q.op === 'subagents.snapshot') value = subagents.snapshot(q.chat)
      else if (q.op === 'subagents.trace') value = subagents.trace(q.chat, q)
      else if (q.op === 'subagents.stop') value = subagents.stop(q.chat, q)
      else if (['stop','goal.pause','goal.stop'].includes(q.op)) value = await stopTurn(q.chat, q.op)
      else throw new Error('未知的本机运行时操作')
    }
    write({ id: q.id, value })
  } catch (error) {
    if (q?.id) write({ id: q.id, error: error.message })
  }
})
input.once('close', async () => {
  subagents.close()
  for (const turn of running.values()) turn.abort.abort()
  await capabilities.close()
  await client.dispose().catch(() => {})
  await driver.close().catch(() => {})
  await daemon.stop().catch(() => {})
  bridge.close()
})
write({ event: 'ready' })
