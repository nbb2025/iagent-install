import { randomBytes, randomUUID } from 'node:crypto'
import { setTimeout as delay } from 'node:timers/promises'

const maxConcurrent = 4
const maxItems = 64
const maxEntries = 128
export const subagentLeaseTimeout = 15 * 60 * 1000
const idPattern = /^[a-f\d]{8}(?:-[a-f\d]{4}){3}-[a-f\d]{12}$/i
const profiles = [
  { role: 'explorer', description: 'Investigate the project and report findings or propose an approach.', readOnly: true },
  { role: 'code-reviewer', description: 'Review changes for correctness, risks, and missing verification.', readOnly: true },
  { role: 'test-runner', description: 'Run focused tests and investigate failures.', readOnly: false },
  { role: 'fixer', description: 'Implement a scoped change and verify it.', readOnly: false },
  { role: 'ui-designer', description: 'Design and implement a scoped interface change.', readOnly: false },
]
export const subagentRoles = profiles.map(({ role }) => role)
const readTools = new Set(['list_files', 'read_file', 'project.instructions', 'git_status', 'git_diff'])
const editTools = new Set(['ask_user', 'write_file', 'edit_file', 'make_directory', 'run_command'])

export function allowsSubagentTool(readOnly, tool) {
  return readTools.has(tool) || (!readOnly && editTools.has(tool))
}

const recipes = {
  advisor: 'Spawn one code-reviewer with spawn_subagent for a read-only second opinion. Use wait_subagents with its childId, then evaluate its findings and advise the user.',
  committee: 'Use spawn_subagent to launch two or three read-only explorers or code-reviewers with distinct perspectives before calling wait_subagents for their childIds. Synthesize their findings and explain any disagreements.',
  handoff: 'Use spawn_subagent and wait_subagents for each stage in sequence. Start with a read-only explorer to propose an architecture, pass the result to a fixer for implementation, then send the implementation and verification context to a read-only code-reviewer. Honor the active permissions and report the outcome.',
}

export function orchestrationGuidance(text) {
  const command = /^\/(advisor|committee|handoff)\s+\S/.exec(text)?.[1]
  return command ? recipes[command] : undefined
}

export class SubagentError extends Error {
  constructor(status, message) {
    super(message)
    this.status = status
  }
}

function checkID(value, label) {
  if (typeof value !== 'string' || !idPattern.test(value)) throw new SubagentError(400, `Invalid ${label}`)
}

function checkText(value, max, label) {
  if (typeof value !== 'string' || !value.trim() || Buffer.byteLength(value) > max || value.includes('\0')) {
    throw new SubagentError(400, `Invalid subagent ${label}`)
  }
  return value.trim()
}

function checkInteger(value, label, minimum) {
  if (value !== undefined && (!Number.isSafeInteger(value) || value < minimum)) throw new SubagentError(400, `Invalid ${label}`)
}

function redact(text, secrets) {
  for (const secret of secrets) if (secret) text = text.replaceAll(secret, '[redacted]')
  return text
    .replace(/-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[^]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)/gi, '[redacted private key]')
    .replace(/\beyJ[A-Za-z0-9_-]*\.[A-Za-z0-9_-]*\.[A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*)?/g, '[redacted token]')
    .replace(/\b(?:sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|xox[baprs]-[A-Za-z0-9-]{8,}|AKIA[A-Z0-9]{16}|AIza[A-Za-z0-9_-]{35}|[a-f\d]{64})\b/gi, '[redacted token]')
    .replace(/\bBearer\s+[A-Za-z0-9_.=+/-]+/gi, 'Bearer [redacted]')
    .replace(/\b([\w-]{0,120}(?:api[_-]?key|token|secret|password|credential)["']?\s*[:=]\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;}]+)/gi, '$1[redacted]')
    .replace(/(\bhttps?:\/\/)[^\s/@]+:[^\s/@]+@/gi, '$1[redacted]@')
}

function modelReference(model) {
  return { model: model.id, providerId: model.provider || model.platform || undefined, groupName: model.group_name || undefined }
}

function pickModel(parent, requested) {
  const current = parent.state.model
  if (requested === undefined || requested === current.id) return current
  const id = checkText(requested, 256, 'model')
  const matches = (parent.request.catalog || []).filter(entry => entry.id === id)
  const model = matches.find(entry => entry.group_id === current.group_id) || (matches.length === 1 ? matches[0] : undefined)
  if (!model) throw new SubagentError(400, matches.length ? 'The model is ambiguous. Choose a model from the active group.' : 'The model is unavailable in the active iAgent catalog.')
  return model
}

export function createSubagents({ launch, resolveKey, emit, bridgeSecret, timeout = subagentLeaseTimeout, notifyAfter = 80 }) {
  const generation = randomUUID()
  const chats = new Map()
  const credentials = new Map()
  let closed = false

  function changed(group) {
    group.revision++
    if (group.notification || closed) return
    group.notification = setTimeout(() => {
      group.notification = undefined
      emit({ chat: group.chat, generation, revision: group.revision })
    }, notifyAfter)
    group.notification.unref()
  }

  function snapshot(chat) {
    const group = chats.get(chat)
    return { chat, generation, revision: group?.revision ?? 0, items: group ? [...group.records.values()].map(({ item }) => ({ ...item })) : [] }
  }

  function recordFor(chat, childId) {
    checkID(childId, 'childId')
    const record = chats.get(chat)?.records.get(childId)
    if (!record) throw new SubagentError(404, 'No subagent with this childId in this chat.')
    return record
  }

  function trace(chat, { childId, cursor, limit }) {
    const { entries } = recordFor(chat, childId)
    checkInteger(cursor, 'trace cursor', 0)
    checkInteger(limit, 'trace limit', 1)
    const available = cursor === undefined ? entries : entries.filter(entry => entry.seq < cursor)
    const page = available.slice(-Math.min(limit ?? 50, 100))
    const hasMore = available.length > page.length
    return { chat, childId, entries: page, ...(hasMore ? { nextCursor: page[0].seq } : {}), hasMore }
  }

  function redactChild(child, text) {
    return redact(text, [bridgeSecret, child.credential, ...child.lease.secrets])
  }

  function append(child, kind, text, { tool, status } = {}) {
    const { group, record } = child
    const entry = { seq: ++record.seq, kind, text: redactChild(child, text).slice(0, 4000), timestamp: Date.now() }
    if (tool) entry.tool = redactChild(child, tool).slice(0, 120)
    if (status) entry.status = status
    record.entries.push(entry)
    if (record.entries.length > maxEntries) record.entries.shift()
    changed(group)
  }

  function settle(child, status, text = '') {
    const { group, record, lease } = child
    if (!group.active.delete(record.item.childId)) return false
    credentials.delete(child.credential)
    record.item.status = status
    record.item.finishedAt = Date.now()
    delete record.item.approvalIds
    if (status === 'done' && text) record.item.summary = redactChild(child, text).slice(0, 4000)
    if (status === 'failed') record.item.error = redactChild(child, text).slice(0, 4000)
    append(child, status === 'failed' ? 'error' : 'status', text && status !== 'done' ? text : status, { status })
    lease.children.delete(child)
    if (!lease.children.size) {
      clearTimeout(lease.timer)
      group.leases.delete(record.item.rootTurnId)
      lease.secrets.clear()
    }
    child.request.key = child.request.sessionToken = undefined
    child.abort.abort()
    record.done.resolve()
    return true
  }

  function expire(lease) {
    for (const child of lease.children) settle(child, 'stopped', 'The subagent lease expired.')
  }

  function stop(chat, { childId, rootTurnId } = {}) {
    if (childId !== undefined) checkID(childId, 'childId')
    if (rootTurnId !== undefined) checkID(rootTurnId, 'rootTurnId')
    const stoppedIds = []
    for (const child of chats.get(chat)?.active.values() || []) {
      const item = child.record.item
      if ((childId === undefined || childId === item.childId) && (rootTurnId === undefined || rootTurnId === item.rootTurnId)) {
        if (settle(child, 'stopped', 'Stopped')) stoppedIds.push(item.childId)
      }
    }
    return { ok: true, stoppedIds }
  }

  function updateApproval(child, id, pending) {
    if (child.abort.signal.aborted || child.approvals.has(id) === pending) return
    if (pending) child.approvals.add(id)
    else child.approvals.delete(id)
    const { item } = child.record
    const status = child.approvals.size ? 'approval' : 'running'
    if (status === 'approval') item.approvalIds = [...child.approvals]
    else delete item.approvalIds
    if (status !== item.status) {
      item.status = status
      append(child, 'status', status === 'approval' ? 'Waiting for approval' : 'Running', { status })
    } else changed(child.group)
  }

  function spawn(parent, args) {
    const profile = profiles.find(({ role }) => role === args.role)
    if (!profile) throw new SubagentError(400, 'Unknown subagent role. Use list_profiles for available roles.')
    const title = checkText(args.title, 240, 'title')
    const prompt = checkText(args.prompt, 64 * 1024, 'prompt')
    const model = pickModel(parent, args.model)
    const permission = parent.state.permission
    if (!['ask', 'edits', 'auto'].includes(permission)) throw new SubagentError(403, 'Invalid parent permission mode.')
    const { chat, turn: rootTurnId, workdir, project, rules, worktreeBranch, user, sessionToken } = parent.request
    const group = chats.get(chat) || { chat, revision: 0, records: new Map(), active: new Map(), leases: new Map() }
    if (group.active.size >= maxConcurrent) throw new SubagentError(409, 'Four subagents are already active. Wait for one to finish or stop an existing subagent.')
    parent.subagentDeadline ??= Date.now() + timeout
    const remaining = parent.subagentDeadline - Date.now()
    if (remaining <= 0) throw new SubagentError(409, 'The subagent lease for this turn has expired.')

    const key = parent.request.key
    if (typeof key !== 'string' || !key) throw new SubagentError(403, 'Subagents require an authenticated parent turn.')
    let lease = group.leases.get(rootTurnId)
    if (!lease) {
      lease = { children: new Set(), secrets: new Set(), deadline: parent.subagentDeadline }
      lease.timer = setTimeout(() => expire(lease), remaining)
      lease.timer.unref()
      group.leases.set(rootTurnId, lease)
    }
    lease.secrets.add(key)
    if (sessionToken) lease.secrets.add(sessionToken)
    const childId = randomUUID()
    const credential = randomBytes(32).toString('hex')
    const readOnly = profile.readOnly || parent.state.mode === 'plan'
    const state = {
      model, permission: readOnly ? 'ask' : permission, mode: readOnly ? 'plan' : 'agent', webSearch: false,
      thinking: model.thinking_levels?.includes(parent.state.thinking) ? parent.state.thinking : 'omit',
    }
    const clean = value => value && redact(value, [bridgeSecret, credential, ...lease.secrets])
    const source = modelReference(model)
    const item = {
      childId, rootTurnId, role: profile.role, title: clean(title),
      model: clean(source.model), providerId: clean(source.providerId), groupName: clean(source.groupName),
      status: 'running', startedAt: Date.now(), worktreeBranch: clean(worktreeBranch),
    }
    const record = { item, entries: [], seq: 0, done: Promise.withResolvers() }
    const useParentKey = model.id === parent.state.model.id && model.group_id === parent.state.model.group_id
    const child = {
      depth: 1, group, record, lease, readOnly, credential, state, abort: new AbortController(), approvals: new Set(),
      request: { chat, turn: rootTurnId, project, workdir, rules, user, sessionToken, model: model.id, group: model.group_id,
        key: useParentKey ? key : undefined, grantCheckedAt: useParentKey ? parent.request.grantCheckedAt : 0 },
    }
    // Reserve the slot before starting any asynchronous work.
    for (const [id] of group.records) {
      if (group.records.size < maxItems) break
      if (!group.active.has(id)) group.records.delete(id)
    }
    chats.set(chat, group)
    group.records.set(childId, record)
    group.active.set(childId, child)
    lease.children.add(child)
    credentials.set(credential, child)
    append(child, 'status', 'Running', { status: 'running' })
    void run(child, prompt)
    return { childId, role: item.role, title: item.title, model: item.model, status: item.status }
  }

  async function run(child, prompt) {
    const signal = child.abort.signal
    try {
      if (!child.request.key) {
        const key = await resolveKey(child.request, signal)
        signal.throwIfAborted()
        if (typeof key !== 'string' || !key) throw new Error('No credential for the subagent model.')
        child.lease.secrets.add(key)
        child.request.key = key
        child.request.grantCheckedAt = Date.now()
      }
      const summary = await launch(child, prompt, ({ kind, text, tool, status }) => {
        if (!signal.aborted) append(child, kind, text, { tool, status })
      })
      settle(child, 'done', summary)
    } catch (error) {
      settle(child, 'failed', error.message || 'Subagent failed.')
    }
  }

  async function wait(parent, { childIds, timeoutMs }, signal) {
    const { chat, turn } = parent.request
    checkInteger(timeoutMs, 'timeoutMs', 0)
    const group = chats.get(chat)
    let records
    if (childIds === undefined) {
      records = [...(group?.active.values() || [])].map(child => child.record).filter(({ item }) => item.rootTurnId === turn)
    } else {
      if (!Array.isArray(childIds) || childIds.length > maxItems) throw new SubagentError(400, 'Invalid childIds')
      records = [...new Set(childIds)].map(id => recordFor(chat, id))
      if (records.some(({ item }) => item.rootTurnId !== turn)) throw new SubagentError(403, 'Wait only for children of this turn.')
    }
    const timer = new AbortController()
    try {
      if (records.length && timeoutMs !== 0) {
        await Promise.race([
          Promise.all(records.map(record => record.done.promise)),
          delay(Math.min(timeoutMs ?? 30_000, timeout), undefined, { signal: signal ? AbortSignal.any([signal, timer.signal]) : timer.signal }),
        ])
      }
    } finally { timer.abort() }
    return records.map(({ item: { childId, role, title, status, summary, error } }) => ({ childId, role, title, status, summary, error }))
  }

  function call(parent, tool, args, signal) {
    if (parent.depth !== 0) throw new SubagentError(403, 'Only a parent turn can orchestrate subagents.')
    if (closed || parent.stopping || parent.abort.signal.aborted || parent.request.compact) throw new SubagentError(409, 'No active parent turn for orchestration.')
    if (args === null || typeof args !== 'object' || Array.isArray(args)) throw new SubagentError(400, 'Invalid subagent tool arguments.')
    const { chat } = parent.request
    switch (tool) {
      case 'list_profiles': {
        const catalog = parent.request.catalog || [parent.state.model]
        return { profiles, models: catalog.map(({ id, name, group_id, group_name, provider }) => ({ id, name, groupId: group_id, groupName: group_name, providerId: provider })) }
      }
      case 'spawn_subagent': return spawn(parent, args)
      case 'wait_subagents': return wait(parent, args, signal)
      case 'get_subagent_status': return args.childId === undefined ? snapshot(chat).items : { ...recordFor(chat, args.childId).item }
      case 'get_subagent_trace': return trace(chat, args)
      case 'stop_subagent': return stop(chat, { childId: args.childId })
      default: throw new SubagentError(404, 'Unknown subagent tool.')
    }
  }

  return { snapshot, trace, stop, call, updateApproval,
    authenticate(credential) {
      const child = credentials.get(credential)
      if (child && Date.now() >= child.lease.deadline) {
        expire(child.lease)
        return undefined
      }
      return child
    },
    config: child => ({ state: child.state, model: child.state.model, project: child.request.project,
      subagent: { depth: child.depth, parentChat: child.group.chat, rootTurnId: child.record.item.rootTurnId, role: child.record.item.role } }),
    attribution: ({ record: { item: { childId, role, title, model } } }) => ({ childId, role, title, model }),
    clear(chat) {
      stop(chat)
      const group = chats.get(chat)
      if (group?.records.size) {
        group.records.clear()
        changed(group)
      }
    },
    close() {
      closed = true
      for (const { chat, notification } of chats.values()) {
        clearTimeout(notification)
        stop(chat)
      }
    },
  }
}

export async function createPaseoModel(bridge, chat, credential, info) {
  const [{ InMemoryCredentialStore, InMemoryModelsStore }, { ModelRuntime }, { piModel, protocolBase }] = await Promise.all([
    import('@earendil-works/pi-ai'), import('@earendil-works/pi-coding-agent'), import('./coding-models.mjs'),
  ])
  const runtime = await ModelRuntime.create({
    credentials: new InMemoryCredentialStore(), modelsStore: new InMemoryModelsStore(), modelsPath: null, refreshOnCreate: false,
  })
  const upstream = piModel(info || { id: 'responses', name: 'iAgent Responses', api: 'openai-responses' })
  const baseUrl = protocolBase(`${bridge}/${chat || 'probe'}`, upstream.api)
  runtime.registerProvider('iagent-workspace', {
    name: 'iAgent', baseUrl, api: upstream.api, models: [{ ...upstream, baseUrl }],
  })
  await runtime.setRuntimeApiKey('iagent-workspace', credential)
  return { runtime, upstream, model: runtime.getModel('iagent-workspace', upstream.id) }
}

export async function runSubagent(env, { cwd, prompt, signal, report }) {
  const { IAGENT_PASEO_BRIDGE: bridge, IAGENT_PASEO_CREDENTIAL: credential, IAGENT_PASEO_CHAT: chat, IAGENT_PASEO_PI_HOME: agentDir } = env
  if (env.IAGENT_PASEO_SUBAGENT !== '1' || !/^http:\/\/127\.0\.0\.1:\d+$/.test(bridge) || !credential || !idPattern.test(chat)) {
    throw new Error('Subagents require a scoped loopback bridge.')
  }
  const headers = { Authorization: `Bearer ${credential}` }
  const response = await fetch(`${bridge}/${chat}/config`, { headers, signal, redirect: 'error' })
  if (!response.ok) throw new Error('Unable to load subagent configuration.')
  const { state, model: info, project, subagent } = await response.json()
  if (subagent?.depth !== 1) throw new Error('Invalid subagent depth.')
  const [pi, { Type }, { defineProjectTools, withProjectInstructions }, { policyPrompt }] = await Promise.all([
    import('@earendil-works/pi-coding-agent'), import('typebox'), import('./project-tools.mjs'), import('./run-settings.mjs'),
  ])

  const invoke = withProjectInstructions(async (tool, args, toolSignal) => {
    const response = await fetch(`${bridge}/${chat}/tool`, {
      method: 'POST', headers: { ...headers, 'Content-Type': 'application/json' }, body: JSON.stringify({ tool, args }),
      signal: toolSignal ? AbortSignal.any([signal, toolSignal]) : signal, redirect: 'error',
    })
    const { value, error } = await response.json()
    if (!response.ok) throw new Error(error || 'Subagent project tool failed.')
    return value
  })
  function tool(name, description, parameters) {
    return { name, label: name, description, parameters: Type.Object(parameters, { additionalProperties: false }),
      async execute(_, args, toolSignal) {
        const value = await invoke(name, args, toolSignal)
        return { content: [{ type: 'text', text: name === 'ask_user' ? value.answer : JSON.stringify(value) }], details: {} }
      },
    }
  }
  const tools = project ? [
    ...defineProjectTools(invoke),
    tool('git_status', 'List Git changes within the selected project.', {}),
    tool('git_diff', 'Read a Git patch for a file listed by git_status.', {
      path: Type.String(), stage: Type.Union(['staged', 'unstaged', 'untracked'].map(value => Type.Literal(value))),
    }),
  ] : []
  tools.push(tool('ask_user', 'Ask the parent chat one focused question and wait for an answer.', {
    command: Type.String({ minLength: 1, maxLength: 1000 }),
    options: Type.Optional(Type.Array(Type.String({ minLength: 1, maxLength: 120 }), { maxItems: 8 })),
  }))
  const allowed = tools.filter(({ name }) => allowsSubagentTool(state.mode === 'plan', name))
  const toolNames = allowed.map(tool => tool.name)
  const { runtime, model } = await createPaseoModel(bridge, chat, credential, info)
  try {
    signal.throwIfAborted()
    const services = await pi.createAgentSessionServices({
      cwd, agentDir, modelRuntime: runtime,
      settingsManager: pi.SettingsManager.inMemory({ retry: { enabled: false }, compaction: { enabled: false } }),
      resourceLoaderOptions: {
        noExtensions: true, noSkills: true, noPromptTemplates: true, noThemes: true, noContextFiles: true,
        systemPrompt: `${policyPrompt(state)} You are a ${subagent.role} subagent. Stay within the delegated task and return a concise report to the parent agent.`,
        appendSystemPrompt: [],
      },
    })
    const { session } = await pi.createAgentSessionFromServices({
      services, sessionManager: pi.SessionManager.inMemory(cwd), model,
      thinkingLevel: state.thinking === 'omit' ? 'off' : state.thinking, tools: toolNames, customTools: allowed,
    })
    let final, summary
    const unsubscribe = session.subscribe(event => {
      if (event.type === 'message_end' && event.message.role === 'assistant') {
        final = event.message
        summary = final.content.filter(part => part.type === 'text').map(part => part.text).join('')
        // A complete message lets us redact credentials that span stream chunks.
        if (summary) report({ kind: 'text', text: summary })
      } else if (event.type === 'tool_execution_start' || event.type === 'tool_execution_end') {
        const status = event.type === 'tool_execution_start' ? 'running' : event.isError ? 'failed' : 'done'
        report({ kind: 'tool', tool: event.toolName, text: event.toolName, status })
      }
    })
    const abort = () => { void session.abort().catch(() => {}) }
    signal.addEventListener('abort', abort, { once: true })
    try {
      signal.throwIfAborted()
      session.setActiveToolsByName(toolNames)
      await session.prompt(prompt, { expandPromptTemplates: false })
      signal.throwIfAborted()
      if (!final || final.stopReason === 'error' || final.stopReason === 'aborted') throw new Error(final?.errorMessage || 'Subagent did not finish.')
      return summary
    } finally {
      signal.removeEventListener('abort', abort)
      unsubscribe()
      session.dispose()
    }
  } finally { await runtime.removeRuntimeApiKey('iagent-workspace') }
}
