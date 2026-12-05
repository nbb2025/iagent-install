import { spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { accessSync, constants, readFileSync, renameSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { rm } from 'node:fs/promises'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { generatedDirectory, generatedImageBytes, DEFAULT_IMAGE_MODEL, validateImageModel } from './image-generation.mjs'

const defaults = {
  computerUse: { enabled: false, actionBudget: 40, idleExpirySec: 900 },
  imageGeneration: { groupId: null, model: '', selectionVersion: 1 },
}
const backends = { darwin: 'macos-ax', windows: 'windows-uia' }
const actions = new Set(['list_windows', 'bind_window', 'inspect', 'click', 'double_click', 'right_click', 'set_value', 'press_keys', 'scroll', 'select', 'screenshot'])
const cooldownMs = 30_000

function computerError(errorCode, message) {
  return Object.assign(new Error(message), { errorCode })
}

function updateSettings(current, patch, supported, reading = false) {
  const object = value => value !== null && typeof value === 'object' && !Array.isArray(value)
  if (!object(patch) || Object.keys(patch).some(key => !Object.hasOwn(defaults, key))) throw new Error('设备能力配置无效')
  const computerUse = { ...current.computerUse }
  let imageGeneration = current.imageGeneration
  if (patch.computerUse !== undefined) {
    const value = patch.computerUse
    if (!object(value) || Object.keys(value).some(key => !Object.hasOwn(defaults.computerUse, key))) throw new Error('电脑操作配置无效')
    if (value.enabled !== undefined) {
      if (typeof value.enabled !== 'boolean') throw new Error('电脑操作开关须为布尔值')
      if (value.enabled && !supported) throw new Error('当前系统不支持电脑操作，Linux 设备无法启用此能力')
      computerUse.enabled = value.enabled
    }
    for (const [key, min, max, label] of [['actionBudget', 1, 200, '操作次数'], ['idleExpirySec', 30, 3600, '空闲过期时间（秒）']]) {
      if (value[key] === undefined) continue
      if (!Number.isInteger(value[key]) || value[key] < min || value[key] > max) throw new Error(`${label}须为 ${min} 至 ${max} 的整数`)
      computerUse[key] = value[key]
    }
  }
  if (patch.imageGeneration !== undefined) {
    const value = patch.imageGeneration
    if (!object(value) || Object.keys(value).some(key => key !== 'model' && key !== 'groupId' && !(reading && key === 'selectionVersion')) ||
        Object.hasOwn(value, 'selectionVersion') && value.selectionVersion !== 1) throw new Error('生图配置无效')
    if (Object.hasOwn(value, 'model') || Object.hasOwn(value, 'groupId')) {
      const model = validateImageModel(value.model)
      const groupId = value.groupId ?? null
      if (groupId !== null && (!Number.isSafeInteger(groupId) || groupId <= 0 || !model) ||
          groupId === null && model && Object.hasOwn(value, 'groupId') && !reading) {
        throw new Error('生图分组和模型须同时选择')
      }
      imageGeneration = { groupId, model, selectionVersion: 1 }
    }
  }
  return { computerUse, imageGeneration }
}

function installedExecutable(binary) {
  if (!binary) return false
  try {
    if (!statSync(binary).isFile()) return false
    accessSync(binary, constants.X_OK)
    return true
  } catch { return false }
}

function companionProcess(binary, onExit) {
  const child = spawn(binary, [], { stdio: ['pipe', 'pipe', 'ignore'], windowsHide: true })
  const pending = new Map()
  const lines = createInterface({ input: child.stdout })
  let closed = false
  const exited = new Promise(resolve => child.once('close', resolve))
  function fail(error) {
    if (closed) return
    closed = true
    if (child.pid && child.exitCode === null && child.signalCode === null) child.kill()
    lines.close()
    onExit()
    for (const { reject } of pending.values()) reject(error)
    pending.clear()
  }
  const failed = () => fail(computerError('COMPUTER_PROCESS_EXITED', '电脑操作组件已退出'))
  child.on('error', failed)
  child.stdin.on('error', failed)
  child.once('close', failed)
  lines.on('line', line => {
    let packet
    try { packet = JSON.parse(line) }
    catch { return }
    const call = pending.get(packet.id)
    if (packet.error) call?.reject(computerError(packet.error.code, packet.error.message))
    else call?.resolve(packet.value)
  })
  return {
    call(op, params) {
      if (closed) throw computerError('COMPUTER_PROCESS_EXITED', '电脑操作组件已退出')
      const id = randomUUID()
      let timeout
      return new Promise((resolve, reject) => {
        pending.set(id, { resolve, reject })
        timeout = setTimeout(() => {
          fail(computerError('COMPUTER_TIMEOUT', '电脑操作组件响应超时'))
        }, 10_000)
        timeout.unref()
        child.stdin.write(JSON.stringify({ id, op, params }) + '\n')
      }).finally(() => {
        clearTimeout(timeout)
        pending.delete(id)
      })
    },
    async close(force = false) {
      if (force) child.kill()
      else child.stdin.end()
      const timer = setTimeout(() => child.kill(), 1000)
      timer.unref()
      try { await exited }
      finally { clearTimeout(timer) }
    },
  }
}

export function createComputerUse(piHome, {
  platform = process.platform === 'win32' ? 'windows' : process.platform,
  binary = process.env.IAGENT_COMPUTER_BIN,
  stopTurn = async () => {},
} = {}) {
  const file = join(piHome, 'device-capabilities.json')
  const supported = Object.hasOwn(backends, platform)
  let config = defaults
  try {
    const saved = JSON.parse(readFileSync(file, 'utf8'))
    config = updateSettings(defaults, saved, true, true)
    if (!supported) config.computerUse.enabled = false
  } catch (error) {
    if (error.code !== 'ENOENT') throw error
  }
  let companion, grant, closed = false, epoch = 0, cooldownUntil = 0
  const cooldown = () => Math.max(0, cooldownUntil - performance.now())
  const installed = () => supported && installedExecutable(binary)
  const enabled = () => supported && config.computerUse.enabled
  function rpc(op, params = {}) {
    if (!companion) {
      if (closed || !installed()) throw computerError('COMPUTER_UNSUPPORTED', '电脑操作组件不可用')
      companion = companionProcess(binary, () => { companion = undefined; grant = undefined; epoch++ })
    }
    return companion.call(op, params)
  }
  function remember(value) {
    grant = value?.state === 'active' ? value : undefined
    return value
  }
  async function getCapabilities() {
    const computerUse = {
      ...config.computerUse, supported, installed: installed(), enabled: enabled(),
      permission: supported ? 'not-requested' : 'unsupported',
      capturePermission: supported ? 'not-requested' : 'unsupported',
      platform, backend: backends[platform] || 'unsupported', activeGrant: null,
      cooldownRemainingMs: cooldown(), error: '',
    }
    if (computerUse.installed) {
      try {
        const observedEpoch = epoch
        const status = await rpc('capabilities')
        const backend = status.capabilities
        Object.assign(computerUse, {
          supported: backend.backend !== 'unsupported', backend: backend.backend,
          permission: backend.accessibility, capturePermission: backend.capture,
          error: backend.inputUnsupportedReason || '',
          cooldownRemainingMs: Math.max(cooldown(), status.cooldownRemainingMs),
        })
        computerUse.enabled = computerUse.supported && enabled()
        if (epoch === observedEpoch && remember(status.activeGrant)) {
          const { grantId, revision, targetLabel, appKey, remainingBudget, expiresAt, state } = grant
          computerUse.activeGrant = { grantId, revision, targetLabel, appKey, remainingBudget, expiresAt, state }
        }
      } catch (error) { computerUse.error = error.message }
    }
    return { computerUse, imageGeneration: { ...config.imageGeneration, defaultModel: DEFAULT_IMAGE_MODEL } }
  }
  async function revoke(byUser) {
    epoch++
    grant = undefined
    if (!companion && (!byUser || !installed())) return { revoked: false }
    try { return await rpc('grant.revoke', { byUser }) }
    catch (error) {
      const child = companion
      if (child) await child.close(true)
      throw error
    }
  }
  async function setCapabilities(patch) {
    const next = updateSettings(config, patch, supported)
    const temp = file + '.' + randomUUID() + '.tmp'
    try {
      writeFileSync(temp, JSON.stringify(next), { mode: 0o600, flag: 'wx' })
      renameSync(temp, file)
    } finally { rmSync(temp, { force: true }) }
    config = next
    let error
    if (patch.computerUse?.enabled === false) {
      try { await revoke(false) }
      catch (problem) { error = problem }
    }
    const capabilities = await getCapabilities()
    if (error) capabilities.computerUse.error = error.message
    return capabilities
  }
  async function requestPermission() {
    let error
    if (installed()) {
      try { await rpc('permission.request') }
      catch (problem) { error = problem }
    }
    const capabilities = await getCapabilities()
    if (error) capabilities.computerUse.error = error.message
    return capabilities
  }
  async function stop(chat) {
    const lastOwner = grant?.sessionId
    if (supported) cooldownUntil = performance.now() + cooldownMs
    const revocation = revoke(true)
    const explicitStop = chat ? stopTurn(chat) : Promise.resolve()
    const stopOwner = owner => owner && owner !== chat ? stopTurn(owner) : undefined
    const [revoked, stopped, ownerStopped] = await Promise.allSettled([
      revocation, explicitStop,
      revocation.then(result => stopOwner(result.sessionId || (result.revoked ? lastOwner : null)), () => stopOwner(lastOwner)),
    ])
    const capabilities = await getCapabilities()
    if (revoked.status === 'rejected') capabilities.computerUse.error = revoked.reason.message
    else if (stopped.status === 'rejected' || ownerStopped.status === 'rejected') {
      capabilities.computerUse.error = '停止会话轮次失败'
    }
    return {
      revoked: revoked.status === 'fulfilled' && revoked.value.revoked,
      cooldownRemainingMs: capabilities.computerUse.cooldownRemainingMs, capabilities,
    }
  }
  async function toolConfig() {
    const computerUseEnabled = enabled()
    const computerUse = computerUseEnabled && installed() && (await getCapabilities()).computerUse.enabled
    return { computerUseEnabled, computerUse, imageGeneration: { ...config.imageGeneration } }
  }
  async function executeTool(chat, args, signal) {
    const action = args?.action
    const result = { kind: 'computer-use', action: typeof action === 'string' ? action : '', targetLabel: '' }
    const observedEpoch = epoch
    const guard = () => {
      signal.throwIfAborted()
      if (!enabled()) throw computerError('COMPUTER_DISABLED', '设备上的电脑操作已关闭')
      if (cooldown()) throw computerError('COMPUTER_STOPPED_BY_USER', '用户已急停电脑操作，请等待 30 秒冷却结束')
      if (observedEpoch !== epoch) throw computerError('COMPUTER_NO_GRANT', '电脑操作授权已失效')
    }
    const useGrant = value => {
      guard()
      remember(value)
      const { targetLabel, remainingBudget, revision, grantId } = value
      Object.assign(result, { targetLabel, remainingBudget, revision, grantId })
    }
    let screenshot
    try {
      if (!actions.has(action) || (action === 'bind_window' && !args.targetId)) throw computerError('COMPUTER_ACTION_REJECTED', '电脑操作参数无效')
      if (!supported || !installed()) throw computerError('COMPUTER_UNSUPPORTED', '电脑操作组件不可用')
      guard()
      if (action === 'list_windows') {
        const { targets } = await rpc('targets.list')
        guard()
        return { ...result, windows: targets }
      }
      const { actionBudget, idleExpirySec } = config.computerUse
      const sessionId = chat
      const { grant: ensured } = await rpc('grant.ensure', { sessionId, actionBudget, idleExpirySec })
      useGrant(ensured)
      const { grantId } = result
      const { targetId, expectedRevision, uid, point, basis, text, keys, scroll, option } = args
      const params = { grantId, sessionId, expectedRevision, targetId }
      let response
      if (action === 'bind_window') response = await rpc('window.bind', params)
      else if (action === 'inspect') response = await rpc('inspect', params)
      else if (action === 'screenshot') {
        const directory = await generatedDirectory(piHome, chat, true)
        const screenshotFile = `generated-shot-${randomUUID()}.png`
        screenshot = join(directory, screenshotFile)
        guard()
        response = await rpc('screenshot', { ...params, outputPath: screenshot })
        guard()
        const { mimeType } = await generatedImageBytes(piHome, chat, screenshotFile)
        if (mimeType !== 'image/png') throw computerError('COMPUTER_INVALID_SCREENSHOT', '截图格式须为 PNG')
        guard()
        result.screenshotFile = screenshotFile
      } else {
        response = await rpc('act', { ...params, action: { kind: action, uid, point, basis, text, keys, scroll, option } })
      }
      useGrant(response.grant)
      return { ...result, inspection: response.inspection, dispatched: response.result?.dispatched }
    } catch (error) {
      if (screenshot) await rm(screenshot, { force: true }).catch(() => {})
      delete result.screenshotFile
      return { ...result, errorCode: signal.aborted ? 'COMPUTER_CANCELLED' : error.errorCode || 'COMPUTER_INTERNAL',
        error: signal.aborted ? '电脑操作已取消' : error.errorCode ? error.message : '电脑操作失败' }
    }
  }
  return {
    getCapabilities, setCapabilities, requestPermission, stop, executeTool, toolConfig,
    imageSelection: () => ({ ...config.imageGeneration }),
    async release(chat) {
      if (grant?.sessionId === chat) await revoke(false)
    },
    async close() {
      closed = true
      await companion?.close()
    },
  }
}
