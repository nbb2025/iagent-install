import { randomUUID } from 'node:crypto'
import { mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { auth } from '@modelcontextprotocol/sdk/client/auth.js'

export function mcpAuthorization(directory, fetchFn = fetch) {
  const active = new Set()
  const callbacks = new Set(['localhost','127.0.0.1','[::1]'])
  function file(item) {
    if (!/^[a-f0-9-]{36}$/i.test(item.id)) throw new Error('服务标识无效')
    return join(directory,item.id+'.json')
  }
  function read(item) {
    try { const saved = JSON.parse(readFileSync(file(item),'utf8')); return saved.url === item.url ? saved : {} }
    catch (e) { if (e.code === 'ENOENT') return {}; throw e }
  }
  function write(item, data) {
    mkdirSync(directory,{recursive:true,mode:0o700})
    const path = file(item), tmp = path + '.' + randomUUID()
    writeFileSync(tmp,JSON.stringify({...data,url:item.url}),{flag:'wx',mode:0o600})
    renameSync(tmp,path)
  }
  function provider(item, redirect) {
    const stored = read(item)
    if (!stored.redirect || (!redirect && !stored.tokens)) return undefined
    const change = (delta) => {
      const old = read(item)
      if (old.registration !== stored.registration) throw new Error('授权已变更，请重新连接服务')
      write(item,{...old,...delta})
    }
    return {
      redirectUrl:stored.redirect,
      clientMetadata:{client_name:'iAgent',redirect_uris:[stored.redirect],grant_types:['authorization_code','refresh_token'],response_types:['code'],token_endpoint_auth_method:'none'},
      state:() => stored.state,
      clientInformation:() => read(item).client,
      saveClientInformation:client => change({client}),
      tokens:() => read(item).tokens,
      saveTokens:tokens => change({tokens,state:undefined,verifier:undefined,expires:undefined}),
      redirectToAuthorization(address) {
        if (!redirect) throw new Error('需要在设备管理中重新授权')
        if (address.protocol !== 'https:' && !(address.protocol === 'http:' && callbacks.has(address.hostname))) throw new Error('服务返回了无效的授权地址')
        redirect(address.href)
      },
      saveCodeVerifier:verifier => { if (!redirect) throw new Error('需要重新授权'); change({verifier}) },
      codeVerifier:() => { const value=read(item).verifier; if (!value) throw new Error('授权请求已失效'); return value },
      invalidateCredentials(scope) {
        const updates = {}
        if (scope === 'all' || scope === 'tokens') updates.tokens=undefined
        if (scope === 'all' || scope === 'client') updates.client=stored.fixedClient ? {client_id:stored.fixedClient} : undefined
        if (scope === 'verifier') updates.verifier=undefined
        change(updates)
      },
    }
  }
  async function handle(item, input, finish = false) {
    if (item.transport !== 'http' || Object.keys(item.headers || {}).some(k => k.toLowerCase() === 'authorization')) throw new Error('请使用没有手填 Authorization 请求头的 HTTP 服务')
    if (active.has(item.id)) throw new Error('正在处理该服务的授权')
    active.add(item.id)
    try {
      const old=read(item)
      if (finish) {
        if (!old.state || input.state !== old.state || !old.expires || old.expires < Date.now() || typeof input.code !== 'string' || !input.code || input.code.length > 8192) throw new Error('授权请求已过期或已被替换，请重新授权')
      } else {
        const redirect=new URL(input.redirect)
        if (redirect.pathname !== '/coding-oauth.html' || redirect.search || redirect.hash || redirect.username || redirect.password ||
            !(redirect.protocol === 'https:' || (redirect.protocol === 'http:' && callbacks.has(redirect.hostname)))) throw new Error('授权回调地址无效')
        const fixedClient = input.clientId?.trim() || ''
        if (fixedClient.length > 512) throw new Error('客户端标识过长')
        const reusable = old.redirect === redirect.href && fixedClient === (old.fixedClient || '')
        write(item,{redirect:redirect.href,registration:randomUUID(),client:fixedClient ? {client_id:fixedClient} : reusable ? old.client : undefined,
          fixedClient, state:randomUUID(),expires:Date.now()+600000})
      }
      let url
      const context = provider(item, value => {url=value})
      try {
        const result=await auth(context,{serverUrl:new URL(item.url),authorizationCode:finish?input.code:undefined,fetchFn:(url,init)=>fetchFn(url,{...init,signal:AbortSignal.timeout(18000)})})
        if (result === 'AUTHORIZED') return {authorized:true}
        if (!finish && url) return {url,state:read(item).state}
      } catch { throw new Error('服务授权失败，请核对回调地址、客户端 ID 和服务端的 OAuth 配置') }
      throw new Error('服务未完成授权')
    } finally { active.delete(item.id) }
  }
  return { handle,provider,connected:item=>!!read(item).tokens,forget(item){rmSync(file(item),{force:true})} }
}
