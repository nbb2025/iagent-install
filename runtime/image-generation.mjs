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
const taskPath = /^\/(?:site-api\/image-tasks|(?:v1\/)?images\/tasks)\/([A-Za-z0-9_-]{1,128})$/
const success = new Set(['completed', 'complete', 'done', 'succeeded', 'success'])
const failure = new Set(['failed', 'error', 'expired'])
const cancellation = new Set(['cancelled', 'canceled'])
const protocols = new Set(['openai-images', 'gemini-generate', 'grok-images', 'grok-chat'])
const selectImageModel = '请在「工作台设置 → 设备能力」重新选择生图分组和模型'
const readTimeout = 20_000
const generationTimeout = 180_000
const asyncGenerationTimeout = 31 * 60_000
const imageConcurrency = 2
const maxPayload = Math.ceil(MAX_IMAGE_BYTES / 3) * 4 * 10 + 65536
const riffSignature = Buffer.from('RIFF')
const webpSignature = Buffer.from('WEBP')
const pngSignature = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])
const pngHeader = Buffer.from('IHDR')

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
    const images = item.images ?? []
    if (!Array.isArray(images) || images.length > 4 || images.some(file => typeof file !== 'string' || !file.trim() || file.length > 4096 || file.includes('\0'))) {
      throw imageError('IMAGE_INVALID_REQUEST', '每项最多提供 4 个本地参考图路径')
    }
    return { prompt: item.prompt.trim(), count: copies, images: images.map(file => file.trim()) }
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

function generatedImageType(bytes) {
  if (bytes.length > MAX_IMAGE_BYTES) throw imageError('IMAGE_TOO_LARGE', '图片数据超出大小限制')
  const type = imageType(bytes)
  if ((type.extension === 'png' && (bytes.length < 24 || !bytes.subarray(12, 16).equals(pngHeader))) ||
      (type.extension === 'jpg' && (bytes.length <= 4 || bytes.readUInt16BE(bytes.length - 2) !== 0xffd9)) ||
      (type.extension === 'webp' && bytes.length < 16)) {
    throw imageError('IMAGE_INVALID_FORMAT', '图片格式须为 PNG、JPEG 或 WebP')
  }
  return type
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
  const base = roots[0] || roots[1]
  const images = []
  let available = 32 * MiB
  for (const input of files) {
    let data
    try {
      if (!isAbsolute(input) && /^[a-z][a-z\d+.-]*:/i.test(input) || /^(?:[/\\]{2}|\\[?.]\\)/.test(input)) throw new Error()
      if (!isAbsolute(input) && !base) throw new Error()
      const path = await realpath(isAbsolute(input) ? input : resolve(base, input))
      if (!roots.some(root => root && contained(root, path))) throw new Error()
      data = await boundedFile(path, Math.min(available, MAX_IMAGE_BYTES))
    } catch (error) {
      if (error.errorCode === 'IMAGE_TOO_LARGE') throw error
      throw imageError('IMAGE_INVALID_PATH', '参考图须位于当前项目、当前会话的生成目录或附件目录内')
    }
    available -= data.length
    images.push({ data, ...generatedImageType(data) })
  }
  return images
}

const privateV4 = new BlockList()
for (const [network, bits] of [
  ['0.0.0.0', 8], ['10.0.0.0', 8], ['100.64.0.0', 10], ['127.0.0.0', 8],
  ['169.254.0.0', 16], ['172.16.0.0', 12], ['192.0.0.0', 24], ['192.0.2.0', 24],
  ['192.31.196.0', 24], ['192.52.193.0', 24], ['192.88.99.0', 24], ['192.168.0.0', 16], ['192.175.48.0', 24],
  ['198.18.0.0', 15], ['198.51.100.0', 24],
  ['203.0.113.0', 24], ['224.0.0.0', 3], ['168.63.129.16', 32],
]) privateV4.addSubnet(network, bits)
const globalV6 = new BlockList()
globalV6.addSubnet('2000::', 3, 'ipv6')
const specialV6 = new BlockList()
for (const [network, bits] of [['2001::', 23], ['2001:db8::', 32], ['2002::', 16], ['3fff::', 20]]) {
  specialV6.addSubnet(network, bits, 'ipv6')
}

const fakeIpRanges = new BlockList()
fakeIpRanges.addSubnet('198.18.0.0', 15)
fakeIpRanges.addSubnet('::c612:0', 111, 'ipv6') // IPv4-compatible form of the benchmark range.
fakeIpRanges.addSubnet('2001:2::', 48, 'ipv6')
fakeIpRanges.addSubnet('fc00::', 18, 'ipv6')

function isProxyFakeIpAddress(address) {
  const family = isIP(address)
  return family !== 0 && !address.includes('%') && fakeIpRanges.check(address, family === 4 ? 'ipv4' : 'ipv6')
}

function isPublicImageHostname(host) {
  const name = host.toLowerCase().replace(/\.+$/, '')
  return /^[a-z\d-]+(?:\.[a-z\d-]+)+$/.test(name) && !/\.(localhost|local|internal|arpa|lan|localdomain)$/.test(name)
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

export async function downloadGeneratedImage(raw, signal, resolveHost = lookup, get, fetchImpl = fetch) {
  signal = AbortSignal.any([signal, AbortSignal.timeout(readTimeout)])
  let url
  try { url = new URL(raw) } catch { throw imageError('IMAGE_INVALID_URL', '图片下载地址无效') }
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password) {
    throw imageError('IMAGE_INVALID_URL', '图片下载地址无效')
  }
  signal.throwIfAborted()
  const host = url.hostname.replace(/^\[|\]$/g, '')
  const family = isIP(host)
  const addresses = family ? [{ address: host, family }] : await resolveHost(host, { all: true })
  signal.throwIfAborted()
  // A TUN resolver can return its own placeholder for every address of an HTTPS hostname.
  // Keep the hostname for proxy-aware fetch. Literal and mixed answers must pass the pinned policy.
  if (!family && url.protocol === 'https:' && isPublicImageHostname(host) && addresses.length &&
      addresses.every(({ address }) => isProxyFakeIpAddress(address))) {
    let response
    try { response = await fetchImpl(url, { signal, redirect: 'error' }) }
    catch {
      signal.throwIfAborted()
      throw imageError('IMAGE_DOWNLOAD_FAILED', '无法下载生成图片')
    }
    if (!response.ok || response.redirected) {
      await response.body?.cancel()
      throw imageError('IMAGE_DOWNLOAD_FAILED', '无法下载生成图片', { httpStatus: response.status })
    }
    const bytes = await responseBytes(response, MAX_IMAGE_BYTES)
    generatedImageType(bytes)
    return bytes
  }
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
    const bytes = await boundedBytes(response, response.headers['content-length'], MAX_IMAGE_BYTES)
    generatedImageType(bytes)
    return bytes
  } finally { response.destroy() }
}

async function responseBytes(response, limit) {
  if (Number(response.headers.get('content-length')) > limit) {
    await response.body?.cancel()
    throw imageError('IMAGE_TOO_LARGE', '图片数据超出大小限制')
  }
  return boundedBytes(response.body, null, limit)
}

const responseText = async (response, limit = maxPayload) => (await responseBytes(response, limit)).toString('utf8')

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
  return /(?:model[_ -](?:not|denied|unavailable|unsupported)|(?:invalid|unsupported)[_ -](?:model|group)|group[_ -](?:not|disabled|denied)|permission[_ -](?:denied|error))/i.test(details.upstreamCode ?? '') ||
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

function unavailableRoute(status, { details, hasTask, unreadable }) {
  if (hasTask || unreadable || groupPolicy(details)) return false
  const message = details.upstreamMessage ?? ''
  if (status === 409) return /异步生图未启用|async(?:hronous)? image (?:generation|tasks?).*(?:disabled|not enabled)/i.test(message)
  if (status === 405 || status === 501) return true
  if (status !== 404) return false
  if (!message) return details.upstreamCode === undefined || String(details.upstreamCode) === '404'
  return /^(?:404(?: page)?\s+)?not found[.!]?$|\b(?:route|endpoint|path|page)\b.{0,80}\b(?:not found|unavailable|does not exist|missing)\b|cannot post\s+\//i.test(message)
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
  const location = task.poll_url ?? response.headers.get('location')
  const url = typeof location === 'string' && location.length <= 2048 ? URL.parse(location, webOrigin) : null
  if (url?.origin === new URL(webOrigin).origin && !url.username && !url.password && taskPath.exec(url.pathname)?.[1] === id) {
    path = url.pathname + url.search
  }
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
      let next, nextTask
      try {
        next = await request(webOrigin + path, readTimeout, { headers })
        if (next.ok) nextTask = await payload(next)
      } catch (error) {
        signal.throwIfAborted()
        if (error.errorCode === 'IMAGE_TOO_LARGE') throw error
      }
      if (!next || transient(next.status) || (next.ok && !nextTask)) {
        const rejected = next && !next.ok && await rejectedResponse(next)
        if (++failures >= 5) {
          throw imageError('IMAGE_TASK_QUERY_INTERRUPTED', '生图任务查询中断，服务可能仍在处理', {
            httpStatus: next?.status, ...rejected?.details,
          })
        }
        delay = Math.min(delay * 2, 30_000)
        continue
      }
      response = next
      if (!response.ok) throw gatewayError('poll', response.status, (await rejectedResponse(response)).details)
      task = nextTask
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

function requestFor({ key, model, protocol }, item, images, language) {
  const headers = new Headers({ Authorization: 'Bearer ' + key, 'Accept-Language': language })
  const modelHeader = canonicalModel(model)
  const edit = images.length > 0
  const imagesPath = `/images/${edit ? 'edits' : 'generations'}`
  const operation = edit ? 'edit' : 'generation'
  const params = { model, prompt: item.prompt, n: 1 }
  if (protocol === 'gemini-generate') {
    headers.set('x-goog-api-key', key)
    headers.set('Content-Type', 'application/json')
    const parts = [{ text: item.prompt }, ...images.map(image => ({
      inlineData: { mimeType: image.mimeType, data: image.data.toString('base64') },
    }))]
    return { headers, modelHeader, route: 'gemini', path: `/v1beta/models/${encodeURIComponent(modelHeader)}:generateContent`,
      body: JSON.stringify({ contents: [{ parts }], generationConfig: { responseModalities: ['IMAGE'] } }) }
  }
  if (protocol === 'grok-chat') {
    headers.set('Content-Type', 'application/json')
    headers.set('Accept', 'text/event-stream')
    return { headers, modelHeader, route: 'grok-chat', path: '/chat/completions', body: JSON.stringify({
      model, messages: [{ role: 'user', content: item.prompt }], image_config: { size: 'auto' }, stream: true,
    }) }
  }
  if (protocol === 'grok-images') {
    headers.set('Content-Type', 'application/json')
    const references = images.map(image => ({ image_url: `data:${image.mimeType};base64,${image.data.toString('base64')}` }))
    if (edit) params.image = references[0]
    if (references.length > 1) params.images = references
    return { headers, modelHeader, route: `grok-${operation}`, path: imagesPath, body: JSON.stringify(params) }
  }
  if (/^gpt[-_. ]?image/i.test(modelHeader)) {
    Object.assign(params, { size: '1024x1024', quality: 'high', output_format: 'png', moderation: 'auto' })
  } else if (/^dall-e-[23]$/i.test(modelHeader)) {
    params.response_format = 'b64_json'
  }
  let body
  if (edit) {
    body = new FormData()
    for (const [name, value] of Object.entries(params)) body.set(name, String(value))
    for (const [i, image] of images.entries()) {
      body.append('image[]', new Blob([image.data], { type: image.mimeType }), `input-${i}.${image.extension}`)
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
  const { api, webOrigin, fetchImpl, asyncEnabled, syncOnly } = transport
  const request = (url, timeout, init) => fetchImpl(url, {
    method: 'GET', ...init, cache: 'no-store', redirect: 'error',
    signal: AbortSignal.any([signal, AbortSignal.timeout(timeout)]),
  })
  const post = async (url, timeout, headers) => {
    signal.throwIfAborted()
    try { return await request(url, timeout, { method: 'POST', headers, body }) }
    catch {
      throw imageError('IMAGE_SUBMISSION_UNKNOWN', '无法确认生图请求是否已受理', { stage: 'submit' })
    }
  }
  const rejected = (stage, response, details) => transient(response.status)
    ? imageError('IMAGE_SUBMISSION_UNKNOWN', '无法确认生图请求是否已受理', { stage, httpStatus: response.status, ...details })
    : gatewayError(stage, response.status, details)
  if (asyncEnabled && !syncOnly.has(route)) {
    const asyncHeaders = new Headers(headers)
    asyncHeaders.set('X-Iagent-Image-Route', route)
    asyncHeaders.set('X-Iagent-Image-Model', modelHeader)
    const routes = route.startsWith('openai-') ? [path + '/async', '/site-api/image-tasks'] : ['/site-api/image-tasks']
    for (const endpoint of routes) {
      const response = await post(webOrigin + endpoint, 60_000, asyncHeaders)
      if (!response.ok) {
        const rejection = await rejectedResponse(response)
        if (!unavailableRoute(response.status, rejection)) throw rejected('submit', response, rejection.details)
        if (response.status === 409) break
        continue
      }
      const details = { stage: 'submit', httpStatus: response.status }
      const task = await payload(response).catch(error => {
        if (error.errorCode === 'IMAGE_TOO_LARGE') throw Object.assign(error, details)
        throw imageError('IMAGE_SUBMISSION_UNKNOWN', '无法读取已受理的生图任务', details)
      })
      const id = task.task_id ?? task.id
      if (typeof id === 'string' && taskId.test(id)) {
        const queryHeaders = new Headers({ Authorization: headers.get('authorization'), 'Accept-Language': headers.get('accept-language') })
        return pollTask(request, webOrigin, id, task, response, queryHeaders, signal)
      }
      if (typeof task.image_url === 'string' || ['data', 'candidates', 'events', 'choices'].some(field => Array.isArray(task[field]))) {
        return { value: task, httpStatus: response.status }
      }
      throw imageError('IMAGE_SUBMISSION_UNKNOWN', '生图服务未返回有效的任务标识', details)
    }
    syncOnly.add(route)
  }
  let response = await post(api + path, generationTimeout, headers)
  if (!response.ok) {
    const rejection = await rejectedResponse(response)
    if (path.startsWith('/v1beta/') || response.status === 409 || !unavailableRoute(response.status, rejection)) {
      throw rejected('upstream', response, rejection.details)
    }
    response = await post(api + '/v1' + path, generationTimeout, headers)
    if (!response.ok) throw rejected('upstream', response, (await rejectedResponse(response)).details)
  }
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
  if (unavailableRoute(response.status, rejected)) return false
  throw gatewayError('submit', response.status, rejected.details, { authenticated: false })
}

function sourceImage(source) {
  if (typeof source !== 'string' || !source) return undefined
  const data = /^data:image\/(?:png|jpeg|webp);base64,/i.exec(source)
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
    if (outputs.length) return outputs
  }
  return Array.isArray(value.data) && value.data.length ? value.data : image ? [image] : []
}

async function imageOutput(image, signal, download) {
  if (typeof image?.url === 'string' && /^data:/i.test(image.url) && typeof image.b64_json !== 'string') image = sourceImage(image.url)
  if (typeof image?.b64_json === 'string') {
    const data = image.b64_json
    if (data.length > Math.ceil(MAX_IMAGE_BYTES / 3) * 4) throw imageError('IMAGE_TOO_LARGE', '生成图片超过 16 MiB')
    if (data.length % 4 !== 0 || !/^[a-z0-9+/]+={0,2}$/i.test(data)) {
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
    piHome, chat, project, signal, selection, resolveCredentials, onAuthFailure, timeoutMs,
    language = Intl.DateTimeFormat().resolvedOptions().locale,
    fetchImpl = fetch, download = (url, signal) => downloadGeneratedImage(url, signal, undefined, undefined, fetchImpl),
  } = options
  const api = options.api.replace(/\/+$/, '')
  const webOrigin = (options.webOrigin || api).replace(/\/+$/, '')
  const configuredModel = selection?.model || ''
  const modelId = model || configuredModel
  const operations = items.flatMap(item => Array(item.count).fill(item))
  const result = { kind: 'generated-images', modelId: modelId || DEFAULT_IMAGE_MODEL,
    groupId: selection?.groupId ?? null, results: new Array(operations.length) }
  const transport = { api, webOrigin, fetchImpl, asyncEnabled: false, syncOnly: new Set() }
  let binding, directory, setupError, invalidated = false
  const clean = text => typeof text === 'string'
    ? (binding?.key ? text.replaceAll(binding.key, '[redacted]') : text).slice(0, 2048) : text
  async function failed(index, error, stage, response, wireModel) {
    if (error.authFailure && !invalidated) {
      invalidated = true
      try { await onAuthFailure?.(error.httpStatus, binding) } catch {}
    }
    const cancelled = signal.aborted || error.errorCode === 'IMAGE_TASK_CANCELLED'
    return {
      index, status: cancelled ? 'cancelled' : 'failed', stage: error.stage ?? stage,
      groupId: result.groupId, model: wireModel, taskId: clean(error.taskId ?? response?.taskId),
      httpStatus: error.httpStatus ?? response?.httpStatus,
      upstreamCode: clean(error.upstreamCode), upstreamMessage: clean(error.upstreamMessage),
      errorCode: cancelled ? 'IMAGE_TASK_CANCELLED' : error.errorCode || 'IMAGE_REQUEST_FAILED',
      error: cancelled ? '生图任务已取消' : error.errorCode ? clean(error.message) : '生图请求失败',
    }
  }
  let setupStage = 'resolve'
  try {
    signal.throwIfAborted()
    binding = await resolveCredentials(configuredModel, model, items.every(item => item.images.length > 0))
    if (!binding?.key || typeof binding.model !== 'string' || !/^[\x21-\x7e]{1,200}$/.test(binding.model) ||
        !Number.isSafeInteger(binding.groupId) || binding.groupId <= 0 ||
        !Number.isSafeInteger(binding.cacheVersion) || binding.cacheVersion <= 0 ||
        (modelId && binding.model !== modelId) || (selection?.groupId != null && binding.groupId !== selection.groupId) ||
        !protocols.has(binding.protocol)) {
      throw imageError('IMAGE_AUTH_FAILED', `当前会话没有可用的生图凭据，${selectImageModel}`)
    }
    result.modelId = binding.model
    result.groupId = binding.groupId
    signal.throwIfAborted()
    directory = await generatedDirectory(piHome, chat, true)
    setupStage = 'submit'
    transport.asyncEnabled = await configEnabled(webOrigin, fetchImpl, signal)
  } catch (error) {
    setupError = error.errorCode ? error : imageError(setupStage === 'resolve' ? 'IMAGE_RESOLVE_FAILED' : 'IMAGE_CONFIG_FAILED',
      setupStage === 'resolve' ? error.message : '无法读取异步生图配置', { httpStatus: error.httpStatus })
    setupError.stage ??= setupStage
  }
  async function prepare(item, wireModel) {
    const edit = item.images.length > 0
    if (edit ? !binding.canEdit && wireModel === binding.model : !binding.canGenerate) {
      throw imageError(edit ? 'IMAGE_EDIT_UNAVAILABLE' : 'IMAGE_GENERATION_UNAVAILABLE', edit
        ? `当前模型不支持参考图编辑，${selectImageModel}` : '当前模型仅支持参考图编辑，请提供参考图')
    }
    if (binding.protocol === 'grok-images' && item.images.length > 3) {
      throw imageError('IMAGE_INVALID_REQUEST', 'Grok 图片编辑最多支持 3 张参考图')
    }
    const images = await readReferences({ piHome, chat, project }, item.images)
    return requestFor({ ...binding, model: wireModel }, item, images, language)
  }
  let next = 0
  let lastItem, prepared
  const worker = async () => {
    while (next < operations.length) {
      const index = next++
      const item = operations[index]
      const editModel = item.images.length && binding?.protocol === 'grok-images' ? binding.editModel : undefined
      const wireModel = editModel || result.modelId
      let response, deadline
      let stage = 'resolve'
      try {
        if (setupError) throw setupError
        signal.throwIfAborted()
        if (lastItem !== item && !invalidated) {
          lastItem = item
          prepared = prepare(item, wireModel)
        }
        const request = !invalidated && await prepared
        if (invalidated) {
          result.results[index] = { index, status: 'cancelled', stage, groupId: result.groupId, model: wireModel,
            errorCode: 'IMAGE_AUTH_FAILED', error: '当前生图凭据不可用' }
          continue
        }
        stage = 'submit'
        const timeout = timeoutMs ?? (transport.asyncEnabled ? asyncGenerationTimeout : generationTimeout)
        deadline = AbortSignal.any([signal, AbortSignal.timeout(timeout)])
        response = await submit(transport, request, deadline)
        stage = 'upstream'
        const sources = responseImages(response, binding.protocol)
        if (sources.length > 10) throw imageError('IMAGE_INVALID_RESPONSE', '生图服务返回了过多图片')
        const source = sources[0]
        if (source?.url && !source.b64_json) stage = 'download'
        const { bytes, previewUrl } = await imageOutput(source, deadline, download)
        const { mimeType, extension } = generatedImageType(bytes)
        const fileName = `generated-${randomUUID()}.${extension}`
        const path = join(directory, fileName)
        stage = 'download'
        deadline.throwIfAborted()
        await writeFile(path, bytes, { mode: 0o600, flag: 'wx' }).catch(async error => {
          if (error.code !== 'EEXIST') await rm(path, { force: true }).catch(() => {})
          throw error
        })
        result.results[index] = { index, status: 'succeeded', path, fileName, mimeType, bytes: bytes.length,
          ...(previewUrl ? { previewUrl } : {}) }
      } catch (error) {
        const problem = deadline?.aborted && !signal.aborted && !error.errorCode
          ? imageError('IMAGE_TIMEOUT', '生图请求超时') : error
        result.results[index] = await failed(index, problem, stage, response, wireModel)
      }
    }
  }
  await Promise.all(Array.from({ length: Math.min(imageConcurrency, operations.length) }, worker))
  return result
}
