import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { once } from 'node:events'
import { mkdtemp, rm } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { setTimeout as sleep } from 'node:timers/promises'
import { test } from 'node:test'

const declaredTools = request => [...(request.tools || []),
  ...(request.input || []).flatMap(item => item.tools || [])]

test('Paseo uses per-chat Pi configuration and enforces a persistent goal request budget', {timeout: 120000}, async t => {
  const calls = []
  const searches = [], invalidations = [], generated = []
  const chatAuthorizations = [], imageResolutions = [], imageInvalidations = []
  const pixel = 'iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAAEElEQVR4nGP4z8AARAwQCgAf7gP9i18U1AAAAABJRU5ErkJggg=='
  let rejectSearch = false
  let rejectImage = false
  let answer = '需要继续核对'
  let gate
  let denyGrant = false
  let checks = 0
  const api = createServer(async (req,res) => {
    try {
      if (req.url === '/site-api/image-config') {
        res.writeHead(404).end()
        return
      }
      let body = ''
      for await (const part of req) body += part
      const request = JSON.parse(body)
      if (req.url === '/images/generations') {
        generated.push({ request, authorization: req.headers.authorization })
        if (rejectImage) {
          res.writeHead(403, { 'Content-Type': 'application/json' })
          res.end(JSON.stringify({ error: { code: 'group_not_allowed', message: 'fixture image group denied' } }))
          return
        }
        res.writeHead(200, { 'Content-Type': 'application/json' })
        res.end(JSON.stringify({ data: [{ b64_json: pixel }] }))
        return
      }
      if (request.tools?.some(tool => tool.type === 'web_search')) {
        searches.push({ request, authorization: req.headers.authorization, path: req.url })
        if (rejectSearch) {
          res.writeHead(403, { 'Content-Type': 'application/json' })
          res.end(JSON.stringify({ error: { message: 'fixture search denied' } }))
          return
        }
        res.writeHead(200, { 'Content-Type': 'application/json' })
        res.end(JSON.stringify({ output: [
          { type: 'web_search_call', id: 'search_1', status: 'completed' },
          { type: 'message', content: [{ type: 'output_text', text: 'Hosted search result',
            annotations: [{ type: 'url_citation', url: 'https://example.test/docs', title: 'Docs' }] }] },
        ] }))
        return
      }
      calls.push(request)
      chatAuthorizations.push(req.headers.authorization)
      if (gate) await gate.promise
      if (res.destroyed) return
      const n = calls.length
      const item = {type:'message', id:'msg_'+n, role:'assistant',status:'in_progress',content:[]}
      const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({type,...data})}\n\n`)
      res.writeHead(200,{'Content-Type':'text/event-stream'})
      event('response.created',{response:{id:'resp_'+n,status:'in_progress',output:[]}})
      const userPrompt = request.input?.findLast(message => message.role === 'user')
      const prompt = JSON.stringify(userPrompt || '')
      const requestedTool = prompt.includes('HOSTED_SEARCH_FIXTURE') ? 'web_search'
        : prompt.includes('GENERATED_IMAGE_FIXTURE') ? 'generate_images' : ''
      if (requestedTool && declaredTools(request).some(tool => tool.name === requestedTool) &&
          !request.input.slice(request.input.indexOf(userPrompt) + 1).some(message => message.type === 'function_call_output')) {
        const call = { type: 'function_call', id: 'fc_' + n, call_id: 'call_' + n, name: requestedTool, arguments: '', status: 'in_progress' }
        const args = JSON.stringify(requestedTool === 'web_search'
          ? { query: '  hosted query  ' } : { items: [{ prompt: 'A sample image', images: null }] })
        event('response.output_item.added', { output_index: 0, item: call })
        event('response.function_call_arguments.delta', { item_id: call.id, output_index: 0, delta: args })
        event('response.function_call_arguments.done', { item_id: call.id, output_index: 0, arguments: args })
        Object.assign(call, { arguments: args, status: 'completed' })
        event('response.output_item.done', { output_index: 0, item: call })
        event('response.completed', { response: { id: 'resp_' + n, status: 'completed', model: request.model,
          output: [call], usage: { input_tokens: 7, output_tokens: 5, total_tokens: 12 } } })
        res.end()
        return
      }
      event('response.output_item.added',{output_index:0,item})
      event('response.content_part.added',{item_id:item.id,output_index:0,content_index:0,part:{type:'output_text',text:'',annotations:[]}})
      event('response.output_text.delta',{item_id:item.id,output_index:0,content_index:0,delta:answer})
      item.content=[{type:'output_text',text:answer,annotations:[]}]
      item.status='completed'
      event('response.output_item.done',{output_index:0,item})
      event('response.completed',{response:{id:'resp_'+n,status:'completed',model:request.model,output:[item],usage:{input_tokens:7,output_tokens:5,total_tokens:12}}})
      res.end()
    } catch { res.destroy() }
  })
  api.listen(0,'127.0.0.1')
  await once(api,'listening')
  const dir = await mkdtemp(join(tmpdir(),'iagent-policy-'))
  const processHandle = spawn(process.execPath,['runtime/paseo.mjs',dir,'http://127.0.0.1:'+api.address().port])
  const closed = once(processHandle,'exit')
  t.after(async () => {
    processHandle.stdin.end()
    const timer = setTimeout(() => processHandle.kill(), 5000)
    await closed
    clearTimeout(timer)
    await Promise.all([rm(dir,{force:true,recursive:true}),new Promise(done=>api.close(done))])
  })
  const stdout = createInterface({input:processHandle.stdout})
  const pending = new Map()
  const ready = Promise.withResolvers()
  let errors = ''
  processHandle.stderr.on('data',chunk=>{errors=String(chunk).slice(-5000)})
  stdout.on('line',line=>{
    const msg = JSON.parse(line)
    if (msg.event === 'ready') ready.resolve()
    if (msg.event === 'tool' && msg.value.tool === 'credentials.refresh') {
      checks++
      processHandle.stdin.write(JSON.stringify({op:'tool.result',id:msg.value.id,...(denyGrant ? {error:'已撤销该分组'} : {value:'test-only'})})+'\n')
    }
    if (msg.event === 'tool' && msg.value.tool === 'credentials.invalidate') invalidations.push(msg.value)
    if (msg.event === 'tool' && msg.value.tool === 'credentials.image.resolve') {
      imageResolutions.push(msg.value)
      const value = { groupId: 4, model: msg.value.imageAutomatic ? 'gpt-image-2.5-sunburst' : msg.value.model,
        key: 'image-fixture-key', cacheVersion: 8,
        protocol: 'openai-images', canGenerate: true, canEdit: true }
      processHandle.stdin.write(JSON.stringify({ op: 'tool.result', id: msg.value.id, value }) + '\n')
    }
    if (msg.event === 'tool' && msg.value.tool === 'credentials.image.invalidate') {
      imageInvalidations.push(msg.value)
      processHandle.stdin.write(JSON.stringify({ op: 'tool.result', id: msg.value.id, value: null }) + '\n')
    }
    const job = pending.get(msg.id)
    if (job) {pending.delete(msg.id); msg.error ? job.reject(new Error(msg.error)) : job.resolve(msg.value)}
  })
  closed.then(()=>{const e=new Error('Paseo exited '+errors); ready.reject(e); for(const job of pending.values()) job.reject(e)})
  const rpc = (op,args={})=>{
    const id=randomUUID(), job=Promise.withResolvers()
    pending.set(id,job);processHandle.stdin.write(JSON.stringify({id,op,...args})+'\n')
    return job.promise
  }
  await ready.promise
  const chat=randomUUID()
  const model={id:'gpt-6.2-sol',group_id:2,context_length:28000,max_output_tokens:2048}
  const send=(resumeGoal=false,extras={})=>rpc('send',{chat,turn:randomUUID(),model:model.id,group:2,modelInfo:model,project:'',workdir:dir,key:'test-only',text:'核对验收条件',resumeGoal,...extras})
  async function idle(target = chat) {
    for(let i=0;i<250;i++) {
      const page=await rpc('history',{chat:target})
      if (!page.busy) return page
      await sleep(120)
    }
    throw new Error('会话超时 '+errors)
  }
  async function fields() {
    const state=await rpc('run.get',{chat})
    return {mode:state.mode,permission:state.permission,thinking:state.thinking,
      criteria:state.goal.criteria,maxTurns:state.goal.maxTurns,used:state.goal.used,
      goalStatus:state.goal.status,modelKey:state.model ? state.model.group_id + '/' + state.model.id : ''}
  }
  async function configure(patch, expected) {
    return rpc('run.set',{chat,run:{...patch,expected:expected || await fields()}})
  }
  await configure({mode:'goal',permission:'ask',criteria:'验证示例值',maxTurns:2,thinking:'low'})
  await send()
  // No browser command or history subscription is present while the daemon advances.
  // First load from a Windows installation disk can take longer than later turns.
  const coldStartDeadline = Date.now() + 60000
  while (calls.length < 2 && Date.now() < coldStartDeadline) await sleep(100)
  assert.equal(calls.length,2,JSON.stringify((await rpc('history',{chat})).messages) + errors)
  const first=await idle()
  const state=await rpc('run.get',{chat})
  assert.equal(calls.length,2,JSON.stringify(first.messages))
  assert.equal(state.goal.status,'paused')
  assert.equal(state.goal.used,2)
  assert.equal(calls[0].model,model.id)
  assert.ok(!declaredTools(calls[0]).some(tool => ['generate_images', 'computer_use'].includes(tool.name)))
  assert.equal(calls[0].reasoning.effort,'low')
  assert.match(JSON.stringify(calls[0]),/验证示例值/)
  assert.equal((await rpc('list'))[0].group,2)
  await assert.rejects(send(true),/预算/)
  const stale=await fields()
  await configure({maxTurns:3},stale)
  // Another browser's unrelated change must preserve the paused goal and its budget.
  const merged=await configure({thinking:'medium'},stale)
  assert.deepEqual([merged.goal.status,merged.goal.used,merged.goal.maxTurns],['paused',2,3])
  await assert.rejects(configure({maxTurns:4},stale),/其他设备更新/)
  await assert.rejects(configure({criteria:'旧窗口更改验收条件'},stale),/其他设备更新/)
  await assert.rejects(rpc('run.set',{chat,run:{maxTurns:4}}),/刷新工作台/)
  assert.equal((await rpc('run.get',{chat})).goal.maxTurns,3)
  answer='验收完成：示例值等于 4'
  await send(true)
  await idle()
  assert.equal((await rpc('run.get',{chat})).goal.status,'completed')
  assert.equal(calls.length,3)
  await configure({mode:'plan',thinking:'omit'})
  await send()
  const final = await idle()
  assert.equal(calls.length,4,JSON.stringify(final.messages))
  assert.equal(calls[3].reasoning,undefined)
  assert.ok(!declaredTools(calls[3]).some(tool => ['generate_images', 'computer_use'].includes(tool.name)))
  assert.match(JSON.stringify(calls[3]),/Read-only planning mode/)
  const plan = await rpc('run.get',{chat})
  assert.equal(plan.plan.status,'proposed')
  await assert.rejects(send(false,{approvePlan:true,project:randomUUID()}),/此对话已关联其他项目/)
  assert.deepEqual(await rpc('run.get',{chat}),plan)
  await send(false,{approvePlan:true})
  await idle()
  assert.equal((await rpc('run.get',{chat})).mode,'agent')
  assert.doesNotMatch(JSON.stringify(calls.at(-1).instructions || calls.at(-1).input[0]),/Read-only planning mode/)

  await configure({mode:'goal',criteria:'检查新目标',maxTurns:5})
  denyGrant=true
  const count=calls.length
  await send(false,{user:7,sessionToken:'test-session',grantCheckedAt:1})
  await idle()
  assert.equal(checks,1)
  assert.equal(calls.length,count)
  assert.match((await rpc('run.get',{chat})).goal.reason,/撤销/)
  gate=Promise.withResolvers()
  denyGrant=false
  await send(true,{user:7,sessionToken:'test-session',grantCheckedAt:1})
  for (let i=0;i<100 && calls.length===count;i++) await sleep(100)
  assert.equal(calls.length,count+1)
  const paused=await rpc('goal.pause',{chat})
  gate.resolve(); gate=undefined
  assert.equal(paused.goal.status,'paused')
  const stopped=await rpc('goal.stop',{chat})
  assert.equal(stopped.goal.status,'stopped')
  await assert.rejects(send(true),/只能恢复/)
  await configure({mode:'agent'})
  const replacement={id:'another-responses-model',api:'openai-responses',name:'Second model',group_id:4,context_length:16000,max_output_tokens:1200}
  await send(false,{model:replacement.id,group:4,modelInfo:replacement})
  await idle()
  assert.equal(calls.at(-1).model,replacement.id)
  const [record]=await rpc('list')
  assert.equal(record.model,replacement.id)
  assert.equal(record.group,4)
  assert.equal((await rpc('run.get',{chat})).model.context_length,16000)

  const overview=await rpc('session.overview',{chat})
  assert.ok(overview.entries.length>0)
  assert.ok(overview.input>0)
  const search=await rpc('session.search',{entry:{query:'示例值'}})
  assert.equal(search.results[0].chat,chat)
  const marker=overview.entries.filter(e=>e.role==='assistant').at(-1)
  const branch=randomUUID()
  await rpc('session.fork',{chat,entry:{id:branch,entry:marker.entry}})
  assert.ok((await rpc('list')).some(r=>r.id===branch))
  const branchOverview=await rpc('session.overview',{chat:branch})
  assert.equal(branchOverview.entries[0].entry,marker.entry)
  assert.ok(branchOverview.entries.length<overview.entries.length)
  await send(false,{chat:branch,text:'验证分支',rules:'[AGENTS.md] branch-rule-loaded'})
  for(let i=0;i<400 && (await rpc('history',{chat:branch})).busy;i++) await sleep(100)
  assert.match(JSON.stringify(calls.at(-1)),/branch-rule-loaded/)
  const transcript=await rpc('history',{chat:branch})
  assert.ok(transcript.messages.some(m=>m.text.includes('验证分支')))
  assert.ok(transcript.messages.some(m=>m.text.includes(marker.text)),JSON.stringify(transcript.messages))
  const queueId=randomUUID()
  gate=Promise.withResolvers()
  await send(false,{text:'等待下一步'})
  await rpc('session.queue',{chat,entry:{id:queueId,action:'add',text:'排队指令'}})
  await rpc('session.queue',{chat,entry:{id:queueId,action:'add',text:'排队指令'}})
  assert.equal((await rpc('session.overview',{chat})).items.length,1)
  gate.resolve(); gate=undefined
  for(let i=0;i<400;i++){const page=await rpc('history',{chat}); if(!page.busy && page.messages.some(m=>m.text==='排队指令')) break; await sleep(100)}
  assert.equal((await rpc('session.overview',{chat})).items.length,0)
  assert.ok((await rpc('history',{chat})).messages.some(m=>m.text==='排队指令'))

  // A live steer reaches the provider without interrupting the held response.
  assert.deepEqual(await rpc('session.queue',{chat,entry:{id:queueId,action:'add',onlyWhileRunning:true,text:'排队指令'}}),{ok:true})
  assert.deepEqual(await rpc('session.queue',{chat,entry:{id:randomUUID(),action:'add',onlyWhileRunning:true,text:'正常发送'}}),{idle:true})
  const beforeSteer=calls.length
  gate=Promise.withResolvers()
  await send(false,{text:'接收补充说明'})
  for(let i=0;i<200 && calls.length===beforeSteer;i++) await sleep(50)
  const steerId=randomUUID()
  await rpc('session.steer',{chat,entry:{id:steerId,text:'保留旧文件'}})
  await rpc('session.steer',{chat,entry:{id:steerId,text:'保留旧文件'}})
  gate.resolve();gate=undefined
  const guided=await idle()
  assert.equal(guided.messages.filter(m=>m.role==='user' && m.text==='保留旧文件').length,1)
  // Real native compaction needs older turns exceeding the SDK's recent-token floor.
  for(let i=0;i<3;i++) {
    await send(false,{text:'context-section-'+i+' '+'a test sentence. '.repeat(6200)})
    await idle()
  }
  await send(false,{text:'/compact',compact:true})
  await idle()
  for(let i=0;i<60 && !(await rpc('session.overview',{chat})).compactions.length;i++) await sleep(100)
  assert.ok((await rpc('session.overview',{chat})).compactions.length>0,JSON.stringify((await rpc('history',{chat})).messages.map(m=>[m.role,m.text.slice(0,130)])))

  const imageChat=randomUUID(), mediaTurn=randomUUID()
  await send(false,{chat:imageChat,turn:mediaTurn,text:'请检查附件',modelInfo:{...model,input:['text','image']},attachments:[
    {type:'text',mime:'text/plain',name:'sample.ts#L4',data:'const attachmentProbe = 42'},
    {type:'image',mime:'image/png',name:'截图.png',data:pixel}]})
  let mediaHistory
  for(let i=0;i<400;i++) {mediaHistory=await rpc('history',{chat:imageChat});if(!mediaHistory.busy)break;await sleep(100)}
  assert.ok(JSON.stringify(calls.at(-1).input).includes('attachmentProbe'))
  assert.match(JSON.stringify(calls.at(-1).input),/input_image/,JSON.stringify(calls.at(-1).input).slice(-3200))
  assert.match(mediaHistory.messages.find(m=>m.role==='user').text,/iagent-file:/)
  assert.equal((await rpc('chat.attachment',{chat:imageChat,turn:mediaTurn,index:1})).data,pixel)
  await assert.rejects(rpc('chat.attachment',{chat,turn:mediaTurn,index:1}),/找不到/)

  const searchChat = randomUUID()
  const searchModel = { id: 'fixture-search-model', platform: 'openai', api: 'openai-responses', group_id: 2 }
  await rpc('run.set', { chat: searchChat, run: { mode: 'plan', expected: { mode: 'agent' } } })
  assert.equal((await rpc('run.get', { chat: searchChat })).webSearch, true)
  const lookup = async () => {
    await send(false, { chat: searchChat, model: searchModel.id, modelInfo: searchModel,
      text: 'HOSTED_SEARCH_FIXTURE', user: 7, sessionToken: 'test-session', grantCheckedAt: 1, key: 'stale-key' })
    return idle(searchChat)
  }
  const searchPage = await lookup()
  assert.equal(searches.length, 1, JSON.stringify({
    tools: calls.at(-1).tools, input: calls.at(-1).input?.slice(-3), messages: searchPage.messages.slice(-3),
  }).slice(-4000))
  assert.equal(searches[0].path, '/v1/responses')
  assert.equal(searches[0].authorization, 'Bearer test-only')
  assert.equal(searches[0].request.model, searchModel.id)
  assert.equal(searches[0].request.input[0].content, 'hosted query')
  const output = calls.at(-1).input.findLast(message => message.type === 'function_call_output').output
  assert.deepEqual(JSON.parse(output), {
    query: 'hosted query', content: 'Hosted search result',
    citations: [{ url: 'https://example.test/docs', title: 'Docs' }], webSearchCalls: 1,
  })

  rejectSearch = true
  await lookup()
  assert.equal(searches.length, 2)
  assert.deepEqual(invalidations.map(({ group, user }) => ({ group, user })), [{ group: 2, user: 7 }])
  assert.match(JSON.stringify(calls.at(-1).input.findLast(message => message.type === 'function_call_output')), /fixture search denied/)

  await rpc('run.set', { chat: searchChat, run: { webSearch: false, expected: { webSearch: true } } })
  await lookup()
  assert.equal(searches.length, 2)
  assert.ok(!calls.at(-1).tools?.some(tool => tool.name === 'web_search'))
  assert.equal(imageResolutions.length, 0)
  assert.deepEqual((await rpc('capabilities.get')).imageGeneration,
    { defaultModel: 'gpt-image-1', groupId: null, model: '', selectionVersion: 1 })
  const selection = { groupId: 4, model: 'gpt-image-2.6-sunburst' }
  assert.deepEqual((await rpc('capabilities.set', { capabilities: { imageGeneration: selection } })).imageGeneration,
    { ...selection, defaultModel: 'gpt-image-1', selectionVersion: 1 })
  await send(false, { chat: imageChat, text: 'GENERATED_IMAGE_FIXTURE', user: 7,
    sessionToken: 'test-session', grantCheckedAt: 1, key: 'stale-key' })
  const generatedPage = await idle(imageChat)
  assert.deepEqual(generated, [{ request: { model: selection.model, prompt: 'A sample image', n: 1,
    size: '1024x1024', quality: 'high', output_format: 'png', moderation: 'auto' }, authorization: 'Bearer image-fixture-key' }], JSON.stringify({
    requests: calls.slice(-6).map(call => ({ model: call.model, tools: declaredTools(call).map(tool => tool.name),
      user: JSON.stringify(call.input?.findLast(m => m.role === 'user')?.content || '').slice(0, 140) })),
    messages: generatedPage.messages.slice(-3),
  }).slice(-5000) + errors)
  const imageOutput = calls.at(-1).input.findLast(message => message.type === 'function_call_output').output
  const preparedImage = JSON.parse(imageOutput).results[0]
  assert.equal(imageResolutions.length, 1)
  const { group, imageGroupId, user, sessionToken, model: imageModel, overrideModel } = imageResolutions[0]
  assert.deepEqual([group, imageGroupId, user, sessionToken, imageModel, overrideModel], [2, 4, 7, 'test-session', selection.model, ''])
  assert.equal(chatAuthorizations.at(-1), 'Bearer test-only')
  assert.equal(preparedImage.status, 'succeeded')
  assert.ok(generatedPage.messages.some(message => message.tool === 'generate_images' &&
    message.text.includes(preparedImage.fileName)), JSON.stringify(generatedPage.messages.slice(-3)))
  assert.ok(!imageOutput.includes(pixel))
  const imageArgs = { chat: imageChat, path: preparedImage.fileName }
  assert.deepEqual(await rpc('chat.generatedImage', imageArgs), {
    name: preparedImage.fileName, mimeType: 'image/png', bytes: preparedImage.bytes, data: pixel,
  })
  assert.deepEqual(await rpc('chat.generatedImage', { ...imageArgs, offset: 0, limit: 512 * 1024 }), {
    name: preparedImage.fileName, mimeType: 'image/png', bytes: preparedImage.bytes, offset: 0,
    chunkBytes: preparedImage.bytes, eof: true, data: pixel,
  })
  await assert.rejects(rpc('chat.generatedImage', { chat: imageChat, path: '../' + preparedImage.fileName }), /文件名无效/)

  rejectImage = true
  const rejectedChat = randomUUID()
  await send(false, { chat: rejectedChat, text: 'GENERATED_IMAGE_FIXTURE', user: 7,
    sessionToken: 'test-session', grantCheckedAt: Date.now(), key: 'active-chat-key' })
  await idle(rejectedChat)
  assert.equal(imageResolutions.length, 2)
  assert.equal(generated.length, 2)
  assert.equal(generated.at(-1).authorization, 'Bearer image-fixture-key')
  assert.equal(chatAuthorizations.at(-1), 'Bearer active-chat-key')
  assert.deepEqual(imageInvalidations.map(({ user, imageGroupId, cacheVersion }) => [user, imageGroupId, cacheVersion]), [[7, 4, 8]])
  assert.deepEqual(invalidations.map(({ group }) => group), [2])
  const denial = JSON.parse(calls.at(-1).input.findLast(message => message.type === 'function_call_output').output).results[0]
  assert.deepEqual([denial.stage, denial.httpStatus, denial.groupId, denial.upstreamCode], ['upstream', 403, 4, 'group_not_allowed'])
  await rpc('run.set', { chat: imageChat, run: { mode: 'plan', expected: { mode: 'agent' } } })
  await send(false, { chat: imageChat, text: 'GENERATED_IMAGE_FIXTURE' })
  await idle(imageChat)
  assert.equal(generated.length, 2)
  assert.equal(imageResolutions.length, 2)
  assert.ok(!declaredTools(calls.at(-1)).some(tool => tool.name === 'generate_images'))

  rejectImage = false
  await rpc('capabilities.set', { capabilities: { imageGeneration: { groupId: null, model: '' } } })
  const automaticChat = randomUUID()
  await send(false, { chat: automaticChat, text: 'GENERATED_IMAGE_FIXTURE', user: 7,
    sessionToken: 'test-session', grantCheckedAt: Date.now(), key: 'active-chat-key' })
  await idle(automaticChat)
  assert.equal(imageResolutions.length, 3)
  assert.deepEqual([imageResolutions[2].model, imageResolutions[2].imageAutomatic], ['gpt-image-1', true])
  assert.equal(generated.length, 3)
  assert.equal(generated[2].request.model, 'gpt-image-2.5-sunburst')
})
