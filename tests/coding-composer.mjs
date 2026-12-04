import assert from 'node:assert/strict'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({site,user,token,deviceName,catalog,restartAgent}) => {
  const browser = await chromium.launch(process.env.CHROME_PATH ? {executablePath:process.env.CHROME_PATH} : {channel:'chrome'})
  const button = (page,name) => page.getByRole('button',{name,exact:true}).first()
  const input = page => page.getByRole('textbox',{name:'给 iAgent 发消息'})
  async function connect(viewport = {width:1360,height:860}) {
    const page=await browser.newPage({viewport, hasTouch: viewport.width < 760})
    await page.addInitScript(({user,token})=>{
      localStorage.setItem('auth_token',token)
      localStorage.setItem('auth_user',JSON.stringify({...user,username:user.email,role:'user'}))
      localStorage.setItem('token_expires_at',String(Date.now()+3600000))
      localStorage.setItem('iagent_locale','zh-CN')
    },{user,token})
    await page.goto(site+'/app/coding')
    await button(page,deviceName).click()
    await input(page).waitFor()
    return page
  }
  try {
    catalog.groups.push({id: 8, name: '测试分组 · Gemini', platform: 'gemini', status: 'active', rate_multiplier: 3.8})
    catalog.models.push({id: 'gemini-2.5-flash', name: 'Gemini 2.5 Flash', platform: 'gemini', group_id: 8})
    const first=await connect()
    await button(first, '选择模型').click()
    const picker = first.getByRole('dialog', { name: '选择分组与模型' })
    await picker.getByText('账号专属倍率 0.25×', { exact:true }).waitFor()
    await picker.getByText('参考价 / 百万 token · 输入 $0.5 · 输出 $2', { exact:true }).first().waitFor()
    const verifyModelPicker = async (dialog) => {
      const gemini = dialog.locator('.cascade-group-option').filter({hasText: '测试分组 · Gemini'})
      await gemini.click()
      assert.equal(await gemini.innerText(), '测试分组 · Gemini\n分组倍率 3.8×')
      await dialog.getByText('Gemini 2.5 Flash', {exact:true}).waitFor()
      await button(dialog, 'OpenAI').click()
      assert.equal(await gemini.count(), 0)
      await dialog.getByRole('searchbox').fill('gemini')
      await dialog.getByText('Gemini 2.5 Flash', {exact:true}).waitFor()
    }
    await verifyModelPicker(picker)
    await first.keyboard.press('Escape')
    const mobile = await connect({width:390,height:844})
    await button(mobile, '选择模型').click()
    await verifyModelPicker(mobile.getByRole('dialog', {name:'选择分组与模型'}))
    await mobile.close()
    const send=async (page,text,n) => {
      await input(page).fill(text)
      await button(page,'发送').click()
      await page.getByText('测试回复 '+n+' 已经写入本地',{exact:true}).first().waitFor({timeout:40000}).catch(async e=>{throw new Error(e.message+' — '+(await page.getByRole('main',{name:'Coding 工作区'}).innerText()).slice(-750)+' '+await page.locator('[role=alert]').allTextContents())})
    }
    await first.locator('form input[type=file]').setInputFiles([
      {name:'probe.ts',mimeType:'text/plain',buffer:Buffer.from('const localDraft = 17')},
      {name:'pixel.png',mimeType:'image/png',buffer:Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAAEElEQVR4nGP4z8AARAwQCgAf7gP9i18U1AAAAABJRU5ErkJggg==','base64')},
    ])
    await send(first,'核对代码',1)
    const second=await connect()
    await button(second,'核对代码').click()
    await button(second,'probe.ts').click()
    await second.getByRole('dialog').getByText('const localDraft = 17',{exact:true}).waitFor()
    await second.keyboard.press('Escape')
    await button(second,'pixel.png').click()
    const image=second.getByRole('dialog').getByRole('img',{name:'pixel.png'})
    await image.waitFor()
    assert.equal(await image.evaluate(async img=>{await img.decode();return img.naturalWidth}),2)
    await first.getByRole('button',{name:'新建对话',exact:true}).first().click()
    await send(first,'另一个目录问题',2)
    await input(first).fill('会话 B 草稿')
    await button(first,'核对代码').click()
    await first.locator('form input[type=file]').setInputFiles({name:'unsent.md',mimeType:'text/markdown',buffer:Buffer.from('保留到下次发送')})
    await button(first,'移除 unsent.md').waitFor()
    await input(first).fill('会话 A 草稿')
    await button(first,'另一个目录问题').click()
    await first.waitForFunction(()=>document.querySelector('textarea[aria-label="给 iAgent 发消息"]')?.value==='会话 B 草稿')
    await first.reload()
    await input(first).waitFor()
    await first.waitForFunction(()=>document.querySelector('textarea[aria-label="给 iAgent 发消息"]')?.value==='会话 B 草稿')
    await button(first,'核对代码').click()
    await first.waitForFunction(()=>document.querySelector('textarea[aria-label="给 iAgent 发消息"]')?.value==='会话 A 草稿')
    await button(first,'移除 unsent.md').waitFor()
    assert.doesNotMatch(await first.getByRole('main',{name:'Coding 工作区'}).innerText(),/\b(?:pi|paseo)\b/i)
    const choose = async (page, model) => {
      await button(page, '选择模型').click()
      await page.getByRole('dialog', {name:'选择分组与模型'}).getByRole('button', {name: new RegExp('^' + model + ' ')}).click()
    }
    const selected = (page, name) => button(page, '选择模型').getByText(name, {exact:true})
    await choose(first, 'model-two')
    await selected(second, 'model-two').waitFor()
    await button(first, '另一个目录问题').click()
    await selected(first, 'model-one').waitFor()
    await button(first, '核对代码').click()
    await selected(first, 'model-two').waitFor()

    catalog.offline = true
    await restartAgent()
    await first.reload()
    await first.getByText('正在显示设备缓存的模型资料', {exact:false}).waitFor()
    await selected(first, 'model-two').waitFor()
    await choose(first, 'model-one')
    await first.getByRole('alert').filter({hasText:'HTTP 503'}).waitFor()
    assert.match(await button(first, '选择模型').innerText(), /model-two/, 'rejected selection must retain the saved model')

    catalog.offline = false
    catalog.models = catalog.models.filter(item => item.id !== 'model-two')
    await restartAgent()
    await first.reload()
    await button(first, '重新选择模型').waitFor()
    assert.equal(await button(first, '发送').isEnabled(), false, 'draft cannot send with a delisted model')
    await button(first, '重新选择模型').click()
    await first.getByRole('dialog', {name:'选择分组与模型'}).getByRole('button', {name:/^model-one /}).click()
    await selected(first, 'model-one').waitFor()
    await first.reload()
    await selected(first, 'model-one').waitFor()

    const replacementGroup = { ...catalog.groups[0], id: 4, name: '其他可用分组' }
    catalog.groups = [replacementGroup]
    catalog.models.push({ ...catalog.models.find(item => item.id === 'model-one'), group_id: replacementGroup.id })
    await restartAgent()
    await first.reload()
    await button(first, '重新选择模型').waitFor()
    assert.equal(await button(first, '发送').isEnabled(), false, 'another group offering the same model requires an explicit selection')
    await button(first, '重新选择模型').click()
    const replacementPicker = first.getByRole('dialog', {name:'选择分组与模型'})
    await replacementPicker.getByText(replacementGroup.name, {exact:true}).waitFor()
    await replacementPicker.getByRole('button', {name:/^model-one /}).click()
    await selected(first, replacementGroup.name).waitFor()
    await first.reload()
    await selected(first, replacementGroup.name).waitFor()
    console.log('PASS desktop and mobile multi-platform model picker, attachment playback, conversation drafts, model prices, per-session selection, offline rejection and recovery from removed models and groups')
  } finally { await browser.close() }
})
