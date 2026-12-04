import assert from 'node:assert/strict'
import { test } from 'node:test'
import { executeNativeWebSearch, WebSearchError } from '../runtime/web-search.mjs'

const gateway = 'https://gateway.example.test'
const openai = { id: 'gpt-5', api: 'openai-responses', provider: 'openai' }
const anthropic = { id: 'claude-sonnet-4-5', api: 'anthropic-messages' }
const gemini = { id: 'models/team/gemini-3', api: 'google-generative-ai', platform: 'antigravity' }
const source = { url: 'https://example.test/reference', title: 'Reference' }
const extra = { url: 'https://example.test/more', title: 'More' }
const annotation = { type: 'url_citation', ...source }
const summary = '检索摘要 [More](https://example.test/more)'
const searchCall = { type: 'web_search_call', id: 'ws_1', status: 'completed' }
const openaiResult = { output: [searchCall, { type: 'message', content: [
  { type: 'output_text', text: summary, annotations: [annotation] },
] }] }

function sse(values) {
  const raw = values.map(value => 'data: ' + (typeof value === 'string' ? value : JSON.stringify(value)) + '\r\n\r\n').join('')
  const bytes = new TextEncoder().encode(raw)
  const body = new ReadableStream({
    start(controller) {
      for (let i = 0; i < bytes.length; i += 7) controller.enqueue(bytes.slice(i, i + 7))
      controller.close()
    },
  })
  return new Response(body, { headers: { 'Content-Type': 'text/event-stream; charset=utf-8' } })
}

function search(model, response, inspect = () => {}) {
  return executeNativeWebSearch({
    api: gateway + '/', key: 'fixture-key', model, query: '  example query  ',
    async fetchImpl(url, options) {
      assert.equal(options.method, 'POST')
      assert.equal(options.redirect, 'error')
      const headers = new Headers(options.headers)
      assert.equal(headers.get('content-type'), 'application/json')
      inspect(url, headers, JSON.parse(options.body))
      return response
    },
  })
}

for (const [id, choice] of [
  ['claude-opus-5.5', 'auto'], ['alias/Claude-Sonnet-5-5', 'auto'],
  ['claude-fable-5-1', 'auto'], ['claude-mythos-5.2', 'auto'], [anthropic.id, 'any'],
]) {
  test('Anthropic hosted search tool choice for ' + id, async () => {
    const result = await search({ ...anthropic, id }, Response.json({ content: [{ type: 'text', text: summary }] }), (url, headers, body) => {
      assert.equal(url, gateway + '/v1/messages')
      assert.equal(headers.get('x-api-key'), 'fixture-key')
      assert.equal(headers.get('anthropic-version'), '2023-06-01')
      assert.equal(headers.get('accept'), 'text/event-stream')
      assert.equal(body.model, id)
      assert.equal(body.max_tokens, 4096)
      assert.equal(body.stream, true)
      assert.match(body.system, /Markdown/)
      assert.deepEqual(body.messages, [{ role: 'user', content: 'example query' }])
      assert.deepEqual(body.tools, [{ type: 'web_search_20250305', name: 'web_search', max_uses: 2 }])
      assert.deepEqual(body.tool_choice, { type: choice })
    })
    assert.deepEqual(result, { query: 'example query', content: summary, citations: [extra], webSearchCalls: 0 })
  })
}

test('Anthropic SSE and JSON collect results, citation deltas and Markdown links', async () => {
  const tool = { type: 'server_tool_use', name: 'web_search', id: 'srvtool_1' }
  const found = { type: 'web_search_tool_result', tool_use_id: tool.id, content: [{ type: 'web_search_result', ...source }] }
  const citation = { type: 'web_search_result_location', ...source }
  const text = { type: 'text', text: summary, citations: [citation] }
  const usage = { server_tool_use: { web_search_requests: 2 } }
  const responses = [sse([
    { type: 'content_block_start', index: 0, content_block: tool },
    { type: 'content_block_start', index: 1, content_block: found },
    { type: 'content_block_start', index: 2, content_block: { type: 'text', text: summary.slice(0, 2) } },
    { type: 'content_block_delta', index: 2, delta: { type: 'text_delta', text: summary.slice(2) } },
    { type: 'content_block_delta', index: 2, delta: { type: 'citations_delta', citation } },
    { type: 'message_delta', usage },
  ]), Response.json({ content: [tool, found, text], usage })]
  for (const response of responses) {
    assert.deepEqual(await search(anthropic, response), {
      query: 'example query', content: summary, citations: [source, extra], webSearchCalls: 2,
    })
  }
})

test('Anthropic search failures in SSE and JSON surface the tool error code', async () => {
  const block = { type: 'web_search_tool_result', content: { type: 'web_search_tool_result_error', error_code: 'max_uses_exceeded' } }
  for (const response of [sse([{ type: 'content_block_start', content_block: block }]), Response.json({ content: [block] })]) {
    await assert.rejects(search(anthropic, response), /Anthropic 联网搜索失败.*max_uses_exceeded/)
  }
})

test('Responses SSE merges annotations and the completed snapshot without duplicating text or calls', async () => {
  const result = await search(openai, sse([
    { type: 'response.output_item.added', output_index: 0, item: { ...searchCall, status: 'in_progress' } },
    { type: 'response.output_item.done', output_index: 0, item: searchCall },
    { type: 'response.output_text.delta', delta: summary.slice(0, 2) },
    { type: 'response.output_text.delta', delta: summary.slice(2) },
    { type: 'response.output_text.annotation.added', annotation },
    { type: 'response.completed', response: openaiResult },
    '[DONE]',
  ]), (url, headers, body) => {
    assert.equal(url, gateway + '/v1/responses')
    assert.equal(headers.get('authorization'), 'Bearer fixture-key')
    assert.equal(headers.get('accept'), 'text/event-stream')
    assert.equal(body.model, openai.id)
    assert.equal(body.store, false)
    assert.equal(body.stream, true)
    assert.match(body.instructions, /Markdown/)
    assert.deepEqual(body.input, [{ role: 'user', content: 'example query' }])
    assert.deepEqual(body.tools, [{ type: 'web_search', search_context_size: 'medium' }])
    assert.equal(body.tool_choice, 'required')
  })
  assert.deepEqual(result, { query: 'example query', content: summary, citations: [source, extra], webSearchCalls: 1 })
})

test('OpenAI chat-completions models use Responses with JSON output', async () => {
  const result = await search({ ...openai, api: 'openai-completions' }, Response.json(openaiResult), url => {
    assert.equal(url, gateway + '/v1/responses')
  })
  assert.deepEqual(result, { query: 'example query', content: summary, citations: [source, extra], webSearchCalls: 1 })
})

test('Responses SSE reads text and citations when the completed snapshot omits output', async () => {
  const result = await search(openai, sse([
    { type: 'response.output_text.delta', delta: 'Live answer' },
    { type: 'response.output_text.annotation.added', annotation },
    { type: 'response.completed', response: { output: [] } },
  ]))
  assert.equal(result.content, 'Live answer')
  assert.deepEqual(result.citations, [source])
})

test('Gemini SSE and JSON use grounding metadata and skip thoughts', async () => {
  const first = { candidates: [{ content: { parts: [{ thought: true, text: 'hidden' }, { text: 'Result ' }] },
    groundingMetadata: { webSearchQueries: ['first query'] } }] }
  const last = { candidates: [{ content: { parts: [{ text: 'grounded' }] },
    groundingMetadata: { webSearchQueries: ['first query', 'second query'], groundingChunks: [
      { web: { uri: source.url, title: source.title } }, { web: { uri: source.url, title: source.title } },
      { web: { uri: 'javascript:ignored', title: 'Ignored' } },
    ] } }] }
  for (const [model, response, prefix] of [[gemini, sse([first, last]), '/antigravity'],
    [{ ...gemini, platform: 'google' }, Response.json([first, last]), '']]) {
    const result = await search(model, response, (url, headers, body) => {
      assert.equal(url, gateway + prefix + '/v1beta/models/team%2Fgemini-3:streamGenerateContent?alt=sse')
      assert.equal(headers.get('x-goog-api-key'), 'fixture-key')
      assert.match(body.systemInstruction.parts[0].text, /Markdown/)
      assert.deepEqual(body.contents, [{ role: 'user', parts: [{ text: 'example query' }] }])
      assert.deepEqual(body.tools, [{ google_search: {} }])
    })
    assert.deepEqual(result, { query: 'example query', content: 'Result grounded', citations: [source], webSearchCalls: 2 })
  }
})

test('invalid queries and unsupported models fail before reaching the gateway', async () => {
  const args = { model: openai, fetchImpl: () => assert.fail('unexpected fetch') }
  for (const query of [null, '  ', 'a'.repeat(501)]) {
    await assert.rejects(executeNativeWebSearch({ ...args, query }), { status: 400 })
  }
  await assert.rejects(executeNativeWebSearch({ ...args, query: 'x', model: { api: 'openai-completions', provider: 'deepseek' } }), { status: 422 })
})

test('web search reports HTTP status, gateway errors, malformed data and empty responses', async () => {
  for (const status of [401, 403, 429]) {
    await assert.rejects(search(openai, Response.json({ error: { message: 'gateway detail' } }, { status })),
      error => error instanceof WebSearchError && error.status === status && error.message.includes('HTTP ' + status + ' · gateway detail'))
  }
  await assert.rejects(search(openai, new Response('Bad Gateway', { status: 502 })), /HTTP 502.*Bad Gateway/)
  await assert.rejects(search(openai, sse([{ type: 'response.failed', response: { error: { message: 'service unavailable' } } }])), /service unavailable/)
  await assert.rejects(search(gemini, Response.json({ error: { message: 'model unavailable' } })), /model unavailable/)
  await assert.rejects(search(openai, sse(['malformed'])), /无效的 JSON/)
  for (const response of [sse(['[DONE]']), Response.json({ output: [] }), new Response(null, { status: 204 })]) {
    await assert.rejects(search(openai, response), /未返回有效内容/)
  }
})

test('aborting before fetch and during SSE reading cancels the search', async () => {
  const controller = new AbortController()
  const args = { api: gateway, model: openai, query: 'x' }
  await assert.rejects(executeNativeWebSearch({ ...args, signal: AbortSignal.abort(),
    fetchImpl: () => assert.fail('unexpected fetch') }), { name: 'AbortError' })
  const reading = Promise.withResolvers()
  const cancelled = Promise.withResolvers()
  const result = executeNativeWebSearch({
    ...args, signal: controller.signal,
    async fetchImpl(url, options) {
      assert.equal(options.signal, controller.signal)
      const body = new ReadableStream({ pull: () => reading.resolve(), cancel: () => cancelled.resolve() })
      return new Response(body, { headers: { 'Content-Type': 'text/event-stream' } })
    },
  })
  await reading.promise
  controller.abort()
  await assert.rejects(result, { name: 'AbortError' })
  await cancelled.promise
})
