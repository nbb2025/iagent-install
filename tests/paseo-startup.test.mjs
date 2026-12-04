import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { test } from 'node:test'

test('Paseo starts and serves requests without launching the built-in plugin compiler', { timeout: 70000 }, async t => {
  // Paseo catches plugin failures and its fatal log level hides them. Observe
  // compiler launches directly so a suppressed error cannot pass the test.
  const preload = 'data:text/javascript,' + encodeURIComponent(`
    import childProcess from 'node:child_process'
    import { syncBuiltinESMExports } from 'node:module'
    const fork = childProcess.fork
    childProcess.fork = function (entry, ...args) {
      if (String(entry).endsWith('compiler-worker.js')) process.stderr.write('Paseo launched the plugin compiler\\n')
      return fork.call(this, entry, ...args)
    }
    syncBuiltinESMExports()
  `)
  const root = await mkdtemp(join(tmpdir(), 'iagent-paseo-startup-'))
  const child = spawn(process.execPath, ['--import', preload, 'runtime/paseo.mjs', root, 'http://127.0.0.1:1'])
  const closed = once(child, 'close')
  t.after(async () => {
    child.kill()
    try {
      await closed
    } finally {
      await rm(root, { recursive: true, force: true })
    }
  })

  let stderr = ''
  child.stderr.setEncoding('utf8').on('data', chunk => { stderr += chunk })
  const phases = []
  let response
  const stdout = createInterface({ input: child.stdout })
  for await (const line of stdout) {
    const event = JSON.parse(line)
    if (event.event === 'startup') phases.push(event.value)
    if (event.event === 'ready') child.stdin.write(JSON.stringify({ id: 'list', op: 'list' }) + '\n')
    if (event.id === 'list') {
      response = event
      child.stdin.end()
    }
  }
  const [code] = await closed
  assert.equal(code, 0, stderr)
  assert.doesNotMatch(stderr, /launched the plugin compiler|Failed to start built-in plugin|esbuild/i)
  assert.deepEqual(phases, ['imports', 'bridge.setup', 'daemon.create', 'daemon.start', 'driver.connect', 'sessions.recover'])
  assert.deepEqual(response, { id: 'list', value: [] })
})
