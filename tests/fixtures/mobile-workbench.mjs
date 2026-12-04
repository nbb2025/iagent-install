import assert from 'node:assert/strict'
import { execFile, spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { createSocket } from 'node:dgram'
import { once } from 'node:events'
import { access, cp, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { createServer } from 'node:net'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { fileURLToPath } from 'node:url'
import { promisify } from 'node:util'
import { fixture, other } from './responses-upstream.mjs'

const exec = promisify(execFile)
const repo = fileURLToPath(new URL('../../', import.meta.url))
const frontend = resolve(process.env.IAGENT_FRONTEND_DIR || join(repo, '../ai-iagent-dev-frontend'))

// Keep all reservations open until their port numbers have been selected.
async function loopbackPorts(count) {
  const listeners = []
  try {
    for (let i = 0; i < count; i++) {
      const server = createServer().listen(0, '127.0.0.1')
      listeners.push(server)
      await once(server, 'listening')
    }
    return listeners.map(server => server.address().port)
  } finally {
    await Promise.all(listeners.map(s => new Promise(done => s.close(done))))
  }
}

async function loopbackLockPorts(count) {
  const sockets = []
  try {
    for (let i = 0; i < count; i++) {
      const socket = createSocket('udp4')
      sockets.push(socket)
      socket.bind(0, '127.0.0.1')
      await once(socket, 'listening')
    }
    return sockets.map(socket => socket.address().port)
  } finally {
    for (const socket of sockets) socket.close()
  }
}

async function waitFor(probe, description) {
  const end = Date.now() + 45000
  do {
    if (await probe().catch(() => false)) return
    await sleep(200)
  } while (Date.now() < end)
  throw new Error('Timed out waiting for ' + description)
}

async function start(binary, args, env, cwd = repo) {
  const child = spawn(binary, args, { cwd, env: { ...process.env, ...env }, stdio: 'ignore' })
  await once(child, 'spawn')
  return child
}
async function stop(child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return
  const exit = once(child, 'exit')
  child.kill('SIGTERM')
  const force = setTimeout(() => child.kill('SIGKILL'), 10000)
  try { await exit } finally { clearTimeout(force) }
}

// A private site with the checkout's frontend, real Go hub and Paseo/Pi daemon.
// Only the account and Responses provider are test doubles. Each run gets a
// private database, static tree and one installation and workspace per device.
export async function withMobileWorkbench(run, { deferEnrollment = false, deviceNames = ['Mobile QA'], response } = {}) {
  assert.ok(deviceNames.length && new Set(deviceNames).size === deviceNames.length, 'use at least one device and give each device a unique name')
  const sourceDist = process.env.IAGENT_FRONTEND_DIST || join(frontend, 'dist')
  await access(join(sourceDist, 'index.html'))
  const root = await mkdtemp(join(tmpdir(), 'iagent-mobile-workbench-'))
  const dist = join(root, 'dist')
  const packagedRuntime = process.env.IAGENT_TEST_RUNTIME_ARCHIVE
  const entry = join(packagedRuntime ? root : repo, 'runtime/paseo.mjs')
  const suffix = process.platform === 'win32' ? '.exe' : ''
  const devices = deviceNames.map((deviceName, index) => {
    const partition = index ? '-' + (index + 1) : ''
    return {
      deviceName, workspace: join(root, 'workspace' + partition), data: join(root, 'data' + partition),
      binary: join(root, 'agent' + partition + suffix), process: undefined,
    }
  })
  const siteBin = join(root, 'site' + suffix)
  const { server: upstream, catalog, calls } = fixture({ response })
  const user = other, token = 'guest-token'
  const headers = { Authorization: 'Bearer ' + token }
  const dbPass = randomUUID()
  let web, main, database
  try {
    await Promise.all([cp(sourceDist, dist, { recursive: true }), ...devices.map(device => mkdir(device.workspace))])
    if (packagedRuntime) await exec('tar', ['-xzf', resolve(packagedRuntime), '-C', root])
    const [hubPort, sitePort, ...localPorts] = await loopbackPorts(2 + devices.length)
    const [setupPort, ...instancePorts] = await loopbackLockPorts(1 + devices.length)
    const hub = 'http://127.0.0.1:' + hubPort, site = 'http://127.0.0.1:' + sitePort
    await Promise.all([
      ...devices.map(({ binary }, index) => exec('go', [
        'build', '-ldflags=-X main.agentInstanceAddress=127.0.0.1:' + instancePorts[index] +
          ' -X main.agentSetupAddress=127.0.0.1:' + setupPort, '-o', binary, '.',
      ], { cwd: repo })),
      exec('go', ['build', '-o', siteBin, './server'], { cwd: frontend }),
    ])
    upstream.listen(0, '127.0.0.1')
    await once(upstream, 'listening')
    const api = 'http://127.0.0.1:' + upstream.address().port
    database = (await exec('docker', ['run', '-d', '--rm', '-e', 'POSTGRES_PASSWORD=' + dbPass,
      '-e', 'POSTGRES_DB=mobile', '-p', '127.0.0.1::5432', 'postgres:17-alpine'])).stdout.trim()
    await waitFor(async () => (await exec('docker', ['exec', database, 'pg_isready', '-U', 'postgres', '-d', 'mobile'])).stdout.includes('accepting'), 'test PostgreSQL')
    const pgAddress = (await exec('docker', ['port', database, '5432/tcp'])).stdout.trim()
    web = await start(devices[0].binary, ['web', '-listen', '127.0.0.1:' + hubPort, '-web', hub, '-browser-origin', site,
      '-web-data', join(root, 'registry'), '-api', api, '-local-port', String(localPorts[0]), '-stun', 'stun:127.0.0.1:9'])
    await waitFor(async () => (await fetch(hub + '/api/config')).ok, 'device hub')
    main = await start(siteBin, [], { IAGENT_LISTEN: '127.0.0.1:' + sitePort, IAGENT_CODING_UPSTREAM: hub,
      IAGENT_STATIC_DIR: dist, IAGENT_DATABASE_URL: 'postgres://postgres:' + dbPass + '@' + pgAddress + '/mobile?sslmode=disable',
      MODEL_METADATA_URL: api + '/test-metadata', USD_CNY_RATE_URL: api + '/test-currency' })
    await waitFor(async () => (await fetch(site + '/healthz')).ok, 'frontend server')
    await exec('docker', ['exec', database, 'psql', '-U', 'postgres', '-d', 'mobile', '-v', 'ON_ERROR_STOP=1', '-c',
      `UPDATE settings SET value='${JSON.stringify(api)}' WHERE key='sub2api_base_url'`])
    const enrolledDevices = devices.map((device, index) => {
      const { binary, data, workspace, deviceName } = device
      const enrollDevice = async key => {
        assert.ok(key, 'installation command must contain a one-time bind key')
        const enrollment = spawn(binary, ['enroll', '-web', hub, '-data', data], { cwd: repo, stdio: ['pipe', 'ignore', 'ignore'] })
        const enrolled = once(enrollment, 'exit')
        enrollment.stdin.end(key + '\n')
        assert.equal((await enrolled)[0], 0, 'device enrollment failed for ' + deviceName)
        if (index > 0) {
          // Simulate separate machines on one host by assigning each Agent its own loopback listener.
          const path = join(data, 'device.json')
          const metadata = JSON.parse(await readFile(path, 'utf8'))
          const connection = JSON.parse(metadata.connection)
          connection.port = localPorts[index]
          metadata.connection = JSON.stringify(connection)
          await writeFile(path, JSON.stringify(metadata))
        }
      }
      const restartAgent = async () => {
        await stop(device.process)
        device.process = await start(binary, ['agent', '-web', hub, '-data', data, '-runtime', entry,
          '-workspace-root', workspace, '-name', deviceName], undefined, packagedRuntime ? root : repo)
        await waitFor(async () => (await (await fetch(site + '/site-api/coding/devices', { headers })).json()).some(d => d.name === deviceName && d.online !== false), 'online device ' + deviceName)
      }
      return { workspace, data, deviceName, enrollDevice, restartAgent, binary, localPort: localPorts[index] }
    })
    if (!deferEnrollment) {
      for (const { enrollDevice, restartAgent } of enrolledDevices) {
        const response = await fetch(site + '/site-api/coding/device-key', { method: 'POST', headers })
        assert.equal(response.status, 201)
        await enrollDevice(/IAGENT_BIND_KEY='([^']+)'/.exec((await response.json()).command)?.[1])
        await restartAgent()
      }
    }
    return await run({ site, hub, dist, ...enrolledDevices[0], user, token, root, catalog, calls, devices: enrolledDevices })
  } finally {
    await Promise.allSettled([...devices.map(device => stop(device.process)), stop(main), stop(web)])
    upstream.closeAllConnections()
    if (upstream.listening) await new Promise(done => upstream.close(done))
    try { if (database) await exec('docker', ['stop', '-t', '2', database]) }
    finally { await rm(root, { recursive: true, force: true }) }
  }
}
