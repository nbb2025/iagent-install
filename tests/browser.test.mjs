import { test } from 'node:test'
import assert from 'node:assert/strict'
import { fixture, other, owner } from './fixtures/responses-upstream.mjs'
import net from 'node:net'
import dgram from 'node:dgram'
import { once } from 'node:events'
import { createHash } from 'node:crypto'
import { spawn } from 'node:child_process'
import { copyFile, mkdtemp, mkdir, readdir, readFile, writeFile, rm, stat } from 'node:fs/promises'
import { hostname, tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { chromium } from 'playwright-core'
import { SessionManager } from '@earendil-works/pi-coding-agent'

const windows = process.platform === 'win32'
const hostBinary = resolve('bin', windows ? 'iagent-browser.exe' : 'iagent-browser')
const first = '两台设备共同验证本地会话',
  second = '从第二台设备继续'

async function freePort() {
  const server = net.createServer()
  server.listen(0, '127.0.0.1')
  await once(server, 'listening')
  const port = server.address().port
  await new Promise((r) => server.close(r))
  return port
}
async function until(fn, ms = 15000) {
  let last
  const end = Date.now() + ms
  while (Date.now() < end) {
    try {
      const v = await fn()
      if (v) return v
    } catch (e) {
      last = e
    }
    await sleep(90)
  }
  throw new Error(`等待超时 ${last || ''}`)
}
async function runCommand(program, args, { cwd, env, input = '' } = {}) {
  const child = spawn(program, args, { cwd, env, stdio: ['pipe', 'pipe', 'pipe'] })
  let output = ''
  for (const out of [child.stdout, child.stderr]) out.on('data', (b) => (output += b))
  child.stdin.on('error', () => {})
  child.stdin.end(input)
  const [code] = await once(child, 'close')
  return { code, output: output.replace(/iab_[A-Za-z0-9_-]{43}/g, '[binding key]') }
}
async function freeUDPPort() {
  const socket = dgram.createSocket('udp4')
  socket.bind(0, '127.0.0.1')
  await once(socket, 'listening')
  const port = socket.address().port
  await new Promise((resolve) => socket.close(resolve))
  return port
}
async function fixtureDownloads(directory) {
  await mkdir(directory)
  const os = windows ? 'windows' : process.platform
  const arch = process.arch === 'x64' ? 'amd64' : process.arch
  const binary = 'agent-' + os + '-' + arch + (windows ? '.exe' : '')
  const exe = join(directory, binary)
  const archive = 'pi-runtime.tar.gz'
  await copyFile(process.env.IAGENT_TEST_RUNTIME_ARCHIVE || resolve('bin/downloads', archive), join(directory, archive))
  if (process.env.IAGENT_TEST_AGENT_BINARY) {
    await copyFile(process.env.IAGENT_TEST_AGENT_BINARY, exe)
  } else {
    const instance = await freeUDPPort()
    let setup = await freeUDPPort()
    if (setup === instance) setup = await freeUDPPort()
    const built = await runCommand('go', [
      'build',
      '-trimpath',
      '-ldflags',
      '-s -w -X main.agentInstanceAddress=127.0.0.1:' +
        instance +
        ' -X main.agentSetupAddress=127.0.0.1:' +
        setup,
      '-o',
      exe,
      '.',
    ])
    assert.equal(built.code, 0, built.output)
  }
  const entries = await Promise.all(
    [binary, archive].map(
      async (f) =>
        createHash('sha256')
          .update(await readFile(join(directory, f)))
          .digest('hex') +
        '  ' +
        f,
    ),
  )
  await writeFile(join(directory, 'sha256.txt'), entries.join('\n') + '\n')
  return exe
}
function processAt(args, cwd, executable = hostBinary, env) {
  const child = spawn(executable, args, { cwd, env, stdio: ['ignore', 'ignore', 'pipe'] })
  let logs = ''
  child.stderr.on('data', (b) => (logs += b))
  return {
    child,
    logs: () => logs,
    async stop() {
      if (child.exitCode !== null || child.signalCode !== null) return
      const done = once(child, 'exit')
      child.kill('SIGTERM')
      await done
    },
  }
}
async function signIn(page, website, email = owner.email) {
  await page.goto(website)
  await page.getByLabel('邮箱').fill(email)
  await page.getByLabel('密码').fill('fixture-only')
  await page.getByRole('button', { name: '登录', exact: true }).click()
  if (email === owner.email) {
    await page.getByLabel('验证码').fill('123456')
    await page.getByRole('button', { name: '确认登录' }).click()
  }
  await page.getByRole('heading', { name: '选择设备' }).waitFor()
}

test('iAgent 登录、多端工作区、覆盖安装和单实例', { timeout: 160000 }, async (t) => {
  const temporary = await mkdtemp(join(tmpdir(), 'iagent-browser-test-'))
  const cloud = join(temporary, 'web'),
    mac = process.platform === 'darwin',
    userConfig = mac ? join(temporary, 'Library', 'Application Support') : join(temporary, '.config'),
    data = join(userConfig, 'iAgent Browser'),
    registry = join(temporary, 'registry'),
    apps = join(temporary, 'apps')
  const installed = join(apps, windows ? 'iAgent' : 'iagent-browser')
  const installEnv = {
    ...process.env,
    HOME: temporary,
    USERPROFILE: temporary,
    APPDATA: userConfig,
    LOCALAPPDATA: apps,
    XDG_CONFIG_HOME: userConfig,
    XDG_DATA_HOME: apps,
  }
  delete installEnv.IAGENT_APPROVE_IN_BROWSER
  delete installEnv.IAGENT_PURGE
  if (!windows) {
    const serviceBin = join(temporary, 'service-bin')
    await mkdir(serviceBin)
    // The fixture owns its files but shares the OS login session with the test runner.
    for (const command of ['launchctl', 'systemctl', 'loginctl']) {
      await writeFile(join(serviceBin, command), '#!/bin/sh\nexit 1\n', { mode: 0o700 })
    }
    installEnv.PATH = serviceBin + ':' + installEnv.PATH
  }
  await mkdir(cloud)
  const downloads = join(temporary, 'downloads')
  const fixtureAgent = await fixtureDownloads(downloads)
  const upstream = fixture()
  upstream.server.listen(0, '127.0.0.1')
  await once(upstream.server, 'listening')
  const api = `http://127.0.0.1:${upstream.server.address().port}`
  const webPort = await freePort(),
    localPort = await freePort(),
    site = `http://127.0.0.1:${webPort}`,
    local = `http://127.0.0.1:${localPort}`
  const common = ['-web', site, '-api', api, '-local-port', String(localPort), '-stun', 'stun:127.0.0.1:9']
  const web = processAt(
    ['web', '-listen', `127.0.0.1:${webPort}`, '-web-data', registry, '-downloads', downloads, ...common],
    cloud,
  )
  const agentArgs = [
    'agent',
    '-name',
    hostname(),
    '-data',
    data,
    '-workspace-root',
    join(temporary, 'iAgent Projects'),
    '-runtime',
    resolve('runtime/paseo.mjs'),
    ...common,
  ]
  let agent, installedPID, browser
  async function stopInstalled() {
    if (!installedPID) return
    const pid = installedPID
    process.kill(pid, 'SIGTERM')
    await until(async () => {
      if ((await fetch(`${local}/presence`).catch(() => null))?.ok) return false
      try {
        process.kill(pid, 0)
        return false
      } catch (e) {
        return e?.code === 'ESRCH'
      }
    })
    installedPID = undefined
  }
  const pages = []
  t.after(async () => {
    if (t.passed === false) {
      for (const page of pages)
        console.error(
          (
            await page
              .locator('body')
              .innerText()
              .catch(() => '')
          )
            .replace(/iab_[A-Za-z0-9_-]{43}/g, '[binding key]')
            .slice(-1100),
        )
      if (agent) console.error(agent.logs().slice(-1500))
    }
    await browser?.close()
    await agent?.stop()
    await stopInstalled()
    await web.stop()
    upstream.server.closeAllConnections()
    upstream.server.close()
    await rm(temporary, { recursive: true, force: true, maxRetries: 8, retryDelay: 200 })
  })
  await until(async () => (await fetch(`${site}/api/config`)).ok)
  assert.equal((await fetch(`${site}/api/device-keys`, { method: 'POST' })).status, 401)
  const config = await (await fetch(site + '/api/config')).json()
  const publicUpgrade = config.agentUpdate
  for (const path of ['/update.sh', '/update.ps1']) {
    const response = await fetch(site + path)
    assert.equal(response.status, 200)
    assert.equal(response.headers.get('cache-control'), 'no-store')
    assert.ok((await response.text()).includes(site))
  }
  for (const [key, path] of [['command', '/uninstall.sh'], ['windowsCommand', '/uninstall.ps1']]) {
    const response = await fetch(site + path)
    assert.equal(response.status, 200)
    assert.equal(response.headers.get('cache-control'), 'no-store')
    assert.match(response.headers.get('content-type'), /^text\/plain/)
    assert.ok((await response.text()).includes('Agent 已卸载'))
    assert.ok(config.uninstallCommands[key].includes(site + path))
  }
  browser = await chromium.launch({
    executablePath:
      process.env.CHROME_PATH ||
      (process.platform === 'darwin'
        ? '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome'
        : windows
          ? join(process.env.ProgramFiles, 'Google', 'Chrome', 'Application', 'chrome.exe')
          : '/usr/bin/chromium'),
    headless: true,
    args: ['--no-sandbox'],
  })
  const computer = await browser.newContext()
  await computer.addInitScript(() => {
    // On a serial client this local handshake expires before the cloud opens.
    // ICE gathering must also proceed while both handshakes are unresolved.
    const Native = window.WebSocket
    let release
    const relayDialed = new Promise(resolve => { release = resolve })
    let gathering
    const rtcGathering = new Promise(resolve => { gathering = resolve })
    const NativeRTC = window.RTCPeerConnection
    window.RTCPeerConnection = class extends NativeRTC {
      setLocalDescription(description) {
        const setting = super.setLocalDescription(description)
        gathering()
        return setting
      }
    }
    window.WebSocket = class extends Native {
      constructor(url, ...protocols) {
        super(url, ...protocols)
        if (new URL(url).pathname === '/wire') release()
      }
      send(packet) {
        if (new URL(this.url).pathname === '/local' && JSON.parse(packet).kind === 'client') {
          void Promise.all([relayDialed, rtcGathering]).then(() => {
            if (this.readyState === Native.OPEN) super.send(packet)
          })
        } else super.send(packet)
      }
    }
  })
  const a = await computer.newPage()
  pages.push(a)
  a.setDefaultTimeout(10000)
  await a.goto(site)
  await a.getByLabel('邮箱').waitFor()
  assert.equal(await a.getByRole('button', { name: '添加设备' }).count(), 0)
  await signIn(a, site)
  await a.getByRole('button', { name: '升级 Agent', exact: true }).click()
  await a.getByRole('heading', { name: '升级已绑定的 Agent' }).waitFor()
  await a.getByRole('button', { name: 'Windows PowerShell' }).click()
  assert.equal(await a.locator('.install-command').innerText(), publicUpgrade.windowsCommand)
  if (!windows) await a.getByRole('button', { name: 'macOS / Linux' }).click()
  const updateCommand = await a.locator('.install-command').innerText()
  assert.equal(updateCommand, windows ? publicUpgrade.windowsCommand : publicUpgrade.command)
  assert.match(updateCommand, /\/update\.(sh|ps1)/)
  assert.ok(!updateCommand.includes('iab_'))
  await a.getByRole('button', { name: '添加设备' }).click()
  await a.getByRole('button', { name: 'Windows PowerShell' }).click()
  assert.match(await a.locator('.install-command').innerText(), /install\.ps1/)
  if (!windows) await a.getByRole('button', { name: 'macOS / Linux' }).click()
  const command = await a.locator('.install-command').innerText()
  assert.ok(windows ? command.includes('curl.exe -fsS') : command.includes('curl -fsS '))
  const key = command.match(/iab_[A-Za-z0-9_-]{43}/)?.[0]
  assert.ok(key && !command.includes('owner-token'))
  const shell = windows ? 'powershell.exe' : 'sh'
  const shellArgs = windows
    ? [
        '-NoProfile',
        '-NonInteractive',
        '-Command',
        "$ErrorActionPreference = 'Stop'; & ([scriptblock]::Create([Console]::In.ReadToEnd()))",
      ]
    : ['-s']
  function installCommand(input = command, env = installEnv) {
    return runCommand(shell, shellArgs, { input: input + '\n', cwd: cloud, env })
  }
  const unbound = await installCommand(updateCommand)
  assert.notEqual(unbound.code, 0)
  assert.match(unbound.output, /请先从工作台绑定此设备/)
  await assert.rejects(stat(join(registry, 'devices.json')), { code: 'ENOENT' })
  await assert.rejects(stat(join(installed, 'agent.pid')), { code: 'ENOENT' })
  const installation = await installCommand()
  if (installation.code === 0) installedPID = Number(await readFile(join(installed, 'agent.pid'), 'utf8'))
  assert.equal(installation.code, 0, installation.output)
  const steps = [...installation.output.matchAll(/\[(\d)\/6\]/g)].map(match => Number(match[1]))
  assert.deepEqual(steps, [1, 2, 3, 4, 5, 6], installation.output)
  assert.match(installation.output, windows ? /iAgent setup complete/ : /iAgent 安装或更新完成/)
  assert.match(installation.output, /已绑定并上线/)
  const replay = await fetch(`${site}/api/device-keys/redeem`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ device: Buffer.alloc(32, 7).toString('base64url') }),
  })
  assert.equal(replay.status, 403)
  await a.getByRole('button', { name: '连接', exact: true }).click()
  await a.getByRole('button', { name: '同机回环' }).waitFor()
  const choose = a.getByLabel('选择模型')
  await choose.selectOption('3:model-two')
  assert.equal(await choose.locator('option').count(), 2)
  async function remote({ relay = false, guest = false, holdDirect = false } = {}) {
    const c = await browser.newContext({ viewport: { width: 390, height: 844 } })
    await c.route(`${local}/presence`, (r) => r.abort())
    await c.routeWebSocket(`${local.replace('http:', 'ws:')}/local`, (ws) => ws.close())
    if (holdDirect)
      await c.addInitScript(() => {
        const released = new Promise(resolve => { window.releaseDirect = resolve })
        const NativeRTC = window.RTCPeerConnection
        window.RTCPeerConnection = class extends NativeRTC {
          async createOffer(options) {
            await released
            return super.createOffer(options)
          }
          createDataChannel(...args) {
            const channel = super.createDataChannel(...args)
            window.disconnectDirect = () => channel.close()
            return channel
          }
        }
      })
    if (relay)
      await c.addInitScript(() => {
        window.rtcAttempts = []
        const NativeRTC = window.RTCPeerConnection
        window.RTCPeerConnection = class extends NativeRTC {
          constructor(config) {
            super(config)
            window.rtcAttempts.push(config.iceServers.length)
          }
          createOffer() {
            return Promise.reject(new Error('Test network blocks direct connections'))
          }
        }
      })
    const p = await c.newPage()
    p.setDefaultTimeout(12000)
    pages.push(p)
    await signIn(p, site, guest ? other.email : owner.email)
    return p
  }
  const b = await remote({ holdDirect: true })
  await b.getByRole('button', { name: '连接', exact: true }).click()
  await b.getByRole('button', { name: '云中继' }).waitFor()
  await until(async () => (await b.getByLabel('选择模型').inputValue()) === '3:model-two')
  await b.evaluate(() => window.releaseDirect())
  await b.getByRole('button', { name: '局域网直连' }).waitFor()
  assert.equal(await b.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  await a.getByRole('button', { name: '创建目录', exact: true }).click()
  const dialog = a.getByRole('dialog', { name: '项目目录' })
  await until(async () => !!(await dialog.getByLabel('目录路径').inputValue()))
  await dialog.getByLabel('新目录名称').fill('project-one')
  await dialog.getByRole('button', { name: '创建并打开' }).click()
  await a
    .getByRole('button', { name: /project-one/ })
    .first()
    .waitFor()
  const projectPath = join(temporary, 'iAgent Projects', 'project-one')
  await a.getByRole('button', { name: '文件', exact: true }).click()
  await a.getByRole('button', { name: '新建文件', exact: true }).click()
  await a.getByLabel('文件或目录名称').fill('example.txt')
  await a.getByRole('button', { name: '确定', exact: true }).click()
  const editor = a.locator('.code-surface .monaco-editor').first()
  await editor.waitFor()
  await editor.click({ position: { x: 115, y: 13 } })
  await a.keyboard.insertText('local draft')
  await a.getByRole('button', { name: '保存', exact: true }).click()
  await until(async () => (await readFile(join(projectPath, 'example.txt'), 'utf8')) === 'local draft')
  await a.keyboard.press('Escape')
  await editor.click({ position: { x: 115, y: 13 } })
  await a.keyboard.insertText('changed ')
  await writeFile(join(projectPath, 'example.txt'), 'disk edit')
  await a.getByRole('button', { name: '对比我的修改' }).click()
  await a.locator('.monaco-diff-editor').waitFor()
  await a.getByRole('button', { name: '保存', exact: true }).click()
  await until(async () => (await readFile(join(projectPath, 'example.txt'), 'utf8')).includes('changed'))
  await a.getByRole('button', { name: '对话', exact: true }).click()
  await a.getByLabel('消息', { exact: true }).fill(first)
  await a.getByRole('button', { name: '发送', exact: true }).click()
  await a.getByText('测试回复 1 已经写入本地', { exact: true }).waitFor()
  await b.getByRole('button', { name: '打开会话列表' }).click()
  await b.getByRole('navigation').getByRole('button', { name: first }).click()
  await b.getByText('测试回复 1 已经写入本地', { exact: true }).waitFor()
  await b.getByRole('button', { name: '终端', exact: true }).click()
  await b.getByRole('button', { name: '打开终端', exact: true }).click()
  await b.getByRole('button', { name: '结束终端', exact: true }).waitFor()
  await b.locator('.xterm-helper-textarea').focus()
  await b.keyboard.type(
    windows
      ? "[IO.File]::WriteAllText((Join-Path (Get-Location) 'pty.txt'),'terminal-verified')"
      : 'echo terminal-verified > pty.txt',
  )
  await b.keyboard.press('Enter')
  await until(
    async () => (await readFile(join(projectPath, 'pty.txt'), 'utf8')).trim() === 'terminal-verified',
  )
  await b.getByRole('button', { name: '结束终端', exact: true }).click()
  await b.getByRole('button', { name: '新建终端', exact: true }).waitFor()
  await b.getByRole('button', { name: '对话', exact: true }).click()
  await b.evaluate(() => window.disconnectDirect())
  await b.getByRole('button', { name: '云中继' }).waitFor()
  await b.getByLabel('消息', { exact: true }).fill(second)
  await b.getByRole('button', { name: '发送', exact: true }).click()
  await a.getByText('测试回复 2 已经写入本地', { exact: true }).waitFor()
  await b.getByRole('button', { name: '局域网直连' }).waitFor()
  assert.equal(upstream.calls.length, 2)
  assert.deepEqual(
    upstream.calls[0].tools.map((t) => t.name).sort(),
    ['ask_user', 'read_file', 'write_file', 'edit_file', 'make_directory', 'list_files', 'run_command', 'web_search'].sort(),
  )
  await b.getByRole('button', { name: '文件', exact: true }).click()
  await b.getByRole('treeitem', { name: /example.txt/ }).waitFor()
  await b.getByRole('button', { name: '对话', exact: true }).click()
  assert.equal(upstream.countKeys, 1)
  for (const call of upstream.calls) {
    assert.equal(call.store, false)
    assert.equal(call.stream, true)
    assert.equal(call.model, 'model-two')
  }
  assert.ok(JSON.stringify(upstream.calls[1].input).includes(first))
  assert.ok(JSON.stringify(upstream.calls[1].input).includes(second))
  const c = await remote({ relay: true })
  const frames = []
  c.on('websocket', (ws) => {
    if (ws.url() === site.replace('http:', 'ws:') + '/wire') {
      for (const evt of ['framesent', 'framereceived']) ws.on(evt, (e) => frames.push(String(e.payload)))
    }
  })
  await c.getByRole('button', { name: '连接', exact: true }).click()
  await c.getByRole('button', { name: '云中继' }).waitFor()
  await c.getByText('测试回复 2 已经写入本地', { exact: true }).waitFor()
  assert.deepEqual(await c.evaluate(() => [...new Set(window.rtcAttempts)]), [1])
  assert.ok(frames.some((s) => s.includes('"box"')))
  assert.ok(!frames.some((s) => s.includes(first) || s.includes(second) || s.includes('测试回复')))
  const guest = await remote({ guest: true })
  await guest.getByText(/还没有在线设备/).waitFor()
  assert.equal(await guest.getByRole('button', { name: '连接', exact: true }).count(), 0)
  const sessions = join(data, 'paseo', 'pi', 'sessions')
  const files = await readdir(sessions)
  assert.equal(files.length, 1)
  assert.match(files[0], /\.jsonl$/)
  const transcript = await readFile(join(sessions, files[0]), 'utf8')
  assert.ok(!transcript.includes('sk-fixture-only') && !transcript.includes('owner-token'))
  const native = SessionManager.open(join(sessions, files[0]))
  assert.deepEqual(
    native
      .getBranch()
      .filter((e) => e.type === 'message' && e.message.role === 'user')
      .map((e) => e.message.content[0].text),
    [first, second],
  )
  assert.deepEqual(await readdir(cloud), [])
  assert.deepEqual((await readdir(registry)).sort(), ['device-info.json', 'devices.json'])
  const registered = JSON.parse(await readFile(join(registry, 'devices.json'), 'utf8'))
  assert.deepEqual(Object.values(registered), [owner.id])
  const details = JSON.parse(await readFile(join(registry, 'device-info.json'), 'utf8'))
  assert.deepEqual(Object.keys(details), Object.keys(registered))
  assert.equal(Object.values(details)[0].remoteRevoke, true)
  assert.ok(Object.values(details)[0].lastSeen > 0)
  const browserStorage = await b.evaluate(() => JSON.stringify([localStorage, sessionStorage]))
  assert.ok(!browserStorage.includes(first) && !browserStorage.includes(second))
  await c.getByLabel('消息', { exact: true }).fill('APPROVAL_FIXTURE')
  await c.getByRole('button', { name: '发送', exact: true }).click()
  await c.getByRole('button', { name: '允许执行' }).waitFor()
  assert.equal(upstream.calls.length, 3)
  await assert.rejects(stat(join(projectPath, 'approved-command.txt')), { code: 'ENOENT' })
  await c.getByRole('button', { name: '允许执行' }).click()
  await until(() => upstream.calls.length === 4)
  const output = upstream.calls[3].input.findLast((v) => v.type === 'function_call_output')
  assert.match(JSON.stringify(output), /IAGENT_COMMAND_RESULT/)
  assert.match(JSON.stringify(output), /exitCode/)
  assert.ok((await stat(join(projectPath, 'approved-command.txt'))).isFile())
  await b.getByText('测试回复 4 已经写入本地', { exact: true }).waitFor()
  await b.getByLabel('消息', { exact: true }).fill('APPROVAL_FIXTURE DENY')
  await b.getByRole('button', { name: '发送', exact: true }).click()
  await b.getByRole('button', { name: '拒绝', exact: true }).click()
  await until(() => upstream.calls.length === 6)
  assert.match(
    JSON.stringify(upstream.calls[5].input.findLast((v) => v.type === 'function_call_output')),
    /用户拒绝/,
  )
  await assert.rejects(stat(join(projectPath, 'rejected-command.txt')), { code: 'ENOENT' })
  await a.getByText('测试回复 6 已经写入本地', { exact: true }).waitFor()
  const identity = await readFile(join(data, 'device.key'))
  const history = (await readdir(sessions))[0]
  const sessionBytes = await readFile(join(sessions, history))
  const currentPath = join(installed, windows ? 'current.json' : 'current')
  const previous = await readFile(currentPath, 'utf8')
  const runningPort = local + '/presence'
  const originalPID = installedPID
  const token = await readFile(join(data, 'agent-control'), 'utf8')
  const admin = (path, options) => fetch(local + '/_iagent/' + path, options)
  assert.equal((await admin('instance')).status, 404)
  assert.equal(
    (await admin('stop', { method: 'POST', headers: { Authorization: 'Bearer ' + token, Origin: site } }))
      .status,
    404,
  )
  await writeFile(join(installed, 'agent.pid'), '1')
  if (!windows) await mkdir(join(installed, '.install-lock'))
  const alternate = {
    ...installEnv,
    XDG_DATA_HOME: join(temporary, 'separate apps'),
    LOCALAPPDATA: join(temporary, 'separate apps'),
    XDG_CONFIG_HOME: join(temporary, 'separate config'),
    APPDATA: join(temporary, 'separate config'),
  }
  const restart = windows
    ? runCommand(fixtureAgent, ['installed-start', '-install-root', installed], { env: installEnv })
    : runCommand(join(installed, 'start'), [], { env: installEnv })
  for (const check of await Promise.all([
    installCommand(),
    installCommand(updateCommand, alternate),
    restart,
  ]))
    assert.equal(check.code, 0, check.output)
  assert.equal(Number(await readFile(join(installed, 'agent.pid'), 'utf8')), originalPID)
  assert.equal(await readFile(join(data, 'agent-control'), 'utf8'), token)
  assert.deepEqual(await readFile(join(registry, 'devices.json')), Buffer.from(JSON.stringify(registered)))
  const guestKeyResponse = await fetch(site + '/api/device-keys', {
    method: 'POST',
    headers: { Authorization: 'Bearer guest-token' },
  })
  assert.equal(guestKeyResponse.status, 201)
  const guestKey = await guestKeyResponse.json()
  const unauthorized = await installCommand(windows ? guestKey.windowsCommand : guestKey.command)
  assert.notEqual(unauthorized.code, 0)
  assert.match(unauthorized.output, /已绑定其他账号/)
  assert.equal(await readFile(join(data, 'agent-control'), 'utf8'), token)
  const otherData = join(temporary, 'second-data')
  const competing = await runCommand(
    fixtureAgent,
    ['agent', '-data', otherData, '-local-port', String(await freePort()), '-web', site],
    { env: alternate },
  )
  assert.notEqual(competing.code, 0)
  assert.match(competing.output, /本机已有 iAgent Agent/)
  await assert.rejects(stat(otherData), { code: 'ENOENT' })
  async function makeRelease(name, working) {
    const candidate = join(installed, 'releases', name)
    const exe = join(candidate, windows ? 'agent.exe' : 'agent')
    await mkdir(candidate)
    await copyFile(fixtureAgent, exe)
    if (working) {
      const result = await runCommand(windows ? 'tar.exe' : 'tar', [
        '-xzf',
        join(downloads, 'pi-runtime.tar.gz'),
        '-C',
        candidate,
      ])
      assert.equal(result.code, 0, result.output)
    } else {
      await mkdir(join(candidate, 'runtime'))
      await writeFile(join(candidate, 'runtime', 'pi.mjs'), 'process.exit(51)')
    }
    return runCommand(
      exe,
      [
        'setup',
        '-install-root',
        installed,
        '-release',
        candidate,
        '-node',
        process.execPath,
        '-web',
        site,
        '-update',
      ],
      { env: installEnv },
    )
  }
  const failed = await makeRelease('test-failure', false)
  assert.notEqual(failed.code, 0)
  assert.match(failed.output, /已恢复原版本/)
  assert.equal(await readFile(currentPath, 'utf8'), previous)
  installedPID = Number(await readFile(join(installed, 'agent.pid'), 'utf8'))
  assert.notEqual(installedPID, originalPID)
  assert.equal((await (await fetch(runningPort)).json()).online, true)
  const succeeded = await makeRelease('test-next-release', true)
  assert.equal(succeeded.code, 0, succeeded.output)
  const replacementPID = Number(await readFile(join(installed, 'agent.pid'), 'utf8'))
  assert.notEqual(replacementPID, installedPID)
  installedPID = replacementPID
  assert.match(await readFile(currentPath, 'utf8'), /test-next-release/)
  assert.deepEqual(await readFile(join(data, 'device.key')), identity)
  assert.deepEqual(await readFile(join(sessions, history)), sessionBytes)
  assert.deepEqual(await readFile(join(registry, 'devices.json')), Buffer.from(JSON.stringify(registered)))
  assert.equal((await (await fetch(runningPort)).json()).workspaceVersion, 2)
  await stopInstalled()
  agent = processAt(agentArgs, cloud, fixtureAgent, installEnv)
  await until(async () => (await fetch(runningPort)).ok)
  await b.reload()
  await b.getByRole('button', { name: '连接', exact: true }).click()
  await b.evaluate(() => window.releaseDirect())
  await b.getByRole('button', { name: '局域网直连' }).waitFor()
  await b.getByText('测试回复 2 已经写入本地', { exact: true }).waitFor()
  if (!windows) {
    await agent.stop()
    agent = undefined
    const restartInstalled = await runCommand(join(installed, 'start'), [], { env: installEnv })
    assert.equal(restartInstalled.code, 0, restartInstalled.output)
    installedPID = Number(await readFile(join(installed, 'agent.pid'), 'utf8'))
    // A running Agent with a missing control token needs the verified legacy PID path.
    await rm(join(data, 'agent-control'))
    const uninstalled = await installCommand(config.uninstallCommands.command)
    assert.equal(uninstalled.code, 0, uninstalled.output)
    assert.match(uninstalled.output, /已保留本机绑定和会话数据/)
    await until(async () => !(await fetch(runningPort).catch(() => null))?.ok)
    installedPID = undefined
    await assert.rejects(stat(installed), { code: 'ENOENT' })
    await assert.rejects(stat(join(temporary, '.iagent-browser', 'installation')), { code: 'ENOENT' })
    await assert.rejects(stat(join(data, 'device.lock')), { code: 'ENOENT' })
    if (mac) {
      await assert.rejects(stat(join(temporary, 'Library', 'LaunchAgents', 'dev.iagent.agent.plist')), { code: 'ENOENT' })
    }
    assert.deepEqual(await readFile(join(data, 'device.key')), identity)
    assert.deepEqual(await readFile(join(sessions, history)), sessionBytes)

    const reinstalled = await installCommand(updateCommand)
    assert.equal(reinstalled.code, 0, reinstalled.output)
    installedPID = Number(await readFile(join(installed, 'agent.pid'), 'utf8'))
    const [activeRelease] = (await readFile(currentPath, 'utf8')).split('\n')
    await rm(join(activeRelease, 'agent'))
    const purged = await installCommand(config.uninstallCommands.command + ' --purge')
    assert.equal(purged.code, 0, purged.output)
    assert.match(purged.output, /已删除本机绑定和会话数据/)
    await until(async () => !(await fetch(runningPort).catch(() => null))?.ok)
    installedPID = undefined
    await assert.rejects(stat(data), { code: 'ENOENT' })
    assert.ok((await stat(projectPath)).isDirectory())
  }
})

test('Pi 首次回复前持久化用户消息，两个设备重试同一发送只生成一次', { timeout: 25000 }, async (t) => {
  const { createInterface } = await import('node:readline')
  const { randomUUID } = await import('node:crypto')
  const root = await mkdtemp(join(tmpdir(), 'iagent-pi-replay-'))
  const upstream = fixture()
  upstream.server.listen(0, '127.0.0.1')
  await once(upstream.server, 'listening')
  const url = `http://127.0.0.1:${upstream.server.address().port}`
  const chat = randomUUID(),
    turn = randomUUID()
  const args = { chat, turn, text: '一条消息', model: 'model-two', group: 3, key: 'sk-fixture-only' }
  let child, pipe
  async function start() {
    child = spawn(process.execPath, [resolve('runtime/pi.mjs'), root, url], {
      stdio: ['pipe', 'pipe', 'inherit'],
    })
    const lines = createInterface({ input: child.stdout })
    const pending = new Map()
    let ready
    const started = new Promise((r) => {
      ready = r
    })
    lines.on('line', (line) => {
      const v = JSON.parse(line)
      if (v.event === 'ready') ready()
      if (v.id && pending.has(v.id)) {
        pending.get(v.id)(v)
        pending.delete(v.id)
      }
    })
    pipe = (op, body) =>
      new Promise((resolve, reject) => {
        const id = randomUUID()
        pending.set(id, (v) => (v.error ? reject(new Error(v.error)) : resolve(v.value)))
        child.stdin.write(JSON.stringify({ id, op, ...body }) + '\n')
      })
    await started
  }
  async function stop() {
    if (child && child.exitCode === null && child.signalCode === null) {
      const done = once(child, 'exit')
      child.stdin.end()
      await done
    }
  }
  t.after(async () => {
    await stop()
    upstream.server.closeAllConnections()
    upstream.server.close()
    await rm(root, { recursive: true, force: true, maxRetries: 8, retryDelay: 200 })
  })
  await start()
  await Promise.all([pipe('send', args), pipe('send', args)])
  assert.equal((await pipe('history', { chat })).busy, true)
  const session = SessionManager.findById(root, chat, join(root, 'sessions'))
  assert.ok(session)
  assert.equal(
    SessionManager.open(session)
      .getBranch()
      .filter((e) => e.type === 'message' && e.message.role === 'user').length,
    1,
  )
  await assert.rejects(pipe('send', { ...args, turn: randomUUID(), text: '并发写入' }), /正在此会话/)
  await until(async () => !(await pipe('history', { chat })).busy)
  await stop()
  await start()
  await pipe('send', args)
  await assert.rejects(pipe('send', { ...args, text: '重复标识' }), /其他消息/)
  assert.equal(upstream.calls.length, 1)
  const project = 'b'.repeat(32)
  await pipe('send', { ...args, turn: randomUUID(), text: '继续旧对话', project, workdir: root })
  await until(async () => !(await pipe('history', { chat })).busy)
  const recovered = await pipe('history', { chat })
  assert.equal(recovered.project, project)
  assert.equal(recovered.messages.filter((m) => m.role === 'user').length, 2)
  assert.ok(upstream.calls.at(-1).tools.some((t) => t.name === 'run_command'))
  await assert.rejects(
    pipe('send', { ...args, turn: randomUUID(), project: 'c'.repeat(32), workdir: root }),
    /其他项目/,
  )
})
