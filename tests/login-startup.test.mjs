import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { mkdtemp, mkdir, readFile, readdir, realpath, rm, stat, symlink, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { promisify } from 'node:util'

const run = promisify(execFile)
async function profile(t) {
  const dir = await mkdtemp(join(tmpdir(), 'iagent-logon-'))
  t.after(() => rm(dir, { recursive: true, force: true }))
  return dir
}

test('macOS installs a supervised login item and loads it in the current session', { skip: process.platform !== 'darwin' }, async t => {
  const home = await profile(t)
  const base = join(home, '装 & 运行')
  await mkdir(base)
  const install = await readFile(new URL('../install/install.sh', import.meta.url), 'utf8')
  const supervisor = install.slice(install.indexOf('write_agent_supervisor()'), install.indexOf('configure_macos_login()'))
  const login = install.match(/^configure_macos_login\(\) \{[\s\S]*?^\}/m)[0]
  const homeLookup = install.match(/^macos_login_home\(\) \{[\s\S]*?^\}/m)[0]
  const registration = [homeLookup, supervisor, login].join('\n')
  const bin = join(home, 'bin')
  const events = join(home, 'events')
  await mkdir(bin)
  await writeFile(join(bin, 'dscacheutil'), '#!/bin/sh\nprintf "dir: %s\\n" "$HOME"\n', { mode: 0o755 })
  await writeFile(join(bin, 'launchctl'), '#!/bin/sh\nprintf "%s\\n" "$1" >> "$QA_EVENTS"\ncase "$1" in print) test -e "$QA_EVENTS.loaded";; bootstrap) touch "$QA_EVENTS.loaded";; esac\n', { mode: 0o755 })
  const env = { ...process.env, HOME: home, base, tmp: home, PATH: bin + ':' + process.env.PATH, QA_EVENTS: events }
  await run('sh', ['-ec', registration + '\nconfigure_macos_login\nconfigure_macos_login'], { env })
  const dir = join(home, 'Library', 'LaunchAgents')
  assert.deepEqual(await readdir(dir), ['dev.iagent.agent.plist'])
  const path = join(dir, 'dev.iagent.agent.plist')
  const { stdout } = await run('/usr/bin/plutil', ['-convert', 'json', '-o', '-', path])
  const job = JSON.parse(stdout)
  assert.deepEqual(job.ProgramArguments, [join(home, '.iagent-browser', 'service-macos')])
  assert.equal(job.KeepAlive, true)
  assert.match(await readFile(job.ProgramArguments[0], 'utf8'), /while agent_alive/)
  assert.equal(await readFile(events, 'utf8'), 'bootout\nprint\nbootstrap\nprint\n')
  assert.equal(job.RunAtLoad, true)
  assert.equal(job.Label, 'dev.iagent.agent')
})

const powershell = process.env.IAGENT_TEST_POWERSHELL || (process.platform === 'win32' && 'powershell.exe')
test('Windows login registration is repeatable and launches the latest installed pointer', { skip: !powershell }, async t => {
  const home = await profile(t)
  const install = await readFile(new URL('../install/install.ps1', import.meta.url), 'utf8')
  const register = install.match(/^function Set-iAgentLoginStartup\([\s\S]*?^\}/m)[0]
  const testScript = join(home, 'register.ps1')
  await writeFile(testScript, "$ErrorActionPreference='Stop'\n" + register + '\nSet-iAgentLoginStartup $env:QA_STARTUP\nSet-iAgentLoginStartup $env:QA_STARTUP')
  const startup = join(home, 'Startup')
  await mkdir(startup)
  await writeFile(join(startup, 'iAgent.cmd'), 'old')
  const env = { ...process.env, QA_STARTUP: startup, USERPROFILE: home }
  await run(powershell, ['-NoProfile', '-NonInteractive', '-File', testScript], { env })
  assert.deepEqual(await readdir(startup), ['iAgent.cmd'])
  const entry = await readFile(join(startup, 'iAgent.cmd'), 'ascii')
  const command = entry.match(/-Command "([^"]+)"\r?\n/)[1]
  const installDir = join(home, '安装 & 运行')
  await mkdir(installDir)
  await mkdir(join(home, '.iagent-browser'))
  await writeFile(join(home, '.iagent-browser', 'installation'), installDir + '\n' + home + '\n')
  await writeFile(join(installDir, 'start.ps1'), 'Write-Output $env:IAGENT_START_DIR')
  const { stdout } = await run(powershell, ['-NoProfile', '-NonInteractive', '-Command', command], { env })
  assert.equal(stdout.trim(), installDir)
})

test('Windows uninstall removes only the iAgent Startup entry and can be repeated', { skip: !powershell }, async t => {
  const home = await profile(t)
  const uninstall = await readFile(new URL('../install/uninstall.ps1', import.meta.url), 'utf8')
  const functions = ['Get-iAgentItem', 'Remove-iAgentTree', 'Remove-iAgentFile', 'Remove-iAgentLoginStartup']
    .map(name => uninstall.match(new RegExp('^function ' + name + '\\([\\s\\S]*?^\\}', 'm'))[0]).join('\n')
  const testScript = join(home, 'remove.ps1')
  await writeFile(testScript, '\uFEFF$ErrorActionPreference = "Stop"\n' + functions +
    '\nRemove-iAgentLoginStartup $env:QA_STARTUP\nRemove-iAgentLoginStartup $env:QA_STARTUP')
  const startup = join(home, '用户 Startup')
  await mkdir(startup)
  await writeFile(join(startup, 'iAgent.cmd'), 'installed by iAgent')
  await writeFile(join(startup, 'another-app.cmd'), 'keep')
  await run(powershell, ['-NoProfile', '-NonInteractive', '-File', testScript], {
    env: { ...process.env, QA_STARTUP: startup },
  })
  assert.deepEqual(await readdir(startup), ['another-app.cmd'])
})

for (const platform of ['Darwin', 'Linux']) {
  test(platform + ' standalone uninstall handles a damaged Agent and a missing service manager', {
    skip: process.platform === 'win32',
  }, async t => {
    const home = await realpath(await profile(t))
    const bin = join(home, 'bin')
    const apps = join(home, '装 & 运行')
    const config = join(home, 'custom config')
    const root = join(apps, 'iagent-browser')
    const data = join(platform === 'Darwin' ? join(home, 'Library', 'Application Support') : config, 'iAgent Browser')
    const release = join(root, 'releases', 'release')
    const project = join(home, 'iAgent Projects', 'repo', 'file')
    const marker = join(home, '.iagent-browser', 'installation')
    const log = join(home, 'service.log')
    async function fixture(path, content, mode) {
      await mkdir(join(path, '..'), { recursive: true })
      await writeFile(path, content, { mode })
    }
    await fixture(join(bin, 'uname'), '#!/bin/sh\nprintf "%s\\n" ' + platform + '\n', 0o700)
    for (const service of ['launchctl', 'systemctl']) {
      await fixture(join(bin, service), '#!/bin/sh\nprintf "%s\\n" "$*" >> "$QA_SERVICE_LOG"\n' +
        '[ "$1" = list ]\n', 0o700)
    }
    await fixture(join(release, 'agent'), '#!/bin/sh\nexit 42\n', 0o700)
    await fixture(join(root, 'current'), release + '\n' + join(bin, 'node') + '\n')
    await fixture(join(root, 'start'), 'start')
    await fixture(join(root, '.stage-2147483647-fixture', 'tmp'), 'stale stage')
    await fixture(join(root, 'agent.pid'), String(process.pid))
    await fixture(join(data, 'device.key'), 'a'.repeat(32))
    await fixture(join(data, 'sessions', 'history.jsonl'), 'keep history')
    await fixture(join(data, 'device.lock'), 'stale lock')
    await fixture(marker, root + '\n' + data + '\n')
    await fixture(project, 'keep project')
    await symlink(join(project, '..'), join(root, 'node-linked-project'))
    const serviceFiles = platform === 'Darwin'
      ? [join(home, 'Library', 'LaunchAgents', 'dev.iagent.agent.plist')]
      : [
          join(config, 'systemd', 'user', 'iagent-agent.service'),
          join(config, 'systemd', 'user', 'default.target.wants', 'iagent-agent.service'),
          join(home, '.iagent-browser', 'service-linux'),
        ]
    for (const file of serviceFiles) await fixture(file, 'login service')
    const downloaded = join(home, 'uninstall.sh')
    await writeFile(downloaded, await readFile(new URL('../install/uninstall.sh', import.meta.url)))
    const env = { ...process.env, HOME: home, XDG_DATA_HOME: apps, XDG_CONFIG_HOME: config, QA_SERVICE_LOG: log,
      PATH: bin + ':' + process.env.PATH, IAGENT_PURGE: '' }
    const kept = await run('sh', [downloaded], { env })
    assert.match(kept.stdout, /已保留本机绑定和会话数据/)
    assert.ok(kept.stdout.includes(data))
    for (const file of [root, marker, join(data, 'device.lock'), ...serviceFiles]) {
      await assert.rejects(stat(file), { code: 'ENOENT' })
    }
    const calls = await readFile(log, 'utf8')
    if (platform === 'Darwin') {
      assert.match(calls, /bootout gui\/\d+ .*dev\.iagent\.agent\.plist/)
      assert.match(calls, /unload -w .*dev\.iagent\.agent\.plist/)
    } else {
      assert.match(calls, /--user disable --now iagent-agent\.service/)
      assert.match(calls, /--user daemon-reload/)
    }
    assert.equal(await readFile(join(data, 'sessions', 'history.jsonl'), 'utf8'), 'keep history')
    const purged = platform === 'Darwin'
      ? await run('sh', [downloaded, '--purge'], { env })
      : await run('sh', [downloaded], { env: { ...env, IAGENT_PURGE: '1' } })
    assert.match(purged.stdout, /已删除本机绑定和会话数据/)
    await assert.rejects(stat(data), { code: 'ENOENT' })
    assert.equal(await readFile(project, 'utf8'), 'keep project')
  })
}
