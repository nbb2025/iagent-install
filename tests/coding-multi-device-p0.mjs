import assert from 'node:assert/strict'
import { readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const privateMarker = 'diagnostics-fixture-private'
const deviceNames = [`Device A token=${privateMarker}`, 'Device B']
const approvalChat = '设备 A 的审批会话'
const recentChat = '设备 A 的最近会话'
const otherChat = '设备 B 的会话'
const fileA = 'device-a.md', fileB = 'device-b.md'

const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const deviceButton = (page, device) => button(page.locator('.device-list'), device.deviceName)
const composer = page => page.getByRole('textbox', { name: '给 iAgent 发消息' })
const approvalRegion = page => page.getByRole('region', { name: '当前会话待处理操作' })
const reply = (page, number) => page.getByText(`测试回复 ${number} 已经写入本地`, { exact: true })

await withMobileWorkbench(async ({ site, user, token, devices: [deviceA, deviceB] }) => {
  await Promise.all([
    writeFile(join(deviceA.workspace, fileA), 'Device A workspace\n'),
    writeFile(join(deviceB.workspace, fileB), 'Device B workspace\n'),
  ])
  const browser = await chromium.launch(process.env.CHROME_PATH
    ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })

  async function newPage() {
    const page = await browser.newPage({ viewport: { width: 1360, height: 860 } })
    page.setDefaultTimeout(25000)
    await page.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
    }, { user, token })
    return page
  }

  async function send(page, prompt) {
    await composer(page).fill(prompt)
    await button(page, '发送').click()
  }

  try {
    const page = await newPage()
    const sockets = []
    page.on('websocket', socket => {
      const { pathname } = new URL(socket.url())
      if (pathname === '/local' || pathname.endsWith('/wire')) sockets.push(socket.url())
    })
    const rowA = deviceButton(page, deviceA)
    const rowB = deviceButton(page, deviceB)
    const heading = page.getByRole('main', { name: 'Coding 工作区' }).getByRole('heading', { level: 1 })
    const inbox = button(page, '全局收件箱')

    await page.goto(site + '/app/coding')
    await rowA.click()
    await send(page, approvalChat)
    await reply(page, 1).waitFor()
    await button(page, '新建对话').first().click()
    await send(page, recentChat)
    await reply(page, 2).waitFor()
    assert.deepEqual(await heading.allTextContents(), [recentChat])
    const initialSockets = sockets.length
    assert.ok(initialSockets > 0, 'opening Device A must register a real workspace WebSocket')

    await rowB.click()
    await send(page, otherChat)
    await reply(page, 3).waitFor()
    const pooledSockets = sockets.length
    assert.ok(pooledSockets > initialSockets, 'opening Device B must register a new workspace WebSocket')

    await rowA.click()
    assert.deepEqual(await heading.allTextContents(), [recentChat], 'returning to Device A must restore chat #2 without waiting')
    assert.ok(await reply(page, 2).isVisible(), 'returning to Device A must immediately restore the cached conversation')
    assert.deepEqual(sockets.slice(pooledSockets), [], 'returning to Device A must reuse its live connection')
    await rowB.click()
    assert.deepEqual(await heading.allTextContents(), [otherChat])
    assert.equal(await inbox.getAttribute('aria-description'), null)
    assert.equal(await rowA.getAttribute('aria-description'), null)

    const peer = await newPage()
    await peer.goto(site + '/app/coding')
    await deviceButton(peer, deviceA).click()
    await button(peer, approvalChat).click()
    await send(peer, 'APPROVAL_FIXTURE')
    await approvalRegion(peer).waitFor()

    await page.bringToFront()
    await inbox.locator('.inbox-badge', { hasText: /^\s*1\s*$/ }).waitFor()
    await rowA.locator('.device-attention', { hasText: /^\s*1\s*$/ }).waitFor()
    assert.equal(await inbox.getAttribute('aria-description'), '1 个会话待关注')
    assert.equal(await rowA.getAttribute('aria-description'), '1 个会话待关注')
    assert.equal(await rowB.getAttribute('aria-pressed'), 'true', 'the inbox must update while Device B is selected')
    assert.equal(await approvalRegion(page).isVisible(), false)

    await inbox.click()
    const panel = page.getByRole('region', { name: '全局收件箱' })
    await panel.getByRole('heading', { name: deviceA.deviceName, exact: true }).waitFor()
    await button(panel, `${approvalChat} 待审批`).click()
    const pending = approvalRegion(page)
    await pending.waitFor()
    assert.equal(await rowA.getAttribute('aria-pressed'), 'true')
    assert.deepEqual(await heading.allTextContents(), [approvalChat])
    await button(pending, '允许执行').click()
    await pending.waitFor({ state: 'hidden' })
    const receipt = page.getByRole('status', { name: '审批回执' })
    await receipt.getByText('已执行完成', { exact: true }).waitFor()
    await reply(page, 5).waitFor()
    assert.ok(await receipt.isVisible(), 'the completed receipt must persist after the approval and turn finish')
    const approvalOutput = 'approved-command.txt'
    assert.equal((await readFile(join(deviceA.workspace, approvalOutput), 'utf8')).trim(), 'IAGENT_COMMAND_RESULT')
    await assert.rejects(readFile(join(deviceB.workspace, approvalOutput)), { code: 'ENOENT' })
    await inbox.locator('.inbox-badge').waitFor({ state: 'hidden' })
    await rowA.locator('.device-attention').waitFor({ state: 'hidden' })
    await peer.close()

    const editor = composer(page)
    await editor.pressSequentially('@')
    const files = page.getByRole('listbox', { name: '项目文件建议' })
    const file = files.getByRole('option', { name: fileA, exact: true })
    await file.waitFor()
    assert.equal(await files.getByRole('option', { name: fileB, exact: true }).count(), 0)
    await file.click()
    assert.equal(await editor.inputValue(), `@${fileA} `)
    await editor.fill('')
    await editor.pressSequentially('/')
    const commands = page.getByRole('listbox', { name: '命令建议' })
    await commands.getByRole('option', { name: /^\/context\b/ }).click()
    const sessionTools = page.getByRole('dialog', { name: '会话工具' })
    await sessionTools.getByRole('button', { name: '上下文', exact: true, pressed: true }).waitFor()
    await sessionTools.getByText('最近一次模型上下文', { exact: true }).waitFor()
    await button(sessionTools, '关闭').click()
    await sessionTools.waitFor({ state: 'hidden' })

    await page.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin: site })
    await button(page, '连接详情').click()
    const diagnostics = page.getByRole('dialog', { name: '连接详情' })
    await button(diagnostics, '复制诊断摘要').click()
    await button(diagnostics, '已复制').waitFor()
    const summary = await page.evaluate(() => navigator.clipboard.readText())
    assert.match(summary, /^iAgent Coding 连接诊断$/m)
    assert.match(summary, /^设备 · Device A ［已隐藏］$/m)
    assert.match(summary, /^连接池中的设备 · 2$/m)
    assert.ok([privateMarker, token, site, deviceA.workspace, deviceB.workspace, approvalOutput].every(value => !summary.includes(value)),
      'the clipboard summary must omit credentials, endpoints, workspace paths, and approval commands')
    assert.deepEqual(sockets.slice(pooledSockets), [], 'all subsequent switches must reuse the original connections')
    console.log('PASS two bound Agents, socket reuse with immediate session restoration, cross-device approval and receipt, composer menus, sanitized diagnostics clipboard')
  } finally {
    await browser.close()
  }
}, { deviceNames })
