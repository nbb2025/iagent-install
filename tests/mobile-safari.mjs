// Run on macOS with Xcode, an installed iPhone runtime and the shared mobile fixture prerequisites.
import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { once } from 'node:events'
import { cp, readFile, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { fileURLToPath } from 'node:url'
import { promisify } from 'node:util'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const exec = promisify(execFile)
const simctl = (...args) => exec('xcrun', ['simctl', ...args])
const assets = fileURLToPath(new URL('./fixtures/ios/', import.meta.url))
const requested = process.argv[2]
const { runtimes } = JSON.parse((await simctl('list', 'runtimes', '-j')).stdout)
const supported = runtimes.filter(r => r.isAvailable && /^com\.apple\.CoreSimulator\.SimRuntime\.iOS-[\d-]+$/.test(r.identifier))
const runtime = requested ? supported.find(r => r.identifier === requested || r.version === requested)
  : supported.sort((a, b) => b.version.localeCompare(a.version, 'en', { numeric: true }))[0]
assert.ok(runtime, 'Install an iOS Simulator runtime in Xcode or select an available iOS version')
const phones = runtime.supportedDeviceTypes.filter(d => d.name.startsWith('iPhone'))
const phone = phones.find(d => d.name === 'iPhone 17') || phones[0]
assert.ok(phone, 'Selected runtime has no supported iPhone')

await withMobileWorkbench(async ({ site, dist, workspace, deviceName, user, token, restartAgent, root }) => {
  const run = randomUUID()
  const events = new Map()
  let prepareBackground = false
  const server = createServer(async (req, res) => {
    if (req.url !== '/' + run || req.headers.origin !== site) { res.writeHead(403).end(); return }
    res.setHeader('Access-Control-Allow-Origin', site)
    res.setHeader('Cache-Control', 'no-store')
    if (req.method === 'GET') { res.end(JSON.stringify({ prepareBackground })); return }
    if (req.method !== 'POST') { res.writeHead(405).end(); return }
    try {
      const chunks = []
      for await (const chunk of req) chunks.push(chunk)
      const { event, data } = JSON.parse(Buffer.concat(chunks).toString())
      events.set(event, data)
      res.end('ok')
    } catch { res.writeHead(400).end() }
  }).listen(0, '127.0.0.1')
  await once(server, 'listening')
  async function event(name) {
    const deadline = Date.now() + 150000
    do {
      if (events.has('error')) throw new Error(events.get('error'))
      if (events.has(name)) return events.get(name)
      await sleep(150)
    } while (Date.now() < deadline)
    throw new Error('Safari did not report ' + name + ' (observed: ' + [...events.keys()].join(', ') + ')')
  }
  let id
  try {
    const config = { site, run, deviceName, user, token, callback: 'http://127.0.0.1:' + server.address().port + '/' + run }
    const markup = '<script>window.__mobileSafariFixture=' + JSON.stringify(config).replaceAll('<', '\\u003c') +
      '</script><script src="/mobile-safari-qa.js"></script>'
    const index = join(dist, 'index.html')
    const html = await readFile(index, 'utf8')
    assert.ok(html.includes('<head>'))
    await writeFile(index, html.replace('<head>', '<head>' + markup))
    const project = join(root, 'SafariTap.xcodeproj')
    await Promise.all([
      cp(join(assets, 'safari-workspace.js'), join(dist, 'mobile-safari-qa.js')),
      cp(join(assets, 'SafariTap.swift'), join(root, 'SafariTap.swift')),
      cp(join(assets, 'SafariTap.xcodeproj'), project, { recursive: true }),
    ])
    id = (await simctl('create', 'iAgent Safari QA ' + run, phone.identifier, runtime.identifier)).stdout.trim()
    async function xcode(action, ...extra) {
      try {
        await exec('xcodebuild', [action, ...extra, '-project', project, '-scheme', 'SafariTap',
          '-derivedDataPath', join(root, 'xcode'), '-destination', 'platform=iOS Simulator,id=' + id,
          '-parallel-testing-enabled', 'NO'], { maxBuffer: 4 * 1024 * 1024 })
      } catch (error) {
        const assertions = String(error.stdout).split('\n').filter(line => /error:|XCTAssert/.test(line))
        if (assertions.length) throw new Error(assertions.join('\n'))
        throw error
      }
    }
    await simctl('boot', id)
    await Promise.all([simctl('bootstatus', id, '-b'), xcode('build-for-testing')])
    await simctl('launch', id, 'com.apple.mobilesafari')
    await simctl('openurl', id, site + '/app/coding?qa=' + run)
    await event('composerReady')
    await xcode('test-without-building', '-only-testing:SafariTap/SafariTap/testSendWithSoftwareKeyboard')
    const marker = join(workspace, 'approved-command.txt')
    await assert.rejects(readFile(marker), { code: 'ENOENT' })
    await xcode('test-without-building', '-only-testing:SafariTap/SafariTap/testApproveFromSafari')
    await simctl('launch', id, 'com.apple.mobilesafari')
    await event('readyForBackground')
    assert.equal((await readFile(marker, 'utf8')).trim(), 'IAGENT_COMMAND_RESULT')
    prepareBackground = true
    await event('armed')
    await simctl('launch', id, 'com.apple.Preferences')
    await restartAgent()
    await simctl('launch', id, 'com.apple.mobilesafari')
    const { clientWidth, route, userAgent } = await event('verified')
    assert.match(route, /同机回环|局域网直连|外网直连|云中继/)
    assert.ok(clientWidth > 0)
    console.log(phone.name + ', iOS ' + runtime.version + ': Safari software-keyboard send, approval, agent restart, foreground, reload and draft passed',
      JSON.stringify({ clientWidth, route, userAgent }))
  } finally {
    try {
      if (id) {
        try { await simctl('shutdown', id) } finally { await simctl('delete', id) }
      }
    } finally {
      server.closeAllConnections()
      await new Promise(done => server.close(done))
    }
  }
})
