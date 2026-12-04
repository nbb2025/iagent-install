import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createHash } from 'node:crypto'
import { once } from 'node:events'
import { mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { delimiter, join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { promisify } from 'node:util'

const run = promisify(execFile)
const windows = process.platform === 'win32'
const powershell = process.env.IAGENT_TEST_POWERSHELL || (windows && 'powershell.exe')
const sh = process.env.IAGENT_TEST_SH || '/bin/sh'
const scripts = name => fileURLToPath(new URL('../install/' + name, import.meta.url))
const shellSource = await readFile(scripts('install.sh'), 'utf8')
const psSource = await readFile(scripts('install.ps1'), 'utf8')
const mirrors = {
  tencent: 'https://mirrors.cloud.tencent.com/nodejs-release/v24.21.0',
  npmmirror: 'https://cdn.npmmirror.com/binaries/node/v24.21.0',
  upstream: 'https://nodejs.org/dist/v24.21.0',
}
const fixtureNode = 'verified Node.js fixture'
const digest = createHash('sha256').update(fixtureNode).digest('hex')

function section(source, start, end) {
  const from = source.indexOf(start)
  const to = source.indexOf(end, from + start.length)
  assert.ok(from >= 0 && to > from, `Missing installer section starting with ${start}`)
  return source.slice(from, to)
}

async function scratch(t) {
  const dir = await mkdtemp(join(tmpdir(), 'iagent-mirrors-'))
  t.after(() => rm(dir, { recursive: true, force: true }))
  return dir
}

const scenarios = [
  { name: 'fast upstream wins while Tencent and npmmirror are pending', winner: 'upstream',
    order: ['upstream', 'tencent', 'npmmirror'] },
  { name: 'npmmirror wins after Tencent returns 404', winner: 'npmmirror', rejected: 'tencent',
    order: ['npmmirror', 'tencent', 'upstream'] },
  { name: 'all three time out and downloads use the default order',
    order: ['tencent', 'npmmirror', 'upstream'] },
]

async function raceServer(t, block, target, scenario) {
  const probes = new Map()
  const canceled = new Set()
  const downloads = []
  let firstHead
  let firstGet
  const server = createServer((req, res) => {
    const [, mirror, ...path] = req.url.split('/')
    if (!Object.hasOwn(mirrors, mirror) || path.join('/') !== target) {
      res.writeHead(400).end()
      return
    }
    if (req.method === 'HEAD') {
      firstHead ??= performance.now()
      probes.set(mirror, res)
      res.on('close', () => {
        if (!res.writableEnded) canceled.add(mirror)
      })
      if (mirror === scenario.rejected) res.writeHead(404).end()
      // Reply only after all HEADs have arrived. Serial probes cannot win.
      if (probes.size === 3 && scenario.winner) probes.get(scenario.winner).end()
      return
    }
    firstGet ??= performance.now()
    downloads.push(mirror)
    if (downloads.length === 1) res.writeHead(404).end()
    else if (downloads.length === 2) res.end('wrong checksum')
    else res.end(fixtureNode)
  }).listen(0, '127.0.0.1')
  await once(server, 'listening')
  t.after(() => new Promise(resolve => {
    server.close(resolve)
    server.closeAllConnections()
  }))
  const origin = 'http://127.0.0.1:' + server.address().port
  for (const [mirror, url] of Object.entries(mirrors)) {
    assert.ok(block.includes(url))
    block = block.replaceAll(url, origin + '/' + mirror)
  }
  return {
    block,
    verify() {
      assert.deepEqual([...probes.keys()].sort(), Object.keys(mirrors).sort())
      assert.deepEqual(downloads, scenario.order)
      assert.deepEqual([...canceled].sort(), Object.keys(mirrors)
        .filter(mirror => mirror !== scenario.rejected && mirror !== scenario.winner).sort())
      const elapsed = Math.round(firstGet - firstHead)
      t.diagnostic(`${elapsed} ms from first HEAD to first download`)
      if (scenario.winner) assert.ok(elapsed < 2400, `A slow probe delayed downloads by ${elapsed} ms`)
      else assert.ok(elapsed >= 2700 && elapsed < 5000, `Timeout fallback took ${elapsed} ms`)
    },
  }
}

test('Unix installer parses under POSIX sh', { skip: windows }, async () => {
  await run(sh, ['-n', scripts('install.sh')])
})

test('PowerShell isolates silent HEAD probes from its error stream', () => {
  const probe = section(psSource, 'function Get-FastestNodeMirror', 'function StageRuntime')
  assert.match(probe, /-fsI -L --connect-timeout 2 --max-time 3 -o NUL/)
  assert.match(probe, /\[Diagnostics\.Process\]::new\(\)/)
  assert.match(probe, /UseShellExecute = \$false/)
  assert.match(probe, /CreateNoWindow = \$true/)
  assert.match(probe, /StandardOutput\.BaseStream\.CopyToAsync/)
  assert.match(probe, /StandardError\.BaseStream\.CopyToAsync/)
  assert.match(probe, /Process\.Kill\(\)/)
  assert.match(probe, /Process\.Dispose\(\)/)
})

test('Unix Node.js mirror race', { skip: windows }, async t => {
  const block = section(shellSource, '\n  node_mirrors=', '\n  printf \'%s\\n\' \'  正在解压')
  const functions = [
    section(shellSource, 'node_probe_pids=', "trap 'stop_node_probes"),
    section(shellSource, 'download() {', 'fetch() {'),
    section(shellSource, 'hash_file() {', 'verify() {'),
    section(shellSource, 'probe_node_mirror() {', '\nnode_path='),
  ].join('\n')
  for (const scenario of scenarios) {
    await t.test(scenario.name, async t => {
      const dir = await scratch(t)
      const nodeDist = `node-v24.21.0-${process.platform}-${process.arch === 'arm64' ? 'arm64' : 'x64'}`
      const race = await raceServer(t, block, nodeDist + '.tar.gz', scenario)
      const script = `set -eu
tmp=$PWD
node_dist=${nodeDist}
node_sha=${digest}
${functions}
${race.block}
`
      await run(sh, ['-c', script], { cwd: dir, env: { ...process.env, NO_PROXY: '127.0.0.1' }, timeout: 15000 })
      assert.equal(await readFile(join(dir, 'node.tgz'), 'utf8'), fixtureNode)
      race.verify()
    })
  }
})

test('PowerShell Node.js mirror race and native exit handling', { skip: !powershell }, async t => {
  const dir = await scratch(t)
  const testFile = join(dir, 'race.ps1')
  const blockFile = join(dir, 'mirrors.ps1')
  const warning = join(dir, 'stderr.cjs')
  await writeFile(warning, "process.stderr.write('native stderr fixture\\n')\nif (process.env.QA_BAD_NODE) process.exit(1)\n")
  const env = {
    ...process.env,
    NO_PROXY: '127.0.0.1',
    QA_INSTALLER: scripts('install.ps1'),
    QA_MIRRORS: blockFile,
    QA_NODE: process.execPath,
    NODE_OPTIONS: `--require="${warning}"`,
  }
  if (!windows) {
    await symlink('/usr/bin/curl', join(dir, 'curl.exe'))
    env.PATH = dir + delimiter + env.PATH
  }
  await writeFile(testFile, `
$ErrorActionPreference = 'Stop'
$tokens = $null
$parseErrors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($env:QA_INSTALLER, [ref]$tokens, [ref]$parseErrors)
if ($parseErrors) { throw ($parseErrors -join [Environment]::NewLine) }
foreach ($name in 'Invoke-CheckedNative', 'Download', 'Test-NodeVersion', 'Get-FastestNodeMirror') {
  $function = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name }, $true)
  . ([scriptblock]::Create($function.Extent.Text))
}
$env:QA_BAD_NODE = ''
if (-not (Test-NodeVersion $env:QA_NODE)) { throw 'A compatible Node.js was rejected after writing to stderr.' }
$env:QA_BAD_NODE = '1'
if (Test-NodeVersion $env:QA_NODE) { throw 'Node.js with a failing exit code was accepted.' }
Remove-Item Env:QA_BAD_NODE
if ($ErrorActionPreference -ne 'Stop') { throw 'Native execution changed the installer error preference.' }
$nodeArch = 'arm64'
$download = Join-Path $PWD 'node.exe'
$nodeSha = '${digest}'
& ([scriptblock]::Create([IO.File]::ReadAllText($env:QA_MIRRORS))) 2>&1 | Out-Null
`)
  const block = section(psSource, '    $nodeMirrors = @(', "    Write-Host '  Installing portable Node.js'")
  for (const scenario of scenarios) {
    await t.test(scenario.name, async t => {
      const race = await raceServer(t, block, 'win-arm64/node.exe', scenario)
      await writeFile(blockFile, race.block)
      await run(powershell, ['-NoProfile', '-NonInteractive', '-File', testFile], { cwd: dir, env, timeout: 15000 })
      assert.equal(await readFile(join(dir, 'node.exe'), 'utf8'), fixtureNode)
      race.verify()
    })
  }
})

const production = 'https://ai.iagent.dev'
const workbench = 'https://workbench.example'
const cnb = 'https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download'
const mirror = 'https://release.example'
const sourceCases = [
  { site: workbench, want: workbench + '/install' },
  { site: 'https://ai.iagent.dev.example', want: 'https://ai.iagent.dev.example/install' },
  { site: 'https://ai.iagent.dev:443@workbench.example', want: 'https://ai.iagent.dev:443@workbench.example/install' },
  { site: production, want: cnb },
  { site: workbench, source: 'cnb', want: cnb },
  { site: workbench, base: mirror + '/', want: mirror },
  { site: production, source: 'site', base: mirror, want: production + '/install' },
  { site: production, pin: 'pinned', want: production + '/install' },
]

test('Unix installer chooses the asset origin independently of control-plane mode', { skip: windows }, async () => {
  const source = section(shellSource, 'cnb_base=', 'case "$(uname -s)"')
  const fetch = section(shellSource, 'fetch() {', "printf '%s\\n' '[1/6]")
  const script = `set -eu
site=$1
pin=$2
control=1
tmp=.
download() {
  for arg in "$@"; do
    case "$arg" in https://*) printf '%s\\n' "$arg";; esac
  done
}
verify() { :; }
${source}
${fetch}
fetch_asset agent-darwin-arm64 binary sha
fetch_asset runtime-deps.tar.gz runtime sha
`
  for (const { site, source, base, pin, want } of sourceCases) {
    const { stdout } = await run(sh, ['-c', script, 'test', site, pin || ''], {
      env: { ...process.env, IAGENT_INSTALL_SOURCE: source || '', IAGENT_CNB_BASE: base || '' },
    })
    assert.deepEqual(stdout.trim().split('\n'), [want + '/agent-darwin-arm64', want + '/runtime-deps.tar.gz'])
  }
})

test('PowerShell installer chooses the asset origin independently of ControlPlane', { skip: !powershell }, async () => {
  const fetch = section(psSource, '$cnbBase =', 'function Verify(')
  const script = `$ErrorActionPreference = 'Stop'
$Site = $env:QA_SITE
$Pin = $env:QA_PIN
$ControlPlane = $true
function Download($url, $dest, $label, [switch]$Workbench, [switch]$FollowRedirect) { $url }
function Verify($file, $sha) {}
${fetch}
FetchAsset 'agent-windows-amd64.exe' 'binary' 'sha'
FetchAsset 'runtime-deps.tar.gz' 'runtime' 'sha'
`
  for (const { site, source, base, pin, want } of sourceCases) {
    const { stdout } = await run(powershell, ['-NoProfile', '-NonInteractive', '-Command', script], {
      env: { ...process.env, QA_SITE: site, QA_PIN: pin || '',
        IAGENT_INSTALL_SOURCE: source || '', IAGENT_CNB_BASE: base || '' },
    })
    assert.deepEqual(stdout.trim().split(/\r?\n/), [want + '/agent-windows-amd64.exe', want + '/runtime-deps.tar.gz'])
  }
})

test('Relay installer chooses the release origin for its workbench', { skip: windows }, async () => {
  const relaySource = await readFile(scripts('relay-install.sh'), 'utf8')
  const source = section(relaySource, 'base=$site/install', 'has_managed_install()')
  const script = `set -eu
site=$1
authority=${'$'}{site#https://}
${source}
printf '%s\\n' "${'$'}{base%/}"
`
  for (const { site, source, base, want } of sourceCases.filter(scenario => !scenario.pin && !scenario.site.includes('@'))) {
    const { stdout } = await run(sh, ['-c', script, 'test', site], {
      env: { ...process.env, IAGENT_INSTALL_SOURCE: source || '', IAGENT_CNB_BASE: base || '' },
    })
    assert.equal(stdout.trim(), want)
  }
})
