import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { EventEmitter } from 'node:events'
import { mkdir, mkdtemp, realpath, rm, symlink, truncate, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { Readable } from 'node:stream'
import { test } from 'node:test'
import {
  downloadGeneratedImage, generateImages, generatedDirectory, imageType, MAX_IMAGE_BYTES, publicImageAddress,
  readGeneratedImage, validateImageRequest,
} from '../runtime/image-generation.mjs'
import { messageAttachments } from '../runtime/message-attachments.mjs'

const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAACklEQVR4nGNgAAAAAgABSK+kcQAAAABJRU5ErkJggg==', 'base64')
const picture = { b64_json: png.toString('base64') }
const json = (value, init) => Response.json(value, init)
const request = (extra = {}) => ({ items: [{ prompt: 'A sample image', ...extra }] })
const imageKey = 'test-image-group-key'
const imageAuth = 'Bearer ' + imageKey
const sunburst = 'gpt-image-2.6-sunburst'
const grant = (model, options) => ({
  model, key: imageKey, groupId: 4, cacheVersion: 2, protocol: 'openai-images', canGenerate: true, canEdit: true, ...options,
})

async function fixture(t, fetchImpl) {
  const piHome = await mkdtemp(join(tmpdir(), 'iagent-images-'))
  t.after(() => rm(piHome, { recursive: true, force: true }))
  const project = join(piHome, 'project')
  await mkdir(project)
  return { piHome, project, chat: randomUUID(), api: 'http://api.test', webOrigin: 'http://site.test',
    resolveCredentials: async (model, override) => grant(override || model || sunburst),
    signal: new AbortController().signal, language: 'zh-CN', fetchImpl }
}

test('image request enforces batch, prompt, model and reference count limits', () => {
  assert.equal(validateImageRequest(request()).items[0].count, 1)
  assert.equal(validateImageRequest(request({ count: 10, prompt: 'a'.repeat(32000), images: ['a', 'b', 'c', 'd'] })).items[0].count, 10)
  assert.deepEqual(validateImageRequest(request({ prompt: ' draw ', images: null })).items[0], { prompt: 'draw', count: 1, images: [] })
  assert.deepEqual(validateImageRequest(request({ images: [' reference.png '] })).items[0].images, ['reference.png'])
  for (const args of [
    {}, { items: [] }, { items: Array(11).fill({ prompt: 'a' }) },
    { items: [{ prompt: 'a', count: 7 }, { prompt: 'b', count: 4 }] },
    request({ prompt: '\t  ' }), request({ prompt: 'a'.repeat(32001) }), request({ count: 0 }),
    request({ count: 1.5 }), request({ images: Array(5).fill('a') }), request({ images: [1] }),
    { ...request(), model: 'image\nnew-header' },
  ]) assert.throws(() => validateImageRequest(args), { errorCode: 'IMAGE_INVALID_REQUEST' })
})

test('OpenAI uses its async route, retries dropped poll bodies and never resubmits an accepted task', async t => {
  const seen = []
  const options = await fixture(t, async (url, init) => {
    seen.push([String(url), init])
    if (seen.length === 1) return json({ code: 0, data: { async_enabled: true } })
    if (seen.length === 2) return json({ task_id: 'abc-123', status: 'pending', poll_url: 'https://elsewhere.test/site-api/image-tasks/abc-123' },
      { status: 202, headers: { 'retry-after': '0.001' } })
    if (seen.length === 3) return new Response(new ReadableStream({ start(controller) { controller.error(new Error('poll disconnected')) } }))
    if (seen.length === 4) return new Response(null, { status: 503 })
    return json({ code: 0, data: { id: 'abc-123', status: 'completed', result: JSON.stringify({ data: [picture] }) } })
  })
  const generated = await generateImages({ ...options, selection: { groupId: 4, model: sunburst } }, request())
  assert.deepEqual(seen.map(([url]) => url), [
    'http://site.test/site-api/image-config', 'http://site.test/images/generations/async',
    ...Array(3).fill('http://site.test/site-api/image-tasks/abc-123'),
  ])
  assert.equal(seen[1][1].headers.get('authorization'), imageAuth)
  assert.equal(seen[1][1].headers.get('X-Iagent-Image-Route'), 'openai-generation')
  assert.equal(seen[1][1].headers.get('X-Iagent-Image-Model'), sunburst)
  assert.equal(seen[2][1].headers.get('authorization'), imageAuth)
  assert.equal(seen[2][1].headers.get('accept-language'), 'zh-CN')
  assert.equal(seen[2][1].redirect, 'error')
  assert.equal(generated.kind, 'generated-images')
  assert.equal(generated.modelId, sunburst)
  assert.equal(generated.groupId, 4)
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
  const result = await generateImages(options, { ...request(), model: sunburst, items: [
    { prompt: 'create' }, { prompt: 'edit', images: [image] }, { prompt: 'combine', images: ['project.png', image] },
  ] })
  assert.equal(result.results.filter(item => item.status === 'succeeded').length, 3)
  const [, generation] = calls.find(([url]) => url === 'http://api.test/images/generations')
  assert.deepEqual(JSON.parse(generation.body), { model: sunburst, prompt: 'create', n: 1,
    size: '1024x1024', quality: 'high', output_format: 'png', moderation: 'auto' })
  const forms = calls.filter(([url]) => url === 'http://api.test/images/edits').map(([, init]) => init.body)
  const edit = forms.find(form => form.get('prompt') === 'edit')
  assert.deepEqual(Buffer.from(await edit.get('image[]').arrayBuffer()), png)
  assert.equal(edit.get('output_format'), 'png')
  assert.equal(edit.get('moderation'), 'auto')
  assert.equal(forms.find(form => form.get('prompt') === 'combine').getAll('image[]').length, 2)
})

test('projectless sessions can edit an earlier result by its file name', async t => {
  const options = await fixture(t, async (url, init) => {
    if (init.method !== 'POST') return json({})
    assert.equal(String(url), 'http://api.test/images/edits')
    assert.deepEqual(Buffer.from(await init.body.get('image[]').arrayBuffer()), png)
    return json({ data: [picture] })
  })
  const directory = await generatedDirectory(options.piHome, options.chat, true)
  await writeFile(join(directory, 'generated-abc.png'), png)
  const { results: [item] } = await generateImages({ ...options, project: '' }, request({ images: ['generated-abc.png'] }))
  assert.equal(item.status, 'succeeded', JSON.stringify(item))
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
    { prompt: 'Oversized reference', images: [big] },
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
  const options = await fixture(t, async (_url, init) => init.method === 'POST'
    ? json({ data: [response[Number(JSON.parse(init.body).prompt)]] }) : json({}))
  const downloaded = []
  const download = (url, signal) => downloadGeneratedImage(url, signal, async () => [{ address: '8.8.8.8', family: 4 }],
    (target, _options, receive) => {
      downloaded.push(target.href)
      const body = Readable.from([png])
      Object.assign(body, { statusCode: target.href === unavailable ? 404 : 200, headers: {} })
      queueMicrotask(() => receive(body))
      return new EventEmitter()
    })
  const { results } = await generateImages({ ...options, download }, { items: response.map((_, i) => ({ prompt: String(i) })) })
  assert.deepEqual(downloaded.toSorted(), [signed, atLimit, overLimit, httpURL, unavailable].toSorted())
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

test('HTTPS image hostnames that resolve only to IPv4 or IPv6 Fake-IP use proxy-aware fetch', async () => {
  const target = 'https://image.test/result.png?signature=signed'
  const unexpected = () => assert.fail('a Fake-IP answer reached the pinned connection')
  const parent = new AbortController()
  for (const answers of [['198.18.0.193'], ['198.19.0.2'], ['2001:2::5'], ['fc00::42'], ['::c612:c1'],
    ['::ffff:c612:c1'], ['198.18.0.193', '2001:2::5', 'fc00::42']]) {
    const resolve = async (hostname, options) => {
      assert.equal(hostname, 'image.test')
      assert.deepEqual(options, { all: true })
      return answers.map(address => ({ address, family: address.includes(':') ? 6 : 4 }))
    }
    let calls = 0
    const bytes = await downloadGeneratedImage(target, parent.signal, resolve, unexpected, async (url, init) => {
      calls++
      assert.equal(url.href, target)
      assert.equal(init.redirect, 'error')
      assert.ok(init.signal instanceof AbortSignal)
      assert.deepEqual(Object.keys(init).toSorted(), ['redirect', 'signal'])
      return new Response(png)
    })
    assert.deepEqual(bytes, png)
    assert.equal(calls, 1)
  }
})

test('Fake-IP bypass rejects literal and local destinations, mixed DNS answers and plaintext', async () => {
  const signal = new AbortController().signal
  const unexpected = () => assert.fail('unsafe address reached a transport')
  const resolve = (...answers) => async () => answers.map(address => ({ address, family: address.includes(':') ? 6 : 4 }))
  const fake = '198.18.0.193'
  const unsafe = { errorCode: 'IMAGE_UNSAFE_URL' }
  for (const host of [fake, '127.0.0.1', '169.254.169.254', '100.100.100.200', '168.63.129.16', '10.0.0.8',
    '192.31.196.8', '192.52.193.8', '192.175.48.8',
    '[2001:2::5]', '[fc00::42]', '[::c612:c1]', '[::ffff:c612:c1]', '[fd00:ec2:0:0:0:0:0:254]']) {
    assert.equal(publicImageAddress(host.replace(/^\[|\]$/g, '')), false, host)
    await assert.rejects(downloadGeneratedImage(`https://${host}/image.png`, signal, unexpected, unexpected, unexpected), unsafe)
  }
  for (const host of ['localhost', 'outside', 'test.LOCALHOST.', 'printer.local', 'host.internal', 'host.home.arpa',
    'host.arpa', 'host.lan', 'host.localdomain']) {
    await assert.rejects(downloadGeneratedImage(`https://${host}/image.png`, signal, resolve(fake), unexpected, unexpected), unsafe)
  }
  for (const other of ['192.168.1.8', '127.0.0.1', '169.254.169.254', '168.63.129.16', '::ffff:a9fe:a9fe',
    'fd00:ec2::254', 'fd12::1', '8.8.8.8']) {
    await assert.rejects(downloadGeneratedImage('https://image.test', signal, resolve(fake, other), unexpected, unexpected), unsafe)
  }
  for (const host of ['https://image.test', 'http://image.test']) {
    await assert.rejects(downloadGeneratedImage(host, signal, resolve('fd12::1'), unexpected, unexpected), unsafe)
  }
  await assert.rejects(downloadGeneratedImage('http://image.test', signal, resolve(fake), unexpected, unexpected), unsafe)
  await assert.rejects(downloadGeneratedImage('https://user:pass@image.test', signal, resolve(fake), unexpected, unexpected), { errorCode: 'IMAGE_INVALID_URL' })
  assert.equal(publicImageAddress('8.8.8.8'), true)
  assert.equal(publicImageAddress('2606:4700:4700::1111'), true)
})

test('proxy-aware image downloads enforce redirect, size, and image content validation', async () => {
  const signal = new AbortController().signal
  const resolve = async () => [{ address: '198.18.0.10', family: 4 }]
  const download = makeResponse => downloadGeneratedImage('https://image.test', signal, resolve, undefined, async (_url, init) => {
    assert.equal(init.redirect, 'error')
    return makeResponse()
  })
  await assert.rejects(download(() => Response.redirect('https://image.test/other.png')), { errorCode: 'IMAGE_DOWNLOAD_FAILED' })
  await assert.rejects(download(() => { throw new TypeError('unexpected redirect') }), { errorCode: 'IMAGE_DOWNLOAD_FAILED' })
  await assert.rejects(download(() => new Response(png, { headers: { 'content-length': String(MAX_IMAGE_BYTES + 1) } })), { errorCode: 'IMAGE_TOO_LARGE' })
  const oversized = new Uint8Array(MAX_IMAGE_BYTES)
  await assert.rejects(download(() => new Response(new ReadableStream({ start(controller) {
    controller.enqueue(oversized)
    controller.enqueue(png)
    controller.close()
  } }))), { errorCode: 'IMAGE_TOO_LARGE' })
  for (const body of ['<html>Not an image</html>', png.subarray(0, 8), Buffer.from([255, 216, 255, 0, 0]), Buffer.from('RIFF1234WEBP')]) {
    await assert.rejects(download(() => new Response(body)), { errorCode: 'IMAGE_INVALID_FORMAT' })
  }
})

test('accepted tasks report cancellation, failure and uncertain submission without another POST', async t => {
  for (const [status, errorCode] of [
    ['failed', 'IMAGE_TASK_FAILED'], ['cancelled', 'IMAGE_TASK_CANCELLED'], ['broken-receipt', 'IMAGE_SUBMISSION_UNKNOWN'],
    ['auth', 'IMAGE_AUTH_FAILED'], ['unknown', 'IMAGE_SUBMISSION_UNKNOWN'], ['unavailable', 'IMAGE_SUBMISSION_UNKNOWN'],
  ]) {
    let posts = 0
    const auth = []
    const options = await fixture(t, async (_url, init) => {
      if (init.method !== 'POST') return json({ async_enabled: true })
      posts++
      if (status === 'auth') return new Response(null, { status: 403 })
      if (status === 'unknown') throw new Error('connection dropped')
      if (status === 'unavailable') return new Response(null, { status: 503 })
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

test('Gemini sync sends native reference parts and preserves per-image ordering after an upstream rejection', async t => {
  const model = 'models/gemini-3.1-flash-image-preview'
  const r2 = 'https://storage.test/gemini.png?signature=fixture'
  const posts = [], resolutions = []
  const options = await fixture(t, async (url, init) => {
    if (init.method !== 'POST') return json({ async_enabled: false })
    posts.push([String(url), init])
    if (posts.length === 2) return json({ error: { code: 'INVALID_ARGUMENT', message: 'Invalid image request' } }, { status: 400 })
    const parts = posts.length === 1 ? [{ inline_data: { data: picture.b64_json } }] : [{ fileData: { fileUri: r2 } }]
    return json({ candidates: [{ content: { parts } }] })
  })
  await writeFile(join(options.project, 'reference.png'), png)
  const result = await generateImages({ ...options, selection: { groupId: 5, model },
    resolveCredentials: async (...request) => {
      resolutions.push(request)
      return grant(model, { groupId: 5, protocol: 'gemini-generate' })
    },
    download: async url => { assert.equal(url, r2); return png },
  }, request({ count: 3, images: ['reference.png'] }))
  assert.deepEqual(resolutions, [[model, '', true]])
  for (const [url, init] of posts) {
    assert.equal(url, 'http://api.test/v1beta/models/gemini-3.1-flash-image-preview:generateContent')
    assert.equal(init.headers.get('authorization'), imageAuth)
    assert.equal(init.headers.get('x-goog-api-key'), imageKey)
    const body = JSON.parse(init.body)
    assert.deepEqual(body.contents, [{ parts: [{ text: 'A sample image' }, { inlineData: { data: picture.b64_json, mimeType: 'image/png' } }] }])
    assert.deepEqual(body.generationConfig, { responseModalities: ['IMAGE'] })
  }
  assert.deepEqual(result.results.map(({ index, status }) => [index, status]), [[0, 'succeeded'], [1, 'failed'], [2, 'succeeded']])
  const { stage, groupId, httpStatus, upstreamCode, upstreamMessage } = result.results[1]
  assert.deepEqual({ stage, groupId, httpStatus, upstreamCode, upstreamMessage }, {
    stage: 'upstream', groupId: 5, httpStatus: 400, upstreamCode: 'INVALID_ARGUMENT', upstreamMessage: 'Invalid image request',
  })
  assert.equal(result.results[2].previewUrl, r2)
})

test('Grok Images distinguishes generation from editing and validates references before posting', async t => {
  const posts = []
  const options = await fixture(t, async (url, init) => {
    if (init.method !== 'POST') return json({})
    posts.push([String(url), init])
    return json({ data: [picture] })
  })
  await writeFile(join(options.project, 'ref.png'), png)
  const ref = { image_url: `data:image/png;base64,${picture.b64_json}` }
  for (const [model, canGenerate, canEdit, items, statuses] of [
    ['grok-imagine-image', true, false, [{ prompt: 'new', count: 2 }, { prompt: 'edit', images: ['ref.png'] }], ['succeeded', 'succeeded', 'failed']],
    ['grok-imagine-edit', false, true, [{ prompt: 'missing reference' }, { prompt: 'one', images: ['ref.png'] },
      { prompt: 'two', images: ['ref.png', 'ref.png'] }, { prompt: 'four', images: Array(4).fill('ref.png') }],
    ['failed', 'succeeded', 'succeeded', 'failed']],
  ]) {
    const { results } = await generateImages({ ...options, selection: { groupId: 4, model }, resolveCredentials: async () =>
      grant(model, { protocol: 'grok-images', canGenerate, canEdit }) }, { items })
    assert.deepEqual(results.map(item => item.status), statuses)
    for (const entry of results.filter(item => item.status === 'failed')) assert.equal(entry.stage, 'resolve')
  }
  assert.deepEqual(posts.map(([url, init]) => [new URL(url).pathname, JSON.parse(init.body)])
    .sort((left, right) => left[1].prompt.localeCompare(right[1].prompt)), [
    ['/images/generations', { model: 'grok-imagine-image', prompt: 'new', n: 1 }],
    ['/images/generations', { model: 'grok-imagine-image', prompt: 'new', n: 1 }],
    ['/images/edits', { model: 'grok-imagine-edit', prompt: 'one', n: 1, image: ref }],
    ['/images/edits', { model: 'grok-imagine-edit', prompt: 'two', n: 1, image: ref, images: [ref, ref] }],
  ])
  assert.ok(posts.every(([, init]) => init.headers.get('content-type') === 'application/json'))
})

test('a Grok generation selection edits with its same-group companion and retains the selection for generation', async t => {
  const model = 'xai/grok-imagine-image'
  const editModel = 'xai/grok-imagine-edit'
  const posts = []
  const options = await fixture(t, async (_url, init) => {
    if (init.method !== 'POST') return json({ async_enabled: true })
    posts.push([init.headers.get('x-iagent-image-route'), init.headers.get('x-iagent-image-model'), JSON.parse(init.body).model])
    assert.equal(init.headers.get('authorization'), imageAuth)
    return json({ data: [picture] }, { status: 202 })
  })
  await writeFile(join(options.project, 'ref.png'), png)
  const { modelId, results } = await generateImages({ ...options, selection: { groupId: 4, model }, resolveCredentials: async () =>
    grant(model, { protocol: 'grok-images', canEdit: false, editModel }) }, { items: [{ prompt: 'new' }, { prompt: 'edit', images: ['ref.png'] }] })
  assert.equal(modelId, model)
  assert.deepEqual(results.map(item => item.status), ['succeeded', 'succeeded'])
  assert.deepEqual(posts, [['grok-generation', 'grok-imagine-image', model], ['grok-edit', 'grok-imagine-edit', editModel]])
})

test('Grok Chat sync joins split SSE text and parses an inline image in a structured delta', async t => {
  const model = 'grok-imagine-1.0-fast'
  const image = 'https://images.test/grok.png'
  let posts = 0
  const options = await fixture(t, async (url, init) => {
    if (init.method !== 'POST') return json({ async_enabled: false })
    assert.equal(String(url), 'http://api.test/chat/completions')
    assert.equal(init.headers.get('authorization'), imageAuth)
    assert.deepEqual(JSON.parse(init.body), { model, messages: [{ role: 'user', content: 'A sample image' }],
      image_config: { size: 'auto' }, stream: true })
    const events = ++posts === 1 ? [
      { choices: [{ index: 0, delta: { content: '![Generated](https://ima' } }] },
      { choices: [{ index: 0, delta: { content: 'ges.test/grok.png)' } }] },
    ] : [{ choices: [{ index: 0, delta: { content: [{ image_url: { url: `data:image/png;base64,${picture.b64_json}` } }] } }] }]
    const stream = events.map(value => `event: chunk\r\ndata: ${JSON.stringify(value)}\r\n\r\n`).join('') + 'data: [DONE]\r\n\r\n'
    return new Response(stream, { headers: { 'Content-Type': 'text/event-stream' } })
  })
  const { results } = await generateImages({ ...options, selection: { groupId: 4, model },
    resolveCredentials: async () => grant(model, { protocol: 'grok-chat', canEdit: false }),
    download: async url => { assert.equal(url, image); return png },
  }, { items: [{ prompt: 'A sample image', count: 2 }, { prompt: 'edit', images: ['ref.png'] }] })
  assert.deepEqual(results.map(item => item.status), ['succeeded', 'succeeded', 'failed'])
  assert.deepEqual(results.map(item => item.previewUrl), [image, undefined, undefined])
  assert.equal(results[2].errorCode, 'IMAGE_EDIT_UNAVAILABLE')
  assert.equal(posts, 2)
})

test('async routes carry the resolved key and parse Gemini, Grok and OpenAI edit task results', async t => {
  const image = 'https://r2.test/fixture.png'
  for (const [protocol, model, route, result] of [
    ['gemini-generate', 'models/gemini-3-pro-image', 'gemini', { candidates: [{ content: { parts: [{ inlineData: { url: image } }] } }] }],
    ['gemini-generate', 'models/gemini-3-pro-image', 'gemini', { image_url: image }],
    ['grok-images', 'grok-imagine-image', 'grok-generation', { data: [{ url: image }] }],
    ['grok-images', 'grok-imagine-edit', 'grok-edit', { data: [{ url: image }] }],
    ['grok-chat', 'grok-imagine-1.0', 'grok-chat', { events: [{ choices: [{ delta: { content: `![Image](${image})` } }] }] }],
    ['openai-images', sunburst, 'openai-edit', { data: [{ url: image }] }],
  ]) {
    const seen = []
    const options = await fixture(t, async (url, init) => {
      seen.push([String(url), init])
      if (seen.length === 1) return json({ async_enabled: true })
      if (seen.length === 2) return json({ id: 'task-456', status: 'processing' }, { status: 202, headers: { 'retry-after': '0.001' } })
      return json({ task_id: 'task-456', status: 'completed', http_status: 200, result })
    })
    const edit = route.endsWith('-edit')
    if (edit) await writeFile(join(options.project, 'ref.png'), png)
    const { results } = await generateImages({ ...options, selection: { groupId: 4, model },
      resolveCredentials: async () => grant(model, { protocol }), download: async url => { assert.equal(url, image); return png },
    }, request(edit ? { images: ['ref.png'] } : {}))
    assert.equal(results[0].status, 'succeeded', JSON.stringify(results))
    assert.equal(results[0].previewUrl, image)
    assert.deepEqual(seen.map(call => call[0]), [
      'http://site.test/site-api/image-config',
      protocol === 'openai-images' ? 'http://site.test/images/edits/async' : 'http://site.test/site-api/image-tasks',
      'http://site.test/site-api/image-tasks/task-456',
    ])
    assert.equal(seen[1][1].headers.get('x-iagent-image-route'), route)
    assert.equal(seen[1][1].headers.get('x-iagent-image-model'), model.split('/').at(-1))
    assert.equal(seen[1][1].headers.get('authorization'), imageAuth)
    assert.equal(seen[1][1].headers.get('x-goog-api-key'), protocol === 'gemini-generate' ? imageKey : null)
    assert.equal(seen[2][1].headers.get('authorization'), imageAuth)
    assert.equal(seen[2][1].headers.get('x-goog-api-key'), null)
  }
})

test('only explicitly unavailable async submission routes fall back to the API origin', async t => {
  const model = 'gemini-3-pro-image'
  for (const [status, body] of [[404, '404 page not found'], [405, 'Method Not Allowed'], [501, 'Not Implemented'], [409, '异步生图未启用']]) {
    const posts = []
    const options = await fixture(t, async (url, init) => {
      if (init.method !== 'POST') return json({ async_enabled: true })
      posts.push(String(url))
      if (posts.length === 1) return new Response(body, { status })
      assert.equal(init.headers.get('x-iagent-image-route'), null)
      assert.equal(init.headers.get('authorization'), imageAuth)
      return json({ candidates: [{ content: { parts: [{ inlineData: { data: picture.b64_json } }] } }] })
    })
    const { results } = await generateImages({ ...options, selection: { groupId: 4, model },
      resolveCredentials: async () => grant(model, { protocol: 'gemini-generate' }),
    }, request())
    assert.equal(results[0].status, 'succeeded', JSON.stringify(results))
    assert.deepEqual(posts, ['http://site.test/site-api/image-tasks', `http://api.test/v1beta/models/${model}:generateContent`])
  }
})

test('OpenAI supports the generic async route and versioned sync endpoints when preferred routes are absent', async t => {
  for (const useGeneric of [true, false]) {
    const posts = []
    const options = await fixture(t, async (url, init) => {
      if (init.method !== 'POST') return json({ async_enabled: true })
      posts.push([String(url), init.headers.get('x-iagent-image-route')])
      const { pathname } = new URL(url)
      if ((useGeneric && pathname === '/site-api/image-tasks') || pathname === '/v1/images/generations') {
        return json({ data: [picture] })
      }
      return new Response('route not found', { status: 404 })
    })
    const { results: [item] } = await generateImages(options, request())
    assert.equal(item.status, 'succeeded', JSON.stringify(item))
    assert.deepEqual(posts, [
      ['http://site.test/images/generations/async', 'openai-generation'],
      ['http://site.test/site-api/image-tasks', 'openai-generation'],
      ...(useGeneric ? [] : [['http://api.test/images/generations', null], ['http://api.test/v1/images/generations', null]]),
    ])
  }
})

test('OpenAI sends one request per picture, caps concurrency at two, and keeps result order', async t => {
  const requests = []
  const started = Array.from({ length: 3 }, () => Promise.withResolvers())
  const options = await fixture(t, async (_url, init) => {
    if (init.method !== 'POST') return json({})
    const index = requests.length
    requests.push(JSON.parse(init.body))
    const response = Promise.withResolvers()
    started[index].resolve(response)
    return response.promise
  })
  const pending = generateImages(options, { items: [{ prompt: 'one', count: 2 }, { prompt: 'two' }] })
  const [first, second] = await Promise.all(started.slice(0, 2).map(item => item.promise))
  assert.equal(requests.length, 2)
  second.resolve(json({ error: { message: 'one variant failed' } }, { status: 400 }))
  const third = await started[2].promise
  third.resolve(json({ data: [picture] }))
  first.resolve(json({ data: [picture] }))
  const { results } = await pending
  assert.deepEqual(requests.map(({ prompt, n }) => [prompt, n]), [['one', 1], ['one', 1], ['two', 1]])
  assert.deepEqual(results.map(({ index, status }) => [index, status]), [[0, 'succeeded'], [1, 'failed'], [2, 'succeeded']])
})

test('image auth failure invalidates the bound version once and stops queued submissions', async t => {
  const invalidations = []
  let posts = 0
  const options = await fixture(t, async (_url, init) => {
    if (init.method !== 'POST') return json({ async_enabled: true })
    posts++
    return new Response(null, { status: 401 })
  })
  const { results } = await generateImages({ ...options,
    onAuthFailure: (status, { groupId, cacheVersion }) => invalidations.push([status, groupId, cacheVersion]),
  }, request({ count: 5 }))
  assert.equal(posts, 2)
  assert.deepEqual(invalidations, [[401, 4, 2]])
  assert.deepEqual(results.map(item => item.status), ['failed', 'failed', 'cancelled', 'cancelled', 'cancelled'])
  assert.ok(results.every(item => item.errorCode === 'IMAGE_AUTH_FAILED'))
})

test('async image deadlines leave 31 minutes for a poll and prefer a matching receipt over immediate data', async t => {
  const deadlines = []
  const timeout = AbortSignal.timeout
  t.mock.method(AbortSignal, 'timeout', ms => {
    deadlines.push(ms)
    return timeout(ms)
  })
  let queries = 0
  const options = await fixture(t, async (url, init) => {
    if (String(url).endsWith('image-config')) return json({ async_enabled: true })
    if (init.method === 'POST') return json({ task_id: 'long-task', status: 'processing', data: [], poll_url: '/images/tasks/long-task?receipt=1' },
      { status: 200, headers: { 'retry-after': '0.001' } })
    queries++
    assert.equal(String(url), 'http://site.test/images/tasks/long-task?receipt=1')
    return json({ task_id: 'long-task', status: 'completed', data: [picture] })
  })
  const { results: [item] } = await generateImages(options, request())
  assert.equal(item.status, 'succeeded', JSON.stringify(item))
  assert.equal(queries, 1)
  assert.ok(deadlines.includes(31 * 60_000), deadlines)
})

test('DALL-E requests base64 and image responses reject malformed base64 and excess outputs', async t => {
  const model = 'models/dall-e-3'
  for (const [data, expected] of [[[picture], undefined], [[{ b64_json: 'aW1hZ2U' }], 'IMAGE_INVALID_RESPONSE'],
    [Array(11).fill(picture), 'IMAGE_INVALID_RESPONSE']]) {
    const options = await fixture(t, async (_url, init) => {
      if (init.method !== 'POST') return json({})
      assert.deepEqual(JSON.parse(init.body), { model, prompt: 'A sample image', n: 1, response_format: 'b64_json' })
      return json({ data })
    })
    const { results: [item] } = await generateImages({ ...options, selection: { groupId: 4, model } }, request())
    assert.equal(item.errorCode, expected)
  }
})

test('image task diagnostics retain stage, status, selected group, task and upstream error', async t => {
  const model = sunburst
  for (const [stage, httpStatus, code, task] of [
    ['submit', 404, 'model_not_found', undefined], ['poll', 403, 'permission_error', 'task-789'],
    ['upstream', 404, 'group_not_allowed', 'task-789'], ['upstream', 401, 'invalid_api_key', 'task-789'],
  ]) {
    const rejected = { code, message: `Rejected by gateway using ${imageKey}` }
    let posts = 0
    const invalidations = []
    const options = await fixture(t, async (url, init) => {
      if (String(url).endsWith('image-config')) return json({ async_enabled: true })
      if (init.method === 'POST') {
        posts++
        if (stage === 'submit') return json({ error: rejected }, { status: httpStatus })
        return json({ id: task, status: 'processing' }, { status: 202, headers: { 'retry-after': '0.001' } })
      }
      if (stage === 'poll') return json({ error: rejected }, { status: httpStatus })
      return json({ id: task, status: 'failed', http_status: httpStatus, error: rejected })
    })
    const { results } = await generateImages({ ...options, selection: { groupId: 4, model },
      onAuthFailure: (status, { groupId, cacheVersion }) => invalidations.push({ status, groupId, cacheVersion }),
    }, request())
    for (const item of results) {
      assert.equal(item.status, 'failed')
      assert.deepEqual([item.stage, item.httpStatus, item.groupId, item.model, item.taskId, item.upstreamCode, item.upstreamMessage],
        [stage, httpStatus, 4, model, task, code, 'Rejected by gateway using [redacted]'])
      if (httpStatus !== 401) assert.match(item.error, /设备能力.*重新选择/)
      assert.ok(!JSON.stringify(item).includes(imageKey))
    }
    assert.equal(posts, 1)
    assert.deepEqual(invalidations, httpStatus === 404 ? [] : [{ status: httpStatus, groupId: 4, cacheVersion: 2 }])
  }
})

test('a structured rejection does not determine route absence and a task receipt cannot expose the key', async t => {
  for (const reject of [true, false]) {
    let posts = 0
    const options = await fixture(t, async (_url, init) => {
      if (init.method !== 'POST') return json({ async_enabled: true })
      posts++
      return reject ? json({ error: { code: 'record_not_found' } }, { status: 404 })
        : json({ task_id: imageKey, status: 'failed', error: { message: imageKey } })
    })
    const { results: [item] } = await generateImages(options, request())
    assert.equal(posts, 1)
    if (reject) assert.equal(item.errorCode, 'IMAGE_HTTP_404')
    else assert.equal(item.taskId, '[redacted]')
    assert.ok(!JSON.stringify(item).includes(imageKey))
  }
})

test('an accepted asynchronous task times out at poll without another submit', async t => {
  let posts = 0
  const options = await fixture(t, async (url, init) => {
    if (String(url).endsWith('image-config')) return json({ async_enabled: true })
    if (init.method === 'POST') posts++
    return json({ id: 'timed-out', status: 'processing' }, { status: 202, headers: { 'retry-after': '10' } })
  })
  const { results: [item] } = await generateImages({ ...options, timeoutMs: 80 }, request())
  assert.equal(posts, 1)
  assert.deepEqual([item.stage, item.httpStatus, item.taskId, item.errorCode], ['poll', 202, 'timed-out', 'IMAGE_TASK_TIMEOUT'])
})

test('credential resolution fails before network use and download errors leave the image key alone', async t => {
  const options = await fixture(t, async () => { throw new Error('unexpected discovery or image call') })
  const { results: [missing] } = await generateImages({ ...options, selection: { groupId: 4, model: sunburst },
    resolveCredentials: async (selected, override) => {
      assert.equal(selected, sunburst)
      assert.equal(override, 'grok-imagine-image')
      throw new Error('请在「工作台设置 → 设备能力」重新选择生图分组和模型')
    },
  }, { ...request(), model: 'grok-imagine-image' })
  assert.deepEqual([missing.stage, missing.groupId, missing.model, missing.errorCode], ['resolve', 4, 'grok-imagine-image', 'IMAGE_RESOLVE_FAILED'])
  assert.match(missing.error, /重新选择/)
  const invalidations = []
  const { results: [forbidden] } = await generateImages({ ...options,
    fetchImpl: async (_url, init) => init.method === 'POST' ? json({ data: [{ url: 'https://images.test/expired.png' }] }) : json({}),
    download: async () => { throw Object.assign(new Error('已过期'), { errorCode: 'IMAGE_DOWNLOAD_FAILED', httpStatus: 403 }) },
    onAuthFailure: status => invalidations.push(status),
  }, request())
  assert.deepEqual([forbidden.stage, forbidden.httpStatus, forbidden.groupId, forbidden.errorCode], ['download', 403, 4, 'IMAGE_DOWNLOAD_FAILED'])
  assert.deepEqual(invalidations, [])
})
