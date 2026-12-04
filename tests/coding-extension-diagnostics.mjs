import assert from 'node:assert/strict'
import { readdir, readFile, writeFile } from 'node:fs/promises'
import { join, resolve } from 'node:path'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({site, user, token, deviceName, data}) => {
  const browser = await chromium.launch(process.env.CHROME_PATH ? {executablePath:process.env.CHROME_PATH} : {channel:'chrome'})
  try {
    const page = await browser.newPage({viewport:{width:1280,height:840}})
    page.setDefaultTimeout(20000)
    await page.addInitScript(({user,token})=>{
      localStorage.setItem('auth_token',token)
      localStorage.setItem('auth_user',JSON.stringify({...user,username:user.email,role:'user'}))
      localStorage.setItem('token_expires_at',String(Date.now()+3600000))
      localStorage.setItem('iagent_locale','zh-CN')
    },{user,token})
    const button=(name,scope=page)=>scope.getByRole('button',{name,exact:true}).first()
    await page.goto(site+'/app/coding')
    await button(deviceName).click()
    await button('技能').click()
    const dialog = page.getByRole('dialog')
    const card=dialog.getByRole('region',{name:'当前会话载入情况'})
    await card.getByText('首条消息发送后可核对载入情况').waitFor()
    await button('关闭',dialog).click()
    await page.getByRole('textbox',{name:'给 iAgent 发消息'}).fill('测试本地扩展')
    await button('发送').click()
    await page.getByText('测试回复 1 已经写入本地',{exact:true}).waitFor()
    await button('技能').click()
    await card.getByText('会话已载入当前配置').waitFor()
    async function saveSkill(scope) {
      await button('添加',dialog).click()
      await dialog.getByLabel('SKILL.md',{exact:true}).fill('---\nname: review-sample\ndescription: '+scope+' review\n---\nReview the project.')
      await button('保存到'+scope,dialog).click()
      await card.getByText('配置已保存，当前会话待重载').waitFor()
      await dialog.getByText('配置来源 · '+scope,{exact:true}).waitFor()
    }
    await saveSkill('此设备')
    await button('重新载入',card).click()
    await card.getByText('会话已载入当前配置').waitFor()
    await dialog.getByText('本会话已载入',{exact:true}).waitFor()

    // An unreadable observed-state record must not hide the saved list or claim nothing was loaded.
    const records=join(data,'paseo','pi','managed','loaded')
    const names=await readdir(records)
    assert.equal(names.length,1)
    const record=join(records,names[0]), good=await readFile(record)
    try {
      await writeFile(record,'invalid test record')
      await button('刷新扩展列表',dialog).click()
      await card.getByText('未能读取会话载入状态').waitFor()
      await dialog.getByText('review-sample',{exact:true}).waitFor()
      assert.equal(await card.getByText('设备尚无此会话的载入记录').count(),0)
    } finally { await writeFile(record,good) }
    await button('重试读取',card).click()
    await card.getByText('会话已载入当前配置').waitFor()

    await button('当前项目',dialog).click()
    await saveSkill('当前项目')
    await button('此设备',dialog).click()
    await dialog.getByText('当前项目的同名配置优先',{exact:true}).waitFor()
    await button('关闭',dialog).click()
    await button('MCP 服务').click()
    await button('添加',dialog).click()
    await dialog.getByLabel('服务名',{exact:true}).fill('Review probe')
    await dialog.getByLabel('启动命令',{exact:true}).fill(process.execPath)
    await dialog.getByLabel('启动参数 · JSON 数组').fill(JSON.stringify([resolve('tests/fixtures/management-mcp.mjs'),'--stdio']))
    await button('保存到此设备',dialog).click()
    await card.getByText('配置已保存，当前会话待重载').waitFor()
    await button('测试并发现工具',dialog).click()
    await dialog.getByText('已连接，发现 1 个工具。',{exact:true}).waitFor()
    await card.getByText('配置已保存，当前会话待重载').waitFor()
    await button('重新载入',card).click()
    await card.getByText('会话已载入当前配置').waitFor()
    await dialog.getByText('本会话已载入 1 个工具',{exact:true}).waitFor()
    console.log('PASS distinct saved/observed state, real session reload, failed observation with list preserved and retry, scope shadowing and real MCP discovery/activation')
  }finally{await browser.close()}
})
