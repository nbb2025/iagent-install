import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({ site, workspace, user, token, deviceName }) => {
  const browser = await chromium.launch(process.env.CHROME_PATH
    ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    const context = await browser.newContext({ viewport: { width: 1280, height: 850 } })
    // Keep the loopback handshake unresolved until the client abandons it.
    await context.routeWebSocket(/\/local$/, () => {})
    await context.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
      const probe = window.routeProbe = { sockets: [], attempts: [] }
      const BrowserSocket = window.WebSocket
      window.WebSocket = class extends BrowserSocket {
        constructor(...args) {
          super(...args)
          if (!/\/(local|wire)$/.test(this.url)) return
          const path = new URL(this.url).pathname
          probe.sockets.push({ path, opened: performance.now() })
          const record = probe.sockets.at(-1)
          this.addEventListener('close', () => { record.closed = performance.now() })
        }
        send(frame) {
          if (this.url.endsWith('/wire') && typeof frame === 'string' && JSON.parse(frame).kind === 'client') {
            probe.releaseWire = () => super.send(frame)
          } else super.send(frame)
        }
      }
      const BrowserPeer = window.RTCPeerConnection
      window.RTCPeerConnection = class extends BrowserPeer {
        constructor(config) {
          super(config)
          let release
          this.offerGate = new Promise(resolve => { release = resolve })
          probe.attempts.push({ peer: this, release, servers: config.iceServers })
        }
        async createOffer(...args) {
          await this.offerGate
          return super.createOffer(...args)
        }
        createDataChannel(...args) {
          const channel = super.createDataChannel(...args)
          channel.addEventListener('message', event => {
            if (probe.dropDirectReplies) event.stopImmediatePropagation()
          }, { capture: true })
          probe.channel = channel
          return channel
        }
      }
    }, { user, token })

    const page = await context.newPage()
    page.setDefaultTimeout(25000)
    const button = name => page.getByRole('button', { name, exact: true }).first()
    const composer = page.getByRole('textbox', { name: '给 iAgent 发消息' })
    const route = label => page.getByText(new RegExp('^' + label + '(?: · 正在尝试直连)?$')).first()
    await page.goto(site + '/app/coding')
    await button(deviceName).click()
    // ICE gathering must start even while the relay's first authentication frame is held back.
    await page.waitForFunction(() => window.routeProbe.releaseWire && window.routeProbe.attempts.length > 0)
    await page.evaluate(() => window.routeProbe.releaseWire())
    await route('加密云中继').waitFor()
    const initial = await page.evaluate(() => {
      const local = window.routeProbe.sockets.find(s => s.path === '/local')
      const relay = window.routeProbe.sockets.find(s => s.path.endsWith('/wire'))
      return {
        overlap: Boolean(local && relay && (!local.closed || relay.opened < local.closed)),
        ice: window.routeProbe.attempts.map(a => a.servers.length),
      }
    })
    assert.ok(initial.overlap, 'the cloud socket must start while the local handshake is pending')
    assert.deepEqual(initial.ice, [1], 'one connection gathers both LAN and STUN candidates')
    await composer.fill('APPROVAL_FIXTURE 并行连接验证')
    await button('发送').click()
    const approve = button('允许执行')
    await approve.waitFor()

    // The approval request arrived over relay while the real RTC offer was held.
    await page.evaluate(() => window.routeProbe.attempts[0].release())
    await route('局域网直连').waitFor()
    await page.evaluate(() => { window.routeProbe.dropDirectReplies = true })
    await approve.click()
    // The device must execute it first. Drop the reply in transit, as on a phone changing networks.
    const marker = join(workspace, 'approved-command.txt')
    const deadline = Date.now() + 5000
    while (true) {
      try { if ((await readFile(marker, 'utf8')).trim()) break }
      catch (error) { if (error.code !== 'ENOENT') throw error }
      assert.ok(Date.now() < deadline, 'the approval must reach the device on the direct path')
      await sleep(20)
    }
    await page.evaluate(() => window.routeProbe.channel.close())
    await route('加密云中继').waitFor()
    await page.locator('.coding-receipt').filter({ hasText: /已允许|已执行完成/ }).waitFor({ timeout: 8000 })
    await approve.waitFor({ state: 'hidden' })
    await page.getByText('测试回复 2 已经写入本地', { exact: true }).first().waitFor()
    assert.deepEqual((await readFile(join(workspace, 'approved-command.txt'), 'utf8')).trim().split(/\r?\n/), ['IAGENT_COMMAND_RESULT'])
    assert.equal(await page.evaluate(() => window.routeProbe.sockets.filter(s => s.path.endsWith('/wire')).length), 1,
      'fallback must use the authenticated socket from the original connection')
    await page.waitForFunction(() => window.routeProbe.attempts.length >= 2)
    await page.evaluate(() => { window.routeProbe.dropDirectReplies = false })
    await page.evaluate(() => window.routeProbe.attempts.at(-1).release())
    await route('局域网直连').waitFor()
    assert.equal(await page.getByText('测试回复 2 已经写入本地', { exact: true }).count(), 1)
    console.log('PASS parallel loopback/relay, work during ICE, relay → LAN → relay → LAN, one approved execution')
    await context.close()

    const localContext = await browser.newContext({ viewport: { width: 1280, height: 850 } })
    await localContext.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
      window.RTCPeerConnection = undefined
    }, { user, token })
    // Delay the authenticated reply from the real loopback listener, while the cloud peer is already serving.
    let holdAuth = true
    const delayed = []
    await localContext.routeWebSocket(/\/local$/, socket => {
      const server = socket.connectToServer()
      server.onMessage(frame => {
        if (holdAuth && JSON.parse(frame.toString()).kind === 'box') delayed.push(() => socket.send(frame))
        else socket.send(frame)
      })
    })
    try {
      const localPage = await localContext.newPage()
      const localDraft = localPage.getByRole('textbox', { name: '给 iAgent 发消息' })
      await localPage.goto(site + '/app/coding')
      await localPage.getByRole('button', { name: deviceName, exact: true }).first().click()
      await localPage.getByText('加密云中继', { exact: true }).first().waitFor()
      // Select the conversation created above to exercise its device-local subscription.
      await localPage.getByRole('button', { name: /APPROVAL_FIXTURE 并行连接验证/ }).first().click()
      await localPage.getByText('测试回复 2 已经写入本地', { exact: true }).first().waitFor()
      await localDraft.fill('保留在当前会话的草稿')
      assert.ok(delayed.length, 'the local authorization reply must be ready')
      holdAuth = false
      for (const forward of delayed.splice(0)) forward()
      await localPage.getByText('同机回环', { exact: true }).first().waitFor()
      assert.equal(await localDraft.inputValue(), '保留在当前会话的草稿')
      await localPage.getByRole('button', { name: '发送', exact: true }).first().click()
      await localPage.getByText('测试回复 3 已经写入本地', { exact: true }).first().waitFor()
      console.log('PASS late loopback promotion with the original conversation and editable draft')
    } finally { await localContext.close() }
  } finally {
    await browser.close()
  }
})
