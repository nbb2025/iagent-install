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
import { describeModel, piModel } from '../runtime/coding-models.mjs'
import { bridgeRequest, hasTextDelta } from '../runtime/model-bridge.mjs'

test('model capabilities prefer the platform, preserve catalog constraints and support third-party tails', () => {
  const claude = describeModel({ id: 'alias/Claude-Opus-4.8', platform: 'composite', model_platform: 'anthropic',
    thinking_levels: ['low', 'high', 'max'], max_reasoning_effort:'high', default_pricing: { output_price: 0.00009, cache_write_1h_price: 0.000012,
      reasoning_effort_multipliers: {high:1.3} }, rate_multiplier:2, user_rate_multiplier:0.5 })
  assert.equal(claude.api, 'anthropic-messages')
  assert.equal(claude.provider, 'anthropic')
  assert.equal(claude.thinking_protocol, 'adaptive')
  assert.deepEqual(claude.thinking_levels, ['omit', 'low', 'high'])
  assert.equal(claude.thinking_level_map.off, null)
  assert.ok(claude.input.includes('image'))
  assert.ok(claude.prompt_cache)
  assert.ok(claude.input_limits)
  assert.deepEqual(claude.default_pricing.reasoning_effort_multipliers, {high:1.3})
  const model = piModel(claude, 'http://127.0.0.1')
  assert.equal(model.id, claude.id)
  assert.equal(model.api, 'anthropic-messages')
  assert.equal(model.cost.output, 45)
  assert.equal(model.cost.cacheWrite1h, 6)
  assert.equal(describeModel({id:'deepseek-v4-pro',platform:'deepseek'}).provider,'deepseek')
  assert.equal(describeModel({id:'deepseek-v4-pro',platform:'qwen-token-plan'}).provider,'qwen-token-plan')
  assert.equal(describeModel({id:'gemini-custom',platform:'google'}).api,'google-generative-ai')
  assert.equal(describeModel({id:'mistral-large-latest',platform:'mistral'}).api,'openai-completions')
  assert.equal(describeModel({id:'custom',api:'openai-completions',platform:'openai',reasoning:false}).reasoning,false)
  for (const [id, platform, api] of [
    ['MiniMax-M2.7','minimax','anthropic-messages'],
    ['kimi-k2.6','kimi','openai-completions'],
    ['mimo-v2.6-pro','xiaomi','openai-completions'],
    ['glm-4.7','zhipu','openai-completions'],
    ['grok-4.3','grok','openai-responses'],
  ]) assert.equal(describeModel({id,platform}).api,api,id)
  assert.equal(describeModel({ id: 'grok-4.3', platform: 'grok', api: 'openai-completions', api_source: 'catalog' }).api, 'openai-responses')
  assert.equal(describeModel({ id: 'MiniMax-M2.7', platform: 'minimax', api: 'openai-completions', api_source: 'catalog' }).api, 'anthropic-messages')
  assert.deepEqual(describeModel({ id: 'gpt-5.4', platform: 'openai', thinking_levels: ['omit', 'none', 'low', 'high'] }).thinking_levels, ['omit', 'off', 'low', 'high'])
})

test('bridge strips reasoning controls for omit and locates only visible text', () => {
  const model = describeModel({id:'gemini-3-flash-preview',platform:'antigravity'})
  const forwarded = bridgeRequest('v1beta/models/ignored:generateContent', 'key=local', {},
    {generationConfig:{thinkingConfig:{thinkingLevel:'HIGH'},maxOutputTokens:2048}}, {key:'device',rules:'rules'},
    {model,thinking:'omit'})
  assert.equal(forwarded.path,'antigravity/v1beta/models/gemini-3-flash-preview:generateContent')
  assert.equal(forwarded.body.generationConfig.thinkingConfig,undefined)
  assert.equal(forwarded.headers['x-goog-api-key'],'device')
  const event = value => 'data: ' + JSON.stringify(value)
  assert.equal(hasTextDelta('openai-completions',event({choices:[{delta:{reasoning_content:'hidden'}}]})),false)
  assert.equal(hasTextDelta('anthropic-messages',event({delta:{type:'thinking_delta',thinking:'hidden'}})),false)
  assert.equal(hasTextDelta('google-generative-ai',event({candidates:[{content:{parts:[{thought:true,text:'hidden'}]}}]})),false)
})

test('Paseo routes native Pi models across protocols and forks from timeline seq', {timeout:90000}, async t => {
  const captured = [], timings = [], invalidations = []
  let hold
  const api = createServer(async (req,res) => {
    try {
      let raw = ''
      for await (const chunk of req) raw += chunk
      const body = JSON.parse(raw)
      captured.push({path:req.url,headers:req.headers,body})
      const key = req.headers['x-api-key'] || req.headers['x-goog-api-key'] || req.headers.authorization
      if (key.includes('reject')) {
        res.writeHead(403,{'Content-Type':'application/json'})
        res.end(JSON.stringify({error:{message:'key rejected'}}))
        return
      }
      res.writeHead(200,{'Content-Type':'text/event-stream'})
      const event = (data, type) => res.write((type ? 'event: '+type+'\n' : '')+'data: '+JSON.stringify(data)+'\n\n')
      if (req.url === '/v1/chat/completions') {
        const delta = (value, finish_reason = null) => event({id:'cc-reused', model:body.model, choices:[{index:0,delta:value,finish_reason}]})
        delta({role:'assistant',...(hold ? {} : {reasoning_content:'internal'})})
        delta({content:'deepseek reply'})
        if (hold) await hold.promise
        if (res.destroyed) return
        delta({},'stop')
        res.end('data: [DONE]\n\n')
      } else if (req.url === '/v1/messages') {
        const send = (type, value) => event({type,...value},type)
        send('message_start',{message:{id:'msg-'+captured.length,type:'message',role:'assistant',model:body.model,content:[],usage:{input_tokens:4,output_tokens:0}}})
        send('content_block_start',{index:0,content_block:{type:'text',text:''}})
        send('content_block_delta',{index:0,delta:{type:'text_delta',text:'claude reply'}})
        send('content_block_stop',{index:0})
        send('message_delta',{delta:{stop_reason:'end_turn'},usage:{output_tokens:4}})
        send('message_stop',{})
        res.end()
      } else {
        event({candidates:[{index:0,content:{role:'model',parts:[{text:'gemini reply'}]},finishReason:'STOP'}],
          usageMetadata:{promptTokenCount:4,candidatesTokenCount:4,totalTokenCount:8}})
        res.end()
      }
    } catch { res.destroy() }
  })
  api.listen(0,'127.0.0.1')
  await once(api,'listening')
  const dir=await mkdtemp(join(tmpdir(),'iagent-protocols-'))
  const child=spawn(process.execPath,['runtime/paseo.mjs',dir,'http://127.0.0.1:'+api.address().port])
  const exit=once(child,'exit')
  t.after(async () => {
    child.stdin.end()
    const timer=setTimeout(()=>child.kill(),5000)
    await exit
    clearTimeout(timer)
    await Promise.all([rm(dir,{force:true,recursive:true}),new Promise(done=>api.close(done))])
  })
  const ready=Promise.withResolvers(), pending=new Map()
  let stderr=''
  child.stderr.on('data',chunk=>{stderr=(stderr+chunk).slice(-8000)})
  createInterface({input:child.stdout}).on('line',line=>{
    const packet=JSON.parse(line)
    if (packet.event==='ready') ready.resolve()
    if (packet.event==='timing') timings.push(packet.value)
    if (packet.event==='tool' && packet.value.tool==='credentials.invalidate') invalidations.push(packet.value)
    const job=pending.get(packet.id)
    if (job) {
      pending.delete(packet.id)
      if (packet.error) job.reject(new Error(packet.error))
      else job.resolve(packet.value)
    }
  })
  exit.then(()=>{
    const error=new Error('Paseo exited '+stderr)
    ready.reject(error)
    for(const job of pending.values()) job.reject(error)
  })
  const rpc=(op,args={})=>{
    const id=randomUUID(), job=Promise.withResolvers()
    pending.set(id,job)
    child.stdin.write(JSON.stringify({id,op,...args})+'\n')
    return job.promise
  }
  await ready.promise
  const chat=randomUUID()
  async function idle(target=chat, accepts=()=>true) {
    let page
    for (let i=0;i<200;i++) {
      page=await rpc('history',{chat:target})
      if (!page.busy && accepts(page)) return page
      await sleep(75)
    }
    throw new Error('Paseo timed out '+JSON.stringify(page?.messages.slice(-4))+' '+stderr)
  }
  const send = async (modelInfo,text,key='device-key') => {
    const turn=randomUUID()
    await rpc('send',{chat,turn,group:modelInfo.group_id,project:'',workdir:dir,key,model:modelInfo.id,modelInfo,text,rules:'[AGENTS.md] fixture rule'})
    const page=await idle(chat, ({messages})=>{
      const prompt=messages.findLast(message=>message.role==='user' && message.text===text)
      return prompt && messages.some(message=>message.role==='assistant' && message.seq>prompt.seq &&
        message.source && message.source.status!=='streaming')
    })
    return {turn,page}
  }
  await rpc('run.set',{chat,run:{thinking:'high',expected:{thinking:'omit',modelKey:''}}})
  const deepseek={id:'deepseek-v4-pro',platform:'deepseek',group_id:4,group_name:'DeepSeek group'}
  const claude={id:'claude-opus-4-8',platform:'anthropic',group_id:6,group_name:'Claude group'}
  const gemini={id:'gemini-3-flash-preview',platform:'gemini',group_id:7,group_name:'Gemini group'}
  for (const [model,path,reply] of [
    [deepseek,'/v1/chat/completions','deepseek reply'],
    [claude,'/v1/messages','claude reply'],
    [gemini,'/v1beta/models/gemini-3-flash-preview:streamGenerateContent?alt=sse','gemini reply'],
  ]) {
    const {turn,page}=await send(model,'question about '+model.id)
    assert.equal(captured.at(-1)?.path,path,JSON.stringify(page.messages))
    const metadata = page.messages.find(m=>m.text===reply)?.source
    const selected = describeModel(model)
    assert.deepEqual([metadata?.model, metadata?.groupId, metadata?.groupName, metadata?.api, metadata?.status],
      [model.id, String(model.group_id), model.group_name, selected.api, 'done'], JSON.stringify(page.messages))
    assert.ok(Number.isInteger(metadata.durationMs) && metadata.durationMs >= 0)
    if (model !== deepseek) assert.deepEqual([metadata.inputTokens, metadata.outputTokens], [4, 4])
    assert.match(JSON.stringify(captured.at(-1).body),/fixture rule/)
    assert.ok(timings.some(value=>value.turn===turn && value.phase==='textRequested'))
    assert.ok(timings.some(value=>value.turn===turn && value.phase==='firstToken'))
  }
  assert.equal(captured[0].headers.authorization,'Bearer device-key')
  assert.equal(captured[0].body.reasoning_effort,'high')
  assert.equal(captured[0].body.thinking.type,'enabled')
  assert.equal(captured[1].headers['x-api-key'],'device-key')
  assert.equal(captured[1].headers['anthropic-version'],'2023-06-01')
  assert.equal(captured[1].body.thinking.type,'adaptive')
  assert.equal(captured[1].body.output_config.effort,'high')
  assert.equal(captured[2].headers['x-goog-api-key'],'device-key')
  assert.equal(captured[2].body.generationConfig.thinkingConfig.thinkingLevel,'HIGH')

  const messages=(await idle()).messages
  const replies = messages.filter(message => message.role === 'assistant')
  assert.deepEqual(replies.map(message => [message.source.model, message.source.groupName]), [
    [deepseek.id, deepseek.group_name], [claude.id, claude.group_name], [gemini.id, gemini.group_name],
  ])
  const older = await rpc('history', { chat, before: replies.at(-1).seq })
  assert.deepEqual(older.messages.filter(message => message.role === 'assistant').map(message => message.source), replies.slice(0,-1).map(message => message.source))
  for (const message of [
    messages.find(m=>m.role==='user' && m.text.includes(claude.id)),
    messages.find(m=>m.role==='assistant' && m.text==='gemini reply'),
  ]) {
    const id=randomUUID()
    const payload={chat,entry:{id,seq:message.seq}}
    assert.deepEqual(await rpc('session.fork',payload),{id})
    assert.deepEqual(await rpc('session.fork',payload),{id})
    const {entries}=await rpc('session.overview',{chat:id})
    assert.equal(entries[0].text,message.text)
    const forked = await idle(id)
    assert.deepEqual(forked.messages.filter(row => row.role === 'assistant').map(row => row.source),
      replies.filter(row => row.seq <= message.seq).map(row => row.source))
  }
  const failed = await send(claude,'check error handling','reject-key')
  assert.ok(failed.page.messages.some(m=>m.source?.groupName===claude.group_name && m.source.status==='failed' && m.source.finishReason==='error'), JSON.stringify(failed.page.messages))
  assert.equal(invalidations.length,1)
  assert.equal(invalidations[0].group,claude.group_id)

  hold = Promise.withResolvers()
  try {
    await rpc('send', { chat, turn: randomUUID(), group: deepseek.group_id, project: '', workdir: dir,
      key: 'device-key', model: deepseek.id, modelInfo: deepseek, text: 'interrupt this reply' })
    let streaming
    for (let i=0;i<100 && !streaming;i++) {
      streaming=(await rpc('history',{chat})).messages.find(m=>m.source?.status==='streaming' && m.text==='deepseek reply')
      if (!streaming) await sleep(50)
    }
    assert.equal(streaming?.source.groupName,deepseek.group_name, JSON.stringify((await rpc('history',{chat})).messages))
    await rpc('stop',{chat})
    const stopped=await idle()
    assert.ok(stopped.messages.some(m => m.source?.status === 'failed' && m.source.groupName === claude.group_name), 'failed reply survived a provider reload')
    const row=stopped.messages.find(m=>m.seq===streaming.seq)
    assert.deepEqual([row?.source?.model,row?.source?.groupName,row?.source?.status,row?.source?.finishReason],
      [deepseek.id,deepseek.group_name,'cancelled','aborted'], JSON.stringify(stopped.messages))
  } finally { hold.resolve(); hold = undefined }

  const alternative = { ...deepseek, group_id: 9, group_name: 'Alternate DeepSeek group' }
  const { page } = await send(alternative, 'same model, same text and same provider ID in another group')
  const repeated = page.messages.filter(m => m.text === 'deepseek reply')
  assert.deepEqual(repeated.map(m => [m.source.groupName, m.source.status]), [
    [deepseek.group_name, 'done'], [deepseek.group_name, 'cancelled'], [alternative.group_name, 'done'],
  ])
  const branch = randomUUID()
  await rpc('session.fork', { chat, entry: { id: branch, seq: repeated.at(-1).seq } })
  const reopened = await idle(branch)
  assert.deepEqual(reopened.messages.filter(m => m.text === 'deepseek reply').map(m => m.source),
    repeated.map(m => m.source))
})
