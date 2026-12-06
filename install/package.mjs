import { createHash } from 'node:crypto'
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs'
import { execFileSync, spawnSync } from 'node:child_process'
import { homedir, tmpdir } from 'node:os'
import { delimiter, dirname, join, resolve } from 'node:path'
import { bundlePaseoRuntime } from './bundle-runtime.mjs'

const { version: packageVersion } = JSON.parse(readFileSync('package.json', 'utf8'))
const version = 'v' + (process.env.IAGENT_RELEASE_VERSION || packageVersion).replace(/^v/, '')
if (version.length > 32 || !/^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z]+)*$/.test(version)) {
  throw new Error('Invalid iAgent release version: ' + version)
}
const notes = JSON.parse(readFileSync('install/release-notes.json', 'utf8'))
const ldflags = '-ldflags=-s -w -X main.agentVersion=' + version

const out = 'bin/downloads'
mkdirSync(out, { recursive: true })
const checksums = []
const hostBinary = resolve('bin', process.platform === 'win32' ? 'iagent-browser.exe' : 'iagent-browser')
execFileSync('go', ['build', '-trimpath', ldflags, '-o', hostBinary, '.'], { stdio: 'inherit' })
function publish(file) {
  const path = join(out, file)
  renameSync(path + '.tmp', path)
  checksums.push(createHash('sha256').update(readFileSync(path)).digest('hex') + '  ' + file)
}

function legacyRuntimeDependencies(excludes) {
  const { packages } = JSON.parse(readFileSync('package-lock.json', 'utf8'))
  function installedPackage(name, from) {
    let location = from
    for (;;) {
      const candidate = (location ? location + '/' : '') + 'node_modules/' + name
      if (packages[candidate] && existsSync(candidate)) return candidate
      if (!location) return
      const parent = location.lastIndexOf('/node_modules/')
      location = parent >= 0 ? location.slice(0, parent) : ''
    }
  }
  const modules = new Set()
  function include(path) {
    if (modules.has(path)) return
    modules.add(path)
    const pkg = packages[path]
    const names = new Set([
      ...Object.keys(pkg.dependencies || {}),
      ...Object.keys(pkg.optionalDependencies || {}),
      ...Object.keys(pkg.peerDependencies || {}),
    ])
    for (const name of names) {
      const dependency = installedPackage(name, path)
      if (dependency) include(dependency)
    }
  }
  for (const root of ['@earendil-works/pi-ai', '@earendil-works/pi-coding-agent', 'typebox']) {
    const dependency = installedPackage(root, '')
    if (!dependency) throw new Error(`Run npm ci to install ${root} before packaging the runtime.`)
    include(dependency)
  }
  for (const path of modules) {
    // Pi's system prompt exposes its bundled docs, examples and changelog.
    if (path === 'node_modules/@earendil-works/pi-coding-agent') continue
    for (const name of ['docs', 'README.md', 'readme.md', 'CHANGELOG.md', 'changelog.md']) {
      excludes.push(`${path}/${name}`)
    }
  }
  return [...modules].filter(path => !path.slice('node_modules/'.length).includes('/node_modules/')).sort()
}

const paseo = process.argv.includes('--paseo')
const staging = mkdtempSync(join(tmpdir(), 'iagent-runtime-'))
try {
  const excludes = ['*.map', '*.d.ts', '*.d.mts', '*.d.cts', 'test', 'tests', '__tests__']
  let cwd = process.cwd()
  let dependencies
  if (paseo) {
    await bundlePaseoRuntime(staging)
    writeFileSync(join(staging, 'runtime', 'engine'), 'paseo\n')
    cwd = staging
    dependencies = ['node_modules']
  } else {
    dependencies = legacyRuntimeDependencies(excludes)
  }
  const excludeFile = join(staging, 'exclude.txt')
  writeFileSync(excludeFile, excludes.join('\n') + '\n')
  let tar = 'tar'
  if (process.platform === 'darwin') {
    try { execFileSync('gtar', ['--version'], {stdio:'ignore'}); tar = 'gtar' } catch {}
  }
  const gnu = execFileSync(tar, ['--version'], {encoding:'utf8'}).includes('GNU tar')
  const reproducible = gnu ? ['--sort=name', '--mtime=@0', '--owner=0', '--group=0', '--numeric-owner',
    '--mode=u+rw,go+r,go-w', '--format=gnu'] : process.platform === 'darwin' ? ['--no-xattrs', '--no-mac-metadata'] : []
  // Some gzip implementations write the current time even when reading tar from stdin.
  const compression = gnu ? ['--use-compress-program=gzip -n'] : ['-z']
  for (const [archive, files] of [
    ['pi-runtime.tar.gz', ['runtime', ...dependencies]],
    ['runtime-code.tar.gz', ['runtime']],
    ['runtime-deps.tar.gz', dependencies],
  ]) {
    // Dereference links because installed versions also run without Windows symlink privileges.
    execFileSync(tar, [...reproducible, ...compression, '-chf', resolve(out, archive + '.tmp'), '-X', excludeFile, ...files],
      { cwd, env: { ...process.env, COPYFILE_DISABLE: '1' } })
    publish(archive)
  }
} finally {
  rmSync(staging, { recursive: true, force: true })
}
const host = execFileSync('go', ['env', 'GOHOSTOS', 'GOHOSTARCH'], { encoding: 'utf8' })
  .trim()
  .split(/\s+/)
  .join('-')
for (const os of ['darwin', 'linux', 'windows']) {
  for (const arch of ['arm64', 'amd64']) {
    const file = `agent-${os}-${arch}${os === 'windows' ? '.exe' : ''}`
    const output = join(out, file + '.tmp')
    if (`${os}-${arch}` === host) copyFileSync(hostBinary, output)
    else
      execFileSync('go', ['build', '-trimpath', ldflags, '-o', output, '.'], {
        env: { ...process.env, GOOS: os, GOARCH: arch, CGO_ENABLED: '0' },
        stdio: 'inherit',
      })
    publish(file)
  }
}
const companions = 'bin/computer'
const computerTargets = [
  ['computer-darwin-arm64', 'aarch64-apple-darwin'],
  ['computer-darwin-amd64', 'x86_64-apple-darwin'],
  ['computer-windows-arm64.exe', 'aarch64-pc-windows-msvc'],
  ['computer-windows-amd64.exe', 'x86_64-pc-windows-msvc'],
]
const brewOptDirs = ['/opt/homebrew/opt', '/usr/local/opt']

function findWindowsCrossToolchain(cargoEnv) {
  if (spawnSync('cargo-xwin', ['--version'], { env: cargoEnv, stdio: 'ignore' }).status !== 0) {
    return { missing: 'cargo-xwin is unavailable. Run cargo install --locked cargo-xwin.' }
  }

  // cargo-xwin can expose the toolchain's rust-lld directly as lld-link.
  const rustLib = spawnSync('rustc', ['--print', 'target-libdir'], {
    env: cargoEnv, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'],
  })
  const hasRustLld = rustLib.status === 0 && existsSync(join(dirname(rustLib.stdout.trim()), 'bin', 'rust-lld'))
  const linkerPaths = brewOptDirs.flatMap(dir => [join(dir, 'lld', 'bin'), join(dir, 'llvm', 'bin')])
  const env = { ...cargoEnv, PATH: [cargoEnv.PATH, ...linkerPaths.filter(existsSync)].join(delimiter) }
  if (!hasRustLld && spawnSync('lld-link', ['--version'], { env, stdio: 'ignore' }).status !== 0) {
    return { missing: 'lld-link is unavailable. Run rustup component add llvm-tools or install LLVM LLD.' }
  }
  return { env }
}

function buildComputerCompanions() {
  const nativeOS = { darwin: 'darwin', win32: 'windows' }[process.platform]
  const nativeArch = { arm64: 'aarch64', x64: 'x86_64' }[process.arch]
  if (process.env.IAGENT_SKIP_COMPUTER_BUILD === '1' || !nativeOS || !nativeArch) return

  const cargoPaths = nativeOS === 'darwin' ? brewOptDirs.map(dir => join(dir, 'rustup', 'bin')) : []
  cargoPaths.push(join(homedir(), '.cargo', 'bin'))
  const cargoEnv = { ...process.env, PATH: [...cargoPaths.filter(existsSync), process.env.PATH].filter(Boolean).join(delimiter) }
  const rustup = spawnSync('rustup', ['target', 'list', '--installed'], {
    env: cargoEnv, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'],
  })
  const installedTargets = new Set(rustup.status === 0 ? rustup.stdout.trim().split(/\s+/) : [])
  if (spawnSync('cargo', ['--version'], { env: cargoEnv, stdio: 'ignore' }).status !== 0) {
    console.warn('Skipping Computer Use companion builds. Cargo is unavailable.')
    return
  }

  const nativeTarget = nativeArch + (nativeOS === 'darwin' ? '-apple-darwin' : '-pc-windows-msvc')
  const targetDir = resolve('computer', 'target')
  let windowsCrossToolchain
  for (const [file, target] of computerTargets) {
    if (nativeOS === 'windows' && target !== nativeTarget) continue
    if (target !== nativeTarget && !installedTargets.has(target)) {
      console.warn(`Skipping ${file}. Rust target ${target} is unavailable. Run rustup target add ${target}.`)
      continue
    }

    const windows = target.endsWith('-windows-msvc')
    let command = 'cargo'
    let env = cargoEnv
    if (windows && nativeOS === 'darwin') {
      windowsCrossToolchain ??= findWindowsCrossToolchain(cargoEnv)
      if (windowsCrossToolchain.missing) {
        console.warn(`Skipping ${file}. ${windowsCrossToolchain.missing}`)
        continue
      }
      command = 'cargo-xwin'
      env = windowsCrossToolchain.env
    }

    execFileSync(command, ['build', '--release', '--locked', '--manifest-path', 'computer/Cargo.toml',
      '--target', target, '--target-dir', targetDir], { env, stdio: 'inherit' })
    mkdirSync(companions, { recursive: true })
    copyFileSync(join(targetDir, target, 'release', windows ? 'iagent-computer.exe' : 'iagent-computer'), join(companions, file))
  }
}

buildComputerCompanions()
for (const [file] of computerTargets) {
  const source = join(companions, file)
  if (!existsSync(source)) {
    rmSync(join(out, file), { force: true })
    continue
  }
  copyFileSync(source, join(out, file + '.tmp'))
  publish(file)
}
writeFileSync(join(out, 'sha256.txt.tmp'), checksums.join('\n') + '\n')
renameSync(join(out, 'sha256.txt.tmp'), join(out, 'sha256.txt'))
writeFileSync(join(out, 'release.json.tmp'), JSON.stringify({ version, notes }) + '\n')
renameSync(join(out, 'release.json.tmp'), join(out, 'release.json'))
// The agents embed these scripts. Keep standalone copies alongside the downloads.
for (const file of ['install.sh', 'install.ps1', 'relay-update.sh', 'codex-install.sh', 'codex-install.ps1']) {
  copyFileSync(join('install', file), join(out, file + '.tmp'))
  renameSync(join(out, file + '.tmp'), join(out, file))
}

if (process.argv.includes('--dev')) execFileSync(hostBinary, ['dev'], { stdio: 'inherit' })
