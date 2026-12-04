import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createHash } from 'node:crypto'
import { createReadStream } from 'node:fs'
import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { promisify } from 'node:util'
import { test } from 'node:test'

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
  const hashes = new Map(manifest.trim().split('\n').map(line => line.trim().split(/\s+/).reverse()))
  const lists = await Promise.all(names.map(async name => {
    const file = join(downloads, name)
    const hash = createHash('sha256')
    let first = true
    for await (const chunk of createReadStream(file)) {
      if (first && reproducible) assert.equal(chunk.readUInt32LE(4), 0, name + ' gzip timestamp')
      first = false
      hash.update(chunk)
    }
    assert.equal(hash.digest('hex'), hashes.get(name), name)
    const {stdout} = await run('tar', ['-tzf',file], {maxBuffer:16*1024*1024})
    return stdout.trimEnd().split('\n')
  }))
  const [full, code, deps] = lists
  assert.ok(code.every(name => name.startsWith('runtime/')))
  assert.ok(deps.every(name => name.startsWith('node_modules/')))
  assert.ok(code.includes('runtime/paseo.mjs'))
  assert.ok(deps.includes('node_modules/@earendil-works/pi-ai/dist/providers/all.js'))
  assert.deepEqual([...code,...deps].sort(),full.sort())
  if (code.includes('runtime/engine')) {
    const {stdout} = await run('tar', ['-xOzf',join(downloads,names[1]),'runtime/engine'])
    assert.equal(stdout.trim(),'paseo')
  }
})
