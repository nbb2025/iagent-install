import assert from 'node:assert/strict'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({ site, user, token, deviceName }) => {
  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    const page = await browser.newPage({ viewport: { width: 390, height: 844 } })
    await page.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
    }, { user, token })
    const prior = 'a'.repeat(16) + '-' + 'b'.repeat(16)
    const next = 'a'.repeat(16) + '-' + 'c'.repeat(16)
    let online = true, reported = prior, legacy = false
    await page.route('**/site-api/coding/devices', async route => {
      const response = await route.fetch()
      const [device] = await response.json()
      if (!legacy) {
        device.installation = { os: 'windows', arch: 'arm64', release: reported }
        device.availableRelease = next
      } else {
        delete device.installation
        delete device.availableRelease
      }
      await route.fulfill({ response, json: [{ ...device, online }] })
    })
    const button = name => page.getByRole('button', { name, exact: true }).first()
    async function open() {
      await button('设备与会话').click()
      await button('管理设备 ' + deviceName).click()
      await page.getByRole('dialog', { name: '设备设置' }).getByRole('button', { name: '升级 iAgent' }).click()
    }
    await page.goto(site + '/app/coding')
    await open()
    const dialog = page.getByRole('dialog', { name: '升级 iAgent' })
    const command = dialog.getByRole('textbox', { name: '升级命令' })
    await dialog.getByText('有可用更新').waitFor()
    await dialog.getByText('Windows · ARM64').waitFor()
    await dialog.getByRole('button', { name: '立即升级' }).waitFor()
    await dialog.getByRole('button', { name: '查看原始升级命令' }).click()
    assert.match(await command.inputValue(), /update\.ps1/)
    online = false
    await dialog.getByText('设备离线，显示上次连接时的信息').waitFor()
    reported = next
    online = true
    await dialog.getByText('已重新连接，升级完成').waitFor()
    assert.equal(await dialog.getByText('可用版本').count(), 0)
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false)
    await dialog.getByRole('button', { name: '关闭' }).click()
    legacy = true
    await page.reload()
    await open()
    await dialog.getByText('设备尚未报告已装版本').waitFor()
    if (!(await command.isVisible())) await dialog.getByRole('button', { name: '查看原始升级命令' }).click()
    await dialog.getByRole('button', { name: '设备系统' }).click()
    await page.getByRole('menuitemradio', { name: 'Windows PowerShell' }).click()
    assert.match(await command.inputValue(), /update\.ps1/)
    console.log('PASS Windows command on a mobile browser, release comparison, offline/reconnect receipt, legacy fallback')
  } finally { await browser.close() }
})
