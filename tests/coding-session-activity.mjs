import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({ site, workspace, user, token, deviceName, restartAgent }) => {
  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  const button = (page, name) => page.getByRole('button', { name, exact: true }).first()
  const composer = page => page.getByRole('textbox', { name: '给 iAgent 发消息' })
  const send = async (page, text) => {
    await composer(page).fill(text)
    await button(page, '发送').click()
  }
  const row = (page, name) => page.locator('.session-row').filter({ has: button(page,name) })
  async function open(options = {}) {
    const page = await browser.newPage({ viewport: { width: 1280, height: 800 }, ...options })
    page.setDefaultTimeout(20000)
    await page.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
    }, { user, token })
    await page.goto(site + '/app/coding')
    await button(page, deviceName).click()
    await composer(page).waitFor()
    return page
  }
  try {
    const desktop = await open()
    await send(desktop, '原会话')
    await desktop.getByText('测试回复 1 已经写入本地', { exact:true }).waitFor()
    const mobile = await open({ hasTouch: true })
    await button(mobile, '原会话').click()
    const work = '另一个项目'
    await button(desktop,'新建对话').click()
    await send(desktop, work)
    await desktop.getByText('测试回复 2 已经写入本地', {exact:true}).waitFor()
    await send(desktop, 'SLOW_FIXTURE')
    await row(mobile, work).getByText('运行中', { exact:true }).waitFor()
    assert.doesNotMatch(await mobile.locator('.coding-thread').innerText(), /SLOW_FIXTURE/)
    await desktop.getByText('测试回复 3 已经写入本地', { exact:true }).waitFor()
    await send(desktop, 'APPROVAL_FIXTURE')
    await row(mobile, work).getByText('待审批', {exact:true}).waitFor()
    await mobile.setViewportSize({width:390,height:844})
    const notification = button(mobile, '查看待处理会话 ' + work)
    await notification.waitFor()
    await mobile.reload()
    await notification.tap()
    const approvals = mobile.getByRole('region', {name:'当前会话待处理操作'})
    await approvals.waitFor()
    await button(mobile, '允许执行').tap()
    await button(desktop, '允许执行').waitFor({state:'hidden'})
    await approvals.waitFor({state:'hidden'})
    await mobile.getByText('测试回复 5 已经写入本地', {exact:true}).waitFor()
    const result = await readFile(join(workspace, 'approved-command.txt'), 'utf8')
    assert.deepEqual(result.trim().split(/\r?\n/), ['IAGENT_COMMAND_RESULT'])
    await button(mobile, '设备与会话').click()
    await button(mobile, '原会话').click()
    await send(desktop, 'QUESTION_FIXTURE')
    await notification.tap()
    await button(mobile, 'docs').tap()
    await desktop.getByText('测试回复 7 已经写入本地', {exact:true}).waitFor()
    await button(mobile,'设备与会话').click()
    await button(mobile,'原会话').click()
    await mobile.setViewportSize({width:1280,height:800})
    await send(desktop, 'ERROR_FIXTURE')
    await row(mobile, work).getByText('本轮出错').waitFor()
    await button(mobile, '管理会话 ' + work).click()
    await button(mobile, '归档').click()
    await row(mobile, work).waitFor({state:'hidden'})
    await button(mobile, '撤销').click()
    await row(mobile, work).getByText('本轮出错').waitFor()
    await restartAgent()
    await mobile.reload()
    await row(mobile, work).getByText('本轮出错').waitFor()
    await button(mobile, work).click()
    await send(mobile,'恢复任务')
    await mobile.getByText('测试回复 9 已经写入本地',{exact:true}).waitFor()
    await row(mobile,work).locator('.run-activity').waitFor({state:'hidden'})
    console.log('PASS cross-session running, approval, mobile jump and peer receipt, question, failed run restored after restart and cleared by successful retry')
  } finally { await browser.close() }
})
