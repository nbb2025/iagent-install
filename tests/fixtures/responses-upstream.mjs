import http from 'node:http'
import { setTimeout as sleep } from 'node:timers/promises'

export const owner = { id: 71, email: 'owner@example.test' },
  other = { id: 72, email: 'guest@example.test' }
const models = ['model-one', 'model-two'].map((id) => ({
  id,
  name: id,
  platform: 'openai',
  input: ['text', 'image'],
  group_id: 3,
  group_name: '测试分组',
  default_pricing: { found: true, input_price: 0.000002, output_price: 0.000008 },
}))
async function jsonBody(r) {
  let raw = ''
  for await (const part of r) raw += part
  return raw ? JSON.parse(raw) : {}
}
export function fixture({ response } = {}) {
  const calls = []
  const catalog = {
    offline: false,
    groups: [{ id: 3, name: '测试分组', platform: 'openai', status: 'active', rate_multiplier: 1.5 }],
    models: [
      ...models,
      { ...models[0], group_id: 99, id: 'private-model' },
      { ...models[0], id: 'gpt-image-1' },
    ],
  }
  let countKeys = 0
  const keys = new Map()
  const server = http.createServer(async (r, w) => {
    const path = new URL(r.url, 'http://localhost').pathname
    const send = (data, raw = false) => {
      w.setHeader('Content-Type', 'application/json')
      w.end(JSON.stringify(raw ? data : { code: 0, data }))
    }
    const bearer = r.headers.authorization?.replace(/^Bearer /, '')
    const user = bearer === 'owner-token' ? owner : bearer === 'guest-token' ? other : null
    if (path === '/api/v1/auth/login') {
      const { email, password } = await jsonBody(r)
      if (password !== 'fixture-only') {
        w.statusCode = 401
        return send(null)
      }
      if (email === owner.email) return send({ requires_2fa: true, temp_token: 'challenge' })
      return send({ user: other, access_token: 'guest-token', expires_in: 3600 })
    }
    if (path === '/api/v1/auth/login/2fa') {
      const body = await jsonBody(r)
      if (body.temp_token !== 'challenge' || body.totp_code !== '123456') {
        w.statusCode = 401
        return send(null)
      }
      return send({
        user: owner,
        access_token: 'owner-token',
        refresh_token: 'test-refresh',
        expires_in: 3600,
      })
    }
    if (path === '/api/v1/settings/public') return send({})
    if (path === '/api/v1/groups/rates' && user) return send({ 3: 0.25 })
    if (path === '/api/v1/announcements') return send([])
    if (path === '/api/v1/auth/me' && user) return send(user)
    if (path === '/api/v1/groups/available' && user) return send(catalog.groups)
    if (path === '/site-api/models') {
      if (catalog.offline) w.statusCode = 503
      return send({ models: catalog.offline ? [] : catalog.models }, true)
    }
    if (path === '/api/v1/keys' && user) {
      if (r.method === 'GET') {
        const group = Number(new URL(r.url, 'http://localhost').searchParams.get('group_id'))
        const items = [...keys.values()].filter(key => !group || key.group_id === group)
        return send({ items, total: items.length, pages: 1 })
      }
      const { group_id = 3 } = await jsonBody(r)
      const key = { id: group_id + 8, name: '聊天', group_id, key: group_id === 3 ? 'sk-fixture-only' : 'sk-fixture-' + group_id, status: 'active' }
      countKeys++
      keys.set(group_id, key)
      return send(key)
    }
    if (path === '/v1/responses' && (bearer === 'sk-fixture-only' || [...keys.values()].some(key => key.key === bearer))) {
      const body = await jsonBody(r)
      calls.push(body)
      const toolPrompt = Array.isArray(body.input) && body.input.findLast((x) => x.role === 'user')
      if (JSON.stringify(toolPrompt || '').includes('ERROR_FIXTURE')) {
        w.writeHead(400, { 'Content-Type': 'application/json' })
        w.end(JSON.stringify({ error: { type: 'invalid_request_error', message: '测试模型拒绝这次请求' } }))
        return
      }
      const n = calls.length
      const id = `resp_${n}`,
        item = { type: 'message', id: `msg_${n}`, role: 'assistant', content: [], status: 'in_progress' }
      const prompt = JSON.stringify(toolPrompt || '')
      const custom = response?.(prompt)
      const first = custom?.first ?? '测试回复 ' + n
      const remaining = custom?.remaining ?? ' 已经写入本地'
      const answer = first + remaining
      w.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-store' })
      const event = (type, extra) =>
        w.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...extra })}\n\n`)
      event('response.created', { response: { id, status: 'in_progress', output: [] } })

      const question = JSON.stringify(toolPrompt || '').includes('QUESTION_FIXTURE')
      if (
        (question || JSON.stringify(toolPrompt || '').includes('APPROVAL_FIXTURE')) &&
        !body.input.slice(body.input.indexOf(toolPrompt) + 1).some((x) => x.type === 'function_call_output')
      ) {
        const call = {
          id: 'fc_' + n,
          type: 'function_call',
          call_id: 'call_' + n,
          name: question ? 'ask_user' : 'run_command',
          arguments: '',
          status: 'in_progress',
        }
        const command = JSON.stringify(toolPrompt).includes('APPROVAL_FIXTURE DENY')
          ? 'echo DO_NOT_RUN > rejected-command.txt'
          : 'echo IAGENT_COMMAND_RESULT >> approved-command.txt; echo IAGENT_COMMAND_RESULT'
        const args = JSON.stringify(question ? {command:'在哪个目录保存这次修改？',options:['src','docs']} : {command})
        event('response.output_item.added', { output_index: 0, item: call })
        event('response.function_call_arguments.delta', { item_id: call.id, output_index: 0, delta: args })
        call.arguments = args
        call.status = 'completed'
        event('response.function_call_arguments.done', { item_id: call.id, output_index: 0, arguments: args })
        event('response.output_item.done', { output_index: 0, item: call })
        event('response.completed', {
          response: {
            id,
            status: 'completed',
            model: body.model,
            output: [call],
            usage: { input_tokens: 9, output_tokens: 5, total_tokens: 14 },
          },
        })
        w.end()
        return
      }
      event('response.output_item.added', { output_index: 0, item })
      event('response.content_part.added', {
        item_id: item.id,
        output_index: 0,
        content_index: 0,
        part: { type: 'output_text', text: '', annotations: [] },
      })
      event('response.output_text.delta', {
        item_id: item.id,
        output_index: 0,
        content_index: 0,
        delta: first,
      })
      w.flushHeaders()
      await (custom?.wait ?? sleep(prompt.includes('SLOW_FIXTURE') ? 2200 : 600))
      event('response.output_text.delta', {
        item_id: item.id,
        output_index: 0,
        content_index: 0,
        delta: remaining,
      })
      item.content = [{ type: 'output_text', text: answer, annotations: [] }]
      item.status = 'completed'
      event('response.output_item.done', { item, output_index: 0 })
      event('response.completed', {
        response: {
          id,
          status: 'completed',
          model: body.model,
          output: [item],
          usage: { input_tokens: 9, output_tokens: 5, total_tokens: 14 },
        },
      })
      w.end()
      return
    }
    w.statusCode = 401
    send(null)
  })
  return {
    server,
    calls,
    catalog,
    get countKeys() {
      return countKeys
    },
  }
}
