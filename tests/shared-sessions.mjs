import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { mkdir, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({ site, user, token, deviceName, data, workspace, restartAgent }) => {
  const directory = join(data, 'paseo', 'agents')
  await mkdir(directory, { recursive: true })
  // Seed durable directory records to cross Paseo's 200-entry default page
  // without creating hundreds of model conversations.
  for (let index = 0; index < 202; index++) {
    const id = randomUUID()
    const date = new Date(Date.UTC(2025, 0, 1) + index * 1000).toISOString()
    const record = { id, title: 'Session ' + index, provider: 'pi', cwd: workspace, createdAt: date, updatedAt: date }
    if (index === 0) record.updatedAt = '2025-02-01T00:00:00.000Z'
    if (index === 201) record.archivedAt = date
    await writeFile(join(directory, id + '.json'), JSON.stringify(record))
  }
  await restartAgent()
  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    const connect = async () => {
      const page = await browser.newPage({ viewport: { width: 1350, height: 900 } })
      await page.addInitScript(({ user, token }) => {
        localStorage.setItem('auth_token', token)
        localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
        localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
        localStorage.setItem('iagent_locale', 'zh-CN')
      }, { user, token })
      await page.goto(site + '/app/coding')
      await page.getByRole('button', { name: deviceName, exact: true }).first().click()
      await page.getByText(/同机回环/).first().waitFor()
      return page
    }
    const [first, second] = await Promise.all([connect(), connect()])
    const button = (root, name) => root.getByRole('button', { name, exact: true })
    for (const page of [first, second]) {
      await button(page, 'Session 200').waitFor()
      const sidebarEntries = page.getByRole('button', { name: /^Session \d+$/ })
      assert.equal(await sidebarEntries.count(), 201, 'every active local session must be available')
      assert.equal(await sidebarEntries.first().getAttribute('aria-label'), 'Session 0')
      assert.equal(await sidebarEntries.last().getAttribute('aria-label'), 'Session 1')
      await button(page, '管理会话').click()
      await button(page, '已归档').click()
      await button(page, '管理 Session 201').waitFor()
    }
    const writing = first.getByRole('dialog'), observing = second.getByRole('dialog')
    await button(writing, '管理 Session 201').click()
    await button(writing, '改名').click()
    await writing.getByRole('textbox', { name: '新会话名称' }).fill('已归档的新名称')
    await button(writing, '保存').click()
    await button(writing, '管理 已归档的新名称').waitFor({ timeout: 10000 })
    await button(observing, '管理 已归档的新名称').waitFor({ timeout: 10000 })
    await button(writing, '删除').click()
    await button(writing, '永久删除').click()
    await observing.getByText('没有已归档的会话').waitFor({ timeout: 10000 })
    console.log('PASS 201 sorted active sessions, archived rename and deletion propagated to a second open manager.')
  } finally {
    await browser.close()
  }
})
