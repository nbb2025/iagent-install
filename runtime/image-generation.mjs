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
const readTimeout = 20_000
const generationTimeout = 180_000
const maxPayload = Math.ceil(MAX_IMAGE_BYTES / 3) * 4 * 10 + 65536
const riffSignature = Buffer.from('RIFF')
const webpSignature = Buffer.from('WEBP')
const pngSignature = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])

function imageError(errorCode, message, status) {
  return Object.assign(new Error(message), { errorCode, status })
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
      throw imageError('IMAGE_DOWNLOAD_FAILED', '无法下载生成图片')
    }
    return await boundedBytes(response, response.headers['content-length'], MAX_IMAGE_BYTES)
  } finally { response.destroy() }
}

async function payload(response, limit = maxPayload) {
  if (Number(response.headers.get('content-length')) > limit) {
    await response.body?.cancel()
    throw imageError('IMAGE_TOO_LARGE', '图片数据超出大小限制')
  }
  const bytes = await boundedBytes(response.body, null, limit)
  let result
  try { result = JSON.parse(bytes) } catch {}
  if (!result || typeof result !== 'object' || Array.isArray(result)) {
    throw imageError('IMAGE_INVALID_RESPONSE', '生图服务返回了无效的结果')
  }
  return result.code === 0 && result.data && !Array.isArray(result.data) ? result.data : result
}

function statusError(status) {
  const code = status === 401 || status === 403 ? 'IMAGE_AUTH_FAILED' : 'IMAGE_HTTP_' + status
  return imageError(code, '生图服务返回 HTTP ' + status, status)
}
const transient = status => status === 408 || status === 429 || status >= 500
const pollDelay = response => {
  const seconds = Number(response.headers.get('retry-after'))
  return seconds > 0 && Number.isFinite(seconds) ? Math.min(seconds * 1000, 30_000) : 3000
}

function completedTask(task) {
  let result = task.result
  if (typeof result === 'string') {
    try { result = JSON.parse(result) } catch {}
  }
  if (Array.isArray(result?.data) && result.data.length) return result
  if (typeof task.image_url === 'string') return { data: [{ url: task.image_url }] }
  throw imageError('IMAGE_INVALID_RESPONSE', '生图任务没有返回图片')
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
  for (;;) {
    const state = typeof task.status === 'string' ? task.status.toLowerCase() : ''
    if (success.has(state)) return completedTask(task)
    if (cancellation.has(state)) throw imageError('IMAGE_TASK_CANCELLED', '生图任务已取消')
    if (failure.has(state)) {
      if (Number.isInteger(task.http_status) && task.http_status >= 400 && task.http_status < 600) throw statusError(task.http_status)
      throw imageError('IMAGE_TASK_FAILED', '生图任务失败')
    }
    await sleep(delay, undefined, { signal })
    try { response = await request(new URL(path, webOrigin), readTimeout, { headers }) }
    catch { signal.throwIfAborted(); response = null }
    if (!response || transient(response.status)) {
      await response?.body?.cancel()
      if (++failures >= 5) throw imageError('IMAGE_TASK_QUERY_INTERRUPTED', '生图任务查询中断，服务可能仍在处理')
      delay = Math.min(delay * 2, 30_000)
      continue
    }
    if (!response.ok) {
      await response.body?.cancel()
      throw statusError(response.status)
    }
    task = await payload(response)
    if ((task.task_id ?? task.id) !== id) throw imageError('IMAGE_INVALID_RESPONSE', '生图任务标识不匹配')
    failures = 0
    delay = pollDelay(response)
  }
}

async function submit({ api, webOrigin, key, asyncEnabled, fetchImpl }, item, model, images, signal) {
  const endpoint = images.length ? 'edits' : 'generations'
  const headers = new Headers({ Authorization: 'Bearer ' + key })
  const params = { model, prompt: item.prompt, n: item.count }
  let body
  if (images.length) {
    body = new FormData()
    for (const [key, value] of Object.entries(params)) body.set(key, String(value))
    for (const [i, image] of images.entries()) {
      body.append(images.length === 1 ? 'image' : 'image[]', new Blob([image.data], { type: image.mimeType }), `image-${i}.${image.extension}`)
    }
  } else {
    headers.set('Content-Type', 'application/json')
    body = JSON.stringify(params)
  }
  const request = (url, timeout, init) => fetchImpl(url, {
    ...init, cache: 'no-store', redirect: 'error',
    signal: AbortSignal.any([signal, AbortSignal.timeout(timeout)]),
  })
  const post = async (url, timeout) => {
    signal.throwIfAborted()
    let response
    try { response = await request(url, timeout, { method: 'POST', headers, body }) }
    catch {
      signal.throwIfAborted()
      throw imageError('IMAGE_SUBMISSION_UNKNOWN', '无法确认生图请求是否已受理')
    }
    if (!response.ok) {
      await response.body?.cancel()
      if (transient(response.status)) throw imageError('IMAGE_SUBMISSION_UNKNOWN', '无法确认生图请求是否已受理', response.status)
      throw statusError(response.status)
    }
    return response
  }
  if (!asyncEnabled) return payload(await post(`${api}/v1/images/${endpoint}`, generationTimeout))
  headers.set('X-Iagent-Image-Route', images.length ? 'openai-edit' : 'openai-generation')
  headers.set('X-Iagent-Image-Model', model)
  const response = await post(`${webOrigin}/images/${endpoint}/async`, 60_000)
  const task = await payload(response).catch(error => {
    signal.throwIfAborted()
    if (error.errorCode === 'IMAGE_TOO_LARGE') throw error
    throw imageError('IMAGE_SUBMISSION_UNKNOWN', '无法读取已受理的生图任务')
  })
  const id = task.task_id ?? task.id
  if (typeof id === 'string' && taskId.test(id)) {
    return pollTask(request, webOrigin, id, task, response, { Authorization: 'Bearer ' + key }, signal)
  }
  if (Array.isArray(task.data)) return task
  throw imageError('IMAGE_SUBMISSION_UNKNOWN', '生图服务未返回有效的任务标识')
}

async function configEnabled(origin, fetchImpl, signal) {
  const response = await fetchImpl(origin + '/site-api/image-config', {
    cache: 'no-store', redirect: 'error', signal: AbortSignal.any([signal, AbortSignal.timeout(readTimeout)]),
  })
  if (response.ok) return (await payload(response, 65536)).async_enabled === true
  await response.body?.cancel()
  if (response.status === 404) return false
  throw statusError(response.status)
}

async function imageOutput(image, signal, download) {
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
    piHome, chat, project, key, signal, model: configuredModel, onAuthFailure,
    fetchImpl = fetch, download = downloadGeneratedImage,
  } = options
  const api = options.api.replace(/\/+$/, '')
  const webOrigin = (options.webOrigin || api).replace(/\/+$/, '')
  const modelId = model || configuredModel || DEFAULT_IMAGE_MODEL
  const result = { kind: 'generated-images', modelId, results: [] }
  function failed(index, error) {
    if (error.status === 401 || error.status === 403) onAuthFailure?.(error.status)
    const cancelled = signal.aborted || error.errorCode === 'IMAGE_TASK_CANCELLED'
    return { index, status: cancelled ? 'cancelled' : 'failed',
      errorCode: cancelled ? 'IMAGE_TASK_CANCELLED' : error.errorCode || 'IMAGE_REQUEST_FAILED',
      error: cancelled ? '生图任务已取消' : error.errorCode ? error.message : '生图请求失败' }
  }
  let asyncEnabled, directory, setupError
  try {
    if (!key) throw imageError('IMAGE_AUTH_FAILED', '当前会话没有可用的生图凭据')
    directory = await generatedDirectory(piHome, chat, true)
    asyncEnabled = await configEnabled(webOrigin, fetchImpl, signal)
  } catch (error) { setupError = error }
  for (const item of items) {
    let data, requestError = setupError
    if (!requestError && !signal.aborted) {
      const deadline = AbortSignal.any([signal, AbortSignal.timeout(generationTimeout)])
      try {
        const images = await readReferences({ piHome, chat, project }, item.images)
        const response = await submit({ api, webOrigin, key, asyncEnabled, fetchImpl }, item, modelId, images, deadline)
        if (!Array.isArray(response.data)) throw imageError('IMAGE_INVALID_RESPONSE', '生图服务没有返回图片列表')
        data = response.data
      } catch (error) {
        requestError = deadline.aborted && !signal.aborted
          ? imageError('IMAGE_SUBMISSION_UNKNOWN', '生图等待超时，服务可能仍在处理')
          : error
      }
    }
    for (let i = 0; i < item.count; i++) {
      const index = result.results.length
      try {
        signal.throwIfAborted()
        if (requestError) throw requestError
        const { bytes, previewUrl } = await imageOutput(data?.[i], signal, download)
        if (bytes.length > MAX_IMAGE_BYTES) throw imageError('IMAGE_TOO_LARGE', '生成图片超过 16 MiB')
        const { mimeType, extension } = imageType(bytes)
        const fileName = `generated-${randomUUID()}.${extension}`
        const path = join(directory, fileName)
        signal.throwIfAborted()
        await writeFile(path, bytes, { mode: 0o600, flag: 'wx' }).catch(async error => {
          if (error.code !== 'EEXIST') await rm(path, { force: true }).catch(() => {})
          throw error
        })
        const output = { index, status: 'succeeded', path, fileName, mimeType, bytes: bytes.length }
        if (previewUrl) output.previewUrl = previewUrl
        result.results.push(output)
      } catch (error) { result.results.push(failed(index, error)) }
    }
  }
  return result
}
