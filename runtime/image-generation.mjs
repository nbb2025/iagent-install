import { randomUUID } from 'node:crypto'
import { lookup } from 'node:dns/promises'
import { constants } from 'node:fs'
import { mkdir, open, realpath, rm, writeFile } from 'node:fs/promises'
import { get as httpGet } from 'node:http'
import { get as httpsGet } from 'node:https'
import { BlockList, isIP } from 'node:net'
import { isAbsolute, join, relative, resolve, sep } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'

const MiB = 1024 * 1024
export const MAX_IMAGE_BYTES = 16 * MiB
export const DEFAULT_IMAGE_MODEL = 'gpt-image-1'
const maxImageChunkBytes = 512 * 1024
const uuid = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i
const generatedName = /^generated-(?:shot-)?[a-f0-9-]+\.(png|jpe?g|webp)$/i
const taskId = /^[a-zA-Z0-9_-]{1,128}$/
const success = new Set(['completed', 'complete', 'done', 'succeeded', 'success'])
const failure = new Set(['failed', 'error', 'expired'])
const cancellation = new Set(['cancelled', 'canceled'])
const protocols = new Set(['openai-images', 'gemini-generate', 'grok-images', 'grok-chat'])
const selectImageModel = '请在「工作台设置 → 设备能力」重新选择生图分组和模型'
const readTimeout = 20_000
const generationTimeout = 180_000
const maxPayload = Math.ceil(MAX_IMAGE_BYTES / 3) * 4 * 10 + 65536
const riffSignature = Buffer.from('RIFF')
const webpSignature = Buffer.from('WEBP')
const pngSignature = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])

function imageError(errorCode, message, details) {
  return Object.assign(new Error(message), { errorCode }, details)
}

export function validateImageModel(model) {
  if (typeof model !== 'string' || model.length > 200 || !/^[\x21-\x7e]*$/.test(model.trim())) {
    throw imageError('IMAGE_INVALID_REQUEST', '生图模型须为不超过 200 字符的模型 ID')
  }
  return model.trim()
}

export function validateImageRequest(args) {
  if (!Array.isArray(args?.items) || args.items.length < 1 || args.items.length > 10) {
    throw imageError('IMAGE_INVALID_REQUEST', '每次生图须提交 1 至 10 项')
  }
  let count = 0
  const items = args.items.map(item => {
    if (typeof item?.prompt !== 'string' || !item.prompt.trim() || item.prompt.length > 32000) {
      throw imageError('IMAGE_INVALID_REQUEST', '提示词须为 1 至 32,000 字符')
    }
    const copies = item.count === undefined ? 1 : item.count
    if (!Number.isInteger(copies) || copies < 1 || (count += copies) > 10) {
      throw imageError('IMAGE_INVALID_REQUEST', '一次最多生成 10 张图片，每项张数须为正整数')
    }
    const images = item.images === undefined ? [] : item.images
    if (!Array.isArray(images) || images.length > 4 || images.some(file => typeof file !== 'string' || !file.trim() || file.length > 4096 || file.includes('\0'))) {
      throw imageError('IMAGE_INVALID_REQUEST', '每项最多提供 4 个本地参考图路径')
    }
    return { prompt: item.prompt, count: copies, images }
  })
  return { items, model: args.model === undefined ? '' : validateImageModel(args.model) }
}

function contained(root, path) {
  const child = relative(root, path)
  return child && child !== '..' && !child.startsWith('..' + sep) && !isAbsolute(child)
}

async function sessionDirectory(piHome, storage, chat, create = false) {
  if (typeof chat !== 'string' || !uuid.test(chat)) throw imageError('IMAGE_INVALID_PATH', '会话标识无效')
  const root = await realpath(piHome)
  const parent = join(root, storage)
  const path = join(parent, chat)
  if (create) {
    await mkdir(parent, { mode: 0o700 }).catch(error => { if (error.code !== 'EEXIST') throw error })
    if (await realpath(parent) !== parent) throw imageError('IMAGE_INVALID_PATH', '图片存储目录无效')
    await mkdir(path, { mode: 0o700 }).catch(error => { if (error.code !== 'EEXIST') throw error })
  }
  if (await realpath(path) !== path) throw imageError('IMAGE_INVALID_PATH', '图片存储目录无效')
  return path
}

export const generatedDirectory = (piHome, chat, create) => sessionDirectory(piHome, 'generated', chat, create)

async function withImageFile(path, limit, read) {
  const file = await open(path, constants.O_RDONLY | (constants.O_NOFOLLOW || 0) | (constants.O_NONBLOCK || 0))
  try {
    const stat = await file.stat()
    if (!stat.isFile()) throw imageError('IMAGE_INVALID_PATH', '图片路径须指向普通文件')
    if (stat.size > limit) throw imageError('IMAGE_TOO_LARGE', '图片数据超出大小限制')
    return await read(file, stat.size)
  } finally { await file.close() }
}

async function readFileBytes(file, start, length) {
  const buffer = Buffer.allocUnsafe(length)
  let size = 0
  while (size < length) {
    const { bytesRead } = await file.read(buffer, size, length - size, start + size)
    if (!bytesRead) break
    size += bytesRead
  }
  return buffer.subarray(0, size)
}

async function boundedFile(path, limit) {
  return withImageFile(path, limit, async (file, size) => {
    const data = await readFileBytes(file, 0, size + 1)
    if (data.length !== size) throw imageError('IMAGE_INVALID_PATH', '读取时图片文件已变更')
    return data
  })
}

export function imageType(bytes) {
  if (bytes.subarray(0, 8).equals(pngSignature)) return { extension: 'png', mimeType: 'image/png' }
  if (bytes.length >= 3 && bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) {
    return { extension: 'jpg', mimeType: 'image/jpeg' }
  }
  if (bytes.subarray(0, 4).equals(riffSignature) && bytes.subarray(8, 12).equals(webpSignature)) {
    return { extension: 'webp', mimeType: 'image/webp' }
  }
  throw imageError('IMAGE_INVALID_FORMAT', '图片格式须为 PNG、JPEG 或 WebP')
}

async function generatedImagePath(piHome, chat, name) {
  if (typeof name !== 'string' || !generatedName.test(name)) throw imageError('IMAGE_INVALID_PATH', '生成图片文件名无效')
  const directory = await generatedDirectory(piHome, chat)
  const path = join(directory, name)
  if (await realpath(path) !== path) throw imageError('IMAGE_INVALID_PATH', '生成图片路径无效')
  return path
}

export async function generatedImageBytes(piHome, chat, name) {
  const data = await boundedFile(await generatedImagePath(piHome, chat, name), MAX_IMAGE_BYTES)
  return { mimeType: imageType(data).mimeType, data }
}

export async function readGeneratedImage(piHome, chat, name, options) {
  if (options?.limit === undefined && options?.offset === undefined) {
    const { mimeType, data } = await generatedImageBytes(piHome, chat, name)
    return { name, mimeType, bytes: data.length, data: data.toString('base64') }
  }
  const { offset = 0 } = options
  if (!Number.isInteger(offset) || offset < 0 || offset > MAX_IMAGE_BYTES) {
    throw imageError('IMAGE_INVALID_OFFSET', '图片分片偏移超出范围')
  }
  const limit = Number.isFinite(options.limit)
    ? Math.min(maxImageChunkBytes, Math.max(1, Math.trunc(options.limit)))
    : maxImageChunkBytes
  return withImageFile(await generatedImagePath(piHome, chat, name), MAX_IMAGE_BYTES, async (file, bytes) => {
    const headerLength = Math.min(12, bytes)
    if (offset > bytes) throw imageError('IMAGE_INVALID_OFFSET', '图片分片偏移超出范围')
    const header = await readFileBytes(file, 0, headerLength)
    const chunkBytes = Math.min(limit, bytes - offset)
    const slice = await readFileBytes(file, offset, chunkBytes)
    if (header.length !== headerLength || slice.length !== chunkBytes || (await file.stat()).size !== bytes) {
      throw imageError('IMAGE_INVALID_PATH', '读取时图片文件已变更')
    }
    return { name, mimeType: imageType(header).mimeType, bytes, offset, chunkBytes,
      eof: offset + chunkBytes >= bytes, data: slice.toString('base64') }
  })
}

async function readReferences({ piHome, chat, project }, files) {
  if (!files.length) return []
  const roots = await Promise.all([
    project && realpath(project),
    generatedDirectory(piHome, chat),
    sessionDirectory(piHome, 'message-files', chat),
  ].map(root => Promise.resolve(root).catch(error => { if (error.code === 'ENOENT') return null; throw error })))
  const images = []
  let available = 32 * MiB
  for (const input of files) {
    let data
    try {
      if (!isAbsolute(input) && /^[a-z][a-z\d+.-]*:/i.test(input) || /^(?:[/\\]{2}|\\[?.]\\)/.test(input)) throw new Error()
      if (!isAbsolute(input) && !project) throw new Error()
      const path = await realpath(resolve(project || piHome, input))
      if (!roots.some(root => root && contained(root, path))) throw new Error()
      data = await boundedFile(path, available)
    } catch (error) {
      if (error.errorCode === 'IMAGE_TOO_LARGE') throw error
      throw imageError('IMAGE_INVALID_PATH', '参考图须位于当前项目、当前会话的生成目录或附件目录内')
    }
    available -= data.length
    images.push({ data, ...imageType(data) })
  }
  return images
}

const privateV4 = new BlockList()
for (const [network, bits] of [
  ['0.0.0.0', 8], ['10.0.0.0', 8], ['100.64.0.0', 10], ['127.0.0.0', 8],
  ['169.254.0.0', 16], ['172.16.0.0', 12], ['192.0.0.0', 24], ['192.0.2.0', 24],
  ['192.88.99.0', 24], ['192.168.0.0', 16], ['198.18.0.0', 15], ['198.51.100.0', 24],
  ['203.0.113.0', 24], ['224.0.0.0', 3], ['168.63.129.16', 32],
]) privateV4.addSubnet(network, bits)
const globalV6 = new BlockList()
globalV6.addSubnet('2000::', 3, 'ipv6')
const specialV6 = new BlockList()
for (const [network, bits] of [['2001::', 23], ['2001:db8::', 32], ['2002::', 16], ['3fff::', 20]]) {
  specialV6.addSubnet(network, bits, 'ipv6')
}

export function publicImageAddress(address) {
  const family = isIP(address)
  if (family === 4) return !privateV4.check(address)
  return family === 6 && !address.includes('%') && globalV6.check(address, 'ipv6') && !specialV6.check(address, 'ipv6')
}

async function boundedBytes(body, length, limit) {
  if (Number(length) > limit) throw imageError('IMAGE_TOO_LARGE', '图片数据超出大小限制')
  const chunks = []
  let size = 0
  for await (const chunk of body || []) {
    size += chunk.length
    if (size > limit) throw imageError('IMAGE_TOO_LARGE', '图片数据超出大小限制')
    chunks.push(chunk)
  }
  return Buffer.concat(chunks, size)
}

export async function downloadGeneratedImage(raw, signal, resolveHost = lookup, get) {
  signal = AbortSignal.any([signal, AbortSignal.timeout(readTimeout)])
  let url
  try { url = new URL(raw) } catch { throw imageError('IMAGE_INVALID_URL', '图片下载地址无效') }
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password) {
    throw imageError('IMAGE_INVALID_URL', '图片下载地址无效')
  }
  const host = url.hostname.replace(/^\[|\]$/g, '')
  const family = isIP(host)
  const addresses = family ? [{ address: host, family }] : await resolveHost(host, { all: true })
  signal.throwIfAborted()
  if (!addresses.length || addresses.some(({ address }) => !publicImageAddress(address))) {
    throw imageError('IMAGE_UNSAFE_URL', '图片下载地址指向非公网网络')
  }
  const address = addresses[0]
  // Dial the validated address while preserving the original Host and TLS identity.
  // http.get and https.get return the redirect response without following it.
  const request = get || (url.protocol === 'https:' ? httpsGet : httpGet)
  const response = await new Promise((resolve, reject) => {
    request(url, {
      signal, agent: false,
      lookup(_host, options, callback) {
        if (options.all) callback(null, [address])
        else callback(null, address.address, address.family)
      },
    }, resolve).once('error', reject)
  })
  try {
    if (response.statusCode < 200 || response.statusCode >= 300) {
      throw imageError('IMAGE_DOWNLOAD_FAILED', '无法下载生成图片', { httpStatus: response.statusCode })
    }
    return await boundedBytes(response, response.headers['content-length'], MAX_IMAGE_BYTES)
  } finally { response.destroy() }
}

async function responseText(response, limit = maxPayload) {
  if (Number(response.headers.get('content-length')) > limit) {
    await response.body?.cancel()
    throw imageError('IMAGE_TOO_LARGE', '图片数据超出大小限制')
  }
  return (await boundedBytes(response.body, null, limit)).toString('utf8')
}

const isRecord = value => value && typeof value === 'object' && !Array.isArray(value)
const unwrap = value => value?.code === 0 && isRecord(value.data) ? value.data : value
function parseJSON(text) {
  try { return JSON.parse(text) } catch { return undefined }
}

async function payload(response, limit) {
  const value = unwrap(parseJSON(await responseText(response, limit)))
  if (isRecord(value)) return value
  throw imageError('IMAGE_INVALID_RESPONSE', '生图服务返回了无效的结果')
}

function upstreamDetails(value) {
  const error = value?.error ?? value
  const code = error?.code ?? value?.code ?? error?.status ?? error?.type
  const message = typeof error === 'string' ? error : error?.message ?? value?.message
  return {
    upstreamCode: typeof code === 'string' || typeof code === 'number' ? code : undefined,
    upstreamMessage: typeof message === 'string' ? message.trim() : undefined,
  }
}

function groupPolicy(details) {
  const message = details.upstreamMessage ?? ''
  return /(?:model[_ -](?:not|denied|unavailable|unsupported)|(?:invalid|unsupported)[_ -]model|group[_ -](?:not|disabled|denied)|permission[_ -](?:denied|error))/i.test(details.upstreamCode ?? '') ||
    /(?:not supported for this platform|(?:model|group).{0,80}(?:not (?:allowed|available|found|supported)|does not (?:exist|support)|disabled|denied)|分组|模型.{0,20}(?:不可用|不存在|不支持|未授权))/i.test(message)
}

async function rejectedResponse(response) {
  try {
    const text = await responseText(response, 65536)
    const value = unwrap(parseJSON(text))
    return {
      details: upstreamDetails(value ?? (text.trimStart().startsWith('<') ? '' : text)),
      hasTask: response.headers.has('location') || Boolean(value?.task_id || value?.id),
    }
  } catch {
    return { details: {}, unreadable: true }
  }
}

function unavailableAsyncRoute(status, { details, hasTask, unreadable }) {
  if (hasTask || unreadable || groupPolicy(details)) return false
  const message = details.upstreamMessage ?? ''
  if (status === 409) return /异步生图未启用|async(?:hronous)? image (?:generation|tasks?).*(?:disabled|not enabled)/i.test(message)
  if (status === 405 || status === 501) return true
  return status === 404 && (!message || /^(?:404(?: page)?\s+)?not found[.!]?$|\b(?:route|endpoint|path|page)\b.{0,80}\b(?:not found|unavailable|does not exist|missing)\b|cannot post\s+\//i.test(message))
}

function gatewayError(stage, httpStatus, details, options = {}) {
  const authFailure = httpStatus === 401 || httpStatus === 403
  const policy = (httpStatus === 403 || httpStatus === 404) && groupPolicy(details)
  const errorCode = authFailure ? 'IMAGE_AUTH_FAILED'
    : policy ? 'IMAGE_GROUP_POLICY_DENIED'
      : httpStatus >= 400 ? `IMAGE_HTTP_${httpStatus}` : 'IMAGE_TASK_FAILED'
  const message = policy ? `当前生图分组无法使用此模型，${selectImageModel}`
    : httpStatus >= 400 ? `生图服务返回 HTTP ${httpStatus}` : '生图任务失败'
  return imageError(errorCode, details.upstreamMessage ? `${message}。${details.upstreamMessage}` : message, {
    stage, httpStatus, ...details, ...options, authFailure: authFailure && options.authenticated !== false,
  })
}

const transient = status => status === 408 || status === 429 || status >= 500
const pollDelay = response => {
  const seconds = Number(response.headers.get('retry-after'))
  return seconds > 0 && Number.isFinite(seconds) ? Math.min(seconds * 1000, 30_000) : 3000
}

function completedTask(task) {
  const value = unwrap(typeof task.result === 'string' ? parseJSON(task.result) : task.result)
  return { ...(isRecord(value) ? value : task), image_url: task.image_url ?? value?.image_url }
}

async function pollTask(request, webOrigin, id, task, response, headers, signal) {
  let path = '/site-api/image-tasks/' + id
  try {
    const url = new URL(task.poll_url ?? response.headers.get('location'), webOrigin)
    const allowed = /^\/(?:site-api\/image-tasks|(?:v1\/)?images\/tasks)\/([A-Za-z0-9_-]{1,128})$/
    if (url.origin === new URL(webOrigin).origin && !url.username && !url.password && allowed.exec(url.pathname)?.[1] === id) {
      path = url.pathname + url.search
    }
  } catch {}
  let failures = 0
  let delay = pollDelay(response)
  try {
    for (;;) {
      const state = typeof task.status === 'string' ? task.status.toLowerCase() : ''
      const status = Number.isInteger(task.http_status) && task.http_status >= 100 && task.http_status <= 599 ? task.http_status : undefined
      if (success.has(state)) return { value: completedTask(task), taskId: id, httpStatus: status ?? response.status }
      if (cancellation.has(state)) {
        throw imageError('IMAGE_TASK_CANCELLED', '生图任务已取消', { stage: 'poll', taskId: id, httpStatus: status ?? response.status, ...upstreamDetails(task.error) })
      }
      if (failure.has(state)) throw gatewayError('upstream', status, upstreamDetails(task.error), { taskId: id })
      await sleep(delay, undefined, { signal })
      try { response = await request(new URL(path, webOrigin), readTimeout, { headers }) }
      catch { signal.throwIfAborted(); response = null }
      if (!response || transient(response.status)) {
        const rejected = response && await rejectedResponse(response)
        if (++failures >= 5) {
          throw imageError('IMAGE_TASK_QUERY_INTERRUPTED', '生图任务查询中断，服务可能仍在处理', {
            httpStatus: response?.status, ...rejected?.details,
          })
        }
        delay = Math.min(delay * 2, 30_000)
        continue
      }
      if (!response.ok) throw gatewayError('poll', response.status, (await rejectedResponse(response)).details)
      task = await payload(response)
      if ((task.task_id ?? task.id) !== id) throw imageError('IMAGE_INVALID_RESPONSE', '生图任务标识不匹配')
      failures = 0
      delay = pollDelay(response)
    }
  } catch (error) {
    const problem = signal.aborted && !error.stage
      ? imageError('IMAGE_TASK_TIMEOUT', '生图任务等待超时，服务可能仍在处理') : error
    throw Object.assign(problem, { stage: problem.stage ?? 'poll', taskId: id, httpStatus: problem.httpStatus ?? response?.status })
  }
}

function canonicalModel(model) {
  return model.split('/').filter(Boolean).at(-1) || model
}

function requestFor({ key, model, protocol }, item, images, count) {
  const headers = new Headers({ Authorization: 'Bearer ' + key })
  const modelHeader = canonicalModel(model)
  const edit = images.length > 0
  const imagesPath = `/v1/images/${edit ? 'edits' : 'generations'}`
  const operation = edit ? 'edit' : 'generation'
  const params = { model, prompt: item.prompt, n: count }
  if (protocol === 'gemini-generate') {
    headers.set('x-goog-api-key', key)
    headers.set('Content-Type', 'application/json')
    const parts = [{ text: item.prompt }, ...images.map(image => ({
      inlineData: { mimeType: image.mimeType, data: image.data.toString('base64') },
    }))]
    return { headers, modelHeader, route: 'gemini', path: `/v1beta/models/${encodeURIComponent(modelHeader)}:generateContent`,
      body: JSON.stringify({ contents: [{ parts }], generationConfig: { responseModalities: ['IMAGE'], imageConfig: { aspectRatio: '1:1' } } }) }
  }
  if (protocol === 'grok-chat') {
    headers.set('Content-Type', 'application/json')
    headers.set('Accept', 'text/event-stream')
    return { headers, modelHeader, route: 'grok-chat', path: '/v1/chat/completions', body: JSON.stringify({
      model, messages: [{ role: 'user', content: item.prompt }], image_config: { size: 'auto' }, stream: true,
    }) }
  }
  if (protocol === 'grok-images') {
    headers.set('Content-Type', 'application/json')
    const references = images.map(image => ({ image_url: `data:${image.mimeType};base64,${image.data.toString('base64')}` }))
    if (references.length > 1) params.images = references
    else if (edit) params.image = references[0]
    return { headers, modelHeader, route: `grok-${operation}`, path: imagesPath, body: JSON.stringify(params) }
  }
  if (/^gpt[-_. ]?image/i.test(modelHeader)) {
    Object.assign(params, { size: '1024x1024', quality: 'high', output_format: 'png' })
  } else if (/^dall-e-[23]$/i.test(modelHeader)) {
    Object.assign(params, { size: '1024x1024', response_format: 'b64_json' })
    if (/^dall-e-3$/i.test(modelHeader)) params.quality = 'standard'
  }
  let body
  if (edit) {
    body = new FormData()
    for (const [name, value] of Object.entries(params)) body.set(name, String(value))
    for (const [i, image] of images.entries()) {
      body.append('image[]', new Blob([image.data], { type: image.mimeType }), `image-${i}.${image.extension}`)
    }
  } else {
    headers.set('Content-Type', 'application/json')
    body = JSON.stringify(params)
  }
  return { headers, modelHeader, route: `openai-${operation}`, path: imagesPath, body }
}

function sseEvents(text) {
  return text.replaceAll('\r\n', '\n').split('\n\n').flatMap(block => {
    const data = block.split('\n').filter(line => line.startsWith('data:')).map(line => line.slice(5).trimStart()).join('\n')
    return data && data !== '[DONE]' ? [parseJSON(data) ?? data] : []
  })
}

async function submit(transport, { headers, modelHeader, route, path, body }, signal) {
  const { api, webOrigin, fetchImpl } = transport
  const request = (url, timeout, init) => fetchImpl(url, {
    ...init, cache: 'no-store', redirect: 'error',
    signal: AbortSignal.any([signal, AbortSignal.timeout(timeout)]),
  })
  const post = async (url, timeout, headers) => {
    signal.throwIfAborted()
    try { return await request(url, timeout, { method: 'POST', headers, body }) }
    catch {
      throw imageError('IMAGE_SUBMISSION_UNKNOWN', '无法确认生图请求是否已受理', { stage: 'submit' })
    }
  }
  if (transport.asyncEnabled) {
    const asyncHeaders = new Headers(headers)
    asyncHeaders.set('X-Iagent-Image-Route', route)
    asyncHeaders.set('X-Iagent-Image-Model', modelHeader)
    const response = await post(`${webOrigin}/site-api/image-tasks`, 60_000, asyncHeaders)
    if (response.ok) {
      const details = { stage: 'submit', httpStatus: response.status }
      const task = await payload(response).catch(error => {
        if (error.errorCode === 'IMAGE_TOO_LARGE') throw Object.assign(error, details)
        throw imageError('IMAGE_SUBMISSION_UNKNOWN', '无法读取已受理的生图任务', details)
      })
      if (response.status !== 202 && (Array.isArray(task.data) || Array.isArray(task.candidates) || Array.isArray(task.events) || Array.isArray(task.choices))) {
        return { value: task, httpStatus: response.status }
      }
      const id = task.task_id ?? task.id
      if (typeof id === 'string' && taskId.test(id)) {
        return pollTask(request, webOrigin, id, task, response, { Authorization: headers.get('authorization') }, signal)
      }
      throw imageError('IMAGE_SUBMISSION_UNKNOWN', '生图服务未返回有效的任务标识', details)
    }
    const rejected = await rejectedResponse(response)
    if (!unavailableAsyncRoute(response.status, rejected)) throw gatewayError('submit', response.status, rejected.details)
    transport.asyncEnabled = false
  }
  const response = await post(api + path, generationTimeout, headers)
  if (!response.ok) throw gatewayError('upstream', response.status, (await rejectedResponse(response)).details)
  try {
    const value = route === 'grok-chat' && response.headers.get('content-type')?.toLowerCase().includes('text/event-stream')
      ? { events: sseEvents(await responseText(response)) } : await payload(response)
    return { value, httpStatus: response.status }
  } catch (error) {
    throw Object.assign(error, { stage: 'upstream', httpStatus: response.status })
  }
}

async function configEnabled(origin, fetchImpl, signal) {
  const response = await fetchImpl(origin + '/site-api/image-config', {
    cache: 'no-store', redirect: 'error', signal: AbortSignal.any([signal, AbortSignal.timeout(readTimeout)]),
  })
  if (response.ok) {
    try { return (await payload(response, 65536)).async_enabled === true }
    catch (error) { throw Object.assign(error, { httpStatus: response.status }) }
  }
  const rejected = await rejectedResponse(response)
  if (unavailableAsyncRoute(response.status, rejected)) return false
  throw gatewayError('submit', response.status, rejected.details, { authenticated: false })
}

function sourceImage(source) {
  if (typeof source !== 'string' || !source) return undefined
  const data = /^data:image\/[a-z\d.+-]+;base64,/i.exec(source)
  return data ? { b64_json: source.slice(data[0].length) } : { url: source }
}

function grokChatOutputs(value) {
  const images = new Map()
  const fragments = new Map()
  const add = (image) => {
    if (image) images.set(image.b64_json ?? image.url, image)
  }
  const visit = (node, key, depth = 0) => {
    if (!node || depth > 10) return
    if (typeof node === 'string') {
      if (/^(?:b64_json|b64|base64|image_base64)$/i.test(key)) add({ b64_json: node })
      else if (/^(?:url|image_url|imageUrl)$/i.test(key)) add(sourceImage(node))
      else if (key === 'content' || key === 'text' || key === '') {
        for (const match of node.matchAll(/data:image\/[a-z\d.+-]+;base64,[a-z\d+/]+={0,2}|https?:\/\/[^\s<>"'`()\[\]]+/gi)) {
          add(sourceImage(match[0]))
        }
        if (/^\s*[\[{]/.test(node)) visit(parseJSON(node), '', depth + 1)
      }
    } else if (Array.isArray(node)) {
      for (const part of node) visit(part, key, depth + 1)
    } else if (isRecord(node)) {
      for (const [name, part] of Object.entries(node)) visit(part, name, depth + 1)
    }
  }
  const { events, ...response } = value
  if (Array.isArray(events)) visit(response, '')
  for (const raw of Array.isArray(events) ? events : [value]) {
    const event = typeof raw === 'string' ? parseJSON(raw) ?? raw : raw
    if (!Array.isArray(event?.choices)) {
      visit(event, '')
      continue
    }
    const { choices, ...rest } = event
    visit(rest, '')
    for (const [i, choice] of choices.entries()) {
      if (!isRecord(choice)) continue
      const { delta, ...message } = choice
      visit(message, '')
      const { content, ...parts } = delta ?? {}
      visit(parts, '')
      if (typeof content === 'string') {
        const index = choice.index ?? i
        const chunks = fragments.get(index) ?? []
        chunks.push(content)
        fragments.set(index, chunks)
      } else visit(content, 'content')
    }
  }
  for (const chunks of fragments.values()) visit(chunks.join(''), 'content')
  return [...images.values()]
}

function responseImages({ value, taskId, httpStatus }, protocol) {
  const rejected = value.error || (typeof value.code === 'number' && value.code !== 0 && value.message)
    ? value : Array.isArray(value.events) && value.events.find(event => event?.error)
  if (rejected) throw gatewayError('upstream', httpStatus, upstreamDetails(rejected), { taskId })
  if (protocol === 'grok-chat') return grokChatOutputs(value)
  const image = sourceImage(value.image_url)
  if (protocol === 'gemini-generate') {
    const outputs = []
    for (const candidate of Array.isArray(value.candidates) ? value.candidates : []) {
      const parts = candidate?.content?.parts
      if (!Array.isArray(parts)) continue
      for (const part of parts) {
        const inline = part?.inlineData ?? part?.inline_data
        const file = part?.fileData ?? part?.file_data
        const output = typeof inline?.data === 'string' ? { b64_json: inline.data }
          : sourceImage(inline?.url ?? file?.fileUri ?? file?.file_uri ?? part?.image_url?.url ?? part?.image_url ?? part?.url)
        if (output) outputs.push(output)
      }
    }
    return outputs.length ? outputs : image ? [image] : []
  }
  return Array.isArray(value.data) && value.data.length ? value.data : image ? [image] : []
}

async function imageOutput(image, signal, download) {
  if (typeof image?.url === 'string' && /^data:/i.test(image.url) && typeof image.b64_json !== 'string') image = sourceImage(image.url)
  if (typeof image?.b64_json === 'string') {
    const data = image.b64_json
    if (data.length > Math.ceil(MAX_IMAGE_BYTES / 3) * 4) throw imageError('IMAGE_TOO_LARGE', '生成图片超过 16 MiB')
    if (!/^[a-z0-9+/]+={0,2}$/i.test(data) || data.length % 4 === 1) {
      throw imageError('IMAGE_INVALID_RESPONSE', '生图服务返回了无效的图片数据')
    }
    return { bytes: Buffer.from(data, 'base64') }
  }
  if (typeof image?.url === 'string') {
    const bytes = await download(image.url, signal)
    const url = image.url.length <= 2048 ? URL.parse(image.url) : null
    const previewUrl = url?.protocol === 'https:' && !url.username && !url.password ? image.url : undefined
    return { bytes, previewUrl }
  }
  throw imageError('IMAGE_INVALID_RESPONSE', '生图服务没有返回预期的图片')
}

export async function generateImages(options, args) {
  const { items, model } = validateImageRequest(args)
  const {
    piHome, chat, project, signal, selection, resolveCredentials, onAuthFailure, timeoutMs = generationTimeout,
    fetchImpl = fetch, download = downloadGeneratedImage,
  } = options
  const api = options.api.replace(/\/+$/, '')
  const webOrigin = (options.webOrigin || api).replace(/\/+$/, '')
  const configuredModel = selection?.model || DEFAULT_IMAGE_MODEL
  const modelId = model || configuredModel
  const result = { kind: 'generated-images', modelId, groupId: selection?.groupId ?? null, results: [] }
  const transport = { api, webOrigin, fetchImpl, asyncEnabled: false }
  let binding, directory, setupError, invalidated = false
  const clean = text => typeof text === 'string'
    ? (binding?.key ? text.replaceAll(binding.key, '[redacted]') : text).slice(0, 2048) : text
  async function failed(index, error, stage, response) {
    if (error.authFailure && !invalidated) {
      invalidated = true
      try { await onAuthFailure?.(error.httpStatus, binding) } catch {}
    }
    const cancelled = signal.aborted || error.errorCode === 'IMAGE_TASK_CANCELLED'
    return {
      index, status: cancelled ? 'cancelled' : 'failed', stage: error.stage ?? stage,
      groupId: result.groupId, model: modelId, taskId: error.taskId ?? response?.taskId,
      httpStatus: error.httpStatus ?? response?.httpStatus,
      upstreamCode: clean(error.upstreamCode), upstreamMessage: clean(error.upstreamMessage),
      errorCode: cancelled ? 'IMAGE_TASK_CANCELLED' : error.errorCode || 'IMAGE_REQUEST_FAILED',
      error: cancelled ? '生图任务已取消' : error.errorCode ? clean(error.message) : '生图请求失败',
    }
  }
  let setupStage = 'resolve'
  try {
    signal.throwIfAborted()
    binding = await resolveCredentials(configuredModel, model)
    if (!binding?.key || !Number.isSafeInteger(binding.groupId) || binding.groupId <= 0 ||
        !Number.isSafeInteger(binding.cacheVersion) || binding.cacheVersion <= 0 ||
        binding.model !== modelId || selection?.groupId != null && binding.groupId !== selection.groupId || !protocols.has(binding.protocol)) {
      throw imageError('IMAGE_AUTH_FAILED', `当前会话没有可用的生图凭据，${selectImageModel}`)
    }
    result.groupId = binding.groupId
    directory = await generatedDirectory(piHome, chat, true)
    setupStage = 'submit'
    transport.asyncEnabled = await configEnabled(webOrigin, fetchImpl, signal)
  } catch (error) {
    setupError = error.errorCode ? error : imageError(setupStage === 'resolve' ? 'IMAGE_RESOLVE_FAILED' : 'IMAGE_CONFIG_FAILED',
      setupStage === 'resolve' ? error.message : '无法读取异步生图配置', { httpStatus: error.httpStatus })
    setupError.stage ??= setupStage
  }
  for (const item of items) {
    let prepared, itemError = setupError
    const modelName = canonicalModel(modelId)
    const batch = binding?.protocol === 'openai-images' && !/^dall-e-3$/i.test(modelName) ? item.count : 1
    if (!itemError && !signal.aborted) {
      try {
        const edit = item.images.length > 0
        if (edit ? !binding.canEdit : !binding.canGenerate) {
          throw imageError(edit ? 'IMAGE_EDIT_UNAVAILABLE' : 'IMAGE_GENERATION_UNAVAILABLE', edit
            ? `当前模型不支持参考图编辑，${selectImageModel}` : '当前模型仅支持参考图编辑，请提供参考图')
        }
        if (binding.protocol === 'grok-images' && item.images.length > 3) {
          throw imageError('IMAGE_INVALID_REQUEST', 'Grok 图片编辑最多支持 3 张参考图')
        }
        const images = await readReferences({ piHome, chat, project }, item.images)
        prepared = requestFor(binding, item, images, batch)
      } catch (error) { itemError = error }
    }
    for (let start = 0; start < item.count; start += batch) {
      let response, images, requestError = itemError
      let stage = 'resolve'
      if (!requestError && !signal.aborted) {
        const deadline = AbortSignal.any([signal, AbortSignal.timeout(timeoutMs)])
        try {
          stage = 'submit'
          response = await submit(transport, prepared, deadline)
          stage = 'upstream'
          images = responseImages(response, binding.protocol)
        } catch (error) { requestError = error }
      }
      for (let offset = 0; offset < batch; offset++) {
        const index = result.results.length
        let outputStage = stage
        try {
          if (requestError) throw requestError
          signal.throwIfAborted()
          const source = images?.[offset]
          if (source?.url && !source.b64_json) outputStage = 'download'
          const { bytes, previewUrl } = await imageOutput(source, signal, download)
          if (bytes.length > MAX_IMAGE_BYTES) throw imageError('IMAGE_TOO_LARGE', '生成图片超过 16 MiB')
          const { mimeType, extension } = imageType(bytes)
          const fileName = `generated-${randomUUID()}.${extension}`
          const path = join(directory, fileName)
          outputStage = 'download'
          signal.throwIfAborted()
          await writeFile(path, bytes, { mode: 0o600, flag: 'wx' }).catch(async error => {
            if (error.code !== 'EEXIST') await rm(path, { force: true }).catch(() => {})
            throw error
          })
          const output = { index, status: 'succeeded', path, fileName, mimeType, bytes: bytes.length }
          if (previewUrl) output.previewUrl = previewUrl
          result.results.push(output)
        } catch (error) { result.results.push(await failed(index, error, outputStage, response)) }
      }
    }
  }
  return result
}
