import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtempSync, readFileSync, rmSync } from 'node:fs'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { createDeviceExtensions } from '../runtime/device-extensions.mjs'

test('bound device preview keeps credentials local and imports only exact selected snapshots',async t=>{
  const dir=mkdtempSync(join(tmpdir(),'iagent-bound-import-'))
  t.after(()=>rmSync(dir,{recursive:true,force:true}))
  const manager=createDeviceExtensions(dir)
  const config={kind:'mcp',name:'docs',transport:'stdio',command:'node',args:['private-program'],env:{TOKEN:'private-token'}}
  const item={source:'用户配置',key:'home/docs',entry:config}
  const scan={candidates:[item,{...item,key:'home/other',entry:{...config,name:'other'}}],skipped:1,limited:false}
  const query=(op,rest={})=>manager.handle({op:'extensions.'+op,project:'demo',scan,...rest})
  const preview=await query('scan')
  assert.equal(preview.candidates.length,2)
  assert.ok(!JSON.stringify(preview).includes('private'))
  const ids=[preview.candidates[0].id]
  await assert.rejects(query('import',{ids,project:'another-project'}),/重新扫描/)
  config.env.TOKEN='rotated'
  await assert.rejects(query('import',{ids}),/重新扫描/)
  config.env.TOKEN='private-token'
  assert.deepEqual(await query('import',{ids}),{imported:1,existing:0})
  assert.deepEqual(await query('import',{ids}),{imported:0,existing:1})
  const stored=JSON.parse(readFileSync(join(dir,'managed','entries.json'),'utf8'))
  assert.equal(stored.length,1)
  assert.equal(stored[0].enabled,false)
  assert.equal(stored[0].env.TOKEN,'private-token')
  assert.equal((await query('scan')).candidates[0].conflict,true)
})
