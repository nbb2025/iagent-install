import assert from 'node:assert/strict'
import { execFile, spawn } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { createReadStream, existsSync } from 'node:fs'
import { once } from 'node:events'
import { mkdir, mkdtemp, readdir, readFile, rm, stat } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'
import { test } from 'node:test'
import { fixture } from './fixtures/responses-upstream.mjs'

const run = promisify(execFile)

test('runtime packages match the release manifest and partition the compatible full archive', async t => {
  const downloads = 'bin/downloads'
  const manifest = await readFile(join(downloads, 'sha256.txt'), 'utf8').catch(error => {
    if (error.code !== 'ENOENT') throw error
  })
  if (!manifest?.includes('runtime-code.tar.gz')) return t.skip('run npm run build:paseo first')
  const tarVersion = await run(process.platform === 'darwin' ? 'gtar' : 'tar', ['--version']).catch(() => ({stdout: ''}))
  const reproducible = tarVersion.stdout.includes('GNU tar')
  const names = ['pi-runtime.tar.gz', 'runtime-code.tar.gz', 'runtime-deps.tar.gz']
  const binaries = ['darwin', 'linux', 'windows'].flatMap(os =>
    ['arm64', 'amd64'].map(arch => `agent-${os}-${arch}${os === 'windows' ? '.exe' : ''}`))
  const entries = manifest.trimEnd().split('\n')
  const hashes = new Map(entries.map(line => {
    assert.match(line, /^[a-f0-9]{64}  [a-z0-9.-]+$/)
    return line.split('  ').reverse()
  }))
  assert.equal(entries.length, hashes.size)
  const companions = ['darwin', 'windows'].flatMap(os => ['arm64', 'amd64']
    .map(arch => `computer-${os}-${arch}${os === 'windows' ? '.exe' : ''}`))
    .filter(file => existsSync(join('bin/computer', file)))
  assert.deepEqual([...hashes.keys()].sort(), [...names, ...binaries, ...companions].sort())
  await Promise.all([...hashes].map(async ([name, expected]) => {
    const hash = createHash('sha256')
    let first = true
    for await (const chunk of createReadStream(join(downloads, name))) {
      if (first && reproducible && names.includes(name)) assert.equal(chunk.readUInt32LE(4), 0, name + ' gzip timestamp')
      first = false
      hash.update(chunk)
    }
    assert.equal(hash.digest('hex'), expected, name)
  }))
  const { version: packageVersion } = JSON.parse(await readFile('package.json', 'utf8'))
  const version = 'v' + (process.env.IAGENT_RELEASE_VERSION || packageVersion).replace(/^v/, '')
  const notes = JSON.parse(await readFile('install/release-notes.json', 'utf8'))
  const release = await readFile(join(downloads, 'release.json'), 'utf8')
  assert.equal(release, JSON.stringify({ version, notes }) + '\n')
  const lists = await Promise.all(names.map(async name => {
    const {stdout} = await run('tar', ['-tzf',join(downloads, name)], {maxBuffer:16*1024*1024})
    return stdout.trimEnd().split('\n')
  }))
  const [full, code, deps] = lists
  assert.ok(code.every(name => name.startsWith('runtime/')))
  assert.ok(deps.every(name => name.startsWith('node_modules/')))
  for (const file of ['paseo.mjs', 'image-generation.mjs', 'computer-use.mjs', 'builtin-skills.mjs']) {
    assert.ok(code.includes('runtime/' + file), file)
  }
  assert.ok(deps.includes('node_modules/@earendil-works/pi-ai/dist/providers/all.js'))
  assert.deepEqual([...code,...deps].sort(),full.sort())
  if (code.includes('runtime/engine')) {
    assert.ok(full.filter(name => !name.endsWith('/')).length < 500, 'too many loose files')
    assert.ok((await stat(join(downloads, names[0]))).size < 15_000_000, 'runtime package exceeds 15 MB')
    assert.ok(!full.some(name => /(?:^|\/)(?:sherpa-onnx[^/]*|quickjs-wasi|node-pty|doom\.wasm|@aws-sdk)(?:\/|$)/.test(name)))
    const {stdout} = await run('tar', ['-xOzf',join(downloads,names[1]),'runtime/engine'])
    assert.equal(stdout.trim(),'paseo')
  }
})

for (const [layout, archives] of [
  ['full', ['pi-runtime.tar.gz']],
  ['split', ['runtime-code.tar.gz', 'runtime-deps.tar.gz']],
]) {
  test(`the ${layout} Paseo release starts and persists a reply in isolation`, { timeout: 70000 }, async t => {
    const downloads = resolve('bin/downloads')
    const manifest = await readFile(join(downloads, 'sha256.txt'), 'utf8').catch(error => {
      if (error.code !== 'ENOENT') throw error
    })
    if (!manifest?.includes('runtime-code.tar.gz')) return t.skip('run npm run build:paseo first')
    const { stdout: paths } = await run('tar', ['-tzf', join(downloads, archives[0])], { maxBuffer: 16 * 1024 * 1024 })
    if (!paths.split(/\r?\n/).includes('runtime/engine')) return t.skip('requires the Paseo release')

    const root = await mkdtemp(join(tmpdir(), 'iagent-release-test-'))
    const workdir = join(root, 'workspace')
    const { server, calls, catalog } = fixture()
    let child, closed
    t.after(async () => {
      if (child?.exitCode === null && child.signalCode === null) child.kill()
      await closed
      if (server.listening) {
        server.closeAllConnections()
        await new Promise(done => server.close(done))
      }
      await rm(root, { recursive: true, force: true })
    })
    for (const archive of archives) await run('tar', ['-xzf', join(downloads, archive), '-C', root])
    await mkdir(workdir)
    server.listen(0, '127.0.0.1')
    await once(server, 'listening')
    const api = 'http://127.0.0.1:' + server.address().port
    const env = { ...process.env, NODE_DISABLE_COMPILE_CACHE: '1' }
    delete env.NODE_PATH
    delete env.NODE_OPTIONS
    const start = performance.now()
    child = spawn(process.execPath, [join(root, 'runtime/paseo.mjs'), join(root, 'data'), api], { cwd: workdir, env })
    closed = once(child, 'close')
    let stderr = ''
    child.stderr.setEncoding('utf8').on('data', chunk => { stderr = (stderr + chunk).slice(-8000) })
    const lines = createInterface({ input: child.stdout })[Symbol.asyncIterator]()
    async function readUntil(matches) {
      for (;;) {
        const { value, done } = await lines.next()
        assert.ok(!done, 'Paseo stopped before replying\n' + stderr)
        const message = JSON.parse(value)
        if (matches(message)) return message
      }
    }
    await readUntil(message => message.event === 'ready')
    t.diagnostic(`Cold start to ready: ${Math.round(performance.now() - start)} ms`)
    async function rpc(op, args = {}) {
      const id = randomUUID()
      child.stdin.write(JSON.stringify({ id, op, ...args }) + '\n')
      const result = await readUntil(message => message.id === id)
      assert.equal(result.error, undefined, stderr)
      return result.value
    }
    assert.deepEqual(await rpc('list'), [])
    const chat = randomUUID()
    const model = catalog.models[0]
    const text = 'Verify a turn from the installed runtime'
    await rpc('send', { chat, turn: randomUUID(), text, model: model.id, group: model.group_id,
      modelInfo: model, project: '', workdir, key: 'sk-fixture-only' })
    const deadline = Date.now() + 30000
    let history
    do {
      history = await rpc('history', { chat })
      if (!history.busy) break
      await sleep(100)
    } while (Date.now() < deadline)
    assert.equal(history.busy, false)
    assert.equal(calls.length, 1, JSON.stringify(history.messages) + stderr)
    assert.ok(history.messages.some(message => message.text === text), JSON.stringify(history.messages))
    assert.ok(history.messages.some(message => message.text === '测试回复 1 已经写入本地'), JSON.stringify(history.messages))
    assert.ok((await rpc('list')).some(session => session.id === chat))
    const sessions = join(root, 'data/paseo/pi/sessions')
    const files = (await readdir(sessions)).filter(file => file.endsWith('.jsonl'))
    assert.equal(files.length, 1)
    assert.match(await readFile(join(sessions, files[0]), 'utf8'), /测试回复 1 已经写入本地/)
    child.stdin.end()
    assert.equal((await closed)[0], 0, stderr)
  })
}
