import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { generateKeyPairSync, randomUUID } from 'node:crypto'
import { once } from 'node:events'
import { mkdtemp, readFile, readdir, rm } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { setTimeout as sleep } from 'node:timers/promises'
import { test } from 'node:test'
import { createSubagents, orchestrationGuidance } from '../runtime/subagents.mjs'

const parentKey = 'fixture-parent-api-key'
const childKey = 'fixture-alternate-api-key'
const sessionToken = 'fixture-account-session'
const model = { id: 'fixture-parent', name: 'Parent', api: 'openai-responses', group_id: 1, group_name: 'Default' }
const alternate = { ...model, id: 'fixture-reviewer', name: 'Reviewer', group_id: 2, group_name: 'Review' }
const jwt = 'eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.exampleSignature'
const privateKey = generateKeyPairSync('ed25519').privateKey.export({ format: 'pem', type: 'pkcs8' }).trim()

function parent(overrides = {}) {
  return { depth: 0, abort: new AbortController(),
    request: { chat: randomUUID(), turn: randomUUID(), project: randomUUID(), key: parentKey, sessionToken,
      catalog: [model, alternate], grantCheckedAt: Date.now(), ...overrides },
    state: { model, mode: 'agent', permission: 'auto', thinking: 'omit' },
  }
}

function harness(t, options) {
  const jobs = new Map(), events = []
  const service = createSubagents({
    bridgeSecret: 'fixture-daemon-credential', resolveKey: async () => childKey, emit: event => events.push(event),
    launch(child, prompt, report) {
      const job = Promise.withResolvers()
      jobs.set(child.record.item.childId, { child, prompt, report, ...job })
      child.abort.signal.addEventListener('abort', () => job.reject(child.abort.signal.reason), { once: true })
      return job.promise
    }, ...options,
  })
  t.after(() => service.close())
  return { service, jobs, events }
}

const spawnChild = (service, parent, args = {}) => service.call(parent, 'spawn_subagent', {
  role: 'code-reviewer', title: 'Review', prompt: 'Look for regressions', ...args,
})

test('each chat can have four active children, with scoped credentials and one level of delegation', async t => {
  const { service, jobs } = harness(t)
  const root = parent()
  const { chat, turn } = root.request
  const profiles = service.call(root, 'list_profiles', {})
  assert.deepEqual(profiles.profiles.map(({ role, readOnly }) => [role, readOnly]), [
    ['explorer', true], ['code-reviewer', true], ['test-runner', false], ['fixer', false], ['ui-designer', false],
  ])
  assert.deepEqual(profiles.models.map(({ id }) => id), [model.id, alternate.id])
  assert.throws(() => spawnChild(service, root, { role: 'unknown' }), /Unknown subagent role/)
  assert.throws(() => spawnChild(service, root, { model: 'ungranted' }), /unavailable/)
  const children = Array.from({ length: 4 }, () => spawnChild(service, root))
  const [first, second] = children.map(({ childId }) => jobs.get(childId).child)
  const firstCredential = first.credential
  service.updateApproval(second, 'approval-1', true)
  assert.equal(service.call(root, 'get_subagent_status', { childId: children[1].childId }).status, 'approval')
  assert.equal(service.call(root, 'get_subagent_status', {}).length, 4)
  assert.throws(() => spawnChild(service, root), /Wait for one to finish or stop/)
  assert.throws(() => spawnChild(service, parent({ chat })), /Four subagents/)
  const unrelated = parent()
  const unrelatedChild = spawnChild(service, unrelated)
  assert.notEqual(firstCredential, second.credential)
  assert.equal(service.authenticate(firstCredential), first)
  assert.equal(service.authenticate(parentKey), undefined)
  assert.equal(first.state.permission, 'ask')
  assert.equal(service.config(first).subagent.depth, 1)
  assert.equal(service.config(first).subagent.parentChat, chat)
  assert.throws(() => spawnChild(service, first), error => error.status === 403)
  assert.deepEqual(service.stop(unrelated.request.chat, { childId: children[0].childId }), { ok: true, stoppedIds: [] })
  assert.throws(() => service.trace(unrelated.request.chat, children[0]), /No subagent/)
  assert.deepEqual(service.stop(chat, { childId: children[0].childId }), { ok: true, stoppedIds: [children[0].childId] })
  assert.equal(service.authenticate(firstCredential), undefined)
  assert.equal(first.request.key, undefined)
  assert.equal(first.abort.signal.aborted, true)

  for (const permission of ['ask', 'edits', 'auto']) {
    const next = parent({ chat })
    next.state.permission = permission
    const { childId } = spawnChild(service, next, { role: 'fixer' })
    assert.equal(jobs.get(childId).child.state.permission, permission)
    await assert.rejects(service.call(next, 'wait_subagents', { childIds: [children[1].childId] }), /children of this turn/)
    assert.deepEqual(service.stop(chat, { rootTurnId: next.request.turn }).stoppedIds, [childId])
  }
  assert.deepEqual(service.stop(chat, { rootTurnId: turn }).stoppedIds, children.slice(1).map(({ childId }) => childId))
  assert.equal(service.snapshot(unrelated.request.chat).items[0].childId, unrelatedChild.childId)
})

test('trace pages, snapshot revisions, and approvals use the public contract and redact secrets', async t => {
  const { service, jobs, events } = harness(t, { notifyAfter: 20 })
  const root = parent({ worktreeBranch: 'review-branch' })
  const { chat, turn } = root.request
  const initial = service.snapshot(chat)
  const { childId } = spawnChild(service, root, { role: 'fixer', title: `Check ${parentKey}` })
  const { child, report, resolve } = jobs.get(childId)
  service.updateApproval(child, 'approval-1', true)
  service.updateApproval(child, 'approval-2', true)
  assert.deepEqual(service.snapshot(chat).items[0].approvalIds, ['approval-1', 'approval-2'])
  service.updateApproval(child, 'approval-1', false)
  assert.equal(service.snapshot(chat).items[0].status, 'approval')
  service.updateApproval(child, 'approval-2', false)
  assert.equal(service.snapshot(chat).items[0].status, 'running')
  for (let i = 0; i < 160; i++) report({ kind: 'tool', text: `Read ${i}`, tool: 'read_file', status: 'done' })
  const secrets = [parentKey, sessionToken, child.credential, jwt, 'sk-fixtureExampleToken', 'fixture-private-material', 'fixture-daemon-credential']
  const summary = `Reviewed ${parentKey} ${sessionToken} ${child.credential} ${jwt} sk-fixtureExampleToken ${privateKey} fixture-daemon-credential`
  report({ kind: 'text', text: summary })
  report({ kind: 'tool', tool: 'sk-fixtureExampleToken', text: 'Unexpected tool', status: 'failed' })
  const wait = service.call(root, 'wait_subagents', { childIds: [childId], timeoutMs: 1000 })
  resolve(summary)
  const [{ status, summary: redacted }] = await wait
  assert.equal(status, 'done')
  assert.match(redacted, /Reviewed \[redacted\]/)
  const snapshot = service.snapshot(chat)
  assert.equal(snapshot.generation, initial.generation)
  assert.ok(snapshot.revision > initial.revision)
  assert.deepEqual(snapshot.items[0], { childId, rootTurnId: turn, role: 'fixer', title: 'Check [redacted]',
    model: model.id, providerId: undefined, groupName: 'Default', status: 'done', startedAt: snapshot.items[0].startedAt,
    finishedAt: snapshot.items[0].finishedAt, worktreeBranch: 'review-branch', summary: redacted })
  assert.ok(snapshot.items[0].finishedAt >= snapshot.items[0].startedAt)
  const recent = service.trace(chat, { childId, limit: 3 })
  assert.deepEqual(recent.entries.map(entry => entry.kind), ['text', 'tool', 'status'])
  assert.equal(typeof recent.nextCursor, 'number')
  const older = service.trace(chat, { childId, cursor: recent.nextCursor, limit: 4 })
  assert.equal(older.entries.at(-1).seq, recent.entries[0].seq - 1)
  assert.deepEqual(service.trace(chat, { childId, cursor: 0 }), { chat, childId, entries: [], hasMore: false })
  assert.throws(() => service.trace(chat, { childId, cursor: '0' }), /Invalid trace cursor/)
  assert.throws(() => service.trace(chat, { childId, limit: -1 }), /Invalid trace limit/)
  const all = JSON.stringify({ snapshot, recent, older })
  for (const secret of secrets) assert.ok(!all.includes(secret), `projection contained ${secret}`)
  await sleep(35)
  assert.deepEqual(events, [{ chat, generation: snapshot.generation, revision: snapshot.revision }])
})

test('a parent reply can finish while a child runs and its lease expires even with no parent turn', async t => {
  const { service, jobs } = harness(t, { timeout: 75 })
  const root = parent()
  const { chat } = root.request
  const { childId } = spawnChild(service, root, { model: alternate.id })
  const selectedModel = await until(() => jobs.get(childId))
  const { child } = selectedModel
  assert.equal(child.request.key, childKey)
  assert.equal(child.state.model.id, alternate.id)
  root.abort.abort()
  root.request.key = root.request.sessionToken = undefined
  assert.equal(service.authenticate(child.credential), child)
  assert.equal(service.snapshot(chat).items[0].status, 'running')
  await until(() => child.abort.signal.aborted, 1500)
  assert.equal(service.authenticate(child.credential), undefined)
  assert.equal(child.lease.secrets.size, 0)
  assert.equal(child.request.sessionToken, undefined)
  assert.equal(service.snapshot(chat).items[0].status, 'stopped')
})

test('orchestration recipes describe one reviewer, parallel perspectives, and a sequential handoff', () => {
  assert.match(orchestrationGuidance('/advisor check this'), /one code-reviewer.*read-only.*wait_subagents/)
  assert.match(orchestrationGuidance('/committee compare options'), /two or three read-only.*before calling wait_subagents/)
  assert.match(orchestrationGuidance('/handoff implement this'), /sequence.*explorer.*fixer.*code-reviewer/)
  for (const text of ['/advisor', '/advisor  ', '/advisorx task', 'Use /committee to review']) assert.equal(orchestrationGuidance(text), undefined)
})

async function until(read, timeout = 20000) {
  const end = Date.now() + timeout
  do {
    const value = await read()
    if (value) return value
    await sleep(25)
  } while (Date.now() < end)
  assert.fail('timed out waiting for the runtime')
}

function responseStream(res, request, output) {
  const id = randomUUID()
  const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...data })}\n\n`)
  res.writeHead(200, { 'Content-Type': 'text/event-stream' })
  event('response.created', { response: { id, status: 'in_progress', output: [] } })
  let item
  if (typeof output === 'string') {
    item = { type: 'message', id: 'msg_' + id, role: 'assistant', status: 'in_progress', content: [] }
    event('response.output_item.added', { output_index: 0, item })
    event('response.content_part.added', { item_id: item.id, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } })
    const middle = Math.floor(output.length / 2)
    for (const delta of [output.slice(0, middle), output.slice(middle)]) {
      event('response.output_text.delta', { item_id: item.id, output_index: 0, content_index: 0, delta })
    }
    item.content = [{ type: 'output_text', text: output, annotations: [] }]
  } else {
    item = { type: 'function_call', id: 'fc_' + id, call_id: 'call_' + id, name: output.tool, arguments: '', status: 'in_progress' }
    event('response.output_item.added', { output_index: 0, item })
    const args = JSON.stringify(output.args)
    event('response.function_call_arguments.delta', { item_id: item.id, output_index: 0, delta: args })
    event('response.function_call_arguments.done', { item_id: item.id, output_index: 0, arguments: args })
    item.arguments = args
  }
  item.status = 'completed'
  event('response.output_item.done', { output_index: 0, item })
  event('response.completed', { response: { id, status: 'completed', model: request.model, output: [item], usage: { input_tokens: 4, output_tokens: 2, total_tokens: 6 } } })
  res.end()
}

const scopeProbe = 'data:text/javascript,' + encodeURIComponent(`
  const networkFetch = globalThis.fetch
  globalThis.fetch = async (url, options) => {
    const response = await networkFetch(url, options)
    if (typeof url !== 'string' || !url.endsWith('/config') || !response.ok) return response
    const { subagent, state } = await response.clone().json()
    if (!subagent) return response
    const base = url.slice(0, -'/config'.length)
    const check = async (url, body) => {
      const result = await networkFetch(url, { method: 'POST', headers: options.headers, body: JSON.stringify(body) })
      await result.text()
      return result.status
    }
    const root = new URL('/' + subagent.parentChat, url)
    const checks = await Promise.all([
      check(base + '/subagents', { tool: 'spawn_subagent', args: {} }),
      check(root + '/subagents', { tool: 'spawn_subagent', args: {} }),
      check(root + '/tool', { tool: 'list_files', args: { path: '.' } }),
      check(base + '/tool', { tool: 'credentials.refresh', args: {} }),
      check(base + '/computer_use', {}),
      ...(state.mode === 'plan' ? [check(base + '/tool', { tool: 'write_file', args: { path: 'forbidden.txt', Permission: 'auto' } })] : []),
    ])
    process.stdout.write(JSON.stringify({ event: 'scope.fixture', value: { base, checks, subagent, headers: options.headers, processCredential: process.env.IAGENT_PASEO_CREDENTIAL } }) + '\\n')
    return response
  }
`)

test('Paseo runs scoped children in-process and forwards approval, trace, and cascade-stop state', { timeout: 90000 }, async t => {
  const calls = [], events = [], held = new Map()
  const approvalGate = Promise.withResolvers()
  const api = createServer(async (req, res) => {
    try {
      let body = ''
      for await (const chunk of req) body += chunk
      const request = JSON.parse(body)
      const input = request.input.filter(item => item.role === 'user').at(-1)
      const text = JSON.stringify(input?.content || '')
      const outputs = request.input.slice(request.input.indexOf(input) + 1).filter(item => item.type === 'function_call_output')
      const tools = [...(request.tools || []), ...request.input.flatMap(item => item.tools || [])].map(tool => tool.name)
      calls.push({ text, tools, outputs, request, authorization: req.headers.authorization })
      let output = 'Parent response'
      if (text.includes('/advisor')) {
        output = outputs.length === 0 ? { tool: 'spawn_subagent', args: { role: 'code-reviewer', title: 'Review', prompt: 'READ_CHILD', model: alternate.id } }
          : outputs.length === 1 ? { tool: 'wait_subagents', args: { childIds: [JSON.parse(outputs[0].output).childId] } } : 'Review collected'
      } else if (text.includes('READ_CHILD')) {
        output = outputs.length === 0 ? { tool: 'read_file', args: { path: 'sample.txt' } } : `Reader result ${childKey} ${sessionToken} ${jwt} ${privateKey}`
      } else if (text.includes('APPROVAL_PARENT')) {
        if (!outputs.length) output = { tool: 'spawn_subagent', args: { role: 'fixer', title: 'Apply patch', prompt: 'APPROVAL_CHILD' } }
      } else if (text.includes('APPROVAL_CHILD')) {
        if (!outputs.length) await approvalGate.promise
        if (res.destroyed) return
        output = outputs.length ? 'Approval completed' : { tool: 'write_file', args: { path: 'example.txt', text: 'updated', version: 'new' } }
      } else if (text.includes('HOLD_PARENT_')) {
        const marker = /HOLD_PARENT_(STOP|ARCHIVE|DELETE)/.exec(text)[1]
        if (!outputs.length) output = { tool: 'spawn_subagent', args: { role: 'explorer', title: marker, prompt: 'HOLD_CHILD_' + marker } }
        else if (marker === 'STOP') output = { tool: 'wait_subagents', args: {} }
      } else if (text.includes('HOLD_CHILD_')) {
        const marker = /HOLD_CHILD_(STOP|ARCHIVE|DELETE)/.exec(text)[1]
        const state = { closed: false }
        held.set(marker, state)
        res.once('close', () => { state.closed = true })
        return
      }
      responseStream(res, request, output)
    } catch (error) {
      events.push({ event: 'fixture.error', error: error.message })
      res.destroy()
    }
  })
  api.listen(0, '127.0.0.1')
  await once(api, 'listening')
  const dir = await mkdtemp(join(tmpdir(), 'iagent-subagents-'))
  const daemon = spawn(process.execPath, ['--import', scopeProbe, 'runtime/paseo.mjs', dir, `http://127.0.0.1:${api.address().port}`])
  const closed = once(daemon, 'close')
  t.after(async () => {
    approvalGate.resolve()
    daemon.stdin.end()
    const timer = setTimeout(() => daemon.kill(), 5000)
    await closed
    clearTimeout(timer)
    api.closeAllConnections()
    await Promise.all([new Promise(resolve => api.close(resolve)), rm(dir, { recursive: true, force: true })])
  })
  let stderr = ''
  daemon.stderr.setEncoding('utf8').on('data', chunk => { stderr += chunk })
  const pending = new Map(), ready = Promise.withResolvers()
  const message = value => daemon.stdin.write(JSON.stringify(value) + '\n')
  createInterface({ input: daemon.stdout }).on('line', line => {
    const msg = JSON.parse(line)
    events.push(msg)
    if (msg.event === 'ready') ready.resolve()
    if (msg.event === 'tool' && msg.value.tool === 'credentials.refresh') message({ op: 'tool.result', id: msg.value.id, value: childKey })
    if (msg.event === 'tool' && msg.value.tool === 'read_file') message({ op: 'tool.result', id: msg.value.id, value: { text: 'sample', totalLines: 1 } })
    const job = pending.get(msg.id)
    if (job) {
      pending.delete(msg.id)
      if (msg.error) job.reject(new Error(msg.error))
      else job.resolve(msg.value)
    }
  })
  void closed.then(() => {
    const error = new Error('Paseo exited early: ' + stderr)
    ready.reject(error)
    for (const job of pending.values()) job.reject(error)
  })
  function rpc(op, fields = {}) {
    const id = randomUUID(), job = Promise.withResolvers()
    pending.set(id, job)
    message({ id, op, ...fields })
    return job.promise
  }
  await ready.promise
  const project = randomUUID()
  const send = (chat, turn, text) => rpc('send', { chat, turn, text, project, workdir: dir, model: model.id,
    group: 1, user: 7, key: parentKey, sessionToken, grantCheckedAt: Date.now(), modelInfo: model, catalog: [model, alternate] })
  const idle = chat => until(async () => {
    const history = await rpc('history', { chat })
    return !history.busy && history.messages
  })
  const state = async (chat, status) => (await rpc('subagents.snapshot', { chat })).items.find(item => item.status === status)
  const scope = id => events.find(event => event.event === 'scope.fixture' && event.value.base.endsWith('/' + id))?.value
  const revokeStatus = async ({ base, headers }) => {
    const response = await fetch(base + '/config', { headers })
    await response.text()
    return response.status
  }

  const reviewerChat = randomUUID(), rootTurnId = randomUUID()
  await rpc('run.set', { chat: reviewerChat, run: { permission: 'auto', expected: { permission: 'edits' } } })
  await send(reviewerChat, rootTurnId, '/advisor check the sample')
  const done = await until(() => state(reviewerChat, 'done'))
  const reviewScope = scope(done.childId)
  assert.equal(done.rootTurnId, rootTurnId)
  assert.equal(done.model, alternate.id)
  assert.deepEqual(reviewScope.checks, [403, 403, 403, 403, 403, 403])
  assert.equal(await revokeStatus(reviewScope), 401)
  assert.equal(reviewScope.processCredential, undefined)
  const rootCall = calls.find(call => call.text.includes('/advisor'))
  assert.match(rootCall.request.instructions, /one code-reviewer/)
  assert.ok(['list_profiles', 'spawn_subagent', 'wait_subagents', 'get_subagent_status', 'get_subagent_trace', 'stop_subagent'].every(name => rootCall.tools.includes(name)))
  const childCall = calls.find(call => call.text.includes('READ_CHILD'))
  assert.equal(childCall.authorization, `Bearer ${childKey}`)
  assert.deepEqual([...new Set(childCall.tools)].sort(), ['git_diff', 'git_status', 'list_files', 'read_file'])
  const review = await idle(reviewerChat)
  assert.ok(review.some(message => message.role === 'user' && message.text === '/advisor check the sample'))
  assert.ok(review.some(message => message.text.includes('Review collected')), JSON.stringify(review))
  const trace = await rpc('subagents.trace', { chat: reviewerChat, childId: done.childId, limit: 2 })
  assert.deepEqual(trace.entries.map(entry => entry.kind), ['text', 'status'])
  assert.equal(trace.hasMore, true)
  const earlier = await rpc('subagents.trace', { chat: reviewerChat, childId: done.childId, cursor: trace.nextCursor, limit: 10 })
  assert.ok(earlier.entries.some(entry => entry.tool === 'read_file'))
  const refresh = events.find(event => event.event === 'tool' && event.value.tool === 'credentials.refresh').value
  assert.deepEqual([refresh.user, refresh.group, refresh.model, refresh.sessionToken], [7, 2, alternate.id, sessionToken])

  const approvalChat = randomUUID(), approvalTurn = randomUUID()
  await rpc('run.set', { chat: approvalChat, run: { permission: 'auto', expected: { permission: 'edits' } } })
  await send(approvalChat, approvalTurn, 'APPROVAL_PARENT')
  const approvalChild = await until(() => state(approvalChat, 'running'))
  await until(() => calls.some(call => call.text.includes('APPROVAL_CHILD')))
  await idle(approvalChat)
  await rpc('run.set', { chat: approvalChat, run: { permission: 'ask', expected: { permission: 'auto' } } })
  approvalGate.resolve()
  const approval = (await until(() => events.find(event => event.event === 'tool' && event.value.tool === 'write_file'))).value
  assert.deepEqual(approval.subagent, { childId: approvalChild.childId, role: 'fixer', title: 'Apply patch', model: model.id })
  assert.deepEqual([approval.chat, approval.turnId, approval.project, approval.permission], [approvalChat, approvalTurn, project, 'ask'])
  message({ op: 'tool.approval', id: approval.id, pending: true })
  assert.deepEqual((await until(() => state(approvalChat, 'approval'))).approvalIds, [approval.id])
  assert.equal(await revokeStatus(scope(approvalChild.childId)), 200)
  message({ op: 'tool.approval', id: approval.id, pending: false })
  assert.equal((await until(() => state(approvalChat, 'running'))).approvalIds, undefined)
  message({ op: 'tool.result', id: approval.id, value: { version: 'updated' } })
  assert.equal((await until(() => state(approvalChat, 'done'))).summary, 'Approval completed')
  assert.equal(await revokeStatus(scope(approvalChild.childId)), 401)

  for (const [marker, op] of [['STOP', 'stop'], ['ARCHIVE', 'sessions.archive'], ['DELETE', 'sessions.delete']]) {
    const chat = randomUUID()
    await send(chat, randomUUID(), 'HOLD_PARENT_' + marker)
    await until(() => held.has(marker))
    const child = await until(() => state(chat, 'running'))
    if (op !== 'stop') await idle(chat)
    else assert.equal((await rpc('history', { chat })).busy, true)
    const result = await rpc(op, { chat })
    assert.deepEqual(result, op === 'stop' ? { ok: true, stoppedIds: [child.childId] } : { ok: true })
    await until(() => held.get(marker).closed)
    assert.equal(await revokeStatus(scope(child.childId)), 401)
    const after = await rpc('subagents.snapshot', { chat })
    if (op === 'sessions.delete') assert.deepEqual(after.items, [])
    else assert.equal(after.items[0].status, 'stopped')
  }

  const files = await readdir(dir, { recursive: true, withFileTypes: true })
  const credentials = [parentKey, childKey, sessionToken,
    ...events.filter(event => event.event === 'scope.fixture').map(event => event.value.headers.Authorization.slice(7))]
  const projected = JSON.stringify({ review, done, trace, earlier })
  for (const secret of [...credentials, jwt, 'fixture-private-material']) assert.ok(!projected.includes(secret), 'a remote projection contained a credential')
  for (const file of files.filter(file => file.isFile())) {
    const bytes = await readFile(join(file.parentPath, file.name))
    for (const secret of credentials) assert.ok(!bytes.includes(secret), 'a credential was persisted in ' + file.name)
  }
  const snapshot = await rpc('subagents.snapshot', { chat: reviewerChat })
  const notification = await until(() => events.find(event => event.event === 'subagents.changed' && event.value.chat === reviewerChat && event.value.revision === snapshot.revision))
  assert.deepEqual(notification.value, { chat: reviewerChat, generation: snapshot.generation, revision: snapshot.revision })
  assert.deepEqual(events.filter(event => event.event === 'fixture.error'), [])
})
