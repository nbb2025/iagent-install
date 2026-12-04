import assert from 'node:assert/strict'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({ site, user, token, deviceName, enrollDevice, restartAgent }) => {
  const browser = await chromium.launch(process.env.CHROME_PATH
    ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    const context = await browser.newContext({ locale: 'zh-CN' })
    const page = await context.newPage()
    await page.goto(site + '/app/coding')
    await page.locator('input[type=email]').fill(user.email)
    await page.locator('input[type=password]').fill('fixture-only')
    await page.locator('form button[type=submit]').click()
    await page.getByRole('button', { name: '连接第一台设备' }).click()
    const command = await page.getByLabel('设备安装命令').inputValue()
    const key = /IAGENT_BIND_KEY='([^']+)'/.exec(command)?.[1]
    assert.ok(key)
    const saved = await page.evaluate(id => sessionStorage.getItem('iagent.coding.enrollment.' + id), user.id)
    assert.ok(saved)
    assert.ok(!saved.includes(key))
    const { receipt } = JSON.parse(saved)
    const status = async (id, credential) => {
      const res = await fetch(site + '/site-api/coding/device-key/status', {
        method: 'POST', headers: { Authorization: 'Bearer ' + credential, 'Content-Type': 'application/json' },
        body: JSON.stringify({ receipt: id }),
      })
      return { code: res.status, body: await res.json() }
    }
    assert.equal((await status(receipt, token)).body.state, 'waiting')
    assert.equal((await status(receipt, 'invalid')).code, 401)
    assert.equal((await status('invalid', token)).code, 400)
    const second = await fetch(site + '/site-api/coding/device-key', { method: 'POST', headers: { Authorization: 'Bearer ' + token } })
    const otherReceipt = (await second.json()).receipt
    assert.notEqual(otherReceipt, receipt)

    // A restarted hub loses pending receipts. The page must let the user
    // recover without storing an install command or taking over another tab.
    const lost = await context.newPage()
    await lost.goto(site + '/app/coding')
    await lost.evaluate(({ userId, expiresAt }) => {
      sessionStorage.setItem('iagent.coding.enrollment.' + userId, JSON.stringify({ receipt: 'f'.repeat(64), expiresAt }))
    }, { userId: user.id, expiresAt: JSON.parse(saved).expiresAt })
    await lost.reload()
    await lost.getByText(/这条安装进度已失效/).waitFor()
    await lost.getByRole('button', { name: '重新生成命令' }).click()
    await lost.getByLabel('设备安装命令').waitFor()
    await lost.close()

    await page.reload()
    await page.getByRole('button', { name: '重新生成命令' }).waitFor()
    assert.equal(await page.getByLabel('设备安装命令').count(), 0)
    await enrollDevice(key)
    await page.getByRole('heading', { name: '设备已绑定' }).waitFor()
    await restartAgent()
    await page.setViewportSize({ width: 390, height: 844 })
    await page.getByRole('heading', { name: '设备已上线' }).waitFor()
    await page.locator('.coding-enroll [role=status]').filter({ hasText: deviceName }).waitFor()
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
    assert.equal(await page.getByLabel('设备安装命令').count(), 0)
    assert.deepEqual((await status(receipt, 'owner-token')).body, { state: 'expired' })
    assert.equal((await status(otherReceipt, token)).body.state, 'waiting')
    await page.getByRole('button', { name: '连接这台设备' }).click()
    await page.getByText(/同机回环/).first().waitFor()
    assert.equal(await page.evaluate(id => sessionStorage.getItem('iagent.coding.enrollment.' + id), user.id), null)
    console.log('PASS: enrollment through reload, binding, exact-device discovery, account isolation and live connection')
  } finally { await browser.close() }
}, { deferEnrollment: true })
