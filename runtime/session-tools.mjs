import { createHash, randomUUID } from 'node:crypto'
import { mkdirSync, readFileSync, readdirSync, realpathSync, renameSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { Worker } from 'node:worker_threads'
import { basename, dirname, join } from 'node:path'
import { SessionManager } from '@earendil-works/pi-coding-agent'

const uuid = /^[a-f\d]{8}(?:-[a-f\d]{4}){3}-[a-f\d]{12}$/i
const messageEntry = entry => entry.type === 'message' && ['user','assistant'].includes(entry.message.role)
const cleanText = text => {
  if (typeof text !== 'string' || !text.trim() || Buffer.byteLength(text) > 128 * 1024) throw new Error('请输入有效消息')
  return text.trim()
}

export function createSessionTools({piHome,daemon,driver,settings,sessions,running,changed,timelineMessage}) {
  const directory = join(piHome,'sessions')
  const queueDirectory = join(piHome,'outbox')
  mkdirSync(queueDirectory,{recursive:true, mode:0o700})
  const queueState = new Map()
  function queue(chat) {
    if (!uuid.test(chat)) throw new Error('无效会话')
    if (!queueState.has(chat)) {
      let data = {items:[],delivered:[]}
      try { data = JSON.parse(readFileSync(join(queueDirectory,chat+'.json'),'utf8')) }
      catch (error) { if (error.code !== 'ENOENT') throw error }
      queueState.set(chat,data)
    }
    return queueState.get(chat)
  }
  const version = items => createHash('sha256').update(JSON.stringify(items)).digest('hex')
  function commit(chat, data) {
    const file = join(queueDirectory,chat+'.json'), temp = file+'.'+randomUUID()+'.tmp'
    writeFileSync(temp, JSON.stringify(data), {mode:0o600})
    renameSync(temp,file)
    queueState.set(chat,data)
    changed()
  }
  function delivered(chat,id) {
    const data=queue(chat)
    if (data.delivered.includes(id)) return
    commit(chat,{items:data.items.filter(item=>item.id!==id),delivered:[...data.delivered.slice(-63),id]})
  }
  function mutate(chat,entry) {
    const data=queue(chat), items=[...data.items]
    if (!uuid.test(entry.id)) throw new Error('无效消息')
    const index=items.findIndex(v=>v.id===entry.id)
    if (data.delivered.includes(entry.id)) return
    if (entry.action==='add') {
      const text=cleanText(entry.text)
      if (index!==-1 && items[index].text===text) return
      if (index!==-1 || items.length>=24) throw new Error('待发队列已满或标识冲突')
      items.push({id:entry.id,text})
    } else {
      if (entry.version!==version(items) || index<0) throw new Error('待发队列已更新，请刷新后重试')
      if (entry.action==='edit') items[index]={id:entry.id,text:cleanText(entry.text)}
      else if (entry.action==='remove') items.splice(index,1)
      else if (entry.action==='up' && index>0) [items[index-1],items[index]]=[items[index],items[index-1]]
      else if (entry.action==='down' && index+1<items.length) [items[index+1],items[index]]=[items[index],items[index+1]]
      else throw new Error('无法移动此消息')
    }
    commit(chat,{...data,items})
  }
  async function owned(chat) {
    if (!uuid.test(chat)) throw new Error('无效会话')
    sessions.ensureOpen(chat)
    const r=await daemon.agentStorage.get(chat)
    if (!r || r.internal || r.provider!=='pi') throw new Error('请先选择已有会话')
    return r
  }
  function nativeFile(record) {
    const sessionId=record.persistence?.sessionId
    if (!sessionId || !uuid.test(sessionId)) return
    let file=record.persistence.nativeHandle
    if (!file) {
      let names
      try { names=readdirSync(directory) } catch(error) { if(error.code==='ENOENT') return; throw error }
      const name=names.find(name=>name.endsWith('_'+sessionId+'.jsonl'))
      if (!name) return
      file=join(directory,name)
    }
    if (typeof file!=='string' || !basename(file).endsWith('_'+sessionId+'.jsonl')) throw new Error('会话记录路径无效')
    let path
    try { path=realpathSync(file) } catch (error) { if(error.code==='ENOENT') return; throw error }
    if (dirname(path)!==realpathSync(directory) || !statSync(path).size) return
    return path
  }
  let reader
  const pendingReads = new Map()
  function read(record,op,entry) {
    const file=nativeFile(record)
    if (!reader) {
      const worker=new Worker(new URL('./read-session.mjs',import.meta.url))
      worker.on('message',({id,value,error})=>{
        const job=pendingReads.get(id)
        pendingReads.delete(id)
        if(error) job?.reject(new Error(error))
        else job?.resolve(value)
      })
      const stopped=error=>{
        if(reader!==worker) return
        reader=undefined
        for(const job of pendingReads.values()) job.reject(error)
        pendingReads.clear()
      }
      worker.on('error',stopped)
      worker.on('exit',()=>stopped(new Error('会话读取已中止，请重试')))
      worker.unref()
      reader=worker
    }
    const id=randomUUID()
    return new Promise((resolve,reject)=>{
      pendingReads.set(id,{resolve,reject})
      reader.postMessage({id,file,op,entry})
    })
  }
  async function search(q) {
    const query=String(q.entry?.query || '').trim().toLowerCase()
    if (!query || query.length>256) throw new Error('请输入 1–256 字的关键词')
    const records=(await daemon.agentStorage.listAll()).filter(r=>r.provider==='pi' && !r.internal && !r.archivedAt).sort((a,b)=>a.id.localeCompare(b.id))
    const [chat='',start='']=String(q.entry.after || '').split(':')
    const candidates=records.filter(record=>record.id>chat || (record.id===chat && start))
    const results=[]
    let after
    for (const record of candidates.slice(0,12)) {
      const page=await read(record,'search',{query,after:record.id===chat?start:''})
      if(page.matches.length) results.push({chat:record.id,title:record.title||'新对话',matches:page.matches})
      if(page.after) return {results,after:record.id+':'+page.after}
      after=record.id
    }
    return {results,after:candidates.length>12?after:null}
  }
  async function fork(q) {
    const record=await owned(q.chat)
    const id=q.entry?.id
    let entry=q.entry?.entry
    if (!uuid.test(id) || (typeof entry!=='string' && (!Number.isSafeInteger(q.entry?.seq) || q.entry.seq<0))) throw new Error('分支位置无效')
    await sessions.writable(q.chat)
    if (typeof entry!=='string') {
      const rows=await projectedRows(q.chat)
      const messages=rows.flatMap(row=>{
        const {item}=row
        if (item.type==='user_message') return [{seq:row.seqStart,role:'user',source:row.providerMessageId||item.messageId,text:item.text}]
        if (item.type==='assistant_message') return [{seq:row.seqStart,role:'assistant',source:item.messageId,text:item.text}]
        return []
      })
      entry=await read(record,'forkEntry',{seq:q.entry.seq,messages})
    }
    const old=await daemon.agentStorage.get(id)
    if(old) {
      if(old.metadata?.['iagent.fork']===q.chat+':'+entry) return {id}
      throw new Error('分支标识已使用')
    }
    sessions.ensureOpen(id)
    const path=nativeFile(record)
    const manager=path && SessionManager.open(path,directory,record.cwd)
    if (!manager || !manager.getBranch().some(e=>e.id===entry && messageEntry(e))) throw new Error('找不到此分支位置，请重新打开会话')
    const model=settings.get(q.chat).model
    if(model) settings.choose(id,model)
    const file=manager.createBranchedSession(entry)
    if(!file) throw new Error('无法创建本地分支')
    const now=new Date().toISOString()
    try {
      await daemon.agentStorage.upsert({
        id, provider:record.provider, cwd:record.cwd, workspaceId:record.workspaceId, config:record.config,
        title:'分支 · '+(record.title||'新对话'), createdAt:now, updatedAt:now, lastStatus:'idle', labels:{},
        metadata:{...record.metadata,'iagent.fork':q.chat+':'+entry,'iagent.config':''},
        launchEnv:{...record.launchEnv,IAGENT_PASEO_CHAT:id},
        persistence:{...record.persistence,sessionId:manager.getSessionId(),nativeHandle:file},
      })
    } catch(error) { rmSync(file,{force:true}); throw error }
    changed()
    return {id}
  }
  const forks = new Map()
  async function projectedRows(chat) {
    const page=await driver.fetchAgentTimeline(chat,{direction:'tail',limit:1})
    if (page.error) throw new Error('暂时无法读取设备对话，请稍后重试')
    return daemon.agentManager.fetchTimeline(chat,{direction:'tail',limit:0}).rows
  }
  async function projectedPosition(chat,role,id) {
    if (!id) return
    // Submitted user rows retain their native ID alongside the client ID.
    const rows=await projectedRows(chat)
    const same=row=>role==='user'
      ? row.item.type==='user_message' && (row.providerMessageId || row.item.messageId)===id
      : row.item.type==='assistant_message' && row.item.messageId===id
    const index=rows.findIndex(same)
    if(index>=0 && rows.findLastIndex(same)===index) return {rows,index}
  }
  async function replySources(record, rows) {
    const entries = rows.flatMap(({item, seqStart: seq}) => item.type === 'assistant_message'
      ? [{seq, id:item.messageId, text:item.text}] : [])
    return new Map(entries.length && record ? await read(record, 'replySources', entries) : [])
  }
  async function handle(q) {
    if(q.op==='session.search') return search(q)
    if(q.op==='session.fork') {
      const key=q.entry?.id
      if (!uuid.test(key)) throw new Error('分支标识无效')
      if (forks.has(key)) { await forks.get(key); return fork(q) }
      const work=fork(q); forks.set(key,work)
      try{return await work}finally{forks.delete(key)}
    }
    if(q.op==='session.queueState') {
      if (!uuid.test(q.chat)) throw new Error('无效会话')
      sessions.ensureOpen(q.chat)
      const record=await daemon.agentStorage.get(q.chat)
      const available=!!record && !record.internal && record.provider==='pi'
      const items=available ? queue(q.chat).items : []
      return {items,version:version(items),available}
    }
    const record=await owned(q.chat)
    if(q.op==='session.queue' || q.op==='session.steer') {
      await sessions.writable(q.chat)
      if (q.op==='session.queue') {
        const data=queue(q.chat)
        if (q.entry?.action==='add') {
          const existing=data.delivered.includes(q.entry.id) || data.items.some(item=>item.id===q.entry.id)
          if (q.entry.onlyWhileRunning && !running.has(q.chat) && !existing) return {idle:true}
          if (!existing && running.get(q.chat)?.state.mode==='goal') throw new Error('目标运行中，请使用「补充到当前任务」')
        }
        mutate(q.chat,q.entry)
        return {ok:true}
      }
      const turn=running.get(q.chat), id=q.entry?.id
      if (!uuid.test(id)) throw new Error('无效消息')
      if (queue(q.chat).delivered.includes(id)) return {ok:true}
      if (!turn || turn.abort.signal.aborted) throw new Error('本轮已结束，请正常发送消息')
      await turn.accepted
      const text=cleanText(q.entry.text)
      await driver.sendMessage(q.chat,text,{activeTurnBehavior:'steer',messageId:id})
      delivered(q.chat,id)
      return {ok:true}
    }
    if(q.op==='session.locate') {
      if (q.entry?.view==='native') return read(record,'context',q.entry)
      const source=await read(record,'source',q.entry)
      const located=await projectedPosition(q.chat,source.role,source.id)
      if (!located) throw new Error('对话位置已更新，请重新打开这条搜索结果。')
      const {rows,index}=located
      const page=rows.slice(Math.max(index-15,0),index+16)
      const sources=await replySources(record,page)
      const messages=page.map(row=>timelineMessage(row,sources.get(row.seqStart),q.chat)).filter(Boolean)
      return {seq:rows[index].seqStart,messages}
    }
    if(q.op==='session.message') {
      const {sourceId,...message}=await read(record,'message',q.entry)
      if (q.entry?.withPosition) {
        // Native history remains available on devices with an unhydrated timeline.
        const position=await projectedPosition(q.chat,message.role,sourceId).catch(()=>undefined)
        message.position=position?'timeline':'native'
      }
      return message
    }
    if(q.op!=='session.overview') throw new Error('未知的会话操作')
    const items=queue(q.chat).items
    return {...await read(record,'overview',q.entry),items,version:version(items)}
  }
  return {handle, replySources, next:chat=>queue(chat).items[0], matches:(chat,id,text)=>queue(chat).items.some(item=>item.id===id && item.text===text), delivered,
    forget(chat) { queueState.delete(chat); rmSync(join(queueDirectory,chat+'.json'),{force:true}) }}
}
