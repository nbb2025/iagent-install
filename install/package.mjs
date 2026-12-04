import { createHash } from 'node:crypto'
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs'
import { execFileSync } from 'node:child_process'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'

const out = 'bin/downloads'
mkdirSync(out, { recursive: true })
const checksums = []
const hostBinary = resolve('bin', process.platform === 'win32' ? 'iagent-browser.exe' : 'iagent-browser')
execFileSync('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', hostBinary, '.'], { stdio: 'inherit' })
function publish(file) {
  const path = join(out, file)
  renameSync(path + '.tmp', path)
  checksums.push(createHash('sha256').update(readFileSync(path)).digest('hex') + '  ' + file)
}

const { packages } = JSON.parse(readFileSync('package-lock.json', 'utf8'))
const paseo = process.argv.includes('--paseo')
// Paseo imports the JS SDK on startup, even with the Claude provider disabled.
// The optional platform packages only supply the CLI for that disabled provider.
const claudeExecutables = new Set(Object.keys(packages).filter(path =>
  /(?:^|\/)node_modules\/@anthropic-ai\/claude-agent-sdk-/.test(path) && packages[path].optional))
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
  if (modules.has(path) || claudeExecutables.has(path)) return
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
const roots = ['@earendil-works/pi-ai', '@earendil-works/pi-coding-agent', 'typebox']
if (paseo) roots.push('@getpaseo/client', '@getpaseo/server', '@modelcontextprotocol/sdk')
for (const root of roots) {
  const dependency = installedPackage(root, '')
  if (!dependency) throw new Error(`Run npm ci to install ${root} before packaging the runtime.`)
  include(dependency)
}
const dependencies = [...modules].filter(path => !path.slice('node_modules/'.length).includes('/node_modules/')).sort()
const staging = mkdtempSync(join(tmpdir(), 'iagent-runtime-'))
try {
  const excludes = ['*.map', '*.d.ts', '*.d.mts', '*.d.cts', 'test', 'tests', '__tests__', ...claudeExecutables]
  for (const path of modules) {
    // Pi's system prompt exposes its bundled docs, examples and changelog.
    if (path === 'node_modules/@earendil-works/pi-coding-agent') continue
    for (const name of ['docs', 'README.md', 'readme.md', 'CHANGELOG.md', 'changelog.md']) {
      excludes.push(`${path}/${name}`)
    }
  }
  // iAgent serves its own UI, and the embedded daemon leaves Paseo's web UI off.
  if (paseo) excludes.push('node_modules/@getpaseo/server/dist/server/web-ui')
  const excludeFile = join(staging, 'exclude.txt')
  writeFileSync(excludeFile, excludes.join('\n') + '\n')
  const engine = []
  if (paseo) {
    mkdirSync(join(staging, 'runtime'))
    writeFileSync(join(staging, 'runtime', 'engine'), 'paseo\n')
    engine.push('-C', staging, 'runtime/engine')
  }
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
    ['pi-runtime.tar.gz', ['runtime', ...dependencies, ...engine]],
    ['runtime-code.tar.gz', ['runtime', ...engine]],
    ['runtime-deps.tar.gz', dependencies],
  ]) {
    // Dereference links because installed versions also run without Windows symlink privileges.
    execFileSync(tar, [...reproducible, ...compression, '-chf', resolve(out, archive + '.tmp'), '-X', excludeFile, ...files],
      { env: { ...process.env, COPYFILE_DISABLE: '1' } })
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
      execFileSync('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', output, '.'], {
        env: { ...process.env, GOOS: os, GOARCH: arch, CGO_ENABLED: '0' },
        stdio: 'inherit',
      })
    publish(file)
  }
}
writeFileSync(join(out, 'sha256.txt.tmp'), checksums.join('\n') + '\n')
renameSync(join(out, 'sha256.txt.tmp'), join(out, 'sha256.txt'))
// The agents embed these scripts. Keep standalone copies alongside the downloads.
for (const file of ['install.sh', 'install.ps1']) {
  copyFileSync(join('install', file), join(out, file + '.tmp'))
  renameSync(join(out, file + '.tmp'), join(out, file))
}

if (process.argv.includes('--dev')) execFileSync(hostBinary, ['dev'], { stdio: 'inherit' })
