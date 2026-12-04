// Run against an unlocked Android test device with Chrome and USB debugging.
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const serial = process.env.IAGENT_ANDROID_SERIAL
if (!serial) throw new Error('Set IAGENT_ANDROID_SERIAL to the test device from adb devices.')
const adb = (...args) => execFileSync('adb', ['-s', serial, ...args], { encoding: 'utf8', timeout: 20000 }).trim()
assert.equal(adb('get-state'), 'device')
const android = adb('shell', 'getprop', 'ro.build.version.release')
const dedicatedEmulator = /^emulator-\d+$/.test(serial) && /^iAgent_/.test(adb('emu', 'avd', 'name'))

function chromeTree() {
  const path = '/data/local/tmp/iagent-mobile-' + process.pid + '.xml'
  try {
    adb('shell','uiautomator','dump',path)
    return adb('shell','cat',path)
  } catch { return '' } finally { adb('shell','rm','-f',path) }
}
function chromeControlBounds(xml, resource) {
  const node = (xml.match(/<node\b[^>]*>/g) || []).find(n => n.includes('resource-id="com.android.chrome:id/'+resource+'"'))
  return node?.match(/bounds="\[(\d+),(\d+)\]\[(\d+),(\d+)\]"/)?.slice(1).map(Number)
}
function tapChromeSetupButton(xml, resource) {
  const bounds = chromeControlBounds(xml, resource)
  if (!bounds) return false
  const [left,top,right,bottom] = bounds
  adb('shell','input','tap',String(Math.floor((left+right)/2)),String(Math.floor((top+bottom)/2)))
  return true
}
function dismissEmulatorPasswordPrompt(xml) {
  if (!dedicatedEmulator) return false
  const title = (xml.match(/<node\b[^>]*>/g) || []).find(n => n.includes('resource-id="com.android.chrome:id/message_title"'))
  if (!title || !/text="(?:要保存密码吗[？?]|Save password[^"]*\?)"/i.test(title)) return false
  const bounds = chromeControlBounds(xml, 'message_container')
  if (!bounds) return false
  const [left,top,right,bottom] = bounds
  const y = String(Math.floor((top+bottom)/2))
  // Swipe the native banner away without saving the fixture credential.
  adb('shell','input','swipe',String(Math.floor(left+(right-left)*.2)),y,String(right-2),y,'160')
  return true
}
function completeEmulatorChromeSetup() {
  // New read-only QA instances have no Chrome profile. Leave physical devices and other AVDs alone.
  if (!dedicatedEmulator || !adb('shell','dumpsys','activity','activities')
      .split('\n').some(line => line.includes('topResumedActivity=') && line.includes('chrome.browser.firstrun.FirstRunActivity'))) return false
  return tapChromeSetupButton(chromeTree(),'signin_fre_dismiss_button')
}

await withMobileWorkbench(async ({ site, workspace, deviceName, user, token, restartAgent }) => {
  const port = new URL(site).port
  const entry = site + '/app/coding'
  const devicePort = 'tcp:' + port
  let debugPort, desktopBrowser, mobileBrowser, mobile
  adb('reverse', '--no-rebind', devicePort, devicePort)
  try {
    adb('shell', 'am', 'start', '-a', 'android.intent.action.VIEW', '-d', entry,
      '--ez', 'create_new_tab', 'true', '-p', 'com.android.chrome')
    debugPort = adb('forward', 'tcp:0', 'localabstract:chrome_devtools_remote')
    const debug = 'http://127.0.0.1:' + debugPort
    let ready = false, welcomed = false
    for (let i = 0; i < 100 && !ready; i++) {
      ready = await fetch(debug + '/json/version').then(r => r.ok).catch(() => false)
      if (!ready) {
        if (!welcomed && i % 8 === 7) welcomed = completeEmulatorChromeSetup()
        await sleep(250)
      }
    }
    assert.ok(ready, 'Open Chrome and complete first-run setup on the test device.')
    mobileBrowser = await chromium.connectOverCDP(debug)
    const ctx = mobileBrowser.contexts()[0]
    mobile = ctx.pages().find(p => p.url().startsWith(site + '/')) || await ctx.newPage()
    await mobile.bringToFront()
    const touch = await ctx.newCDPSession(mobile)
    await touch.send('Accessibility.enable')
    const tap = async locator => {
      await locator.scrollIntoViewIfNeeded()
      await locator.click({ trial: true })
      const box = await locator.boundingBox()
      assert.ok(box, 'touch target is not visible')
      await touch.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x: box.x + box.width / 2, y: box.y + box.height / 2 }] })
      await touch.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] })
    }
    // Use a physical display tap for the two actions that must work through
    // Chrome's native controls and the Android software keyboard.
    const tapSystemButton = async (label, { requireKeyboard = false } = {}) => {
      const button = mobile.getByRole('button', { name: label, exact: true })
      await button.scrollIntoViewIfNeeded()
      await button.click({ trial: true })
      if (requireKeyboard) {
        assert.match(adb('shell', 'dumpsys', 'input_method'), /\bmInputShown=true\b/,
          'Open the Android software keyboard before tapping Send.')
      }
      let tree = chromeTree()
      if (dedicatedEmulator && /Chrome notifications make things easier|Chrome 通知/.test(tree) && tapChromeSetupButton(tree,'negative_button')) {
        tree = chromeTree()
      }
      if (dismissEmulatorPasswordPrompt(tree)) {
        await sleep(500)
        tree = chromeTree()
      }
      const nodes = (tree.match(/<node\b[^>]*>/g) || []).filter(node => node.includes('package="com.android.chrome"'))
      const surface = nodes.find(node => node.includes('class="android.webkit.WebView"')) ||
        nodes.find(node => /content-desc="(?:Web View|网页视图)"/.test(node))
      const bounds = /bounds="\[(\d+),(\d+)\]\[(\d+),(\d+)\]"/.exec(surface || '')
      assert.ok(bounds, 'Chrome web content must be visible on the Android display')
      const [left, top, right, bottom] = bounds.slice(1).map(Number)
      assert.ok(right > left && bottom > top)
      const point = await button.evaluate(el => {
        const rect = el.getBoundingClientRect(), view = visualViewport
        const x = rect.x + rect.width / 2, y = rect.y + rect.height / 2
        const hit = document.elementFromPoint(x, y)
        return { x: x - view.offsetLeft, y: y - view.offsetTop, width: view.width, height: view.height,
          scale: view.scale, ratio: devicePixelRatio, rect: rect.toJSON(), hit: Boolean(hit && el.contains(hit)) }
      })
      assert.ok(point.hit, 'Page controls must not cover ' + label)
      // With Gboard open AX can expose only Chrome's compositor, whose top
      // includes the address toolbar. Its bottom still meets the IME boundary.
      const px = (right - left) / point.width
      const x = Math.round(left + point.x * px)
      const y = Math.round(bottom - (point.height - point.y) * px)
      assert.ok(x >= left && x < right && y >= top && y < bottom, 'button lies outside Android web content')
      const evidence = process.env.IAGENT_ANDROID_ARTIFACTS
      if (evidence) {
        await mkdir(evidence, { recursive: true })
        await writeFile(join(evidence, label + '.xml'), tree)
        await writeFile(join(evidence, label + '.png'), execFileSync('adb', ['-s', serial, 'exec-out', 'screencap', '-p']))
        await writeFile(join(evidence, label + '.json'), JSON.stringify({ ...point, xDisplay: x, yDisplay: y, left, top, right, bottom }))
      }
      const trace = await button.evaluateHandle(el => {
        const events = []
        const controller = new AbortController()
        for (const name of ['pointerdown', 'pointerup', 'click', 'submit']) {
          document.addEventListener(name, e => {
            events.push({ type: e.type, trusted: e.isTrusted, hit: el.contains(e.target),
              target: e.target.closest?.('button')?.getAttribute('aria-label') || e.target.tagName,
              x: e.clientX, y: e.clientY, pointerType: e.pointerType })
          }, { capture: true, signal: controller.signal })
        }
        return { events, controller }
      })
      try {
        adb('shell', 'input', 'tap', String(x), String(y))
        await mobile.waitForFunction(({ events }) =>
          events.some(e => e.trusted && e.hit && e.type === 'pointerdown' && e.pointerType === 'touch') &&
          events.some(e => e.trusted && e.hit && e.type === 'click'), trace, { timeout: 3000 })
      } finally {
        const events = await trace.evaluate(({ controller, events }) => { controller.abort(); return events })
        await trace.dispose()
        if (evidence) await writeFile(join(evidence, label + '-events.json'), JSON.stringify(events))
      }
    }

    desktopBrowser = await chromium.launch(process.env.CHROME_PATH
      ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
    const desktop = await desktopBrowser.newPage({ viewport: { width: 1440, height: 900 }, locale: 'zh-CN' })
    await desktop.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
    }, { user, token })
    await desktop.goto(entry)
    const deviceButton = page => page.getByRole('button', { name: deviceName, exact: true }).first()
    const composer = page => page.getByRole('textbox', { name: '给 iAgent 发消息' })
    const button = (page, name) => page.getByRole('button', { name, exact: true })
    const synced = page => page.getByText('已与本机核对', { exact: true }).first()
    await deviceButton(desktop).click()
    await desktop.getByText(/同机回环/).first().waitFor()
    await mobile.goto(entry)
    await mobile.evaluate(() => localStorage.setItem('iagent_locale', 'zh-CN'))
    await mobile.reload()
    await mobile.locator('input[type=email]').fill(user.email)
    await mobile.locator('input[type=password]').fill('fixture-only')
    await tap(mobile.locator('form button[type=submit]'))
    await mobile.waitForURL(entry)

    await composer(desktop).fill('APPROVAL_FIXTURE ANDROID')
    await button(desktop, '发送').click()
    await button(desktop, '允许执行').waitFor()
    await assert.rejects(readFile(join(workspace, 'approved-command.txt')), { code: 'ENOENT' })
    await tap(deviceButton(mobile))
    await button(mobile, '允许执行').waitFor({ timeout: 60000 })
    await tapSystemButton('允许执行')
    for (const page of [desktop, mobile]) {
      await button(page, '允许执行').waitFor({ state: 'hidden' })
      await page.getByText(/测试回复 2 已经写入本地/).first().waitFor()
    }
    assert.equal((await readFile(join(workspace, 'approved-command.txt'), 'utf8')).trim(), 'IAGENT_COMMAND_RESULT')

    const draft = 'Android 重连后保留的草稿'
    await tap(composer(mobile))
    await composer(mobile).fill(draft)
    adb('shell', 'input', 'keyevent', 'KEYCODE_HOME')
    // Chrome can suspend page timers in the background. Observe the OS activity.
    let background = false
    for (let i = 0; i < 20 && !background; i++) {
      const resumed = adb('shell', 'dumpsys', 'activity', 'activities').split('\n').find(line => /topResumedActivity=ActivityRecord|mResumedActivity: ActivityRecord/.test(line))
      background = Boolean(resumed && !resumed.includes('com.android.chrome'))
      if (!background) await sleep(250)
    }
    assert.ok(background, 'Chrome did not leave the foreground')
    await restartAgent()
    adb('shell', 'am', 'start', '-a', 'android.intent.action.MAIN', '-c', 'android.intent.category.LAUNCHER',
      '-p', 'com.android.chrome')
    await mobile.bringToFront()
    await synced(mobile).waitFor({ timeout: 60000 })
    assert.equal(await composer(mobile).inputValue(), draft)
    await mobile.reload()
    await synced(mobile).waitFor({ timeout: 60000 })
    assert.equal(await composer(mobile).inputValue(), draft)
    await mobile.getByText(/测试回复 2 已经写入本地/).first().waitFor()
    const route = (await mobile.getByText(/(同机回环|局域网直连|外网直连|云中继)/).first().innerText()).trim()

    await tap(button(mobile, '工具权限'))
    await tap(mobile.getByRole('menuitemradio', { name: /每次询问/ }))
    await desktop.getByText('每次询问', { exact: true }).waitFor()
    await tap(composer(mobile))
    await composer(mobile).fill('APPROVAL_FIXTURE DENY')
    await tapSystemButton('发送', { requireKeyboard: true })
    await tap(button(mobile, '拒绝'))
    for (const page of [mobile, desktop]) {
      await page.getByText(/测试回复 4 已经写入本地/).first().waitFor()
      assert.equal(await button(page, '允许执行').count(), 0)
    }
    await assert.rejects(readFile(join(workspace, 'rejected-command.txt')), { code: 'ENOENT' })
    assert.ok(await mobile.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
    console.log(`PASS Android ${android}, Chrome ${mobileBrowser.version()} (${route}): login, single-tap approval, software-keyboard send, background restart, draft recovery, policy sync and denial.`)
  } finally {
    try {
      await mobile?.close()
      await mobileBrowser?.close()
      await desktopBrowser?.close()
    } finally {
      if (debugPort) adb('forward', '--remove', 'tcp:' + debugPort)
      adb('reverse', '--remove', devicePort)
    }
  }
})
