import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { once } from 'node:events'
import { existsSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { StreamableHTTPServerTransport } from '@modelcontextprotocol/sdk/server/streamableHttp.js'
import { createDeviceExtensions } from '../runtime/device-extensions.mjs'
import { createFixture } from './fixtures/management-mcp.mjs'

test('MCP OAuth verifies state, PKCE and expiry, then renews on the bound device after restart', async t => {
  const directory = mkdtempSync(join(tmpdir(), 'iagent-oauth-'))
  t.after(() => rmSync(directory, {recursive:true, force:true}))
  let origin, expectedChallenge
  const grants = []
  const server = createServer(async (req, res) => {
    const json = (status, data) => { res.writeHead(status, {'Content-Type':'application/json'}); res.end(JSON.stringify(data)) }
    const path = new URL(req.url, origin).pathname
    if (path.startsWith('/.well-known/oauth-protected-resource')) {
      return json(200, {resource:origin+'/mcp',authorization_servers:[origin]})
    }
    if (path === '/.well-known/oauth-authorization-server') {
      return json(200, {issuer:origin,authorization_endpoint:origin+'/authorize',token_endpoint:origin+'/token',
        registration_endpoint:origin+'/register',response_types_supported:['code'],code_challenge_methods_supported:['S256'],
        token_endpoint_auth_methods_supported:['none'],grant_types_supported:['authorization_code','refresh_token']})
    }
    if (path === '/register') {
      let metadata = ''
      for await (const chunk of req) metadata += chunk
      return json(201,{...JSON.parse(metadata), client_id:'fixture-client'})
    }
    if (path === '/token') {
      let data = ''
      for await (const chunk of req) data += chunk
      const fields = new URLSearchParams(data)
      const grant = fields.get('grant_type')
      grants.push(grant)
      if (grant === 'authorization_code' && fields.get('code') === 'fixture-code' &&
          createHash('sha256').update(fields.get('code_verifier') || '').digest('base64url') === expectedChallenge) {
        return json(200, {access_token:'device-access-initial',refresh_token:'device-refresh-initial',token_type:'Bearer',expires_in:1})
      }
      if (grant === 'refresh_token' && fields.get('refresh_token') === 'device-refresh-initial') {
        return json(200, {access_token:'device-access-renewed',refresh_token:'device-refresh-rotated',token_type:'Bearer'})
      }
      return json(400, {error:'invalid_grant'})
    }
    if (path === '/mcp' && req.headers.authorization !== 'Bearer device-access-renewed') {
      res.setHeader('WWW-Authenticate', 'Bearer resource_metadata="' + origin + '/.well-known/oauth-protected-resource/mcp"')
      return json(401,{error:'invalid_token'})
    }
    if (path !== '/mcp') return json(404,{})
    if (req.method !== 'POST') return json(405,{})
    const transport = new StreamableHTTPServerTransport({sessionIdGenerator:undefined,enableJsonResponse:true})
    const mcp = createFixture()
    await mcp.connect(transport)
    res.once('close', () => { void transport.close(); void mcp.close() })
    await transport.handleRequest(req,res)
  })
  server.listen(0,'127.0.0.1')
  await once(server, 'listening')
  t.after(() => { server.closeAllConnections(); return new Promise(resolve => server.close(resolve)) })
  origin = 'http://127.0.0.1:' + server.address().port
  let manager = createDeviceExtensions(directory)
  const item = await manager.handle({op:'extensions.save',entry:{kind:'mcp',transport:'http',name:'Docs',url:origin+'/mcp'}})
  const run = (op, value={}) => manager.handle({op:'extensions.'+op,entry:{id:item.id,version:item.version,...value}})
  const begin = () => run('authorize',{redirect:'https://workbench.example/coding-oauth.html'})
  const finish = state => run('callback',{code:'fixture-code',state})
  const credentials = join(directory,'managed','oauth',item.id+'.json')
  const stored = () => JSON.parse(readFileSync(credentials,'utf8'))

  const first = await begin()
  await assert.rejects(finish('unrelated-state'),/已过期或已被替换/)
  writeFileSync(credentials, JSON.stringify({...stored(), expires:Date.now()-1000}))
  await assert.rejects(finish(first.state),/已过期或已被替换/)
  assert.deepEqual(grants,[])
  const next = await begin()
  const url = new URL(next.url)
  assert.notEqual(next.state, first.state)
  assert.equal(url.origin,origin)
  assert.equal(url.searchParams.get('state'),next.state)
  assert.equal(url.searchParams.get('code_challenge_method'),'S256')
  expectedChallenge = url.searchParams.get('code_challenge')
  assert.notEqual(expectedChallenge,stored().verifier)
  assert.equal(createHash('sha256').update(stored().verifier).digest('base64url'),expectedChallenge)
  await assert.rejects(finish(first.state),/已过期或已被替换/)
  assert.deepEqual(await finish(next.state),{authorized:true})
  await assert.rejects(finish(next.state),/已过期或已被替换/)
  assert.equal(stored().verifier,undefined)
  assert.equal(stored().state,undefined)
  if(process.platform!=='win32') assert.equal(statSync(credentials).mode & 0o777,0o600)
  manager = createDeviceExtensions(directory)
  const discovered = await run('test')
  assert.deepEqual(discovered.tools,['echo'])
  assert.deepEqual(grants,['authorization_code','refresh_token'])
  assert.equal(stored().tokens.refresh_token,'device-refresh-rotated')
  const list = await manager.handle({op:'extensions.list'})
  assert.equal(list[0].oauth,true)
  assert.doesNotMatch(JSON.stringify([list,discovered,first,next]), /device-access-|device-refresh-/)
  assert.doesNotMatch(readFileSync(join(directory,'managed','entries.json'),'utf8'), /device-access-|device-refresh-/)
  await manager.handle({op:'extensions.delete',entry:{id:item.id,version:discovered.version}})
  assert.equal(existsSync(credentials),false)
})
