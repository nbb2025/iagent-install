// Parse native history away from the device event loop. A search through older
// conversations must not delay approval acknowledgements or streamed replies.
import { parentPort } from 'node:worker_threads'
import { createReadStream } from 'node:fs'
import { stat } from 'node:fs/promises'
import { isReplyId, nativeReplySource } from './reply-source.mjs'
import { createInterface } from 'node:readline'

function textOf(message) {
  if (typeof message.content === 'string') return message.content
  return (message.content || []).filter(part => part.type === 'text').map(part => part.text).join('\n')
}

async function branch(file) {
  if (!file) return []
  const stream = createReadStream(file)
  const input = createInterface({input:stream, crlfDelay:Infinity})
  const nodes = new Map()
  let leaf
  try {
    for await (const line of input) {
      let entry
      // A device writing its last JSONL entry can leave an incomplete tail.
      try { entry=JSON.parse(line) } catch { continue }
      if (!entry.id || entry.type === 'session') continue
      leaf = entry.id
      const row = {id:entry.id,parent:entry.parentId,at:entry.timestamp}
      if (entry.type === 'message' && ['user','assistant'].includes(entry.message?.role)) {
        row.role=entry.message.role
        row.text=textOf(entry.message)
        if (Array.isArray(entry.message.content)) row.textParts=entry.message.content.filter(part=>part.type==='text').map(part=>part.text)
        row.usage=entry.message.usage
        if (row.role==='assistant') {
          row.responseId=entry.message.iagentReply?.id || entry.message.responseId
          row.reply=nativeReplySource(entry.message)
          if (!row.text && entry.message.iagentReply && row.reply.error) row.text=row.reply.error
        }
      } else if (entry.type==='compaction') {
        row.before=entry.tokensBefore
        row.usage=entry.usage
      } else if (entry.usage) row.usage=entry.usage
      nodes.set(row.id,row)
    }
  } finally { input.close(); stream.destroy() }
  const active=[]
  while(leaf && nodes.has(leaf)) {
    const row=nodes.get(leaf)
    nodes.delete(leaf)
    active.push(row)
    leaf=row.parent
  }
  return active
}

// Reuse the index across streaming history snapshots and invalidate on append.
const indexes = new Map()
async function replySources(file, entries) {
  if (!file) return []
  const info = await stat(file).catch(error => {
    if (error.code !== 'ENOENT') throw error
  })
  if (!info) return []
  const version = info.size + ':' + info.mtimeMs
  let index = indexes.get(file)
  if (index?.version !== version) {
    const rows = (await branch(file)).reverse().filter(row => row.role === 'assistant')
    const byId = new Map(), byText = new Map()
    function indexBy(map, key, row) {
      if (key) map.set(key, map.has(key) ? null : row)
    }
    for (const row of rows) {
      indexBy(byId, row.responseId, row)
      for (const text of new Set([row.text, ...(row.textParts || [])])) indexBy(byText, text, row)
    }
    index = { version, byId, byText }
    indexes.delete(file)
    indexes.set(file, index)
    if (indexes.size > 8) indexes.delete(indexes.keys().next().value)
  }
  return entries.flatMap(({seq, id, text}) => {
    const row = index.byId.get(id) || (!isReplyId(id) ? index.byText.get(text) : undefined)
    return row ? [[seq, row.reply]] : []
  })
}

function excerpt(row, at=0) {
  const start=Math.max(0,at-64)
  return {entry:row.id,role:row.role,at:row.at,text:(start?'…':'')+row.text.slice(start,start+260)+(row.text.length>start+260?'…':'')}
}

async function read({file,op,entry={}}) {
  if (op==='replySources') return replySources(file,entry)
  const rows=await branch(file)
  if (op==='forkEntry') {
    const {messages,seq}=entry
    const index=messages.findIndex(message=>message.seq===seq)
    const target=messages[index]
    const missing=()=>new Error('找不到此分支位置，请重新打开会话')
    if (!target) throw missing()
    const native=rows.filter(row=>row.role).reverse()
    const userByID=new Map(native.filter(row=>row.role==='user').map(row=>[row.id,row]))
    if (target.role==='user' && userByID.has(target.source)) return target.source
    // Bound text fallback by adjacent native user messages. Some models omit
    // response IDs and some gateways reuse them across assistant messages.
    const before=messages.slice(0,index).findLastIndex(row=>row.role==='user' && userByID.has(row.source))
    const after=messages.findIndex((row,i)=>i>index && row.role==='user' && userByID.has(row.source))
    const start=before<0 ? 0 : native.indexOf(userByID.get(messages[before].source))+1
    const end=after<0 ? native.length : native.indexOf(userByID.get(messages[after].source))
    const candidates=native.slice(start,end).filter(row=>row.role===target.role)
    if (target.role==='assistant' && target.source) {
      const ids=candidates.filter(row=>row.responseId===target.source)
      if (ids.length===1) return ids[0].id
    }
    const matching=candidates.filter(row=>row.text===target.text || row.textParts?.includes(target.text))
    if (matching.length===1) return matching[0].id
    const siblings=messages.slice(before+1,after<0?undefined:after).filter(row=>row.role===target.role && row.text===target.text)
    if (matching.length && siblings.length===matching.length) return matching[siblings.indexOf(target)].id
    throw missing()
  }
  if (op==='context') {
    const messages=rows.filter(row=>row.role && row.text?.trim()).reverse()
    const at=messages.findIndex(row=>row.id===entry.entry)
    if (at<0) throw new Error('消息位置已失效')
    return messages.slice(Math.max(0,at-5),at+6).map(row=>({
      entry:row.id,role:row.role,at:row.at,text:row.id===entry.entry?row.text:excerpt(row).text,
    }))
  }
  if(op==='message' || op==='source') {
    const row=rows.find(r=>r.id===entry.entry && r.role)
    if (!row) throw new Error('消息位置已失效')
    // Provider response IDs are optional and some gateways reuse them. A
    // non-unique ID cannot address a single message in the device timeline.
    const id=row.role==='user' ? row.id : row.responseId
    const unique=typeof id==='string' && !!id && (row.role==='user' || rows.filter(r=>r.role==='assistant' && r.responseId===id).length===1)
    if (op==='source') return {role:row.role,id:unique?id:null}
    return {entry:row.id,role:row.role,at:row.at,text:row.text,sourceId:unique?id:null}
  }
  const messages=rows.filter(row=>row.role && row.text?.trim())
  const start=entry.after ? messages.findIndex(row=>row.id===entry.after)+1 : 0
  if(entry.after && start===0) throw new Error('历史记录已更新，请重新查找')
  if(op==='search') {
    const matches=[]
    for(const row of messages.slice(start)) {
      const index=row.text.toLowerCase().indexOf(entry.query)
      if(index<0) continue
      if(matches.length===12) return {matches,after:matches.at(-1).entry}
      matches.push(excerpt(row,index))
    }
    return {matches,after:''}
  }
  const page=messages.slice(start,start+35)
  const result={input:0,output:0,cacheRead:0,cacheWrite:0,cost:0,lastTokens:null,compactions:[],
    entries:page.map(row=>excerpt(row)),after:messages.length>start+35?page.at(-1).id:null}
  for(const row of rows.reverse()) {
    const usage=row.usage
    if(usage) {
      for(const key of ['input','output','cacheRead','cacheWrite']) result[key]+=usage[key]||0
      result.cost+=usage.cost?.total||0
      if(row.role==='assistant') result.lastTokens=usage.totalTokens || (usage.input||0)+(usage.output||0)+(usage.cacheRead||0)+(usage.cacheWrite||0) || null
    }
    if(row.before!==undefined) {result.lastTokens=null;result.compactions.push({at:row.at,before:row.before})}
  }
  result.compactions=result.compactions.slice(-30)
  return result
}

// Serial reads bound memory even when two clients explore large histories.
let previous=Promise.resolve()
parentPort.on('message',job=>{
  previous=previous.then(()=>read(job)).then(value=>parentPort.postMessage({id:job.id,value}),
    error=>parentPort.postMessage({id:job.id,error:error.message}))
})
