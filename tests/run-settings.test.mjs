import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { mkdtempSync, rmSync } from 'node:fs'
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
