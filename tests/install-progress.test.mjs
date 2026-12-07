import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { once } from 'node:events'
import { mkdir, mkdtemp, readFile, realpath, rm, stat, symlink, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { delimiter, join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

const windows = process.platform === 'win32'
const powershell = process.env.IAGENT_TEST_POWERSHELL || (windows && 'powershell.exe')
const installer = name => fileURLToPath(new URL('../install/' + name, import.meta.url))
const checksum = 'a'.repeat(64)
const arch = process.arch === 'arm64' ? 'arm64' : 'amd64'

async function fixture(t, binary) {
  const home = await mkdtemp(join(tmpdir(), 'iagent-install-progress-'))
  const server = createServer((req, res) => {
    if (req.url === '/install/sha256.txt') {
      res.end(`${checksum}  ${binary}\n${checksum}  pi-runtime.tar.gz\n`)
    } else if (req.url === '/install/' + binary) {
      res.setHeader('Content-Length', 256_000)
      res.end(Buffer.alloc(256_000))
    } else {
      res.writeHead(404).end()
    }
  }).listen(0, '127.0.0.1')
  await once(server, 'listening')
  t.after(async () => {
    await new Promise(resolve => server.close(resolve))
    await rm(home, { recursive: true, force: true })
  })
  const site = 'http://127.0.0.1:' + server.address().port
  const env = { ...process.env, HOME: home, XDG_DATA_HOME: home, USERPROFILE: home, LOCALAPPDATA: home, IAGENT_UPDATE: '1' }
  return { home, site, env }
}

function run(file, args, env, { cwd, input } = {}) {
  return new Promise(resolve => {
    const child = execFile(file, args, { cwd, env, timeout: 15000 }, (error, stdout, stderr) => resolve({ error, output: stdout + stderr }))
    if (input !== undefined) child.stdin.end(input)
  })
}

function terminal(file, args, env) {
  // BSD script needs a terminal of its own. Give only stderr a PTY so this
  // also checks that redirected stdout does not suppress the curl meter.
  const pty = `import errno, os, pty, subprocess, sys
master, slave = pty.openpty()
child = subprocess.Popen(sys.argv[1:], stderr=slave)
os.close(slave)
try:
    while True:
        data = os.read(master, 8192)
        if not data:
            break
        sys.stderr.buffer.write(data)
except OSError as error:
    if error.errno != errno.EIO:
        raise
finally:
    os.close(master)
sys.exit(child.wait())`
  return run('python3', ['-c', pty, file, ...args], env)
}

test('Unix installer shows stage names in pipes and a real curl meter in a terminal', { skip: windows }, async t => {
  const { site, env } = await fixture(t, `agent-${process.platform}-${arch}`)
  const args = [installer('install.sh'), site]
  const piped = await run('sh', args, env)
  assert.ok(piped.error, piped.output)
  assert.match(piped.output, /\[1\/6\] 获取版本清单[\s\S]+\[2\/6\] 准备 Agent 主程序[\s\S]+安装包校验失败/)
  assert.doesNotMatch(piped.output, /[\r\x1b]|100\.0%|\[3\/6\]/)

  const interactive = await terminal('sh', args, env)
  assert.ok(interactive.error, interactive.output)
  assert.match(interactive.output, /#+\s+100\.0%/)
  assert.match(interactive.output, /安装包校验失败/)
  assert.doesNotMatch(interactive.output, /\[3\/6\]/)
})

test('Unix installer selects a compatible Node.js by explicit path', { skip: windows }, async t => {
  const os = process.platform
  const nodeArch = process.arch === 'arm64' ? 'arm64' : 'x64'
  const nodeDist = `node-v24.21.0-${os}-${nodeArch}`
  const script = installer('install.sh')
  const scriptSource = await readFile(script, 'utf8')
  const pin = scriptSource.match(new RegExp(`${os}-${nodeArch}\\) node_sha=([0-9a-f]{64})`))?.[1]
  assert.ok(pin, 'portable Node checksum for the test platform')
  const fakeNode = (version, exitCode) => `#!/bin/sh
case "$1" in
  -e) exit ${exitCode} ;;
  -p) printf '%s\\n' "$0" ;;
  --version) printf '%s\\n' '${version}' ;;
  *) exit 1 ;;
esac
`

  for (const scenario of [
    { name: 'downloads with Node 22.14.0 on PATH', download: true },
    { name: 'replaces an incomplete portable directory', download: true, leftover: true },
    { name: 'reuses a compatible portable binary first', portable: true, system: true },
    { name: 'falls back to a compatible system binary', leftover: true, system: true },
  ]) {
    await t.test(scenario.name, async t => {
      const home = await mkdtemp(join(tmpdir(), 'iagent-node-selection-'))
      t.after(() => rm(home, { recursive: true, force: true }))
      const base = join(home, 'iagent-browser')
      const bin = join(home, 'fixture bin')
      const nodeDir = join(base, nodeDist)
      const portable = join(nodeDir, 'bin', 'node')
      const release = join(base, 'releases', `${checksum}-${checksum}`)
      await mkdir(bin)
      await mkdir(release, { recursive: true })
      await writeFile(join(bin, 'node'), scenario.system ? fakeNode('v22.19.0', 0) : fakeNode('v22.14.0', 1), { mode: 0o755 })
      if (scenario.leftover) await mkdir(nodeDir)
      if (scenario.portable) {
        await mkdir(join(nodeDir, 'bin'), { recursive: true })
        await writeFile(portable, fakeNode('v24.21.0', 0), { mode: 0o755 })
      }
      if (scenario.download) {
        const archiveBin = join(home, nodeDist, 'bin')
        await mkdir(archiveBin, { recursive: true })
        await writeFile(join(archiveBin, 'node'), fakeNode('v24.21.0', 0), { mode: 0o755 })
        const archive = await run('/usr/bin/tar', ['-czf', join(home, 'node.tgz'), '-C', home, nodeDist], process.env)
        assert.equal(archive.error, null, archive.output)
      }
      await writeFile(join(home, 'manifest'), `${checksum}  agent-${os}-${arch}\n${checksum}  pi-runtime.tar.gz\n`)
      await writeFile(join(bin, 'curl'), `#!/bin/sh
if [ "$1" = -fsI ]; then exit 1; fi
while [ "$1" != -o ]; do
  case "$1" in
    */sha256.txt) source="$HOME/manifest" ;;
    */${nodeDist}.tar.gz) source="$HOME/node.tgz" ;;
  esac
  shift
done
cp "${'$'}{source:?unexpected download}" "$2"
`, { mode: 0o755 })
      // Keep the upstream pin in the production script and substitute the digest only for the fixture archive.
      await writeFile(join(bin, 'sha256sum'), `#!/bin/sh
case "$1" in
  */node.tgz) printf '%s  %s\\n' '${pin}' "$1" ;;
  *) exit 1 ;;
esac
`, { mode: 0o755 })
      await writeFile(join(release, 'agent'), `#!/bin/sh
test "$1" = setup || exit 1
shift
while [ "$#" -ge 2 ]; do
  if [ "$1" = -node ]; then
    printf '%s\\n' "$2" > "$HOME/selected-node"
    exit 0
  fi
  shift 2
done
exit 1
`, { mode: 0o755 })
      for (const command of ['dscacheutil', 'launchctl', 'loginctl', 'systemctl']) {
        await writeFile(join(bin, command), '#!/bin/sh\nexit 1\n', { mode: 0o755 })
      }
      const env = { HOME: home, XDG_DATA_HOME: home, XDG_CONFIG_HOME: join(home, 'config'),
        PATH: bin + ':/usr/bin:/bin', IAGENT_UPDATE: '1' }
      const installed = await run('/bin/sh', [script, 'http://127.0.0.1'], env)
      assert.equal(installed.error, null, installed.output)
      const expected = scenario.download || scenario.portable ? portable : join(bin, 'node')
      const selected = (await readFile(join(home, 'selected-node'), 'utf8')).trimEnd()
      assert.equal(selected, expected)
      const version = await run(selected, ['--version'], env)
      assert.equal(version.error, null, version.output)
      assert.equal(version.output.trim(), expected === portable ? 'v24.21.0' : 'v22.19.0')
      assert.equal(installed.output.includes('正在解压便携版 Node.js'), Boolean(scenario.download))
    })
  }
})

test('PowerShell reports stages, fails checksum validation, and confines the meter to the console', { skip: !powershell }, async t => {
  const { home, site, env } = await fixture(t, `agent-windows-${arch}.exe`)
  if (!windows) {
    const bin = join(home, 'bin')
    await mkdir(bin)
    await symlink('/usr/bin/curl', join(bin, 'curl.exe'))
    env.PATH = bin + delimiter + env.PATH
    env.PROCESSOR_ARCHITECTURE = arch === 'arm64' ? 'ARM64' : 'AMD64'
  }
  const args = ['-NoProfile', '-NonInteractive', '-File', installer('install.ps1'), '-Site', site, '-Update']
  const piped = await run(powershell, args, env)
  assert.ok(piped.error, piped.output)
  assert.match(piped.output, /\[1\/6\] Fetching the release manifest[\s\S]+\[2\/6\] Preparing the iAgent executable[\s\S]+Package checksum mismatch/)
  assert.doesNotMatch(piped.output, /100\.0%|\[3\/6\]/)
  if (!windows) {
    const interactive = await terminal(powershell, args, env)
    assert.match(interactive.output, /#+\s+100\.0%/)
    assert.match(interactive.output, /Package checksum mismatch/)
  }
})

test('Unix Codex installer accepts the workbench command and a key on stdin', { skip: windows }, async t => {
  const { createHash } = await import('node:crypto')
  const root = await realpath(await mkdtemp(join(tmpdir(), 'iagent-codex-install-')))
  const home = join(root, 'home')
  const workspace = join(root, 'project with spaces')
  await Promise.all([mkdir(home), mkdir(workspace)])
  const asset = `agent-${process.platform}-${arch}`
  const agent = `#!/bin/sh
set -eu
case "$2" in
  stop) printf '%s\\n' "$4" >"$HOME/stopped-data" ;;
  enroll) [ "$(cat "$HOME/stopped-data")" = "$4" ]; printf '%s\\n' "$@"; IFS= read -r key; printf '%s\\n' "$key" ;;
  run) [ -z "\${IAGENT_BIND_KEY:-}" ]; printf 'started\\n'; sleep 2 ;;
  status) grep -qx started "$4/codex-device.log" && printf '%s\\n' '{"state":"ready","socket":"fixture"}' ;;
  *) exit 1 ;;
esac
`
  const hash = createHash('sha256').update(agent).digest('hex')
  const downloads = []
  let corrupt = false
  const server = createServer((req, res) => {
    if (req.url === '/site-api/coding/sha256.txt') res.end(`${hash}  ${asset}\n`)
    else if (req.url === `/install/${asset}`) {
      downloads.push(req.url)
      res.writeHead(200, { 'Content-Type': 'text/html' }).end('<html>Workbench</html>')
    } else if (req.url === `/cnb/${asset}`) {
      downloads.push(req.url)
      res.end(corrupt ? 'mismatched binary' : agent)
    } else res.writeHead(404).end()
  }).listen(0, '127.0.0.1')
  t.after(async () => {
    await new Promise(resolve => server.close(resolve))
    await rm(root, { recursive: true, force: true })
  })
  await once(server, 'listening')
  const site = 'http://127.0.0.1:' + server.address().port
  const args = [installer('codex-install.sh'), site]
  const env = { ...process.env, HOME: home, XDG_CACHE_HOME: join(root, 'cache'), XDG_CONFIG_HOME: home, XDG_DATA_HOME: home, IAGENT_CNB_BASE: `${site}/cnb/` }
  const defaultData = process.platform === 'darwin' ? join(home, 'Library', 'Application Support', 'iAgent Codex') : join(home, 'iAgent Codex')

  const generated = await run('sh', args, { ...env, IAGENT_CODING_CONTROL: '1', IAGENT_BIND_KEY: 'iac_fixture' }, { cwd: home })
  assert.deepEqual(downloads.splice(0), [`/cnb/${asset}`])
  const customData = join(root, 'custom data')
  const piped = await run('sh', [...args, workspace, customData], {
    ...env, XDG_CACHE_HOME: join(root, 'fallback-cache'), IAGENT_CODING_CONTROL: '', IAGENT_BIND_KEY: ''
  }, { cwd: home, input: 'iac_pipe\n' })
  assert.deepEqual(downloads, [`/install/${asset}`, `/cnb/${asset}`])
  for (const [result, data, key, workspaceArgs] of [[generated, defaultData, 'iac_fixture', []], [piped, customData, 'iac_pipe', ['--workspace', workspace]]]) {
    assert.equal(result.error, null, result.output)
    assert.deepEqual(result.output.trim().split('\n'), [
      'codex', 'enroll', '--data', data, '--server', site, ...workspaceArgs, '--key-stdin', key, '{"state":"ready","socket":"fixture"}'
    ])
    assert.equal((await stat(data)).mode & 0o777, 0o700)
  }
  corrupt = true
  const rejected = await run('sh', [...args, '', defaultData], {
    ...env, XDG_CACHE_HOME: join(root, 'corrupt-cache'), IAGENT_CODING_CONTROL: '1', IAGENT_BIND_KEY: 'iac_fixture'
  }, { cwd: home })
  assert.ok(rejected.error, rejected.output)
  assert.match(rejected.output, /checksum mismatch/)
  assert.equal((await readFile(join(home, 'stopped-data'), 'utf8')).trim(), customData)
})

test('PowerShell Codex installer accepts the workbench command and piped keys', { skip: !powershell }, async t => {
  const home = await realpath(await mkdtemp(join(tmpdir(), 'iagent-codex-install-ps-')))
  t.after(() => rm(home, { recursive: true, force: true }))
  const workspace = join(home, 'project with spaces')
  await mkdir(workspace)
  const script = join(home, 'verify.ps1')
  await writeFile(script, String.raw`
$ErrorActionPreference = 'Stop'
Set-Location -LiteralPath $env:USERPROFILE
$cache = Join-Path $env:LOCALAPPDATA 'iAgent\codex-cache'
$payload = Join-Path $env:LOCALAPPDATA 'fixture'
Set-Content -LiteralPath $payload -Value 'fixture'
$checksum = (Get-FileHash -LiteralPath $payload).Hash.ToLowerInvariant()
$binary = Join-Path $cache "$checksum.exe"
$asset = 'agent-windows-arm64.exe'
$manifestUrl = 'https://ai.iagent.dev/site-api/coding/sha256.txt'
$siteUrl = "https://ai.iagent.dev/install/$asset"
$env:IAGENT_CNB_BASE = 'https://mirror.example/release/'
$cnbUrl = "https://mirror.example/release/$asset"
$downloads = [System.Collections.Generic.List[string]]::new()
$calls = [System.Collections.Generic.List[string]]::new()
function curl.exe {
  $downloads.Add($args[1])
  switch ($args[1]) {
    $manifestUrl { Set-Content -LiteralPath $args[3] -Value "$checksum  $asset" }
    $siteUrl { Set-Content -LiteralPath $args[3] -Value '<html>Workbench</html>' }
    $cnbUrl { Copy-Item -LiteralPath $payload -Destination $args[3] }
    default { throw "Unexpected download: $args" }
  }
  $global:LASTEXITCODE = 0
}
function Invoke-CodexFixture {
  $global:LASTEXITCODE = 0
  $calls.Add($args[1])
  if ($args[1] -eq 'enroll') {
    if ($args[5] -ne 'https://ai.iagent.dev' -or $args[-1] -ne '--key-stdin') {
      throw "Unexpected enrollment arguments: $args"
    }
    if ($expectedWorkspace) {
      if ($args[6] -ne '--workspace' -or $args[7] -ne $expectedWorkspace) { throw "Unexpected workspace arguments: $args" }
    } elseif ($args.Count -ne 7) { throw "Unexpected workspace arguments: $args" }
    @($input) -join ''
  } elseif ($args[1] -eq 'status') { '{"state":"ready","socket":"fixture"}' }
}
function Start-Process { $calls.Add('run'); [PSCustomObject]@{ HasExited = $false } }
Set-Alias -Name $binary -Value Invoke-CodexFixture
& $env:IAGENT_TEST_INSTALLER -Site 'https://ai.iagent.dev' -ControlPlane -BindKey 'iac_fixture'
if (($downloads -join ' ') -ne "$manifestUrl $cnbUrl") { throw "Unexpected control plane downloads: $downloads" }
Remove-Item -LiteralPath $binary
$downloads.Clear()
$expectedWorkspace = $env:IAGENT_TEST_PROJECT
'iac_', 'pipe' | & $env:IAGENT_TEST_INSTALLER -Server 'https://ai.iagent.dev/' -Workspace $expectedWorkspace -BindKey ''
if (($downloads -join ' ') -ne "$manifestUrl $siteUrl $cnbUrl") { throw "Unexpected fallback downloads: $downloads" }
if (($calls -join ' ') -ne 'stop enroll run status stop enroll run status') { throw "Unexpected handoff order: $calls" }
`)
  const env = {
    ...process.env, USERPROFILE: home, APPDATA: home, LOCALAPPDATA: home,
    PROCESSOR_ARCHITECTURE: 'ARM64', PROCESSOR_ARCHITEW6432: '',
    IAGENT_TEST_PROJECT: workspace, IAGENT_TEST_INSTALLER: installer('codex-install.ps1')
  }
  const result = await run(powershell, ['-NoProfile', '-NonInteractive', '-File', script], env)
  assert.equal(result.error, null, result.output)
  assert.deepEqual(result.output.trim().split(/\r?\n/), ['iac_fixture', '{"state":"ready","socket":"fixture"}', 'iac_pipe', '{"state":"ready","socket":"fixture"}'])
})

test('Unix installer uses CNB mirror without falling back to workbench on mismatch', { skip: windows }, async t => {
  const { createHash } = await import('node:crypto')
  const home = await mkdtemp(join(tmpdir(), 'iagent-install-cnb-'))
  const binary = `agent-${process.platform}-${arch}`
  const goodPayload = Buffer.from('verified-workbench-binary')
  const goodHash = createHash('sha256').update(goodPayload).digest('hex')
  const badCnbPayload = Buffer.from('mismatched-cnb-binary')
  let cnbHits = 0
  let siteHits = 0
  const cnbServer = createServer((req, res) => {
    cnbHits++
    if (req.url === '/' + binary) {
      res.end(badCnbPayload)
    } else {
      res.writeHead(404).end()
    }
  }).listen(0, '127.0.0.1')
  const siteServer = createServer((req, res) => {
    if (req.url === '/site-api/coding/sha256.txt') {
      res.end(`${goodHash}  ${binary}\n${checksum}  pi-runtime.tar.gz\n`)
    } else if (req.url === '/install/' + binary) {
      siteHits++
      res.end(goodPayload)
    } else {
      res.writeHead(404).end()
    }
  }).listen(0, '127.0.0.1')
  await Promise.all([once(cnbServer, 'listening'), once(siteServer, 'listening')])
  t.after(async () => {
    await Promise.all([
      new Promise(resolve => cnbServer.close(resolve)),
      new Promise(resolve => siteServer.close(resolve))
    ])
    await rm(home, { recursive: true, force: true })
  })
  const cnbBase = 'http://127.0.0.1:' + cnbServer.address().port
  const site = 'http://127.0.0.1:' + siteServer.address().port
  const controlEnv = {
    ...process.env, HOME: home, XDG_DATA_HOME: home, IAGENT_UPDATE: '1', IAGENT_CODING_CONTROL: '1',
    IAGENT_CNB_BASE: '', IAGENT_INSTALL_SOURCE: ''
  }
  const siteResult = await run('sh', [installer('install.sh'), site], controlEnv)
  assert.ok(siteResult.error, siteResult.output)
  assert.equal(cnbHits, 0)
  assert.equal(siteHits, 1)

  const cnbEnv = { ...controlEnv, IAGENT_CNB_BASE: cnbBase }
  const cnbResult = await run('sh', [installer('install.sh'), site], cnbEnv)
  assert.ok(cnbResult.error, cnbResult.output)
  assert.equal(cnbHits, 1)
  assert.equal(siteHits, 1)
  assert.match(cnbResult.output, /安装包校验失败/)
  assert.doesNotMatch(cnbResult.output, /回退下载/)

  const forcedSite = await run('sh', [installer('install.sh'), site], { ...cnbEnv, IAGENT_INSTALL_SOURCE: 'site' })
  assert.ok(forcedSite.error, forcedSite.output)
  assert.equal(cnbHits, 1)
  assert.equal(siteHits, 2)
})

test('Unix installer lets the user choose to stop an existing conflicting Agent', { skip: windows }, async t => {
  const { createHash } = await import('node:crypto')
  const { chmod, writeFile } = await import('node:fs/promises')
  const { spawn } = await import('node:child_process')
  const home = await mkdtemp(join(tmpdir(), 'iagent-install-replace-'))
  const binary = `agent-${process.platform}-${arch}`
  // Mock installer binary acting both as setup and fake running old agent.
  const scriptBin = join(home, 'mock-agent.sh')
  const marker = join(home, 'agent.running')
  const agentPayload = Buffer.from(`#!/bin/sh
if [ "\${1:-}" = "setup" ]; then
  if [ "\${2:-}" = "-install-root" ] && [ "\${4:-}" = "-stage-runtime" ]; then
    part=
    prev=
    for a in "$@"; do
      if [ "$prev" = "-stage-runtime" ]; then part=$a; fi
      if [ "$prev" = "-staging-dir" ]; then sdir=$a; fi
      prev=$a
    done
    : > "$sdir/release/.$part.sha256"
    exit 0
  fi
  if [ -f "${marker}" ]; then
    echo "本机已有 iAgent Agent 在运行，无法从当前配置确认实例。请使用原系统账号和安装位置" >&2
    exit 1
  fi
  echo "SETUP_SUCCEEDED" >&2
  exit 0
fi
exit 0
`)
  await writeFile(scriptBin, agentPayload)
  await chmod(scriptBin, 0o755)
  const agentHash = createHash('sha256').update(agentPayload).digest('hex')
  const fakeNodeDir = join(home, 'node-bin')
  await mkdir(fakeNodeDir)
  await writeFile(join(fakeNodeDir, 'node'), `#!/bin/sh
if [ "\${1:-}" = "-p" ]; then echo "${join(fakeNodeDir, 'node')}"; exit 0; fi
exit 0
`)
  await chmod(join(fakeNodeDir, 'node'), 0o755)

  // Put fake old running agent at a matching .../iagent-browser/releases/old/agent path
  const oldReleaseDir = join(home, 'iagent-browser', 'releases', 'old')
  await mkdir(oldReleaseDir, { recursive: true })
  const oldAgentBin = join(oldReleaseDir, 'agent')
  await writeFile(oldAgentBin, `#!/bin/sh
trap 'rm -f "${marker}"; exit 0' TERM
: > "${marker}"
while true; do sleep 1; done
`)
  await chmod(oldAgentBin, 0o755)
  const runtimeTgz = join(home, 'runtime.tgz')
  // Create a valid empty gzipped tar for pi-runtime.tar.gz
  await new Promise((resolve, reject) => {
    execFile('tar', ['-czf', runtimeTgz, '-C', fakeNodeDir, 'node'], err => err ? reject(err) : resolve())
  })
  const { readFileSync } = await import('node:fs')
  const runtimeBytes = readFileSync(runtimeTgz)
  const runtimeHash = createHash('sha256').update(runtimeBytes).digest('hex')

  const server = createServer((req, res) => {
    if (req.url === '/install/sha256.txt') {
      res.end(`${agentHash}  ${binary}\n${runtimeHash}  pi-runtime.tar.gz\n`)
    } else if (req.url === '/install/' + binary) {
      res.end(agentPayload)
    } else if (req.url === '/install/pi-runtime.tar.gz') {
      res.end(runtimeBytes)
    } else {
      res.writeHead(404).end()
    }
  }).listen(0, '127.0.0.1')
  await once(server, 'listening')

  const child = spawn(oldAgentBin, [], { stdio: 'ignore' })
  t.after(async () => {
    try { child.kill('SIGKILL') } catch {}
    await new Promise(resolve => server.close(resolve))
    await rm(home, { recursive: true, force: true })
  })
  for (let i = 0; i < 30; i++) {
    try { readFileSync(marker); break } catch {}
    await new Promise(r => setTimeout(r, 50))
  }

  const site = 'http://127.0.0.1:' + server.address().port
  await writeFile(join(fakeNodeDir, 'ps'), '#!/bin/sh\n/bin/ps "$@" | awk \'$1 == ENVIRON["QA_AGENT_PID"]\'\n', { mode: 0o755 })
  const env = { ...process.env, HOME: home, XDG_DATA_HOME: home, PATH: fakeNodeDir + delimiter + process.env.PATH, IAGENT_UPDATE: '1', IAGENT_INSTALL_SOURCE: 'site', QA_AGENT_PID: String(child.pid) }
  const nonInteractive = await run('sh', [installer('install.sh'), site], env)
  assert.ok(nonInteractive.error, nonInteractive.output)
  assert.match(nonInteractive.output, /IAGENT_REPLACE=1/)

  const replaced = await run('sh', [installer('install.sh'), site], { ...env, IAGENT_REPLACE: '1' })
  assert.equal(replaced.error, null, replaced.output)
  assert.match(replaced.output, /SETUP_SUCCEEDED/)
  assert.match(replaced.output, /iAgent 安装或更新完成/)
})

test('Linux takeover resolves the service owner by UID and stops its supervisor before the Agent', { skip: windows }, async t => {
  const { spawn } = await import('node:child_process')
  const { readFile, writeFile } = await import('node:fs/promises')
  const home = await mkdtemp(join(tmpdir(), 'iagent-takeover-'))
  const profile = join(home, '.iagent-browser')
  const release = join(home, 'releases', 'old')
  const bin = join(home, 'bin')
  const order = join(home, 'order')
  const events = join(home, 'events')
  await Promise.all([profile, release, bin].map(dir => mkdir(dir, { recursive: true })))
  const agent = join(release, 'agent')
  const supervisor = join(profile, 'service-linux')
  await writeFile(agent, '#!/bin/sh\ntrap \'printf "agent\\n" >> "$QA_ORDER"; exit 0\' TERM\nwhile :; do sleep 1; done\n', { mode: 0o755 })
  await writeFile(supervisor, '#!/bin/sh\ntrap \'printf "supervisor\\n" >> "$QA_ORDER"; exit 0\' TERM\nwhile :; do sleep 1; done\n', { mode: 0o755 })
  const env = { ...process.env, HOME: home, QA_ORDER: order, QA_EVENTS: events, PATH: bin + delimiter + process.env.PATH }
  const children = [agent, supervisor].map(file => spawn(file, [], { stdio: 'ignore', env }))
  t.after(async () => {
    for (const child of children) child.kill('SIGKILL')
    await rm(home, { recursive: true, force: true })
  })
  const mocks = {
    id: 'case "$*" in -u) printf "0\\n";; "-nu 1234") printf "iagent-device\\n";; *) exit 1;; esac',
    ps: '/bin/ps "$@" | awk \'$1 == ENVIRON["QA_AGENT"] || $1 == ENVIRON["QA_SERVICE"] { $2 = 1234; print }\'',
    systemctl: 'printf "systemctl %s\\n" "$*" >> "$QA_EVENTS"; exit 1',
    runuser: 'printf "runuser %s\\n" "$*" >> "$QA_EVENTS"; case "$4" in env) exit 1;; esac',
    installer: 'test "$3" = "$HOME" && test "$4" = -check-idle && test "$(cat "$QA_ORDER")" = "$(printf "supervisor\\nagent")"',
  }
  for (const [name, script] of Object.entries(mocks)) {
    await writeFile(join(bin, name), '#!/bin/sh\n' + script + '\n', { mode: 0o755 })
  }
  const install = await readFile(installer('install.sh'), 'utf8')
  const functions = install.slice(install.indexOf('find_running_agents()'), install.indexOf('\nif ! run_setup'))
  const script = functions + '\nos=linux; base=$HOME; installer=installer\nstop_running_agents "$(find_running_agents)"'
  const result = await run('sh', ['-ec', script], {
    ...env, QA_AGENT: String(children[0].pid), QA_SERVICE: String(children[1].pid),
  })
  assert.equal(result.error, null, result.output)
  assert.equal(await readFile(order, 'utf8'), 'supervisor\nagent\n')
  const actions = await readFile(events, 'utf8')
  assert.match(actions, /--machine=iagent-device@\.host disable --now iagent-agent\.service/)
  assert.match(actions, /runuser -u iagent-device -- env XDG_RUNTIME_DIR=\/run\/user\/1234 DBUS_SESSION_BUS_ADDRESS=unix:path=\/run\/user\/1234\/bus/)
  assert.match(actions, /runuser -u iagent-device -- sh -c/)
})

test('Relay upgrade preserves enrollment and rolls back on restart failure; partial enrollment can be removed', { skip: windows }, async t => {
  const { createHash } = await import('node:crypto')
  const home = await mkdtemp(join(tmpdir(), 'iagent-relay-install-'))
  t.after(() => rm(home, { recursive: true, force: true }))
  const state = join(home, 'state', '17881')
  const config = join(home, 'config', 'instances', '17881')
  const mockbin = join(home, 'mocks')
  const binary = join(home, 'relay')
  await Promise.all([state, config, mockbin, join(home, 'units')].map(dir => mkdir(dir, { recursive: true })))
  await writeFile(join(home, 'config', 'created-uid'), '1234\n')
  await writeFile(join(config, 'service'), 'https://control.example 17881\n')
  await writeFile(join(state, 'relay.id'), 'existing-relay')
  await writeFile(binary, 'previous')
  await writeFile(join(home, 'download'), 'new')
  const hash = createHash('sha256').update('new').digest('hex')
  await writeFile(join(home, 'sha256.txt'), hash + '  agent-linux-amd64\n')
  const mocks = {
    id: 'if [ "$#" -eq 1 ]; then echo 0; else echo 1234; fi',
    uname: 'if [ "$1" = -s ]; then echo Linux; else echo x86_64; fi',
    getent: ':', flock: ':', ss: ':', useradd: 'exit 1', userdel: ':', runuser: 'exit 1',
    install: 'if [ "$1" = -d ]; then for dir do :; done; mkdir -p "$dir"; else exec /usr/bin/install "$@"; fi',
    curl: 'while [ "$#" -gt 0 ]; do case "$1" in -o) shift; dest=$1;; https://*) src=$1;; esac; shift; done\n' +
      'case "$src" in */sha256.txt) cp "$HOME/sha256.txt" "$dest";; *) cp "$HOME/download" "$dest";; esac',
    sha256sum: 'read -r hash file\nnode -e \'const [hash,file]=process.argv.slice(1); const data=require("node:fs").readFileSync(file); process.exitCode=+ (require("node:crypto").createHash("sha256").update(data).digest("hex")!==hash)\' "$hash" "$file"',
    systemctl: `case "$1" in
      is-active) test "\${QA_LOAD:-active}" = active;;
      restart) test "\${QA_FAIL_RESTART:-0}" = 0 || test "$(cat "$HOME/relay")" = previous;;
      disable) exit 1;;
      show) if [ "$#" -gt 2 ]; then printf '%s\\n' "\${QA_LOAD:-loaded}"; fi;;
    esac`,
  }
  for (const [file, body] of Object.entries(mocks)) await writeFile(join(mockbin, file), '#!/bin/sh\n' + body + '\n', { mode: 0o755 })
  const scripts = {}
  for (const name of ['relay-install.sh', 'relay-uninstall.sh']) {
    const source = await readFile(installer(name), 'utf8')
    scripts[name] = join(home, name)
    await writeFile(scripts[name], source
      .replace('/var/lib/iagent-relay', join(home, 'state'))
      .replace('/etc/iagent-relay', join(home, 'config'))
      .replaceAll('/etc/systemd/system', join(home, 'units'))
      .replace('/usr/local/bin/iagent-relay', binary)
      .replace('/run/lock/iagent-relay-install.lock', join(home, 'fixture.lock')))
  }
  const env = { ...process.env, HOME: home, PATH: mockbin + delimiter + process.env.PATH, IAGENT_RELAY_KEY: 'iar_' + 'a'.repeat(43) }
  const args = [scripts['relay-install.sh'], 'https://control.example', '17881']
  const failed = await run('sh', args, { ...env, QA_FAIL_RESTART: '1' })
  assert.match(failed.output, /Relay upgrade failed/)
  assert.equal(await readFile(binary, 'utf8'), 'previous')

  const upgraded = await run('sh', args, env)
  assert.equal(upgraded.error, null, upgraded.output)
  assert.equal(await readFile(binary, 'utf8'), 'new')
  assert.equal(await readFile(join(state, 'relay.id'), 'utf8'), 'existing-relay')

  const remove = [scripts['relay-uninstall.sh'], 'existing-relay', '17881']
  const stillLoaded = await run('sh', remove, { ...env, QA_LOAD: 'loaded' })
  assert.match(stillLoaded.output, /Could not stop/)
  await stat(state)
  const missing = await run('sh', remove, { ...env, QA_LOAD: 'not-found' })
  assert.equal(missing.error, null, missing.output)
  await assert.rejects(stat(state), { code: 'ENOENT' })
})

test('standalone Relay update checks the artifact, restarts active units and preserves enrollment', { skip: windows }, async t => {
  const { createHash } = await import('node:crypto')
  const root = await mkdtemp(join(tmpdir(), 'iagent-relay-update-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const mockbin = join(root, 'mocks')
  const binary = join(root, 'relay')
  const state = join(root, 'state')
  const config = join(root, 'config')
  await Promise.all([mockbin, state, config].map(dir => mkdir(dir)))
  const enrollment = new Map([
    [join(state, 'relay.id'), 'existing-relay'], [join(state, 'relay.token'), 'fixture-token'],
    [join(state, 'relay.pem'), 'fixture-tls'], [join(config, 'service'), 'https://control.example 17881'],
  ])
  await Promise.all([...enrollment].map(([file, data]) => writeFile(file, data)))
  await writeFile(binary, 'previous')
  const hash = createHash('sha256').update('verified').digest('hex')
  await writeFile(join(root, 'sha256.txt'), hash + '  agent-linux-amd64\n' + hash + '  agent-linux-arm64\n')
  const activeUnits = ['iagent-relay.service', 'iagent-relay@17881.service']
  const mocks = {
    id: 'echo 0', uname: 'if [ "$1" = -s ]; then echo Linux; else echo "${RELAY_UPDATE_ARCH:-x86_64}"; fi',
    flock: ':', sleep: ':',
    curl: `while [ "$#" -gt 0 ]; do case "$1" in -o) shift; dest=$1;; https://*) src=$1;; esac; shift; done
printf '%s\n' "$src" >> "$RELAY_UPDATE_FIXTURE/urls"
case "$src" in */sha256.txt) cp "$RELAY_UPDATE_FIXTURE/sha256.txt" "$dest";; *) cp "$RELAY_UPDATE_FIXTURE/download" "$dest";; esac`,
    sha256sum: `read -r hash file
node -e 'const [hash,file]=process.argv.slice(1); const data=require("node:fs").readFileSync(file); process.exitCode=+(require("node:crypto").createHash("sha256").update(data).digest("hex")!==hash)' "$hash" "$file"`,
    systemctl: `case "$1" in
      list-units) printf '%s loaded active running\n' ${activeUnits.join(' ')} iagent-relay-extra.service ;;
      show) if [ "$2" = --property=MainPID ]; then
        case "$4" in iagent-relay.service) echo 101 ;; iagent-relay@17881.service) echo 102 ;; esac
      fi ;;
      restart) printf 'restart %s\n' "$2" >> "$RELAY_UPDATE_FIXTURE/actions" ;;
      is-active)
        printf 'is-active %s\n' "$3" >> "$RELAY_UPDATE_FIXTURE/actions"
        [ "$RELAY_UPDATE_INACTIVE_UNIT" != "$3" ] || [ "$(cat "$RELAY_UPDATE_FIXTURE/relay")" = previous ] ;;
      *) exit 1 ;;
    esac`,
    readlink: `if [ "$1" = /proc/102/exe ] && [ "$RELAY_UPDATE_STALE" = 1 ]; then
      printf '%s (deleted)\n' "$RELAY_UPDATE_FIXTURE/relay"
    else
      printf '%s\n' "$RELAY_UPDATE_FIXTURE/relay"
    fi`,
  }
  for (const [name, body] of Object.entries(mocks)) {
    await writeFile(join(mockbin, name), '#!/bin/sh\n' + body + '\n', { mode: 0o755 })
  }
  const script = join(root, 'relay-update.sh')
  await writeFile(script, (await readFile(installer('relay-update.sh'), 'utf8'))
    .replaceAll('/var/lib/iagent-relay', state)
    .replaceAll('/etc/iagent-relay', config)
    .replace('/usr/local/bin/iagent-relay', binary)
    .replace('/run/lock/iagent-relay-install.lock', join(root, 'relay.lock')))
  const env = { ...process.env, RELAY_UPDATE_FIXTURE: root, PATH: mockbin + delimiter + process.env.PATH,
    IAGENT_INSTALL_SOURCE: '', IAGENT_CNB_BASE: '' }
  delete env.IAGENT_RELAY_KEY
  async function update(site, extraEnv) {
    await writeFile(join(root, 'actions'), '')
    await writeFile(join(root, 'urls'), '')
    const result = await run('sh', site ? [script, site] : [script], { ...env, ...extraEnv })
    const actions = (await readFile(join(root, 'actions'), 'utf8')).trim().split('\n').filter(Boolean)
    const urls = (await readFile(join(root, 'urls'), 'utf8')).trim().split('\n')
    return { ...result, actions, urls }
  }
  const staging = 'https://control.example'
  const restarted = [...activeUnits.map(unit => 'restart ' + unit), ...activeUnits.map(unit => 'is-active ' + unit)]
  await writeFile(join(root, 'download'), 'tampered')
  const tampered = await update(staging)
  assert.ok(tampered.error)
  assert.match(tampered.output, /Checksum verification failed/)
  assert.deepEqual(tampered.actions, [])
  assert.equal(await readFile(binary, 'utf8'), 'previous')

  await writeFile(join(root, 'download'), 'verified')
  const upgraded = await update(staging)
  assert.equal(upgraded.error, null, upgraded.output)
  assert.deepEqual(upgraded.urls, [staging + '/site-api/coding/sha256.txt', staging + '/install/agent-linux-amd64'])
  assert.deepEqual(upgraded.actions, restarted)
  assert.equal(await readFile(binary, 'utf8'), 'verified')
  assert.equal((await stat(binary)).mode & 0o777, 0o755)

  const current = await update()
  assert.equal(current.error, null, current.output)
  assert.match(current.output, /already up to date/)
  assert.deepEqual(current.actions, [])
  assert.equal(current.urls[1], 'https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download/agent-linux-amd64')

  const stale = await update(staging, { RELAY_UPDATE_STALE: '1', RELAY_UPDATE_ARCH: 'aarch64',
    IAGENT_CNB_BASE: 'https://mirror.example/release/' })
  assert.equal(stale.error, null, stale.output)
  assert.deepEqual(stale.actions, restarted)
  assert.equal(stale.urls[1], 'https://mirror.example/release/agent-linux-arm64')

  await writeFile(binary, 'previous')
  const inactive = await update(undefined, { RELAY_UPDATE_INACTIVE_UNIT: activeUnits[1],
    IAGENT_INSTALL_SOURCE: 'site', IAGENT_CNB_BASE: 'https://mirror.example/release' })
  assert.ok(inactive.error)
  assert.match(inactive.output, /previous binary and active services were restored/)
  assert.deepEqual(inactive.actions, [...restarted, ...restarted])
  assert.equal(inactive.urls[1], 'https://ai.iagent.dev/install/agent-linux-amd64')
  assert.equal(await readFile(binary, 'utf8'), 'previous')
  for (const [file, data] of enrollment) assert.equal(await readFile(file, 'utf8'), data)
})
