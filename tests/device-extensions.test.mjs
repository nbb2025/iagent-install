import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtempSync, rmSync, statSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { createServer } from 'node:http'
import { once } from 'node:events'
import { randomUUID } from 'node:crypto'
import { loadSkills } from '@earendil-works/pi-coding-agent'
import { StreamableHTTPServerTransport } from '@modelcontextprotocol/sdk/server/streamableHttp.js'
import { createDeviceExtensions } from '../runtime/device-extensions.mjs'
import { createFixture } from './fixtures/management-mcp.mjs'

test('device/project skill overrides, stale edits and the Pi loader', async t=>{
  const dir=mkdtempSync(join(tmpdir(),'iagent-skill-'))
  t.after(()=>rmSync(dir,{recursive:true,force:true}))
  const e=createDeviceExtensions(dir)
  const skill={kind:'skill',body:'---\nname: review\ndescription: Review a document\n---\nUse notes.md.',files:{'notes.md':'private notes'}}
  const saved=await e.handle({op:'extensions.save',entry:skill})
  const override=await e.handle({op:'extensions.save',project:'a',entry:{...skill,body:skill.body+' Project A'}})
  const pi=e.forPi('a',dir,()=>assert.fail())
  const loaded=loadSkills({cwd:dir,agentDir:dir,includeDefaults:false,skillPaths:pi.skillPaths}).skills
  assert.deepEqual(loaded.map(s=>s.name).sort(),['imagegen','review'])
  assert.match((await pi.tools[0].execute('',{name:'review'})).content[0].text,/Project A/)
  assert.equal((await pi.tools[0].execute('',{name:'review',file:'notes.md'})).content[0].text,'private notes')
  await assert.rejects(pi.tools[0].execute('',{name:'review',file:'../../file'}))
  const chat=randomUUID()
  pi.note(chat,loaded.map(s=>s.name),pi.tools.map(tool=>tool.name),'agent')
  assert.equal((await e.handle({op:'extensions.loaded',project:'a',chat})).observed.skills.includes('review'),true)
  await e.handle({op:'extensions.toggle',project:'a',entry:{...override,enabled:false}})
  assert.equal(e.forPi('a',dir,()=>{}).skillPaths.length,1)
  assert.equal(e.forPi('b',dir,()=>{}).skillPaths.length,2)
  await assert.rejects(pi.tools[0].execute('',{name:'review'}),/配置已变更/)
  await assert.rejects(e.handle({op:'extensions.delete',project:'a',entry:override}),/其他客户端/)
  await assert.rejects(e.handle({op:'extensions.save',entry:{...skill,files:{'../file':'bad'}}}),/路径无效/)
  await e.handle({op:'extensions.delete',entry:saved})
  assert.equal(e.forPi('b',dir,()=>{}).skillPaths.length,1)
})
test('built-in imagegen can be read, toggled, and overridden by a managed Skill', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'iagent-builtin-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const extensions = createDeviceExtensions(dir)
  const [builtin] = await extensions.handle({ op: 'extensions.list' })
  assert.equal(builtin.name, 'imagegen')
  assert.equal(builtin.builtin, true)
  assert.equal(builtin.enabled, true)
  const effective = extensions.forPi('', dir, () => {})
  assert.equal(loadSkills({ cwd: dir, agentDir: dir, includeDefaults: false, skillPaths: effective.skillPaths }).skills[0].name, 'imagegen')
  assert.match((await effective.tools[0].execute('', { name: 'imagegen' })).content[0].text, /generate_images/)
  assert.match((await extensions.handle({ op: 'extensions.get', entry: builtin })).body, /工作台设置/)
  await assert.rejects(extensions.handle({ op: 'extensions.delete', entry: builtin }), /内置 Skill 不能删除/)
  assert.deepEqual(await extensions.handle({ op: 'extensions.list', project: 'project' }), [])
  const revision = extensions.revision('')
  const disabled = await extensions.handle({ op: 'extensions.toggle', entry: { ...builtin, enabled: false } })
  assert.notEqual(extensions.revision(''), revision)
  assert.equal(createDeviceExtensions(dir).forPi('', dir, () => {}).skillPaths.length, 0)
  await extensions.handle({ op: 'extensions.toggle', entry: { ...disabled, enabled: true } })
  await extensions.handle({ op: 'extensions.save', entry: {
    kind: 'skill', body: '---\nname: imagegen\ndescription: User image skill\n---\nUser override',
  } })
  const override = extensions.forPi('', dir, () => {})
  assert.equal(override.skillPaths.length, 1)
  assert.match((await override.tools[0].execute('', { name: 'imagegen' })).content[0].text, /User override/)
})

for(const transport of ['stdio','http']) test('real MCP '+transport+' discovery, authorized call and write-only configuration', async t=>{
  const dir=mkdtempSync(join(tmpdir(),'iagent-mcp-'))
  t.after(()=>rmSync(dir,{recursive:true,force:true}))
  const secret='fixture-secret'
  let auth
  let config
  if(transport==='stdio') config={command:process.execPath,args:[resolve('tests/fixtures/management-mcp.mjs'),'--stdio'],env:{TEST_SECRET:secret}}
  else {
    const server=createServer(async (req,res)=>{
      if(req.headers.authorization!==secret){res.writeHead(403);res.end();return}
      if(req.method!=='POST'){res.writeHead(405);res.end();return}
      const transport=new StreamableHTTPServerTransport({sessionIdGenerator:undefined,enableJsonResponse:true})
      const mcp=createFixture()
      await mcp.connect(transport)
      res.once('close',()=>{void transport.close();void mcp.close()})
      await transport.handleRequest(req,res)
    })
    server.listen(0,'127.0.0.1')
    await once(server,'listening')
    t.after(()=>server.close())
    config={url:'http://127.0.0.1:'+server.address().port+'/mcp',headers:{Authorization:secret}}
  }
  const e=createDeviceExtensions(dir)
  const saved=await e.handle({op:'extensions.save',entry:{kind:'mcp',name:'fixture',transport,...config}})
  const found=await e.handle({op:'extensions.test',entry:saved,workdir:dir})
  assert.deepEqual(found.tools,['echo'])
  assert.ok(!JSON.stringify(await e.handle({op:'extensions.list'})).includes(secret))
  if(process.platform !== 'win32') assert.equal(statSync(join(dir,'managed','entries.json')).mode&0o777,0o600)
  const tool=e.forPi('project',dir,async (name,args)=>{auth={name,args}}).tools.find(tool=>tool.name.startsWith('mcp_'))
  const result=await tool.execute('',{value:'round trip'})
  assert.equal(result.content[0].text,'round trip')
  assert.equal(auth.name,'mcp.invoke')
  assert.match(auth.args.command,/round trip/)
  assert.equal(e.forPi('',dir,()=>{}).tools.some(tool=>tool.name.startsWith('mcp_')),false)
  const save = patch => e.handle({op:'extensions.save',entry:{id:found.id,version:found.version,name:found.name,transport,...patch}})
  const untouched = await save(transport === 'stdio' ? { command: config.command } : { url: config.url })
  assert.deepEqual(untouched,found, 'saving unchanged write-only configuration must keep the current runtime and discovery')
  const renamed = await save({name:'Renamed'})
  assert.deepEqual(renamed.tools,['echo'])
  assert.equal(renamed.testedAt,found.testedAt)
  const changedTools = e.forPi('project',dir,async()=>{}).tools.filter(tool=>tool.name.startsWith('mcp_'))
  assert.equal(changedTools.length,1)
  assert.equal(changedTools[0].name,tool.name)
  assert.equal(changedTools[0].label,'Renamed / echo')
  await assert.rejects(tool.execute('',{value:'stale'}),/配置已变更/)
  const off = await e.handle({op:'extensions.toggle',entry:{...renamed,enabled:false}})
  await assert.rejects(changedTools[0].execute('',{value:'stale'}),/配置已变更/)
  const adjusted = transport === 'stdio' ? {args:[...config.args,'--changed']} : {headers:{Authorization:'changed'}}
  const changed = await e.handle({op:'extensions.save',entry:{...off,enabled:true,...adjusted}})
  assert.deepEqual(changed.tools,[])
  assert.equal(changed.testedAt,undefined)
  assert.equal(e.forPi('project',dir,async()=>{}).tools.some(tool=>tool.name.startsWith('mcp_')),false)
})
