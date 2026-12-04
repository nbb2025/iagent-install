import { cpSync, existsSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { dirname, join, relative, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'

const pi = 'node_modules/@earendil-works/pi-coding-agent'
const paseo = 'node_modules/@getpaseo/server'
const paseoServer = paseo + '/dist/server/server'
const piAI = 'node_modules/@earendil-works/pi-ai'

// Keep resolution paths for the release's Node entrypoints and for Pi's
// extension loader. Each path points to the same shared dependency build.
const entries = [
  ['pi', '@earendil-works/pi-coding-agent', 'createAgentSession, createAgentSessionFromServices, createAgentSessionRuntime, createAgentSessionServices, createExtensionRuntime, ModelRuntime, parseFrontmatter, runRpcMode, SessionManager, SettingsManager'],
  ['pi-ai', '@earendil-works/pi-ai', 'InMemoryCredentialStore, InMemoryModelsStore'],
  ['pi-providers', '@earendil-works/pi-ai/providers/all'],
  ['pi-models', '@earendil-works/pi-ai/models'],
  ['pi-oauth', '@earendil-works/pi-ai/oauth'],
  ['pi-extension-view', pi + '/dist/core/extensions/pi-ai-extension-view.js'],
  ['pi-agent-core', '@earendil-works/pi-agent-core'],
  ['pi-tui', '@earendil-works/pi-tui'],
  ['typebox', 'typebox'],
  ['typebox-compile', 'typebox/compile'],
  ['typebox-value', 'typebox/value'],
  ['paseo', '@getpaseo/server', 'createPaseoDaemon, createRootLogger, hashDaemonPassword'],
  ['paseo-history', paseoServer + '/agent/providers/pi/history-mapper.js', 'PiHistoryMapper'],
  ['paseo-client', '@getpaseo/client', 'createPaseoApi'],
  ['paseo-driver', '@getpaseo/client/internal/daemon-client', 'DaemonClient'],
  ...['index', 'auth', 'stdio', 'streamableHttp'].map(name => [
    'mcp-' + name, '@modelcontextprotocol/sdk/client/' + name + '.js',
  ]),
]

const providerModules = new Map([
  ['./providers/claude/agent.js', 'ClaudeAgentClient'],
  ['./providers/codex-app-server-agent.js', 'CodexAppServerAgentClient'],
  ['./providers/opencode/runtime-client.js', 'OpenCodeRuntimeClient'],
  ['./providers/copilot-acp-agent.js', 'CopilotACPAgentClient'],
  ['./providers/omp/agent.js', 'OmpAgentClient'],
])

export async function bundlePaseoRuntime(staging) {
  // Vite already installs the bundler. Resolve from Vite in case npm nested it.
  const { build } = createRequire(import.meta.resolve('vite'))('esbuild')
  const workdir = resolve('.')
  const bundleDir = 'node_modules/.iagent-runtime'
  const write = (path, data) => {
    const destination = join(staging, path)
    mkdirSync(dirname(destination), { recursive: true })
    writeFileSync(destination, data)
  }
  const copy = (path, options) => cpSync(path, join(staging, path), { recursive: true, ...options })
  const modulePath = path => relative(workdir, path).split(sep).join('/')
  const importPath = (from, to) => './' + relative(dirname(from), to).split(sep).join('/')
  const inputs = new Map(entries.map(([name, specifier, exports]) => {
    const internal = specifier.startsWith('node_modules/')
    const path = internal ? resolve(specifier) : fileURLToPath(import.meta.resolve(specifier))
    return [name, { path, exports, specifier: internal ? undefined : specifier }]
  }))
  await build({
    absWorkingDir: workdir,
    entryPoints: entries.map(([name]) => ({ in: name, out: name })),
    outdir: join(staging, bundleDir),
    chunkNames: 'chunk-[hash]',
    outExtension: { '.js': '.mjs' },
    format: 'esm',
    platform: 'node',
    // Native CommonJS packages and optional builtins use runtime require().
    banner: { js: 'import { createRequire as iagentCreateRequire } from "node:module"; const require = iagentCreateRequire(import.meta.url);' },
    target: 'node22.19',
    bundle: true,
    splitting: true,
    minifySyntax: true,
    legalComments: 'linked',
    external: ['@silvia-odwyer/photon-node', 'jiti', 'esbuild', 'bufferutil', 'utf-8-validate'],
    plugins: [{
      name: 'embedded-paseo-runtime',
      setup(build) {
        build.onResolve({ filter: /^[a-z]/ }, args => {
          if (args.kind === 'entry-point') return { path: args.path, namespace: 'iagent-dependency' }
        })
        build.onLoad({ filter: /.*/, namespace: 'iagent-dependency' }, ({ path }) => {
          const { path: input, exports } = inputs.get(path)
          return { contents: `export ${exports ? `{ ${exports} }` : '*'} from ${JSON.stringify(input)}`, resolveDir: workdir }
        })
        build.onResolve({ filter: /^\.\/providers\// }, args => {
          if (modulePath(args.importer) !== paseoServer + '/agent/provider-registry.js') return
          const name = providerModules.get(args.path)
          if (name) return { path: name, namespace: 'iagent-disabled' }
        })
        build.onResolve({ filter: /^@anthropic-ai\/claude-agent-sdk$|^@opencode-ai\/sdk\/v2\/client$|^@getpaseo\/highlight$|^\.\/providers\/opencode\/bridge\.js$/ }, args => {
          return { path: args.path, namespace: 'iagent-disabled' }
        })
        build.onLoad({ filter: /.*/, namespace: 'iagent-disabled' }, ({ path }) => ({
          contents: ({
            '@anthropic-ai/claude-agent-sdk': 'export { disabled as query, disabled as forkSession }',
            '@opencode-ai/sdk/v2/client': 'export { disabled as createOpencodeClient }',
            // iAgent uses its own Go terminal and diff service.
            '@getpaseo/highlight': 'export const HIGHLIGHT_MAX_SOURCE_BYTES = 0, isLanguageSupported = () => false, highlightCode = () => [], highlightCodeWithBudget = async () => null',
            './providers/opencode/bridge.js': 'export class OpenCodeBridge { async start() {} async close() {} setManifestCatalog() {} }',
          }[path] || `export class ${path} {
            checkAvailability() { return false }
            createSession() { return disabled() }
            resumeSession() { return disabled() }
            async fetchCatalog() { return { models: [], modes: [] } }
          }`) + '; function disabled() { throw new Error("This Paseo provider is disabled in iAgent") }',
        }))
        build.onLoad({ filter: /[\\/]node_modules[\\/].*\.js$/ }, ({ path }) => {
          const name = modulePath(path)
          if (!name.startsWith(paseo + '/') && !name.startsWith(pi + '/') && !name.startsWith(piAI + '/')) return
          // iAgent registers its own tools. Pi's CLI-only extension and
          // embedded-Bun module table would otherwise pull in QuickJS.
          if (name === pi + '/dist/extensions/codemode/execute.lazy.js') {
            return { contents: 'export async function loadCodemodeExecutor() { throw new Error("Pi codemode is disabled in iAgent") }' }
          }
          if (name === pi + '/dist/core/extensions/virtual-modules.js') {
            return { contents: 'export const VIRTUAL_MODULES = {}' }
          }
          const source = readFileSync(path, 'utf8')
          // Preserve the installed package as the base for metadata, skill
          // assets, workers, generated extension aliases and createRequire().
          const url = `new URL(${JSON.stringify(importPath(bundleDir + '/entry.mjs', name))}, import.meta.url).href`
          return { contents: source.replaceAll('import.meta.url', () => '(' + url + ')'), resolveDir: dirname(path) }
        })
      },
    }],
  })
  const packages = new Map()
  for (const [name, { path: input, specifier }] of inputs) {
    const path = modulePath(input)
    write(path, `export * from ${JSON.stringify(importPath(path, bundleDir + '/' + name + '.mjs'))}\n`)
    if (!specifier) continue
    const packageName = /^(?:@[^/]+\/)?[^/]+/.exec(specifier)[0]
    const packageRoot = 'node_modules/' + packageName
    const key = '.' + specifier.slice(packageName.length)
    if (!packages.has(packageRoot)) packages.set(packageRoot, {})
    packages.get(packageRoot)[key] = './' + path.slice(packageRoot.length + 1)
  }
  for (const [root, exports] of packages) {
    const { name, version, piConfig } = JSON.parse(readFileSync(join(root, 'package.json'), 'utf8'))
    write(root + '/package.json', JSON.stringify({ name, version, piConfig, type: 'module', exports }))
    if (existsSync(root + '/LICENSE')) copy(root + '/LICENSE')
  }
  for (const path of [
    pi + '/docs', pi + '/examples', pi + '/README.md', pi + '/CHANGELOG.md',
    pi + '/dist/modes/interactive/theme/dark.json', pi + '/dist/modes/interactive/theme/light.json',
    paseo + '/dist/server/skills',
    'node_modules/@silvia-odwyer/photon-node/package.json',
    'node_modules/@silvia-odwyer/photon-node/LICENSE.md',
    'node_modules/@silvia-odwyer/photon-node/photon_rs.js',
    'node_modules/@silvia-odwyer/photon-node/photon_rs_bg.wasm',
    'node_modules/jiti/package.json', 'node_modules/jiti/LICENSE',
    'node_modules/jiti/lib/jiti.mjs', 'node_modules/jiti/lib/jiti.cjs', 'node_modules/jiti/lib/jiti-static.mjs',
    'node_modules/jiti/dist/jiti.cjs', 'node_modules/jiti/dist/babel.cjs',
  ]) copy(path, { filter: path => !path.endsWith('/doom.wasm') })

  await build({
    entryPoints: readdirSync('runtime').filter(file => file.endsWith('.mjs')).sort().map(file => join('runtime', file)),
    outdir: join(staging, 'runtime'),
    chunkNames: 'chunk-[hash]',
    outExtension: { '.js': '.mjs' },
    target: 'node22.19',
    platform: 'node',
    format: 'esm',
    bundle: true,
    splitting: true,
    packages: 'external',
  })
}
