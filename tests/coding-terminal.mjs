import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

await withMobileWorkbench(async ({ site, user, token, deviceName, workspace }) => {
  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    const context = await browser.newContext({ viewport: { width: 390, height: 844 }, hasTouch: true })
    let holdLoopback = true
    const pending = []
    await context.routeWebSocket(/\/local$/, client => {
      const server = client.connectToServer()
      server.onMessage(frame => {
        if (holdLoopback && JSON.parse(frame.toString()).kind === 'box') pending.push(() => client.send(frame))
        else client.send(frame)
      })
    })
    await context.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
    }, { user, token })
    const page = await context.newPage()
    const button = (name, p = page) => p.getByRole('button', { name, exact: true }).first()
    const openTerminalTab = async (p = page) => {
      await button('文件', p).click()
      await p.getByRole('navigation', { name: '项目工具' }).getByRole('button', { name: '终端', exact: true }).click()
    }
    const shellCommand = async (text) => {
      await page.locator('.project-terminal .xterm-helper-textarea').focus()
      await page.keyboard.insertText(text)
      await page.keyboard.press('Enter')
    }
    async function expectFile(name, value) {
      const until = Date.now() + 15000
      while (Date.now() < until) {
        try { if ((await readFile(join(workspace, name), 'utf8')).trim() === value) return }
        catch (error) { if (error.code !== 'ENOENT') throw error }
        await sleep(60)
      }
      assert.fail('terminal did not write ' + name + '\n' + (await page.getByRole('region', { name: '项目终端' }).innerText()).slice(-1800))
    }
    const enterDevice = async p => {
      await p.goto(site + '/app/coding')
      await button(deviceName, p).click()
    }
    await enterDevice(page)
    await page.getByRole('textbox', { name: '给 iAgent 发消息' }).waitFor()
    assert.equal(await page.evaluate(() => performance.getEntriesByType('resource').some(r => /CodingTerminal-.*\.js/.test(r.name))), false)
    await openTerminalTab()
    const files = process.platform === 'win32'
      ? ["$env:IAGENT_TERM_PROBE='retained-marker'; Set-Content -Encoding ascii first.txt $env:IAGENT_TERM_PROBE", 'Set-Content -Encoding ascii resumed.txt $env:IAGENT_TERM_PROBE']
      : ['export IAGENT_TERM_PROBE=retained-marker; printf "%s" "$IAGENT_TERM_PROBE" > first.txt', 'printf "%s" "$IAGENT_TERM_PROBE" > resumed.txt']
    await button('结束终端').waitFor()
    await shellCommand(files[0])
    await expectFile('first.txt', 'retained-marker')
    assert.ok(pending.length, 'loopback authentication should still be waiting')
    holdLoopback = false
    for (const deliver of pending.splice(0)) deliver()
    await page.getByText('同机回环', { exact: true }).first().waitFor()
    await button('结束终端').waitFor()
    await shellCommand(files[1].replace('resumed.txt', 'switched.txt'))
    await expectFile('switched.txt', 'retained-marker')
    const bounds = await page.locator('.terminal-surface').boundingBox()
    assert.ok(bounds.height > 150 && bounds.y + bounds.height <= 846, 'the terminal fits the mobile viewport')
    const visit = () => page.evaluate(() => Object.keys(sessionStorage).find(k => k.startsWith('iagent.coding.terminal.') && !k.endsWith('.open-attempt')))
    const key = await visit()
    assert.ok(key)
    const initial = await page.evaluate(k => sessionStorage.getItem(k), key)
    assert.match(initial, /^[0-9a-f-]{36}$/)

    await button('对话').click()
    await openTerminalTab()
    await button('结束终端').waitFor()
    await page.reload()
    if (!await page.getByRole('region', { name: '项目终端' }).isVisible()) await openTerminalTab()
    await button('结束终端').waitFor()
    assert.equal(await page.evaluate(k => sessionStorage.getItem(k), key), initial)
    await shellCommand(files[1])
    await expectFile('resumed.txt', 'retained-marker')
    const second = await context.newPage()
    await enterDevice(second)
    await openTerminalTab(second)
    await button('结束终端', second).waitFor()
    assert.notEqual(await second.evaluate(k => sessionStorage.getItem(k), key), initial)
    await second.close()
    await button('结束终端').click()
    await button('新建终端').waitFor()
    await button('新建终端').click()
    await button('结束终端').waitFor()
    assert.notEqual(await page.evaluate(k => sessionStorage.getItem(k), key), initial)
    await button('结束终端').click()
    await button('新建终端').waitFor()
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
    console.log('PASS compact workspace terminal: lazy load, project-local execution, tab handoff, reload restores same shell, independent tabs, exit/new terminal and no horizontal overflow')
  } finally { await browser.close() }
})
