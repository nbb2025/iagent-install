import assert from 'node:assert/strict'
import { execFile, spawnSync } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { test } from 'node:test'
import { promisify } from 'node:util'
import { createComputerUse } from '../runtime/computer-use.mjs'
import { readGeneratedImage } from '../runtime/image-generation.mjs'

const signal = new AbortController().signal
const run = promisify(execFile)

async function home(t) {
  const path = await mkdtemp(join(tmpdir(), 'iagent-computer-'))
  t.after(() => rm(path, { force: true, recursive: true }))
  return path
}

test('Linux reports unsupported, rejects enabling and persists the image selection and budgets', async t => {
  const piHome = await home(t)
  const runtime = createComputerUse(piHome, { platform: 'linux', binary: process.execPath })
  assert.deepEqual(await runtime.getCapabilities(), {
    computerUse: {
      supported: false, installed: false, enabled: false, platform: 'linux', backend: 'unsupported',
      permission: 'unsupported', capturePermission: 'unsupported', actionBudget: 40, idleExpirySec: 900,
      activeGrant: null, cooldownRemainingMs: 0, error: '',
    },
    imageGeneration: { groupId: null, model: '', defaultModel: 'gpt-image-1', selectionVersion: 1 },
  })
  await assert.rejects(runtime.setCapabilities({ computerUse: { enabled: true } }), /Linux/)
  await assert.rejects(runtime.setCapabilities({ computerUse: { actionBudget: 201 } }), /1 至 200/)
  await assert.rejects(runtime.setCapabilities({ computerUse: { idleExpirySec: 29 } }), /30 至 3600/)
  assert.equal((await runtime.requestPermission()).computerUse.permission, 'unsupported')
  const selection = { groupId: 4, model: 'new-image-model' }
  await runtime.setCapabilities({ imageGeneration: selection, computerUse: { idleExpirySec: 600 } })
  const reopened = createComputerUse(piHome, { platform: 'linux' })
  assert.deepEqual((await reopened.getCapabilities()).imageGeneration, { ...selection, defaultModel: 'gpt-image-1', selectionVersion: 1 })
  assert.equal((await reopened.getCapabilities()).computerUse.idleExpirySec, 600)
  assert.equal((await reopened.stop()).cooldownRemainingMs, 0)
})

test('legacy model settings load unbound and persist the versioned pair atomically', async t => {
  const piHome = await home(t)
  const file = join(piHome, 'device-capabilities.json')
  await writeFile(file, JSON.stringify({ imageGeneration: { model: 'gpt-image-2.6-sunburst' } }))
  const runtime = createComputerUse(piHome, { platform: 'linux' })
  const legacy = { groupId: null, model: 'gpt-image-2.6-sunburst', selectionVersion: 1 }
  assert.deepEqual(runtime.imageSelection(), legacy)
  await runtime.setCapabilities({ computerUse: { actionBudget: 25 } })
  assert.deepEqual(JSON.parse(await readFile(file, 'utf8')).imageGeneration, legacy)
  assert.deepEqual(createComputerUse(piHome, { platform: 'linux' }).imageSelection(), legacy)

  const bound = { groupId: 4, model: legacy.model }
  await runtime.setCapabilities({ imageGeneration: bound })
  const saved = await readFile(file, 'utf8')
  assert.deepEqual(JSON.parse(saved).imageGeneration, { ...bound, selectionVersion: 1 })
  for (const imageGeneration of [{ groupId: 4, model: '' }, { groupId: 1.5, model: bound.model },
    { groupId: '4', model: bound.model }, { groupId: null, model: bound.model }, { groupId: 4 }]) {
    await assert.rejects(runtime.setCapabilities({ imageGeneration }), /生图/)
    assert.equal(await readFile(file, 'utf8'), saved)
  }
  await runtime.setCapabilities({ imageGeneration: { groupId: null, model: '' } })
  assert.deepEqual(createComputerUse(piHome, { platform: 'linux' }).imageSelection(), { groupId: null, model: '', selectionVersion: 1 })
})

test('enable, native dispatch, screenshot, revoke, crash recovery and Stop cooldown', { skip: process.platform === 'win32' }, async t => {
  const piHome = await home(t)
  const binary = join(piHome, 'fixture.mjs')
  const events = join(piHome, 'events')
  await writeFile(binary, '#!' + process.execPath + '\n' + `
    import { createInterface } from 'node:readline'
    import { appendFileSync, writeFileSync } from 'node:fs'
    let activeGrant, stoppedAt
    const capabilities = { platform: 'darwin', backend: 'macos-ax', accessibility: 'granted', capture: 'granted' }
    createInterface({ input: process.stdin }).on('line', line => {
      const { id, op, params } = JSON.parse(line)
      appendFileSync(${JSON.stringify(events)}, JSON.stringify({ op, params }) + '\\n')
      let value
      switch (op) {
        case 'capabilities':
          value = { capabilities, activeGrant, cooldownRemainingMs: Math.max(0, 30000 - (Date.now() - (stoppedAt || 0))) }
          break
        case 'permission.request':
          value = { permission: 'granted', capabilities }
          break
        case 'targets.list':
          value = { targets: [{ targetId: 'win1' }] }
          break
        case 'grant.ensure':
          activeGrant ||= { grantId: 'cug_fixture', revision: 1, appKey: 'fixture', targetLabel: 'Fixture window',
            remainingBudget: params.actionBudget, expiresAt: '2026-01-01T01:00:00Z', state: 'active', sessionId: params.sessionId }
          value = { grant: activeGrant }
          break
        case 'inspect':
          value = { grant: activeGrant, inspection: { nodes: [{ uid: 'ui1' }] } }
          break
        case 'act':
          if (params.action.text === 'CRASH_FIXTURE') process.exit(3)
          activeGrant.remainingBudget--
          value = { grant: activeGrant, result: { dispatched: 'accessibility-action' } }
          break
        case 'screenshot':
          writeFileSync(params.outputPath, Buffer.from('89504e470d0a1a0a', 'hex'))
          value = { grant: activeGrant }
          break
        case 'grant.revoke':
          value = { revoked: Boolean(activeGrant), sessionId: activeGrant?.sessionId,
            cooldownRemainingMs: params.byUser ? 30000 : 0 }
          activeGrant = undefined
          if (params.byUser) stoppedAt = Date.now()
          break
      }
      console.log(JSON.stringify({ id, value }))
    })
  `, { mode: 0o700 })
  const stopped = []
  const runtime = createComputerUse(piHome, { platform: 'darwin', binary, stopTurn: async chat => stopped.push(chat) })
  t.after(() => runtime.close())
  const chat = randomUUID()
  const tool = (action, fields = {}) => runtime.executeTool(chat, { action, ...fields }, signal)
  assert.equal((await tool('inspect')).errorCode, 'COMPUTER_DISABLED')
  await assert.rejects(readFile(events), { code: 'ENOENT' })
  assert.equal((await runtime.requestPermission()).computerUse.permission, 'granted')
  assert.equal((await runtime.setCapabilities({ computerUse: { enabled: true, actionBudget: 7, idleExpirySec: 60 } })).computerUse.enabled, true)
  assert.deepEqual((await tool('list_windows')).windows, [{ targetId: 'win1' }])
  const inspection = await tool('inspect')
  assert.equal(inspection.inspection.nodes[0].uid, 'ui1')
  assert.equal((await tool('click', { uid: 'ui1', expectedRevision: inspection.revision })).dispatched, 'accessibility-action')
  const shot = await tool('screenshot')
  assert.match(shot.screenshotFile, /^generated-shot-/)
  assert.equal((await readGeneratedImage(piHome, chat, shot.screenshotFile)).mimeType, 'image/png')
  const active = (await runtime.getCapabilities()).computerUse.activeGrant
  assert.deepEqual(Object.keys(active).sort(), ['appKey', 'expiresAt', 'grantId', 'remainingBudget', 'revision', 'state', 'targetLabel'])
  assert.equal(active.remainingBudget, 6)
  assert.equal((await runtime.setCapabilities({ computerUse: { enabled: false } })).computerUse.activeGrant, null)
  assert.equal((await tool('inspect')).errorCode, 'COMPUTER_DISABLED')
  await runtime.setCapabilities({ computerUse: { enabled: true } })
  assert.equal((await tool('set_value', { text: 'CRASH_FIXTURE' })).errorCode, 'COMPUTER_PROCESS_EXITED')
  await tool('inspect')
  const anotherChat = randomUUID()
  const stop = await runtime.stop(anotherChat)
  assert.equal(stop.revoked, true)
  assert.ok(stop.cooldownRemainingMs >= 29000 && stop.cooldownRemainingMs <= 30000)
  assert.equal(stop.capabilities.computerUse.activeGrant, null)
  assert.deepEqual(new Set(stopped), new Set([chat, anotherChat]))
  assert.equal((await tool('inspect')).errorCode, 'COMPUTER_STOPPED_BY_USER')
  const transcript = (await readFile(events, 'utf8')).trim().split('\n').map(JSON.parse)
  assert.deepEqual(transcript.filter(entry => entry.op === 'grant.revoke').map(entry => entry.params.byUser), [false, true])
  assert.equal(transcript.find(entry => entry.op === 'grant.ensure').params.idleExpirySec, 60)
})

test('real iagent-computer responds to NDJSON capabilities and emergency revoke', { timeout: 120000 }, async t => {
  if (spawnSync('cargo', ['--version'], { stdio: 'ignore' }).status !== 0) return t.skip('cargo is unavailable')
  const { stdout } = await run('cargo', ['build', '--locked', '--manifest-path', 'computer/Cargo.toml', '--message-format=json'])
  const binary = stdout.trim().split('\n').map(JSON.parse).find(({ target, executable }) => executable && target.name === 'iagent-computer')?.executable
  assert.ok(binary, 'cargo reported the companion executable')
  const runtime = createComputerUse(await home(t), {
    platform: process.platform === 'win32' ? 'windows' : 'darwin',
    binary: resolve(binary),
  })
  t.after(() => runtime.close())
  const status = await runtime.getCapabilities()
  assert.equal(status.computerUse.installed, true)
  assert.equal(status.computerUse.enabled, false)
  if (status.computerUse.supported) assert.equal(status.computerUse.error, '')
  if (process.platform === 'darwin') assert.equal(status.computerUse.backend, 'macos-ax')
  if (process.platform === 'linux') assert.equal(status.computerUse.backend, 'unsupported')
  const result = await runtime.stop()
  assert.ok(result.cooldownRemainingMs >= 29000 && result.cooldownRemainingMs <= 30000)
  assert.equal(result.revoked, false)
  assert.equal(result.capabilities.computerUse.activeGrant, null)
  assert.equal(result.capabilities.computerUse.error, status.computerUse.error)
})
