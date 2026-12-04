import { test } from 'node:test'
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { createServer } from 'node:http'
import { createInterface } from 'node:readline'
import { randomUUID } from 'node:crypto'
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'

async function start(root, origin) {
  const child=spawn(process.execPath,['runtime/paseo.mjs',root,origin],{stdio:['pipe','pipe','pipe']})
  const waiting=new Map()
  const approvals=[]
  let output=''
  child.stderr.on('data',c=>{output+=c})
  const exit=once(child,'exit')
  const ready=Promise.withResolvers()
  createInterface({input:child.stdout}).on('line',line=>{
    const event=JSON.parse(line)
    if(event.event==='ready')ready.resolve()
    if(event.event==='tool') {
      approvals.push(event.value)
      child.stdin.write(JSON.stringify({op:'tool.result',id:event.value.id,value:{ok:true}})+'\n')
    }
    const job=waiting.get(event.id)
    if(job){waiting.delete(event.id);event.error?job.reject(new Error(event.error)):job.resolve(event.value)}
  })
  exit.then(()=>{
    const error=new Error('Paseo stopped: '+output.slice(-1000))
    ready.reject(error)
    for(const job of waiting.values()) job.reject(error)
  })
  await ready.promise
  return {
    approvals,
    call(op,fields={}) {
      const id=randomUUID(), job=Promise.withResolvers()
      waiting.set(id,job)
      child.stdin.write(JSON.stringify({id,op,...fields})+'\n')
      return job.promise
    },
    async close(){child.stdin.end();await exit},
  }
}
async function until(fn) {
  for(let n=0;n<160;n++){if(await fn())return;await delay(100)}
  assert.fail('Timed out waiting for Paseo')
}

test('Paseo sessions retain titles and archives across daemon restarts and remove native transcripts', {timeout:110000}, async t=>{
  const root=mkdtempSync(join(tmpdir(),'iagent-session-'))
  const chat=randomUUID(), project='project-fixture'
  const requests=[]
  const api=createServer(async (req,res)=>{
    let raw=''
    for await(const c of req) raw+=c
    const body=JSON.parse(raw)
    requests.push(body)
    const id='resp_'+requests.length, item={id:'message_'+requests.length,type:'message',role:'assistant',content:[],status:'in_progress'}
    res.writeHead(200,{'Content-Type':'text/event-stream'})
    const event=(type,extra)=>res.write('event: '+type+'\ndata: '+JSON.stringify({type,...extra})+'\n\n')
    event('response.created',{response:{id,status:'in_progress',output:[]}})
    const mcp=body.tools?.find(tool=>tool.name.startsWith('mcp_'))
    if(mcp && requests.length===1) {
      const call={type:'function_call',id:'fc_test',call_id:'call_test',name:mcp.name,arguments:'',status:'in_progress'}
      event('response.output_item.added',{output_index:0,item:call})
      call.arguments=JSON.stringify({value:'fixture echoed a value'})
      event('response.function_call_arguments.delta',{item_id:call.id,output_index:0,delta:call.arguments})
      call.status='completed'
      event('response.function_call_arguments.done',{item_id:call.id,output_index:0,arguments:call.arguments})
      event('response.output_item.done',{item:call,output_index:0})
      event('response.completed',{response:{id,status:'completed',model:body.model,output:[call],usage:{input_tokens:4,output_tokens:1,total_tokens:5}}})
      return res.end()
    }
    event('response.output_item.added',{item,output_index:0})
    event('response.content_part.added',{item_id:item.id,output_index:0,content_index:0,part:{type:'output_text',text:'',annotations:[]}})
    event('response.output_text.delta',{item_id:item.id,content_index:0,output_index:0,delta:'done'})
    item.content=[{type:'output_text',text:'done',annotations:[]}];item.status='completed'
    event('response.output_item.done',{item,output_index:0})
    event('response.completed',{response:{id,status:'completed',model:body.model,output:[item],usage:{input_tokens:4,output_tokens:1,total_tokens:5}}})
    res.end()
  })
  api.listen(0,'127.0.0.1')
  await once(api,'listening')
  const origin='http://127.0.0.1:'+api.address().port
  let daemon=await start(root,origin)
  t.after(async()=>{await daemon?.close();api.close();rmSync(root,{recursive:true,force:true})})
  const send=()=>daemon.call('send',{chat,project,turn:randomUUID(),text:'Read draft',model:'test',group:1,key:'test-key',workdir:root})
  const idle=()=>until(async()=>!(await daemon.call('history',{chat})).busy)
  const skill=await daemon.call('extensions.save',{project,entry:{kind:'skill',body:'---\nname: draft\ndescription: Review a draft\n---\nRead carefully.'}})
  const mcp=await daemon.call('extensions.save',{project,entry:{kind:'mcp',name:'Echo',transport:'stdio',command:process.execPath,args:[resolve('tests/fixtures/management-mcp.mjs'),'--stdio']}})
  await daemon.call('extensions.test',{project,entry:mcp,workdir:root})
  await send()
  await idle()
  assert.equal(daemon.approvals.length,1)
  assert.equal(daemon.approvals[0].tool,'mcp.invoke')
  assert.ok(requests[1].input.some(item=>item.type==='function_call_output'&&JSON.stringify(item.output).includes('fixture echoed a value')))
  assert.ok(requests[0]?.tools?.some(tool=>tool.name==='read_skill'))
  const state=await daemon.call('extensions.loaded',{chat,project})
  assert.equal(state.observed.revision,state.current)
  assert.deepEqual(state.observed.skills.sort(),['draft','imagegen'])
  assert.deepEqual(state.observed.tools,['Echo / echo'])
  assert.equal(state.observed.mode,'agent')
  await daemon.call('run.set',{chat,run:{mode:'plan',expected:{mode:'agent'}}})
  await send()
  await idle()
  assert.ok(requests.at(-1).tools.some(tool=>tool.name==='read_skill'))
  assert.ok(!requests.at(-1).tools.some(tool=>tool.name.startsWith('mcp_')))
  const planLoaded=await daemon.call('extensions.loaded',{chat,project})
  assert.deepEqual(planLoaded.observed.tools,[])
  assert.deepEqual(planLoaded.observed.skills.sort(),['draft','imagegen'])
  assert.equal(planLoaded.observed.mode,'plan')
  await daemon.call('run.set',{chat,run:{mode:'agent',expected:{mode:'plan'}}})
  await daemon.call('extensions.toggle',{project,entry:{...skill,enabled:false}})
  const reloaded=await daemon.call('extensions.reload',{chat,project})
  assert.equal(reloaded.observed.revision,reloaded.current)
  assert.deepEqual(reloaded.observed.skills,['imagegen'])
  assert.deepEqual(reloaded.observed.tools,['Echo / echo'])
  await daemon.call('sessions.rename',{chat,name:'新名称'})
  assert.equal((await daemon.call('list'))[0].title,'新名称')
  await daemon.call('sessions.archive',{chat})
  assert.deepEqual(await daemon.call('list'),[])
  assert.equal((await daemon.call('sessions.list'))[0].archived,true)
  await assert.rejects(send(),/恢复归档/)
  await daemon.close();daemon=undefined
  daemon=await start(root,origin)
  const restored=(await daemon.call('sessions.list'))[0]
  assert.equal(restored.archived,true)
  assert.equal(restored.title,'新名称')
  await daemon.call('sessions.restore',{chat})
  await send()
  await idle()
  assert.equal(requests.length,4)
  assert.ok(requests.at(-1).tools.some(tool=>tool.name==='read_file'))
  const remainingSkillTool = requests.at(-1).tools.find(tool=>tool.name==='read_skill')
  assert.match(remainingSkillTool.description, /imagegen/)
  assert.doesNotMatch(remainingSkillTool.description, /draft/)
  const dir=join(root,'paseo','pi','sessions')
  assert.ok(readdirSync(dir).some(name=>name.endsWith('.jsonl')))
  await daemon.call('sessions.delete',{chat})
  assert.deepEqual(await daemon.call('sessions.list'),[])
  assert.deepEqual(readdirSync(dir).filter(name=>name.endsWith('.jsonl')),[])
  assert.equal(existsSync(join(root,'paseo','run-settings',chat+'.json')),false)
  assert.deepEqual(JSON.parse(readFileSync(join(root,'paseo','pi','removed',chat+'.json'),'utf8')),{done:true})
  await assert.rejects(send(),/已删除/)
  await daemon.call('sessions.delete',{chat})
})
