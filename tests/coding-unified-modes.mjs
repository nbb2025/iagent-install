import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'
import { chromium } from 'playwright-core'
import artifactPreviewWorker from '../../ai-iagent-dev-frontend/workers/artifact-preview/worker.js'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const exec = promisify(execFile)
const chatHold = Promise.withResolvers()
const codingHold = Promise.withResolvers()
const fence = String.fromCharCode(96).repeat(3)
const artifactReply = [
  '这是工作台预览测试。',
  '',
  fence + 'html',
  '<!doctype html><html><head><title>Unified Artifact</title></head>',
  '<body><h1>Artifact survives the mode switch</h1></body></html>',
  fence,
].join('\n')
const chatStreamStart = '后台对话开始'
const chatStreamEnd = '后台对话完整结束'
const codingStreamStart = '后台编程开始'
const codingStreamEnd = '后台编程完整结束'
const originalHTML = '<!doctype html><title>Project page</title><h1>Saved project page</h1>\n'
const editedHTML = originalHTML.replace('Saved project page', 'Unsaved editor buffer')
const branch = 'feature/unified-handoff'

async function checkFile(path, expected) {
  for (let attempt = 0; attempt < 100; attempt++) {
    const text = await readFile(path, 'utf8').catch(error => {
      if (error.code !== 'ENOENT') throw error
    })
    if (text === expected) return
    await sleep(80)
  }
  assert.fail('Expected terminal output in ' + path)
}

function button(scope, name) {
  return scope.getByRole('button', { name, exact: true })
}

function modeTab(scope, name) {
  return scope.getByRole('tablist', { name: '工作台模式' }).getByRole('tab', { name, exact: true })
}

async function switchMode(page, scope, label) {
  await modeTab(scope, label).click()
  await page.getByRole('tabpanel', { name: label, exact: true }).waitFor()
}

async function configureContext(context, user, token, catalog) {
  await context.addInitScript(({ user, token }) => {
    localStorage.setItem('auth_token', token)
    localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
    localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
    localStorage.setItem('iagent_locale', 'zh-CN')
  }, { user, token })
  // The private fixture has no configured public display-group catalogue.
  await context.route('**/site-api/models*', route => route.fulfill({
    json: { models: catalog.models.filter(model => model.group_id === 3).map(model => ({ ...model, rate_multiplier: 1.5 })) }
  }))
  // Deliver the checkout's real isolated runner without making tests depend on a public host.
  const previewRunner = new URL('https://preview.example.test/runner.html')
  await context.route(url => url.pathname === previewRunner.pathname, async route => {
    const response = await artifactPreviewWorker.fetch(new Request(previewRunner))
    await route.fulfill({
      status: response.status,
      headers: Object.fromEntries(response.headers),
      body: await response.text()
    })
  })
}

function monitor(page) {
  const errors = []
  const requests = []
  const sockets = []
  const streamFailures = []
  page.on('pageerror', error => errors.push(error.message))
  page.on('request', request => {
    const url = new URL(request.url())
    requests.push({ method: request.method(), path: url.pathname, offset: url.searchParams.get('offset') })
  })
  page.on('requestfailed', request => {
    if (new URL(request.url()).pathname.startsWith('/site-api/chat-streams/')) streamFailures.push(request.failure()?.errorText)
  })
  page.on('websocket', socket => {
    if (!/\/(?:wire|local)$/.test(socket.url())) return
    sockets.push(socket)
  })
  return { errors, requests, sockets, streamFailures }
}

async function assertMobileLayout(page, pane) {
  const heading = await pane.locator('.chat-phone-heading').boundingBox()
  const bar = await pane.locator('.workbench-mode-header.is-phone').boundingBox()
  const nav = await page.getByRole('navigation', { name: '移动端导航' }).boundingBox()
  assert.ok(heading && bar && nav, 'Mobile heading, switch, and bottom navigation must be visible')
  assert.ok(heading.y + heading.height <= bar.y + 1, 'The mode bar starts below the mobile header')
  assert.ok(bar.y + bar.height < nav.y, 'The bottom navigation is below the mode bar')
  assert.ok(bar.x >= -1 && bar.x + bar.width <= 391 && bar.width >= 380, 'The mode bar fits the viewport')
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 390)
}

await withMobileWorkbench(async ({ site, workspace, user, token, deviceName, calls, catalog }) => {
  await Promise.all([
    writeFile(join(workspace, 'index.html'), originalHTML),
    writeFile(join(workspace, 'mark.svg'), '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 40"><text y="24">Project SVG</text></svg>'),
    writeFile(join(workspace, 'plain.ts'), 'export const plain = true\n')
  ])
  const git = (...args) => exec('git', args, { cwd: workspace })
  await git('init', '-q', '-b', 'main')
  await git('add', '.')
  await git('-c', 'user.name=iAgent fixture', '-c', 'user.email=fixture@example.invalid', '-c', 'commit.gpgSign=false', 'commit', '-qm', 'Preview fixtures')

  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, reducedMotion: 'reduce' })
    await configureContext(context, user, token, catalog)
    const desktop = await context.newPage()
    desktop.setDefaultTimeout(18000)
    const { errors, requests, sockets, streamFailures } = monitor(desktop)
    const chat = desktop.getByRole('tabpanel', { name: '对话', exact: true })
    const code = desktop.getByRole('tabpanel', { name: '编程', exact: true })
    const codingMain = code.getByRole('main')
    const chatComposer = chat.getByRole('textbox', { name: '输入消息…' })
    const codingComposer = code.getByRole('textbox', { name: '给 iAgent 发消息' })
    const artifactDock = chat.locator('.chat-artifact-dock')
    const allTools = code.getByRole('navigation', { name: '项目工具' })
    const files = code.getByRole('region', { name: '项目文件' })
    const entries = files.getByRole('navigation', { name: '目录内容' })
    const terminal = code.getByRole('region', { name: '项目终端' })
    const palette = desktop.getByRole('dialog', { name: '命令面板' })
    const handoff = desktop.getByRole('dialog', { name: '在项目中继续' })

    await desktop.goto(site + '/app/chat?ref=legacy&mode=code#resume')
    await chatComposer.waitFor()
    const canonical = new URL(desktop.url())
    assert.equal(canonical.pathname, '/app/coding')
    assert.equal(canonical.searchParams.get('mode'), 'chat')
    assert.equal(canonical.searchParams.get('ref'), 'legacy')
    assert.equal(canonical.hash, '#resume')
    const topNav = desktop.getByRole('navigation', { name: '用户中心导航' })
    assert.equal(await topNav.locator('a[href="/app/coding"]').count(), 1)
    assert.equal(await topNav.getByRole('link', { name: '聊天', exact: true }).count(), 0)

    await chatComposer.fill('UNIFIED_CHAT_ARTIFACT')
    await button(chat, '发送消息').click()
    const renderedArtifact = artifactDock.frameLocator('iframe').getByRole('heading', { name: 'Artifact survives the mode switch' })
    await renderedArtifact.waitFor()
    assert.ok(!requests.some(({ path }) => path.startsWith('/site-api/coding/') || /\/CodingPane-.*\.js$/.test(path)),
      'A cold Chat visit must leave the Coding pane and device discovery idle')
    await artifactDock.locator('iframe').evaluate(iframe => { iframe.dataset.identity = 'open-artifact' })
    assert.equal(Math.round((await chat.locator('.chat-sidebar').boundingBox()).width), 256)
    assert.equal(Math.round((await chat.locator('.chat-toolbar').boundingBox()).height), 44)

    // Both the assistant action and the desktop toolbar offer the handoff.
    await button(chat.locator('.chat-message.assistant'), '在项目中继续').click()
    await handoff.getByRole('button', { name: '项目目录' }).waitFor()
    assert.match(await handoff.getByRole('button', { name: '上下文范围' }).innerText(), /仅此条回复/)
    await button(handoff, '取消').click()
    await handoff.waitFor({ state: 'hidden' })

    await switchMode(desktop, chat, '编程')
    await button(code.getByRole('complementary', { name: '设备与会话' }), deviceName).click()
    await codingComposer.waitFor()
    await codingMain.getByText('同机回环', { exact: true }).waitFor()
    assert.equal(Math.round((await code.locator('.coding-sidebar').boundingBox()).width), 256)
    assert.equal(Math.round((await code.locator('.coding-toolbar').boundingBox()).height), 44)

    await button(allTools, '终端').click()
    await button(terminal, '结束终端').waitFor()
    const shell = async text => {
      await terminal.locator('.xterm-helper-textarea').focus()
      await desktop.keyboard.insertText(text)
      await desktop.keyboard.press('Enter')
    }
    const windows = process.platform === 'win32'
    await shell(windows ? "$env:UNIFIED_PROBE='retained'" : 'export UNIFIED_PROBE=retained')
    const activeSockets = sockets.filter(socket => !socket.isClosed())
    const socketCount = sockets.length

    await switchMode(desktop, code, '对话')
    await renderedArtifact.waitFor()
    await chatComposer.fill('UNIFIED_CHAT_STREAM')
    await button(chat, '发送消息').click()
    await chat.getByText(chatStreamStart, { exact: true }).waitFor()
    await chatComposer.fill('保留这个云端草稿')
    await switchMode(desktop, chat, '编程')
    assert.equal(await modeTab(code, '对话').getAttribute('aria-description'), '正在生成对话回复')
    await button(terminal, '结束终端').waitFor()
    await shell(windows ? 'Set-Content -NoNewline -Path terminal-proof.txt -Value $env:UNIFIED_PROBE' : 'printf "%s" "$UNIFIED_PROBE" > terminal-proof.txt')
    await checkFile(join(workspace, 'terminal-proof.txt'), 'retained')
    await codingComposer.fill('UNIFIED_CODING_STREAM')
    await button(code, '发送').click()
    await button(code, '停止').waitFor()

    await switchMode(desktop, code, '对话')
    await chat.locator('.coding-activity-pill').getByText('运行中', { exact: true }).waitFor()
    assert.equal(await modeTab(chat, '编程').getAttribute('aria-description'), '编程会话运行中')
    await chat.locator('.coding-activity-pill').click()
    await button(code, '停止').waitFor()
    chatHold.resolve()
    codingHold.resolve()
    await code.getByText(codingStreamEnd, { exact: false }).first().waitFor()
    assert.ok(activeSockets.length > 0 && activeSockets.every(socket => !socket.isClosed()), 'Mode switches keep the existing device socket open')
    assert.equal(sockets.length, socketCount, 'Mode switches do not dial new device sockets')
    assert.equal(await code.locator('.coding-offline').count(), 0)
    await desktop.keyboard.press('Control+k')
    await palette.getByRole('option', { name: /切换到对话/ }).click()
    await chat.getByText(chatStreamEnd, { exact: false }).first().waitFor()
    assert.equal(await chatComposer.inputValue(), '保留这个云端草稿')
    assert.equal(await artifactDock.locator('iframe').getAttribute('data-identity'), 'open-artifact')
    await renderedArtifact.waitFor()
    assert.equal(requests.filter(({ path, method }) => path.startsWith('/site-api/chat-streams/') && method === 'PUT').length, 2,
      'Each Cloud Chat reply starts just one stream')
    assert.equal(requests.filter(({ path, method, offset }) => path.startsWith('/site-api/chat-streams/') && method === 'GET' && offset === '0').length, 2,
      'Switching modes does not restart the live Cloud Chat reader')
    assert.deepEqual(streamFailures, [], 'No Cloud Chat read is aborted during a mode change')

    await desktop.keyboard.press('Control+k')
    await palette.getByRole('option', { name: /UNIFIED_CODING_STREAM/ }).click()
    await code.getByText(codingStreamEnd, { exact: false }).first().waitFor()
    await codingComposer.fill('QUESTION_FIXTURE UNIFIED')
    await button(code, '发送').click()
    const question = code.getByRole('region', { name: '当前会话待处理操作' })
    await button(question, 'docs').waitFor()
    await switchMode(desktop, code, '对话')
    await chat.locator('.coding-activity-pill').getByText('待关注', { exact: true }).waitFor()
    assert.equal(await modeTab(chat, '编程').getAttribute('aria-description'), '1 个会话待关注')
    await chat.locator('.coding-activity-pill').click()
    await button(question, 'docs').click()
    await question.waitFor({ state: 'hidden' })
    await desktop.locator('#workbench-code .chat-send.stop').waitFor({ state: 'hidden' })

    await button(code, '新建对话').click()
    await codingComposer.fill('原有的设备草稿')
    await code.getByRole('button', { name: /^继续草稿 原有的设备草稿/ }).waitFor()
    await switchMode(desktop, code, '对话')

    await button(chat.locator('.chat-toolbar'), '在项目中继续').click()
    await handoff.getByRole('button', { name: '项目目录' }).waitFor()
    assert.match(await handoff.getByRole('button', { name: '开发设备' }).innerText(), new RegExp(deviceName))
    await handoff.getByRole('button', { name: '上下文范围' }).click()
    await desktop.getByRole('menuitemradio', { name: '携带 Artifact 代码' }).click()
    await handoff.getByRole('textbox', { name: '起始提示词' }).fill('在工作树中完成页面')
    await handoff.getByRole('checkbox', { name: '新建独立 Worktree 分支再继续' }).check()
    await handoff.getByRole('textbox', { name: '新分支名称' }).fill(branch)
    const submissionsBeforeHandoff = calls.length
    await button(handoff, '打开编程草稿').click()
    await handoff.waitFor({ state: 'hidden' })
    await codingComposer.waitFor()
    assert.match(await codingComposer.inputValue(), /在工作树中完成页面[\s\S]*Artifact survives the mode switch/)
    assert.match((await git('worktree', 'list', '--porcelain')).stdout, /branch refs\/heads\/feature\/unified-handoff/)
    assert.equal(calls.length, submissionsBeforeHandoff)
    await code.getByRole('button', { name: /^继续草稿 原有的设备草稿/ }).click()
    await desktop.waitForFunction(() => document.querySelector('#workbench-code textarea[aria-label="给 iAgent 发消息"]')?.value === '原有的设备草稿')
    await code.getByRole('button', { name: /^继续草稿 在工作树中完成页面/ }).click()
    await code.getByRole('button', { name: /^来自对话 · UNIFIED_CHAT_ARTIFACT/ }).click()
    assert.equal(await chatComposer.inputValue(), '保留这个云端草稿')
    await renderedArtifact.waitFor()

    await desktop.keyboard.press('Control+k')
    await palette.getByRole('option', { name: /打开项目文件面板/ }).click()
    await button(entries, 'index.html').click()
    const editor = files.getByRole('textbox', { name: '文件内容' })
    const fileView = files.getByRole('group', { name: '文件视图' })
    await editor.fill(editedHTML)
    await button(fileView, '预览').click()
    await files.frameLocator('iframe').getByRole('heading', { name: 'Unsaved editor buffer' }).waitFor()
    assert.equal(await readFile(join(workspace, 'index.html'), 'utf8'), originalHTML)
    await button(fileView, '代码').click()
    assert.equal(await editor.inputValue(), editedHTML)
    await button(files, '发送到对话分析').click()
    await chatComposer.waitFor()
    assert.match(await chatComposer.inputValue(), /index\.html[\s\S]*Unsaved editor buffer/)
    assert.equal(calls.length, submissionsBeforeHandoff)

    await desktop.keyboard.press('Meta+k')
    await palette.getByRole('option', { name: /UNIFIED_CHAT_ARTIFACT/ }).click()
    assert.equal(await chatComposer.inputValue(), '保留这个云端草稿')
    await button(chat.locator('.chat-artifact-card'), '预览').click()
    await renderedArtifact.waitFor()
    await switchMode(desktop, chat, '编程')
    await editor.fill(originalHTML)
    await button(entries, 'mark.svg').click()
    await button(fileView, '预览').click()
    await files.locator('svg text').getByText('Project SVG').waitFor()
    await button(entries, 'plain.ts').click()
    await editor.waitFor()
    assert.equal(await fileView.count(), 0)
    assert.deepEqual(errors, [])
    await context.close()

    const mobileContext = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, reducedMotion: 'reduce' })
    await configureContext(mobileContext, user, token, catalog)
    const mobile = await mobileContext.newPage()
    mobile.setDefaultTimeout(18000)
    const mobileLog = monitor(mobile)
    const mobileCode = mobile.getByRole('tabpanel', { name: '编程', exact: true })
    const mobileChat = mobile.getByRole('tabpanel', { name: '对话', exact: true })
    await mobile.goto(site + '/app/coding')
    await button(mobileCode, deviceName).waitFor()
    assert.equal(new URL(mobile.url()).search, '')
    assert.ok(!mobileLog.requests.some(({ path }) => /\/ChatView-.*\.js$|\/api\/v1\/groups\/available/.test(path)),
      'The bare Coding route must not load Cloud Chat history or its model list')
    const mobileNav = mobile.getByRole('navigation', { name: '移动端导航' })
    assert.equal(await mobileNav.getByRole('link').count(), 4)
    assert.equal(await mobileNav.locator('a[href="/app/coding"]').getAttribute('aria-current'), 'page')
    await assertMobileLayout(mobile, mobileCode)
    await button(mobileCode, '设备与会话').click()
    const drawer = mobile.getByRole('dialog', { name: '设备与会话' })
    await drawer.waitFor()
    assert.equal(await drawer.getByRole('tablist', { name: '工作台模式' }).count(), 0)
    await button(drawer, '关闭设备与会话').click()
    await drawer.waitFor({ state: 'hidden' })
    await switchMode(mobile, mobileCode, '对话')
    await assertMobileLayout(mobile, mobileChat)

    const phoneComposer = mobileChat.getByRole('textbox', { name: '输入消息…' })
    await phoneComposer.fill('UNIFIED_CHAT_ARTIFACT')
    await button(mobileChat, '发送消息').click()
    const sheet = mobile.getByRole('dialog', { name: 'Unified Artifact' })
    await sheet.frameLocator('iframe').getByRole('heading', { name: 'Artifact survives the mode switch' }).waitFor()
    assert.equal(await sheet.getByRole('tablist', { name: '工作台模式' }).count(), 0)
    await button(sheet, '关闭工作台').click()
    await sheet.waitFor({ state: 'hidden' })
    await switchMode(mobile, mobileChat, '编程')
    await assertMobileLayout(mobile, mobileCode)
    await switchMode(mobile, mobileCode, '对话')
    await button(mobileChat, '预览').click()
    await sheet.waitFor()
    await sheet.frameLocator('iframe').getByRole('heading', { name: 'Artifact survives the mode switch' }).waitFor()
    await button(sheet, '关闭工作台').click()
    await sheet.waitFor({ state: 'hidden' })

    // Headless Chromium has no system keyboard. Drive its visualViewport
    // measurement as the OS would when the mobile composer receives focus.
    await phoneComposer.focus()
    await mobile.evaluate(() => {
      Object.defineProperty(window.visualViewport, 'height', { configurable: true, value: 540 })
      window.visualViewport.dispatchEvent(new Event('resize'))
    })
    const keyboard = await (await mobile.waitForFunction(() => {
      const pane = document.querySelector('#workbench-chat')
      if (!pane?.classList.contains('chat-keyboard-open')) return
      const navVisibility = getComputedStyle(document.querySelector('.mobile-nav')).visibility
      const composerBottom = pane.querySelector('textarea').getBoundingClientRect().bottom
      if (navVisibility === 'hidden' && composerBottom <= 540) return { navVisibility, composerBottom }
    })).jsonValue()
    assert.equal(keyboard.navVisibility, 'hidden', JSON.stringify(keyboard))
    assert.ok(keyboard.composerBottom <= 540, 'The composer fits above the keyboard')
    assert.equal(await modeTab(mobileChat, '编程').isVisible(), false)
    await phoneComposer.blur()
    await mobile.evaluate(() => {
      delete window.visualViewport.height
      window.visualViewport.dispatchEvent(new Event('resize'))
    })
    await switchMode(mobile, mobileChat, '编程')
    await mobileNav.waitFor()
    await assertMobileLayout(mobile, mobileCode)
    assert.deepEqual(mobileLog.errors, [])

    await mobile.goto(site + '/demo/workspace#/app/chat')
    await mobileChat.waitFor()
    assert.equal(new URL(mobile.url()).hash, '#/app/coding?mode=chat')
    await assertMobileLayout(mobile, mobileChat)
    await switchMode(mobile, mobileChat, '编程')
    await button(mobileCode, '连接第一台设备').waitFor()
    await button(mobileCode, '直接用云端对话').click()
    await mobileChat.waitFor()
    assert.deepEqual(mobileLog.errors, [])

    const standalone = await mobileContext.newPage()
    await standalone.addInitScript(() => Object.defineProperty(navigator, 'standalone', { configurable: true, value: true }))
    await standalone.goto(site + '/')
    await standalone.getByRole('tabpanel', { name: '对话', exact: true }).waitFor()
    assert.match(standalone.url(), /\/app\/coding\?mode=chat$/)

    console.log('Chromium desktop and 390×844 mobile verified unified Coding modes, live streams and terminal, project previews, and both draft handoffs.')
  } finally {
    chatHold.resolve()
    codingHold.resolve()
    await browser.close()
  }
}, {
  response: prompt => {
    if (prompt.includes('UNIFIED_CHAT_ARTIFACT')) return { first: artifactReply, remaining: '', wait: Promise.resolve() }
    if (prompt.includes('UNIFIED_CHAT_STREAM')) return { first: chatStreamStart, remaining: ' · ' + chatStreamEnd, wait: chatHold.promise }
    if (prompt.includes('UNIFIED_CODING_STREAM')) return { first: codingStreamStart, remaining: ' · ' + codingStreamEnd, wait: codingHold.promise }
  },
})
