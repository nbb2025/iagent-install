import assert from 'node:assert/strict'
import { test } from 'node:test'
import { supportsNativeWebSearch } from '../runtime/coding-models.mjs'

test('native web search is available on hosted protocols and the OpenAI completions fallback', () => {
  for (const model of [
    { api: 'anthropic-messages', provider: 'anthropic' },
    { api: 'google-generative-ai', provider: 'google' },
    { api: 'openai-responses', provider: 'xai' },
    { api: 'openai-completions', provider: 'openai' },
  ]) assert.equal(supportsNativeWebSearch(model), true, JSON.stringify(model))
  for (const model of [
    { api: 'openai-completions', provider: 'deepseek' },
    { api: 'openai-completions' },
    { api: 'unknown', provider: 'openai' },
    null,
  ]) assert.equal(supportsNativeWebSearch(model), false, JSON.stringify(model))
})
