import { createHash, randomUUID } from 'node:crypto'
import { existsSync, mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { homedir } from 'node:os'
import { isDeepStrictEqual } from 'node:util'
import { parseFrontmatter } from '@earendil-works/pi-coding-agent'
import { Type } from 'typebox'
import { builtinSkills } from './builtin-skills.mjs'
import { handleDeviceImports } from './device-imports.mjs'
import { mcpAuthorization } from './mcp-auth.mjs'
import { discoverMcp, withMcp } from './device-mcp.mjs'

const uuid = /^[a-f\d]{8}(?:-[a-f\d]{4}){3}-[a-f\d]{12}$/i
const slug = /^[a-z0-9]+(?:-[a-z0-9]+)*$/
const digest = value => createHash('sha256').update(value).digest('hex')
function read(file, fallback) {
  try { return JSON.parse(readFileSync(file, 'utf8')) }
  catch (error) { if (error.code === 'ENOENT') return fallback; throw error }
}
function write(file, data) {
  mkdirSync(dirname(file), { recursive: true, mode: 0o700 })
  const temp = file + '.' + randomUUID() + '.tmp'
  writeFileSync(temp, JSON.stringify(data), { mode: 0o600 })
  renameSync(temp, file)
}
function text(value, limit, label) {
  if (typeof value !== 'string' || !value.trim() || Buffer.byteLength(value) > limit || value.includes('\0')) throw new Error(label + '为空或超出长度限制')
  return value
}
function pairs(value, fallback, kind) {
  if (value === undefined) return fallback || {}
  if (!value || Array.isArray(value) || typeof value !== 'object' || Object.keys(value).length > 80) throw new Error('键值配置格式无效')
  for (const [key, val] of Object.entries(value)) {
    const allowed = kind === 'env' ? /^[a-zA-Z_][a-zA-Z0-9_]*$/ : /^[A-Za-z0-9-]+$/
    if (!allowed.test(key) || ['constructor','prototype','__proto__'].includes(key) || typeof val !== 'string' || val.length > 8192 || /[\r\n\0]/.test(val)) throw new Error('键值配置格式无效')
  }
  return value
}
function mcpConfig(input, prev = {}) {
  const transport = input.transport || prev.transport
  if (transport === 'stdio') {
    const command = text(input.command ?? prev.command, 2048, '启动命令').trim()
    const sameCommand = transport === prev.transport && command === prev.command
    const args = input.args ?? (sameCommand ? prev.args : null) ?? []
    if (!Array.isArray(args) || args.length > 128 || args.some(a => typeof a !== 'string' || a.includes('\0') || a.length > 8192)) throw new Error('启动参数须为字符串数组')
    return { transport, command, args, env: pairs(input.env, sameCommand ? prev.env : null, 'env') }
  }
  if (transport !== 'http') throw new Error('请选择 stdio 或 HTTP')
  const url = new URL(text(input.url ?? prev.url, 4096, 'HTTP 地址'))
  if (!['https:', 'http:'].includes(url.protocol) || url.username || url.password || url.hash || url.search) throw new Error('请使用 HTTP 或 HTTPS 地址，认证信息填入请求头')
  const sameOrigin = transport === prev.transport && url.origin === new URL(prev.url).origin
  return { transport, url: url.href, headers: pairs(input.headers, sameOrigin ? prev.headers : null, 'headers') }
}
function summary(entry) {
  const { id, version, kind, name, project, enabled, description, transport, tools, testedAt, command, url, builtin } = entry
  return { id, version, kind, name, project, enabled, description, transport, testedAt,
    ...(builtin ? {builtin} : {}), endpoint: url || command, secretFields: Object.keys(entry.env || entry.headers || {}), hasArgs: Boolean(entry.args?.length),
    tools: tools?.map(tool => tool.name) || [] }
}
function filesForSkill(input) {
  const body = text(input.body, 256 * 1024, 'SKILL.md')
  const { frontmatter } = parseFrontmatter(body)
  const name = text(frontmatter.name, 64, 'Skill 名称')
  const description = text(frontmatter.description, 1024, 'Skill 描述').trim()
  if (!slug.test(name)) throw new Error('Skill 名称仅支持小写字母、数字及连字符')
  const files = { 'SKILL.md': body }
  const assets = input.files || {}
  if (typeof assets !== 'object' || Array.isArray(assets) || Object.keys(assets).length > 80) throw new Error('Skill 附件过多')
  for (const [key, value] of Object.entries(assets)) {
    if (key === 'SKILL.md') continue
    if (key.length > 240 || key.split('/').some(part => !/^[\p{L}\p{N}_-][\p{L}\p{N} ._-]*$/u.test(part) || /[ .]$/.test(part) || /^(?:con|prn|aux|nul|com\d|lpt\d)(?:\.|$)/i.test(part)) || key.includes(':')) throw new Error('Skill 附件路径无效')
    if (typeof value !== 'string' || value.includes('\0') || Buffer.byteLength(value) > 256*1024) throw new Error('Skill 仅支持 UTF-8 文本文件')
    files[key] = value
  }
  if (Buffer.byteLength(JSON.stringify(files)) > 1024*1024) throw new Error('单个 Skill 的内容上限为 1 MiB')
  return { name, description, files, manualOnly: frontmatter['disable-model-invocation'] === true }
}

export function createDeviceExtensions(piHome) {
  const directory = join(piHome, 'managed')
  const oauth = mcpAuthorization(join(directory,'oauth'))
  const config = join(directory, 'entries.json')
  const entries = () => read(config, [])
  const builtinConfig = join(directory, 'builtin-state.json')
  const builtins = () => {
    const state = read(builtinConfig, {})
    return builtinSkills.map(skill => ({
      ...skill, enabled: state[skill.name]?.enabled ?? true,
      version: digest(skill.contentVersion + '/' + (state[skill.name]?.version || '')),
    }))
  }
  const source = (item, file) => item.builtin
    ? join(directory, 'builtin-skills', item.contentVersion, item.name, file)
    : join(directory, 'skills', item.id, item.bundle, item.name, file)
  const loadedFile = chat => join(directory, 'loaded', chat + '.json')
  function effective(project) {
    const visible = new Map()
    const rows = [...builtins(), ...entries()]
    for (const scope of new Set(['', project || ''])) for (const item of rows) {
      if (item.project === scope) visible.set(item.kind + '/' + item.name, item)
    }
    return [...visible.values()].filter(item => item.enabled)
  }
  const signature = rows => digest(JSON.stringify(rows.map(({ id, version }) => [id,version])))
  const revision = project => signature(effective(project))
  function find(rows, input, project) {
    const index = rows.findIndex(row => row.id === input.id && row.project === project)
    if (index < 0) throw new Error('此配置已删除或属于其他范围')
    if (rows[index].version !== input.version) throw new Error('其他客户端已修改此配置，请刷新列表')
    return index
  }
  async function handle(q) {
    const input = q.entry || {}
    const scope = q.project || ''
    const rows = entries()
    if (q.op === 'extensions.scan' || q.op === 'extensions.import') {
      return handleDeviceImports(q, {
        entries,
        describe(entry) {
          if (entry.kind === 'skill') {
            const {name, description, files} = filesForSkill(entry)
            return { name, description, files: Object.keys(files).length }
          }
          const {transport} = mcpConfig(entry)
          return {name: text(entry.name, 80, '服务名称').trim(), transport}
        },
        save: entry => handle({op:'extensions.save', project:scope, entry})
      })
    }
    if (q.op === 'extensions.list') return [...rows, ...(scope ? [] : builtins())].filter(row => row.project === scope).map(row => ({...summary(row), ...(row.transport === 'http' ? {oauth:oauth.connected(row)} : {})}))
    if (q.op === 'extensions.loaded') {
      const observed = uuid.test(q.chat) ? read(loadedFile(q.chat), null) : null
      return { current: revision(scope), observed: observed?.project === scope ? observed : null }
    }
    const builtin = !scope && builtins().find(skill => skill.id === input.id)
    if (builtin) {
      if (q.op === 'extensions.get') return { body: builtin.body, files: {} }
      if (q.op === 'extensions.delete') throw new Error('内置 Skill 不能删除，可在能力与工具中停用')
      if (q.op === 'extensions.toggle' && typeof input.enabled === 'boolean') {
        find([builtin], input, '')
        const state = read(builtinConfig, {})
        state[builtin.name] = { enabled: input.enabled, version: randomUUID() }
        write(builtinConfig, state)
        return summary(builtins().find(skill => skill.id === input.id))
      }
      throw new Error('内置 Skill 仅支持查看和启停')
    }
    if (q.op === 'extensions.save') {
      const index = input.id ? find(rows, input, scope) : -1
      const prev = rows[index]
      const id = prev?.id || randomUUID()
      const kind = prev?.kind || input.kind
      let fields, bundleFiles
      if (kind === 'skill') {
        const { files, ...info } = filesForSkill(input)
        bundleFiles = files
        fields = { ...info, bundle: randomUUID(), paths: Object.keys(files) }
      } else if (kind === 'mcp') {
        const connection = mcpConfig(input, prev)
        fields = { name: text(input.name, 80, '服务名称').trim(), ...connection }
        if (prev && isDeepStrictEqual(connection, mcpConfig({}, prev))) {
          // Discovery belongs to the endpoint, command, arguments and credentials.
          // Renaming a server changes its Pi label but keeps its discovered schemas.
          if (fields.name === prev.name && (input.enabled ?? prev.enabled) === prev.enabled) return summary(prev)
          fields.tools = prev.tools
          fields.testedAt = prev.testedAt
        }
      } else throw new Error('请选择 Skill 或 MCP')
      if (rows.some(row => row.id !== id && row.project === scope && row.kind === kind && row.name === fields.name)) throw new Error('当前范围已有同名配置')
      if (index < 0 && rows.length >= 256) throw new Error('此设备已达到配置上限')
      const item = { id, project: scope, kind, version: randomUUID(), enabled: input.enabled ?? prev?.enabled ?? true, ...fields }
      if (bundleFiles) for (const [path, content] of Object.entries(bundleFiles)) {
        const file = source(item,path)
        mkdirSync(dirname(file), { recursive:true,mode:0o700 })
        writeFileSync(file,content,{mode:0o600})
      }
      if (index < 0) rows.push(item)
      else rows[index] = item
      write(config, rows)
      if (prev?.url && prev.url !== fields.url) oauth.forget(prev)
      if (prev?.bundle) rmSync(join(directory, 'skills', id, prev.bundle), { recursive: true, force: true })
      return summary(item)
    }
    const index = find(rows,input,scope)
    const item = rows[index]
    if (q.op === 'extensions.authorize' || q.op === 'extensions.callback') {
      return oauth.handle(item, input, q.op === 'extensions.callback')
    }
    if (q.op === 'extensions.get' && item.kind === 'skill') {
      return { body:readFileSync(source(item,'SKILL.md'),'utf8'), files:Object.fromEntries(item.paths.filter(p=>p !== 'SKILL.md').map(p=>[p, readFileSync(source(item,p),'utf8')])) }
    }
    if (q.op === 'extensions.test' && item.kind === 'mcp') {
      const tools = await discoverMcp(item, q.workdir || homedir(), oauth.provider(item))
      const fresh = entries()
      const next = { ...item, tools, testedAt: Date.now(), version: randomUUID() }
      fresh[find(fresh,input,scope)] = next
      write(config,fresh)
      return summary(next)
    }
    if (q.op === 'extensions.delete') {
      oauth.forget(item)
      rows.splice(index,1)
      write(config,rows)
      if (item.kind === 'skill') rmSync(join(directory,'skills',item.id),{recursive:true,force:true})
      return { ok:true }
    }
    if (q.op === 'extensions.toggle' && typeof input.enabled === 'boolean') {
      rows[index] = { ...item, enabled:input.enabled, version:randomUUID() }
      write(config,rows)
      return summary(rows[index])
    }
    throw new Error('未知的扩展管理操作')
  }
  function forPi(project, cwd, authorize) {
    const rows = effective(project)
    const rev = signature(rows)
    const skills = rows.filter(r => r.kind === 'skill')
    for (const skill of skills.filter(item => item.builtin)) {
      const file = source(skill, 'SKILL.md')
      mkdirSync(dirname(file), { recursive: true, mode: 0o700 })
      if (!existsSync(file) || readFileSync(file, 'utf8') !== skill.body) {
        const temp = file + '.' + randomUUID() + '.tmp'
        writeFileSync(temp, skill.body, { mode: 0o600 })
        renameSync(temp, file)
      }
    }
    function current(item) {
      if (!effective(project).some(row => row.id === item.id && row.version === item.version)) throw new Error('该配置已变更，请重新载入会话')
    }
    const tools = []
    const discoverable = skills.filter(skill => !skill.manualOnly)
    if (discoverable.length) tools.push({
      name:'read_skill',label:'阅读 Skill',description:'Read an enabled skill before following its instructions. Skills: ' + discoverable.map(s => s.name + ' — ' + s.description).join('\n'),
      parameters:Type.Object({ name: Type.String(), file: Type.Optional(Type.String({ description:'A listed relative resource path. Defaults to SKILL.md.' })) }),
      async execute(_id, { name, file = 'SKILL.md' }) {
        const skill = discoverable.find(s => s.name === name)
        if (!skill || !skill.paths.includes(file)) throw new Error('未找到启用的 Skill 或其附件')
        current(skill)
        return { content: [{ type:'text', text:readFileSync(source(skill,file),'utf8') }], details:{resources:skill.paths} }
      },
    })
    const mcpLabels = new Map()
    for (const item of rows.filter(r => project && r.kind === 'mcp')) for (const tool of item.tools || []) {
      const label = item.name + ' / ' + tool.name
      const name = 'mcp_' + digest(item.id + '/' + tool.name).slice(0,14) + '_' + tool.name.replace(/[^a-zA-Z0-9_]/g,'_').slice(0,44)
      mcpLabels.set(name, label)
      tools.push({ name,label,
        description: label + (tool.description ? '. ' + tool.description : ''),parameters: tool.inputSchema,
        async execute(_id, args, signal) {
          current(item)
          await authorize('mcp.invoke', { command: label + '\n' + JSON.stringify(args) }, signal)
          current(item)
          const result = await withMcp(item,cwd,signal,(client,s) => client.callTool({ name: tool.name, arguments:args },undefined,{signal:s,timeout:55000}),oauth.provider(item))
          const content = Array.isArray(result.content) ? result.content.filter(c=>c.type==='text').map(c=>c.text).join('\n') : ''
          const resultText = content || JSON.stringify(result.structuredContent || {})
          if (result.isError) throw new Error(resultText.slice(0,8000))
          return { content:[{type:'text',text:resultText.slice(0,100000)}],details:{} }
        },
      })
    }
    return { tools, skillPaths:skills.map(s=>source(s,'SKILL.md')),
      note(chat, loadedSkills, activeTools, mode) {
        if (!uuid.test(chat)) return
        write(loadedFile(chat), { project, revision: rev, at: Date.now(), mode, skills: loadedSkills,
          tools: activeTools.filter(name => mcpLabels.has(name)).map(name => mcpLabels.get(name)) })
      } }
  }
  return { handle, revision, forPi, forget(chat) { if (uuid.test(chat)) rmSync(loadedFile(chat),{force:true}) } }
}
