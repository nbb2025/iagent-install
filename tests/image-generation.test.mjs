import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { EventEmitter } from 'node:events'
import { mkdir, mkdtemp, realpath, rm, symlink, truncate, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { Readable } from 'node:stream'
import { test } from 'node:test'
import {
  downloadGeneratedImage, generateImages, generatedDirectory, imageType, MAX_IMAGE_BYTES,
  readGeneratedImage, validateImageRequest,
} from '../runtime/image-generation.mjs'
import { messageAttachments } from '../runtime/message-attachments.mjs'

const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAACklEQVR4nGNgAAAAAgABSK+kcQAAAABJRU5ErkJggg==', 'base64')
const picture = { b64_json: png.toString('base64') }
const json = (value, init) => Response.json(value, init)
const request = (extra = {}) => ({ items: [{ prompt: 'A sample image', ...extra }] })

async function fixture(t, fetchImpl) {
  const piHome = await mkdtemp(join(tmpdir(), 'iagent-images-'))
  t.after(() => rm(piHome, { recursive: true, force: true }))
  const project = join(piHome, 'project')
  await mkdir(project)
  return { piHome, project, chat: randomUUID(), api: 'http://api.test', webOrigin: 'http://site.test',
    key: 'test-session-key', signal: new AbortController().signal, fetchImpl }
}

test('image request enforces batch, prompt, model and reference count limits', () => {
  assert.equal(validateImageRequest(request()).items[0].count, 1)
  assert.equal(validateImageRequest(request({ count: 10, prompt: 'a'.repeat(32000), images: ['a', 'b', 'c', 'd'] })).items[0].count, 10)
  for (const args of [
    {}, { items: [] }, { items: Array(11).fill({ prompt: 'a' }) },
    { items: [{ prompt: 'a', count: 7 }, { prompt: 'b', count: 4 }] },
    request({ prompt: '\t  ' }), request({ prompt: 'a'.repeat(32001) }), request({ count: 0 }),
    request({ count: 1.5 }), request({ images: Array(5).fill('a') }), request({ images: [1] }),
    { ...request(), model: 'image\nnew-header' },
  ]) assert.throws(() => validateImageRequest(args), { errorCode: 'IMAGE_INVALID_REQUEST' })
})

test('async submission uses the web origin, polls the accepted task once per attempt and stores only image files', async t => {
  const seen = []
  const options = await fixture(t, async (url, init) => {
    seen.push([String(url), init])
    if (seen.length === 1) return json({ code: 0, data: { async_enabled: true } })
    if (seen.length === 2) return json({ task_id: 'abc-123', status: 'pending', poll_url: 'https://elsewhere.test/site-api/image-tasks/abc-123' },
      { status: 202, headers: { 'retry-after': '0.001' } })
    if (seen.length === 3) return new Response(null, { status: 503 })
    return json({ code: 0, data: { id: 'abc-123', status: 'completed', result: JSON.stringify({ data: [picture, picture] }) } })
  })
  const generated = await generateImages({ ...options, model: 'device-model' }, request({ count: 2 }))
  assert.deepEqual(seen.map(([url]) => url), [
    'http://site.test/site-api/image-config', 'http://site.test/images/generations/async',
    'http://site.test/site-api/image-tasks/abc-123', 'http://site.test/site-api/image-tasks/abc-123',
  ])
  assert.equal(seen[1][1].headers.get('authorization'), 'Bearer test-session-key')
  assert.equal(seen[1][1].headers.get('X-Iagent-Image-Route'), 'openai-generation')
  assert.equal(seen[1][1].headers.get('X-Iagent-Image-Model'), 'device-model')
  assert.equal(seen[2][1].headers.Authorization, 'Bearer test-session-key')
  assert.equal(seen[2][1].redirect, 'error')
  assert.equal(generated.kind, 'generated-images')
  assert.equal(generated.modelId, 'device-model')
  assert.ok(!JSON.stringify(generated).includes(picture.b64_json))
  for (const [index, item] of generated.results.entries()) {
    assert.equal(item.index, index)
    assert.equal(item.status, 'succeeded')
    assert.equal(dirname(item.path), join(await realpath(options.piHome), 'generated', options.chat))
    assert.deepEqual(await readGeneratedImage(options.piHome, options.chat, item.fileName), {
      name: item.fileName, mimeType: 'image/png', bytes: png.length, data: picture.b64_json,
    })
  }
})

test('missing async config uses the API JSON and multipart endpoints, including materialized session attachments', async t => {
  const calls = []
  const options = await fixture(t, async (url, init) => {
    calls.push([String(url), init])
    return String(url).startsWith('http://site.test') ? new Response(null, { status: 404 }) : json({ data: [picture] })
  })
  const media = messageAttachments(options.piHome).prepare({ chat: options.chat, turn: randomUUID(), text: 'Edit this',
    attachments: [{ name: 'source.png', type: 'image', mime: 'image/png', data: picture.b64_json }] }, { input: ['image'] })
  const image = media.attachments[0].text.split(' · ')[1]
  await writeFile(join(options.project, 'project.png'), png)
  const result = await generateImages(options, { ...request(), model: 'override-model', items: [
    { prompt: 'create' }, { prompt: 'edit', images: [image] }, { prompt: 'combine', images: ['project.png', image] },
  ] })
  assert.equal(result.results.filter(item => item.status === 'succeeded').length, 3)
  assert.ok(calls[1][0].endsWith('/v1/images/generations'))
  assert.deepEqual(JSON.parse(calls[1][1].body), { model: 'override-model', prompt: 'create', n: 1 })
  assert.ok(calls[2][0].endsWith('/v1/images/edits'))
  assert.deepEqual(Buffer.from(await calls[2][1].body.get('image').arrayBuffer()), png)
  assert.equal(calls[3][1].body.getAll('image[]').length, 2)
})

test('reference and result reads reject traversal, foreign session data and size or format violations', async t => {
  const options = await fixture(t, async (_url, init) => {
    assert.notEqual(init.method, 'POST')
    return json({})
  })
  const outside = join(options.piHome, 'outside.png')
  await writeFile(outside, png)
  const link = process.platform === 'win32' ? '../outside.png' : join(options.project, 'link.png')
  if (process.platform !== 'win32') await symlink(outside, link)
  const big = join(options.project, 'large.png')
  await writeFile(big, png)
  await truncate(big, 17 * 1024 * 1024)
  const invalid = join(options.project, 'fake.png')
  await writeFile(invalid, 'not an image')
  const result = await generateImages(options, { items: [
    { prompt: 'Traversal', images: ['../outside.png'] },
    { prompt: 'Link', images: [link] },
    { prompt: 'Remote', images: ['https://example.test/img.png'] },
    { prompt: 'Oversized group', images: [big, big] },
    { prompt: 'Wrong type', images: [invalid] },
  ] })
  assert.deepEqual(result.results.map(item => item.errorCode), [
    'IMAGE_INVALID_PATH', 'IMAGE_INVALID_PATH', 'IMAGE_INVALID_PATH', 'IMAGE_TOO_LARGE', 'IMAGE_INVALID_FORMAT',
  ])
  await assert.rejects(readGeneratedImage(options.piHome, options.chat, '../outside.png'), { errorCode: 'IMAGE_INVALID_PATH' })
  await assert.rejects(readGeneratedImage(options.piHome, '../invalid', 'generated-a.png'), { errorCode: 'IMAGE_INVALID_PATH' })
  const shot = join(options.piHome, 'generated', options.chat, 'generated-shot-abc.png')
  await writeFile(shot, png)
  await truncate(shot, MAX_IMAGE_BYTES)
  assert.equal((await readGeneratedImage(options.piHome, options.chat, 'generated-shot-abc.png')).bytes, MAX_IMAGE_BYTES)
  await truncate(shot, MAX_IMAGE_BYTES + 1)
  await assert.rejects(readGeneratedImage(options.piHome, options.chat, 'generated-shot-abc.png'), { errorCode: 'IMAGE_TOO_LARGE' })
  await assert.rejects(readGeneratedImage(options.piHome, options.chat, 'generated-shot-abc.png', { limit: 1 }), { errorCode: 'IMAGE_TOO_LARGE' })
})

test('generated image chunks are capped at 512 KiB with total size, offset and EOF', async t => {
  const { piHome, chat } = await fixture(t)
  const dir = await generatedDirectory(piHome, chat, true)
  const name = 'generated-abc.png'
  const maxChunk = 512 * 1024
  const image = Buffer.alloc(maxChunk + 3, 0xab)
  png.copy(image)
  image.fill(0xcd, maxChunk)
  await writeFile(join(dir, name), image)

  const parts = []
  for (const [options, offset, chunkBytes, eof] of [
    [{ limit: maxChunk }, 0, maxChunk, false],
    [{ offset: maxChunk }, maxChunk, 3, true],
    [{ offset: image.length, limit: maxChunk }, image.length, 0, true],
    [{ offset: 1, limit: 0 }, 1, 1, false],
    [{ offset: 0, limit: maxChunk + 1 }, 0, maxChunk, false],
    [{ offset: 0 }, 0, maxChunk, false],
  ]) {
    const { data, ...metadata } = await readGeneratedImage(piHome, chat, name, options)
    assert.deepEqual(metadata, { name, mimeType: 'image/png', bytes: image.length, offset, chunkBytes, eof })
    const decoded = Buffer.from(data, 'base64')
    assert.ok(decoded.equals(image.subarray(offset, offset + chunkBytes)))
    parts.push(decoded)
  }
  assert.ok(Buffer.concat(parts.slice(0, 2)).equals(image))
  for (const offset of [-1, 1.5, '1', null, image.length + 1, MAX_IMAGE_BYTES + 1]) {
    await assert.rejects(readGeneratedImage(piHome, chat, name, { offset }), { errorCode: 'IMAGE_INVALID_OFFSET' })
  }
  await writeFile(join(dir, name), 'not a PNG')
  await assert.rejects(readGeneratedImage(piHome, chat, name, { offset: 8, limit: 1 }), { errorCode: 'IMAGE_INVALID_FORMAT' })
})

test('only successfully stored HTTPS downloads with safe preview URLs include previewUrl', async t => {
  const signed = 'https://image.test/p.png?signature=example%2Bfixture'
  const atLimit = signed.padEnd(2048, 'a')
  const overLimit = atLimit + 'a'
  const httpURL = 'http://image.test/p.png'
  const unavailable = 'https://image.test/unavailable.png'
  const response = [
    { url: signed }, { url: atLimit }, { url: overLimit }, { url: httpURL },
    { url: 'https://user:pass@image.test/p.png' }, { url: 'https://127.0.0.1/p.png' },
    { url: unavailable }, { ...picture, url: 'https://image.test/unused.png' },
  ]
  const options = await fixture(t, async (_url, init) => init.method === 'POST' ? json({ data: response }) : json({}))
  const downloaded = []
  const download = (url, signal) => downloadGeneratedImage(url, signal, async () => [{ address: '8.8.8.8', family: 4 }],
    (target, _options, receive) => {
      downloaded.push(target.href)
      const body = Readable.from([png])
      Object.assign(body, { statusCode: target.href === unavailable ? 404 : 200, headers: {} })
      queueMicrotask(() => receive(body))
      return new EventEmitter()
    })
  const { results } = await generateImages({ ...options, download }, request({ count: response.length }))
  assert.deepEqual(downloaded, [signed, atLimit, overLimit, httpURL, unavailable])
  assert.deepEqual(results.map(item => item.errorCode), [
    undefined, undefined, undefined, undefined, 'IMAGE_INVALID_URL', 'IMAGE_UNSAFE_URL', 'IMAGE_DOWNLOAD_FAILED', undefined,
  ])
  assert.deepEqual(results.flatMap(({ previewUrl }) => previewUrl ? [previewUrl] : []), [signed, atLimit])
  for (const item of results) {
    if (item.errorCode) {
      assert.equal(item.status, 'failed')
      assert.ok(!Object.hasOwn(item, 'previewUrl'))
    } else {
      assert.equal(item.status, 'succeeded')
      assert.equal((await readGeneratedImage(options.piHome, options.chat, item.fileName)).data, picture.b64_json)
    }
  }
})

test('result download pins public DNS, refuses private answers and stops at redirects', async () => {
  const signal = new AbortController().signal
  const unexpected = () => assert.fail('unsafe address reached the connection')
  for (const host of ['127.1', '10.0.0.1', '100.64.0.1', '0xa9fea9fe', '168.63.129.16', '[::1]', '[::ffff:a9fe:a9fe]', '[fd00:ec2::254]']) {
    await assert.rejects(downloadGeneratedImage('http://' + host + '/a.png', signal, unexpected, unexpected), { errorCode: 'IMAGE_UNSAFE_URL' })
  }
  await assert.rejects(downloadGeneratedImage('file:///etc/hosts', signal), { errorCode: 'IMAGE_INVALID_URL' })
  const lookup = async () => [{ address: '8.8.8.8', family: 4 }]
  const mixed = async () => [...await lookup(), { address: '192.168.0.1', family: 4 }]
  await assert.rejects(downloadGeneratedImage('https://image.test', signal, mixed, unexpected), { errorCode: 'IMAGE_UNSAFE_URL' })
  const get = statusCode => (url, options, receive) => {
    assert.equal(url.hostname, 'image.test')
    options.lookup(url.hostname, { all: true }, (error, addresses) => {
      assert.equal(error, null)
      assert.deepEqual(addresses, [{ address: '8.8.8.8', family: 4 }])
    })
    const response = Readable.from([png])
    Object.assign(response, { statusCode, headers: { location: 'http://127.0.0.1' } })
    queueMicrotask(() => receive(response))
    return new EventEmitter()
  }
  assert.deepEqual(await downloadGeneratedImage('https://image.test', signal, lookup, get(200)), png)
  await assert.rejects(downloadGeneratedImage('https://image.test', signal, lookup, get(302)), { errorCode: 'IMAGE_DOWNLOAD_FAILED' })
  assert.equal(imageType(Buffer.from([255, 216, 255])).mimeType, 'image/jpeg')
  assert.equal(imageType(Buffer.from('RIFF1234WEBP')).mimeType, 'image/webp')
  assert.throws(() => imageType(Buffer.from(Buffer.from('RIFF1234WEBP').map(byte => byte | 0x80))), { errorCode: 'IMAGE_INVALID_FORMAT' })
  assert.throws(() => imageType(Buffer.from('html')), { errorCode: 'IMAGE_INVALID_FORMAT' })
})

test('accepted tasks report cancellation, failure and uncertain submission without another POST', async t => {
  for (const [status, errorCode] of [
    ['failed', 'IMAGE_TASK_FAILED'], ['cancelled', 'IMAGE_TASK_CANCELLED'], ['broken-receipt', 'IMAGE_SUBMISSION_UNKNOWN'],
    ['auth', 'IMAGE_AUTH_FAILED'], ['unknown', 'IMAGE_SUBMISSION_UNKNOWN'],
  ]) {
    let posts = 0
    const auth = []
    const options = await fixture(t, async (_url, init) => {
      if (init.method !== 'POST') return json({ async_enabled: true })
      posts++
      if (status === 'auth') return new Response(null, { status: 403 })
      if (status === 'unknown') throw new Error('connection dropped')
      if (status === 'broken-receipt') return json({ id: '../bad' })
      return json({ id: 'accepted', status })
    })
    const result = await generateImages({ ...options, onAuthFailure: code => auth.push(code) }, request())
    assert.equal(result.results[0].errorCode, errorCode)
    assert.equal(result.results[0].status, status === 'cancelled' ? 'cancelled' : 'failed')
    assert.equal(posts, 1)
    assert.deepEqual(auth, status === 'auth' ? [403] : [])
  }
})
