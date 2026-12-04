import assert from 'node:assert/strict'
import { readFile, unlink, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const savedNotes = '# Saved notes\n\nProject notes on disk.\n'
const draftNotes = '## Live Markdown Draft\n\nAn unsaved edit.\n'
const windows = process.platform === 'win32'
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const region = (scope, name) => scope.getByRole('region', { name, exact: true })

async function expectFile(workspace, name, expected) {
  const deadline = Date.now() + 15000
  let contents
  do {
    contents = await readFile(join(workspace, name), 'utf8').catch(error => {
      if (error.code !== 'ENOENT') throw error
    })
    if (contents === expected) return
    await sleep(60)
  } while (Date.now() < deadline)
  assert.equal(contents, expected, `Unexpected PTY output in ${name}`)
}

async function checkTerminal(page, tools, code, workspace, mobile) {
  await button(tools, '终端').click()
  const terminal = region(code, '项目终端')
  const tabs = terminal.getByRole('tablist', { name: '终端标签页' })
  const activeTab = name => tabs.getByRole('tab', { name, exact: true, selected: true })
  const shell = async command => {
    await terminal.locator('.terminal-panel:visible .xterm-helper-textarea').focus()
    await page.keyboard.insertText(command)
    await page.keyboard.press('Enter')
  }

  await activeTab('终端 1').waitFor()
  await button(terminal, '结束终端').waitFor()
  await shell(windows
    ? "$env:TAB_ONE='one'; Set-Content -NoNewline -Encoding ascii tab1-ready.txt $env:TAB_ONE"
    : 'export TAB_ONE=one; printf \'%s\' "$TAB_ONE" > tab1-ready.txt')
  await expectFile(workspace, 'tab1-ready.txt', 'one')

  await button(terminal, '新建终端标签页').click()
  await activeTab('终端 2').waitFor()
  await button(terminal, '结束终端').waitFor()
  await shell((windows ? [
    '$env:TAB_TWO="two"',
    'Set-Content -NoNewline -Encoding ascii tab2.txt "${env:TAB_ONE}:$env:TAB_TWO"',
    '$localPort = 5173',
  ] : [
    'export TAB_TWO=two',
    `printf '%s' "$TAB_ONE:$TAB_TWO" > tab2.txt`,
    'localPort=5173',
  ]).concat('echo "Local: http://127.0.0.1:$localPort/"').join('; '))
  await expectFile(workspace, 'tab2.txt', ':two')
  const address = button(terminal.getByRole('group', { name: '本地服务地址' }), '复制地址 http://localhost:5173')
  await address.getByText('http://localhost:5173', { exact: true }).waitFor()

  await tabs.getByRole('tab', { name: '终端 1', exact: true }).click()
  await activeTab('终端 1').waitFor()
  await address.waitFor({ state: 'hidden' })
  const writeTabOne = windows
    ? 'Set-Content -NoNewline -Encoding ascii tab1.txt $env:TAB_ONE'
    : 'printf \'%s\' "$TAB_ONE" > tab1.txt'
  await shell(writeTabOne)
  await expectFile(workspace, 'tab1.txt', 'one')

  await button(terminal, '关闭 终端 2').click()
  await tabs.getByRole('tab', { name: '终端 2', exact: true }).waitFor({ state: 'detached' })
  await activeTab('终端 1').waitFor()
  await unlink(join(workspace, 'tab1.txt'))
  await shell(writeTabOne)
  await expectFile(workspace, 'tab1.txt', 'one')

  if (mobile) {
    const output = terminal.getByRole('tabpanel', { name: '终端 1' }).locator('.xterm-rows > div')
      .filter({ hasText: /^\s*TOUCH_HISTORY_MARKER\s*$/ })
    await shell('echo TOUCH_HISTORY_MARKER')
    await output.first().waitFor()
    assert.equal(await output.count(), 1)
    await button(terminal.getByRole('group', { name: '终端快捷键' }), '↑').tap()
    await page.keyboard.press('Enter')
    await output.nth(1).waitFor()
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 390)
  }

  await button(terminal, '关闭 终端 1').click()
  await button(terminal, '打开终端').waitFor()
  await Promise.all(['tab1-ready.txt', 'tab1.txt', 'tab2.txt'].map(name => unlink(join(workspace, name))))
}

async function checkMarkdown(code, tools, notesPath) {
  await button(tools, '文件').click()
  const files = region(code, '项目文件')
  await button(files.getByRole('navigation', { name: '目录内容' }), 'NOTES.md').click()
  const editor = files.getByRole('textbox', { name: '文件内容' })
  assert.equal(await editor.inputValue(), savedNotes)
  await editor.fill(draftNotes)
  await files.getByText('未保存', { exact: true }).waitFor()
  const view = files.getByRole('group', { name: '文件视图' })
  await button(view, '预览').click()
  await region(files, '预览').getByRole('heading', { name: 'Live Markdown Draft', level: 2, exact: true }).waitFor()
  await button(view, '代码').click()
  await editor.waitFor()
  assert.equal(await editor.inputValue(), draftNotes)
  assert.equal(await readFile(notesPath, 'utf8'), savedNotes)
}

async function checkEnglish(page, mobile) {
  await page.evaluate(() => localStorage.setItem('iagent_locale', 'en'))
  await page.reload()
  const modes = page.getByRole('tablist', { name: 'Workspace mode' })
  await modes.getByRole('tab', { name: 'Chat', exact: true }).waitFor()
  await modes.getByRole('tab', { name: 'Code', exact: true, selected: true }).waitFor()
  assert.equal(await page.locator('html').getAttribute('lang'), 'en')
  const code = page.getByRole('tabpanel', { name: 'Code', exact: true })
  const main = code.getByRole('main', { name: 'Coding workspace' })
  await main.getByRole('textbox', { name: 'Message iAgent' }).waitFor()
  await main.getByText('Local loopback', { exact: true }).waitFor()
  const checkChrome = async panel => {
    const visibleCopy = (await code.ariaSnapshot()).split('\n').filter(line => /\p{Script=Han}/u.test(line))
    assert.deepEqual(visibleCopy, [], `Chinese fallback in the English ${panel} UI`)
  }
  await checkChrome('Coding')

  if (mobile) await button(main, 'Files').tap()
  const tools = main.getByRole('navigation', { name: 'Project tools' })
  for (const label of ['Files', 'Changes', 'Terminal']) await button(tools, label).waitFor()
  if (!mobile) await button(tools, 'Files').click()
  const files = region(main, 'Project files')
  await button(files.getByRole('navigation', { name: 'Directory contents' }), 'NOTES.md').click()
  await files.getByRole('textbox', { name: 'File contents' }).waitFor()
  const view = files.getByRole('group', { name: 'File view' })
  await button(view, 'Code').waitFor()
  await button(view, 'Preview').waitFor()
  await checkChrome('Files')

  await button(tools, 'Changes').click()
  await region(main, 'Git changes').getByText('The current directory is outside a Git repository.', { exact: true }).waitFor()
  await checkChrome('Changes')

  await button(tools, 'Terminal').click()
  const terminal = region(main, 'Project terminal')
  await button(terminal, 'Open terminal').click()
  await terminal.getByRole('tablist', { name: 'Terminal tabs' }).getByRole('tab', { name: 'Terminal 1', exact: true }).waitFor()
  await button(terminal, 'New terminal tab').waitFor()
  await button(terminal, 'End terminal').waitFor()
  if (mobile) await terminal.getByRole('group', { name: 'Terminal shortcuts' }).waitFor()
  await checkChrome('Terminal')
  await button(terminal, 'Close Terminal 1').click()
  await button(terminal, 'Open terminal').waitFor()
}

await withMobileWorkbench(async ({ site, workspace, user, token, deviceName, catalog }) => {
  const notesPath = join(workspace, 'NOTES.md')
  await writeFile(notesPath, savedNotes)
  // Group names come from the upstream account and are displayed verbatim in both locales.
  catalog.groups = catalog.groups.map(group => ({ ...group, name: 'Test models' }))
  catalog.models = catalog.models.map(model => ({ ...model, group_name: 'Test models' }))
  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    for (const mobile of [false, true]) {
      const viewport = mobile ? { width: 390, height: 844 } : { width: 1440, height: 900 }
      const context = await browser.newContext({ viewport, isMobile: mobile, hasTouch: mobile, reducedMotion: 'reduce' })
      try {
        await context.addInitScript(({ user, token }) => {
          localStorage.setItem('auth_token', token)
          localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
          localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
          if (!localStorage.getItem('iagent_locale')) localStorage.setItem('iagent_locale', 'zh-CN')
        }, { user, token })
        const page = await context.newPage()
        page.setDefaultTimeout(18000)
        const errors = []
        page.on('pageerror', error => errors.push(error.message))
        page.on('console', message => {
          if (message.type() === 'error') errors.push(`${message.text()} (${message.location().url})`)
        })

        await page.goto(site + '/app/coding')
        const code = page.getByRole('tabpanel', { name: '编程', exact: true })
        await button(code, deviceName).first().click()
        await code.getByRole('textbox', { name: '给 iAgent 发消息' }).waitFor()
        await code.getByText('同机回环', { exact: true }).first().waitFor()
        if (mobile) await button(code, '文件').tap()
        const tools = code.getByRole('navigation', { name: '项目工具' })
        await checkTerminal(page, tools, code, workspace, mobile)
        await checkMarkdown(code, tools, notesPath)
        await checkEnglish(page, mobile)
        assert.deepEqual(errors, [], 'Chromium reported console or page errors')
        console.log(`PASS ${viewport.width}x${viewport.height} ${mobile ? 'mobile' : 'desktop'}: independent PTYs, local address chip, Markdown draft, English UI${mobile ? ', touch history and no overflow' : ''}, zero console or page errors`)
      } finally {
        await context.close()
      }
    }
  } finally {
    await browser.close()
  }
})
