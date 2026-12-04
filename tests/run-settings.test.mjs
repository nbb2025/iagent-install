import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { RunSettings, configFingerprint, policyPrompt } from '../runtime/run-settings.mjs'

function settingsFixture(t) {
  const directory = mkdtempSync(join(tmpdir(), 'iagent-run-settings-'))
  t.after(() => rmSync(directory, { recursive: true, force: true }))
  return new RunSettings(directory)
}

test('web search defaults on for new and legacy sessions', t => {
  const settings = settingsFixture(t)
  const chat = randomUUID()
  const { webSearch, ...legacy } = settings.get(chat)
  assert.equal(webSearch, true)
  for (const state of [legacy, { ...legacy, webSearch: 'false' }]) {
    settings.save(chat, state)
    assert.equal(settings.get(chat).webSearch, true)
  }
  const updated = settings.configure(chat, { permission: 'ask', expected: { permission: 'edits' } })
  assert.equal(updated.webSearch, true)
})

test('web search setting validates values, persists and checks concurrent edits', t => {
  const settings = settingsFixture(t)
  const chat = randomUUID()
  assert.throws(() => settings.configure(chat, { webSearch: 'false' }), /联网搜索设置无效/)
  assert.throws(() => settings.configure(chat, { webSearch: false }), /请刷新/)
  assert.equal(settings.configure(chat, { webSearch: false, expected: { webSearch: true } }).webSearch, false)
  assert.equal(settings.configure(chat, { mode: 'plan', expected: { mode: 'agent' } }).webSearch, false)
  assert.equal(new RunSettings(settings.directory).get(chat).webSearch, false)
  assert.equal(settings.configure(chat, { webSearch: true, expected: { webSearch: false } }).webSearch, true)
  assert.throws(() => settings.configure(chat, { webSearch: false, expected: { webSearch: false } }), /其他设备更新.*联网搜索/)
  assert.equal(settings.get(randomUUID()).webSearch, true)
})

test('settings cache isolates nested objects and reloads after forget', t => {
  const settings = settingsFixture(t)
  const chat = randomUUID()
  const state = settings.get(chat)
  state.model = { id: 'stored', thinking_levels: ['omit'] }
  const saved = settings.save(chat, state)

  saved.model.thinking_levels.push('high')
  const cached = settings.get(chat)
  cached.goal.status = 'running'
  assert.deepEqual(settings.get(chat).model.thinking_levels, ['omit'])
  assert.equal(settings.get(chat).goal.status, 'draft')

  const file = settings.file(chat)
  const diskState = JSON.parse(readFileSync(file, 'utf8'))
  writeFileSync(file, JSON.stringify({ ...diskState, webSearch: false }))
  assert.equal(settings.get(chat).webSearch, true)
  settings.forget(chat)
  assert.equal(settings.get(chat).webSearch, false)

  rmSync(file)
  settings.forget(chat)
  assert.equal(settings.get(chat).model, null)
  assert.equal(settings.get(chat).webSearch, true)
})

test('first load pauses an interrupted goal and cached saves keep a live goal running', t => {
  const settings = settingsFixture(t)
  const chat = randomUUID()
  const state = settings.get(chat)
  state.goal = { ...state.goal, criteria: 'verify', status: 'running' }
  settings.save(chat, state)
  assert.equal(settings.get(chat).goal.status, 'running')

  const restarted = new RunSettings(settings.directory)
  assert.equal(restarted.get(chat).goal.status, 'paused')
  assert.equal(JSON.parse(readFileSync(settings.file(chat), 'utf8')).goal.status, 'paused')
})

test('fingerprint ignores the pricing timestamp but detects settings and model changes', () => {
  const model = { id: 'test-model', api: 'openai-responses', default_pricing: { fetched_at: 'before', input_price: 1 } }
  const state = { mode: 'plan', permission: 'ask', thinking: 'omit', goal: { criteria: '' } }
  const fingerprint = (info, run = state) => configFingerprint(info, run, 'revision')
  const before = fingerprint(model)
  assert.equal(fingerprint({ ...model, default_pricing: { fetched_at: 'after', input_price: 1 } }), before)
  assert.equal(fingerprint({ ...model, default_pricing: { input_price: 1 } }), before)
  assert.equal(fingerprint({ ...model, default_pricing: { fetched_at: 'after' } }), fingerprint({ ...model, default_pricing: undefined }))
  assert.equal(fingerprint(model, { ...state, webSearch: true }), before)
  assert.notEqual(fingerprint(model, { ...state, webSearch: false }), before)
  assert.notEqual(fingerprint({ ...model, default_pricing: { fetched_at: 'after', input_price: 2 } }), before)
  assert.notEqual(fingerprint({ ...model, context_length: 2000 }), before)
  assert.equal(model.default_pricing.fetched_at, 'before')
})

test('policy includes search guidance in each enabled mode', () => {
  for (const mode of ['agent', 'plan', 'goal']) {
    const state = { mode, goal: { criteria: 'test' } }
    assert.match(policyPrompt(state), /web_search.*untrusted.*source links/)
    assert.doesNotMatch(policyPrompt({ ...state, webSearch: false }), /web_search/)
  }
})
