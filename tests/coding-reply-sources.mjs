import assert from 'node:assert/strict'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const getButton = (scope, name) => scope.getByRole('button', { name, exact: true }).first()
const options = [
  { id: 'model-one', group: '测试分组' },
  { id: 'model-two', group: '第二分组' },
]

async function choose(page, scope, model) {
  await getButton(scope, '选择模型').click()
  const picker = page.getByRole('dialog', { name: '选择分组与模型' })
  await picker.locator('.cascade-group-option').filter({ hasText: model.group }).first().click()
  await picker.getByText(model.id, { exact: true }).first().click()
  await picker.waitFor({ state: 'hidden' })
}

async function checkDetails(page, model, coding, width) {
  const chip = getButton(page, '回复详情 · ' + model.id)
  await chip.waitFor()
  await chip.scrollIntoViewIfNeeded()
  let bounds = await chip.boundingBox()
  assert.ok(bounds?.width && bounds.x >= -1 && bounds.x + bounds.width <= width + 1, 'model chip fits the viewport')
  await chip.click()
  const detail = page.getByRole('dialog', { name: '回复详情' })
  await detail.waitFor()
  bounds = await detail.boundingBox()
  assert.ok(bounds?.width && bounds.x >= -1 && bounds.x + bounds.width <= width + 1, 'reply details fit the viewport')
  const fields = await detail.locator('.chat-reply-fields > div').evaluateAll(rows =>
    Object.fromEntries(rows.map(row => [row.querySelector('dt')?.textContent?.trim(), row.querySelector('dd')?.textContent?.trim()])))
  assert.equal(fields['模型'], model.id)
  assert.equal(fields['分组'], model.group)
  assert.match(fields['协议'], /OpenAI|Responses API/)
  assert.match(fields['总耗时'], /(?:ms|s)$/)
  assert.equal(fields['输入 Token'], '9')
  assert.equal(fields['输出 Token'], '5')
  assert.ok(fields['结束原因'])
  if (coding) {
    assert.equal(fields['令牌'], undefined)
    assert.equal(fields['实际费用'], undefined)
  } else assert.equal(fields['令牌'], '聊天')
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), width)
  await getButton(detail, '关闭').click()
  await detail.waitFor({ state: 'hidden' })
}

await withMobileWorkbench(async ({ site, user, token, deviceName, catalog, restartAgent }) => {
  catalog.groups.push({ ...catalog.groups[0], id: 4, name: options[1].group })
  catalog.models = catalog.models.map(model => model.id === 'model-two' ? { ...model, group_id: 4, group_name: options[1].group } : model)
  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
      const mobile = viewport.width < 500
      const context = await browser.newContext({ viewport, isMobile: mobile, hasTouch: mobile, reducedMotion: 'reduce' })
      try {
        await context.addInitScript(({ user, token }) => {
          localStorage.setItem('auth_token', token)
          localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
          localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
          localStorage.setItem('iagent_locale', 'zh-CN')
        }, { user, token })
        await context.route('**/site-api/models*', route => route.fulfill({
          json: { models: catalog.models.filter(model => model.id.startsWith('model-')) },
        }))
        const page = await context.newPage()
        page.setDefaultTimeout(16000)
        const failed = []
        page.on('pageerror', error => failed.push(error.message))
        const send = async (scope, coding, label, model) => {
          const input = scope.getByRole('textbox', { name: coding ? '给 iAgent 发消息' : '输入消息…' })
          await input.fill(label)
          await getButton(scope, coding ? '发送' : '发送消息').click()
          const reply = scope.locator('.chat-message.assistant').filter({ has: page.getByRole('button', { name: '回复详情 · ' + model.id, exact: true }) }).last()
          await reply.locator('.reply-stat[data-field="finish"]').waitFor()
        }

        await page.goto(site + '/app/coding?mode=chat')
        const chat = page.getByRole('tabpanel', { name: '对话', exact: true })
        await chat.getByRole('textbox', { name: '输入消息…' }).waitFor()
        for (const model of options) {
          await choose(page, chat, model)
          await send(chat, false, '聊天验收 ' + model.id, model)
        }
        await page.reload()
        for (const model of options) await checkDetails(page, model, false, viewport.width)

        await page.goto(site + '/app/coding')
        const coding = page.getByRole('tabpanel', { name: '编程', exact: true })
        await getButton(coding, deviceName).click()
        if (mobile) {
          const drawer = page.getByRole('dialog', { name: '设备与会话' })
          if (await drawer.isVisible()) await getButton(drawer, '关闭设备与会话').click()
        }
        await coding.getByRole('textbox', { name: '给 iAgent 发消息' }).waitFor()
        for (const model of options) {
          await choose(page, coding, model)
          await send(coding, true, '编程验收 ' + model.id, model)
        }
        for (const model of options) await checkDetails(page, model, true, viewport.width)

        await restartAgent()
        await page.reload()
        for (const model of options) await checkDetails(page, model, true, viewport.width)
        assert.deepEqual(failed, [])
        console.log(`PASS ${viewport.width}×${viewport.height} Chat and Coding reply chips, group details, model switches, reload and Agent restart`)
      } finally { await context.close() }
    }
  } finally { await browser.close() }
})
