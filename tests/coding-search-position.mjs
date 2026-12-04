import assert from 'node:assert/strict'
import { readdir, readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({ site, user, token, deviceName, data }) => {
  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel:'chrome' })
  try {
    const page = await browser.newPage({ viewport: { width: 1280, height: 850 } })
    page.setDefaultTimeout(20000)
    await page.addInitScript(({user,token})=>{
      localStorage.setItem('auth_token',token)
      localStorage.setItem('auth_user',JSON.stringify({...user,username:user.email,role:'user'}))
      localStorage.setItem('token_expires_at',String(Date.now()+3600000))
      localStorage.setItem('iagent_locale','zh-CN')
    },{user,token})
    const button=(name,root=page)=>root.getByRole('button',{name,exact:true}).first()
    await page.goto(site+'/app/coding')
    await button(deviceName).click()
    const input=page.getByRole('textbox',{name:'给 iAgent 发消息'})
    let turns=0
    const send=async text=>{
      await input.fill(text)
      await button('发送').click()
      await page.locator('.chat-message.assistant').getByText('测试回复 '+(++turns)+' 已经写入本地',{exact:true}).first().waitFor()
    }
    const query='同一句检查'
    await send(query)
    const seqOfUser=()=>page.locator('.chat-message.user').filter({hasText:query}).last().getAttribute('data-seq')
    const first=await seqOfUser()
    const answer='测试回复 1 已经写入本地'
    await send(query)
    const second=await seqOfUser()
    assert.notEqual(first,second)
    for(let i=0;i<32;i++) await send('后续消息 '+i)
    await page.reload()
    await page.getByText('测试回复 '+turns+' 已经写入本地',{exact:true}).first().waitFor()
    assert.equal(await page.locator('.chat-message[data-seq="'+first+'"]:visible').count(),0)
    await button('新建对话').click()
    await send('定位前的原会话')
    const search=page.getByRole('searchbox',{name:'搜索会话'})
    await search.fill(query)
    await search.press('Enter')
    const dialog=page.getByRole('dialog',{name:'会话工具'})
    const hits=dialog.getByRole('button',{name:new RegExp('你.*'+query)})
    const locate=async(hit,expected)=>{
      await hit.click()
      await button('定位到原消息',dialog).click()
      const location=page.locator('.chat-message[aria-current=location]:visible')
      await location.waitFor({timeout:10000}).catch(async e=>{throw Error(e.message+' '+(await dialog.allTextContents()).join(' ').slice(-500))})
      assert.equal(await location.getAttribute('data-seq'),expected)
      assert.ok(await location.evaluate(el=>el===document.activeElement))
      await button('返回搜索结果').click()
      await dialog.waitFor()
      assert.ok(await hit.evaluate(el=>el===document.activeElement))
    }
    await locate(hits.nth(0),second)
    await locate(hits.nth(1),first)
    await dialog.getByRole('searchbox',{name:'搜索正文'}).fill(answer)
    await button('搜索',dialog).click()
    const replyHit=dialog.getByRole('button',{name:'iAgent '+answer,exact:true})
    const checkNativeContext=async expected=>{
      await replyHit.click()
      await button('查看原文上下文',dialog).waitFor()
      assert.equal(await button('定位到原消息',dialog).count(),0)
      await button('查看原文上下文',dialog).click()
      const native=dialog.getByRole('list',{name:'原始消息上下文'}).locator('[aria-current="location"]')
      await native.waitFor()
      assert.equal(await native.getAttribute('data-entry'),expected)
      assert.equal(await native.locator('pre').innerText(),answer)
      assert.ok(await native.evaluate(el=>el===document.activeElement))
      await button('返回原文预览',dialog).click()
      await button('返回消息列表',dialog).click()
    }
    // This stream starts before its upstream response ID reaches Paseo. Its
    // projected row and native record have different IDs for the same reply.
    const directory=join(data,'paseo','pi','sessions')
    let nativeId
    for(const file of await readdir(directory)) {
      if (!file.endsWith('.jsonl')) continue
      const path=join(directory,file)
      const records=(await readFile(path,'utf8')).trimEnd().split('\n').map(line=>JSON.parse(line))
      const row=records.find(entry=>entry.type==='message' && entry.message.role==='assistant' && entry.message.responseId==='resp_1')
      if (!row) continue
      nativeId=row.id
      await checkNativeContext(nativeId)
      // An older native record may have no response ID at all.
      delete row.message.responseId
      await writeFile(path,records.map(entry=>JSON.stringify(entry)).join('\n')+'\n')
    }
    assert.ok(nativeId)
    await checkNativeContext(nativeId)
    await button('关闭',dialog).click()
    assert.equal(await page.locator('.chat-message.user:visible').last().innerText().then(t=>t.includes('定位前的原会话')),true)
    console.log('PASS repeated user messages land on distinct original rows, mismatched or missing assistant IDs open exact native context, original conversation and search focus restored')
  } finally { await browser.close() }
})
