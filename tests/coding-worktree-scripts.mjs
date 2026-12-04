import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { mkdir, readFile, realpath, stat, unlink, writeFile } from 'node:fs/promises'
import { join, relative, sep } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const exec = promisify(execFile)
const ownedBranch = 'feat/sprint-3-worktree'
const file = 'src/lib/notes[1].txt'
const otherFile = 'notes2.txt'
const original = 'Original worktree text'
const edited = 'Committed from the workbench'
const commitMessage = 'Sprint 3 worktree acceptance'
const marker = '.qa-script-output'
const script = `node -e "require('node:fs').appendFileSync('${marker}', 'ran\\n')"`

async function git(directory, ...args) {
  const { stdout } = await exec('git', args, { cwd: directory })
  return stdout.trim()
}

async function waitForFile(path, expected) {
  const deadline = Date.now() + 15000
  do {
    try { if (await readFile(path, 'utf8') === expected) return }
    catch (error) { if (error.code !== 'ENOENT') throw error }
    await sleep(60)
  } while (Date.now() < deadline)
  assert.fail(`File did not reach expected contents: ${path}`)
}

await withMobileWorkbench(async ({ site, workspace, user, token, deviceName }) => {
  const manifest = name => JSON.stringify({ private: true, scripts: { [name]: script } }) + '\n'
  await mkdir(join(workspace, 'src', 'lib'), { recursive: true })
  await Promise.all([
    writeFile(join(workspace, file), original + '\n'),
    writeFile(join(workspace, 'src', 'lib', otherFile), 'Other file\n'),
    writeFile(join(workspace, 'package.json'), manifest('verify:pty')),
    writeFile(join(workspace, '.gitignore'), marker + '\n'),
  ])
  await git(workspace, 'init', '-q', '-b', 'main')
  await git(workspace, 'config', 'user.name', 'iAgent fixture')
  await git(workspace, 'config', 'user.email', 'fixture@example.invalid')
  await git(workspace, 'config', 'commit.gpgSign', 'false')
  await git(workspace, 'add', '--all')
  await git(workspace, 'commit', '-qm', 'Initial workspace')
  await git(workspace, 'switch', '-qc', 'existing-branch')
  await writeFile(join(workspace, 'package.json'), manifest('verify:alternate'))
  await git(workspace, 'commit', '-qam', 'Alternate script')
  await git(workspace, 'switch', '-q', 'main')

  const browser = await chromium.launch(process.env.CHROME_PATH ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  try {
    const page = await browser.newPage({ viewport: { width: 390, height: 844 }, hasTouch: true })
    page.setDefaultTimeout(18000)
    const errors = []
    page.on('pageerror', error => errors.push(error.message))
    await page.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
    }, { user, token })

    const button = (name, scope = page) => scope.getByRole('button', { name, exact: true })
    const tools = page.getByRole('navigation', { name: '项目工具' })
    const panel = page.getByRole('region', { name: 'Git 变更' })
    const detail = panel.getByRole('region', { name: '文件差异' })
    const terminal = page.getByRole('region', { name: '项目终端' })
    const scripts = terminal.getByRole('group', { name: '项目脚本' })
    const files = page.getByRole('region', { name: '项目文件' })
    const entries = files.getByRole('navigation', { name: '目录内容' })
    const branchTrigger = button('切换分支', panel)
    const branchOption = name => button(name, panel.getByRole('region', { name: '本地分支' }))
    const open = name => button(name, tools).click()
    const waitForBranch = branch => branchTrigger.getByText(branch, { exact: true }).waitFor()
    const createWorktree = async branch => {
      await branchTrigger.click()
      await button('创建独立 Worktree…', panel).click()
      const create = page.getByRole('dialog', { name: '创建 Worktree' })
      await create.getByText('现有 Worktree', { exact: true }).waitFor()
      assert.match(await create.getByRole('button', { name: '基线分支' }).innerText(), /main/)
      await create.getByRole('textbox', { name: '新分支名称' }).fill(branch)
      await button('创建 Worktree', create).click()
      await create.waitFor({ state: 'hidden' })

      const treeList = await git(workspace, 'worktree', 'list', '--porcelain')
      const linked = treeList.split('\n\n').find(entry => entry.split('\n').includes(`branch refs/heads/${branch}`))
      assert.ok(linked, 'Git must register the new linked checkout')
      const path = linked.split('\n')[0].slice('worktree '.length)
      assert.ok(relative(await realpath(workspace), path).startsWith(`.worktrees${sep}`), path)
      assert.equal(await git(path, 'branch', '--show-current'), branch)
      return path
    }
    const manageWorktree = async () => {
      await branchTrigger.click()
      await button('管理 Worktree / 合并预览…', panel).click()
      return page.getByRole('dialog', { name: '管理 Worktree' })
    }

    await page.goto(site + '/app/coding')
    await button(deviceName).click()
    await page.getByRole('textbox', { name: '给 iAgent 发消息' }).waitFor()
    assert.equal(await button('连接详情').getAttribute('title'), '连接详情')
    await button('文件').click()

    await open('终端')
    await button('verify:pty', scripts).waitFor()
    await assert.rejects(stat(join(workspace, marker)), { code: 'ENOENT' })

    await open('变更')
    await waitForBranch('main')
    await branchTrigger.click()
    assert.equal(await branchOption('main').getAttribute('aria-current'), 'true')
    await branchOption('existing-branch').click()
    await waitForBranch('existing-branch')
    assert.equal(await git(workspace, 'branch', '--show-current'), 'existing-branch')

    await open('终端')
    await button('verify:alternate', scripts).waitFor()
    assert.equal(await button('verify:pty', scripts).count(), 0, 'scripts must follow the checked-out manifest')
    await open('变更')
    await branchTrigger.click()
    await panel.getByRole('textbox', { name: '新建分支' }).fill('feat/sprint-3-switch')
    await button('创建并切换', panel).click()
    await waitForBranch('feat/sprint-3-switch')
    assert.equal(await git(workspace, 'branch', '--show-current'), 'feat/sprint-3-switch')
    await branchTrigger.click()
    await branchOption('main').click()
    await waitForBranch('main')

    const worktree = await createWorktree(ownedBranch)

    await button('文件').click()
    await button('管理 Worktree', tools).getByText(ownedBranch, { exact: true }).waitFor()
    await open('终端')
    await button('verify:pty', scripts).click()
    await terminal.getByRole('tab', { name: /verify:pty/ }).waitFor()
    await waitForFile(join(worktree, marker), 'ran\n')
    await assert.rejects(stat(join(workspace, marker)), { code: 'ENOENT' })
    await open('文件')
    await open('终端')
    await button('verify:pty', scripts).waitFor()
    assert.equal(await readFile(join(worktree, marker), 'utf8'), 'ran\n', 'returning to the terminal must not rerun a script')
    await button('新建终端', terminal).waitFor()
    await unlink(join(worktree, marker))

    await open('文件')
    await button('src', entries).click()
    await button('lib', entries).click()
    await button(otherFile, entries).waitFor()
    const filter = files.getByRole('searchbox', { name: '筛选当前目录' })
    await filter.fill('[1]')
    await button('notes[1].txt', entries).locator('mark').getByText('[1]', { exact: true }).waitFor()
    assert.equal(await button(otherFile, entries).count(), 0)
    await filter.press('Escape')
    await button(otherFile, entries).waitFor()
    assert.equal(await filter.inputValue(), '')

    const breadcrumbs = files.getByRole('navigation', { name: '文件路径' })
    await button('notes[1].txt', entries).click()
    await breadcrumbs.getByText('notes[1].txt', { exact: true }).waitFor()
    await button('src', breadcrumbs).click()
    assert.equal(await button('src', entries).getAttribute('aria-expanded'), 'true')
    await button(otherFile, entries).waitFor({ state: 'hidden' })
    await button('lib', entries).click()
    await button('notes[1].txt', entries).click()
    const editor = files.getByRole('textbox', { name: '文件内容' })
    await editor.fill(edited + '\n')
    await button('保存', files).click()
    await waitForFile(join(worktree, file), edited + '\n')
    await button('查看文件变更', files).click()
    await detail.getByRole('heading', { name: file, exact: true }).waitFor()
    await detail.getByText(original, { exact: true }).waitFor()
    await detail.getByText(edited, { exact: true }).waitFor()
    assert.equal(await button('变更', tools).locator('.tab-count').getAttribute('aria-hidden'), 'true')

    await button('暂存', detail).click()
    await button('取消暂存', detail).waitFor()
    await button('返回变更列表', panel).click()
    await panel.getByRole('textbox', { name: '提交说明' }).fill(commitMessage)
    await button('提交', panel).click()
    await panel.getByRole('status').filter({ hasText: commitMessage }).waitFor()
    assert.equal(await git(worktree, 'log', '-1', '--format=%s'), commitMessage)
    const committedHead = await git(worktree, 'rev-parse', 'HEAD')
    assert.equal(await readFile(join(workspace, file), 'utf8'), original + '\n')

    const manage = await manageWorktree()
    await manage.getByText('领先 1 个提交 · 落后 0 个提交', { exact: true }).waitFor()
    await manage.getByText(file, { exact: true }).waitFor()
    await manage.getByRole('checkbox', { name: '合并后自动清理此 Worktree' }).check()
    await button('确认合并到 main', manage).click()
    await manage.waitFor({ state: 'hidden' })
    await waitForBranch('main')
    assert.equal(await git(workspace, 'rev-parse', 'HEAD'), committedHead)
    assert.equal(await readFile(join(workspace, file), 'utf8'), edited + '\n')
    await assert.rejects(stat(worktree), { code: 'ENOENT' })
    assert.ok(!(await git(workspace, 'worktree', 'list', '--porcelain')).includes(worktree))
    assert.equal(await button('管理 Worktree', tools).count(), 0)

    const retainedBranch = 'feat/ignored-file-cleanup'
    const retained = await createWorktree(retainedBranch)
    const ignoredFile = join(retained, marker)
    await writeFile(ignoredFile, 'local data\n')
    await writeFile(join(retained, 'cleanup.txt'), 'Another merged change\n')
    await git(retained, 'add', 'cleanup.txt')
    await git(retained, 'commit', '-qm', 'Change with ignored local data')
    const retainedHead = await git(retained, 'rev-parse', 'HEAD')

    await button('文件').click()
    await open('变更')
    await waitForBranch(retainedBranch)
    const cleanup = await manageWorktree()
    await cleanup.getByText('领先 1 个提交 · 落后 0 个提交', { exact: true }).waitFor()
    await cleanup.getByRole('checkbox', { name: '合并后自动清理此 Worktree' }).check()
    await button('确认合并到 main', cleanup).click()
    await cleanup.getByRole('status').filter({ hasText: /^已合并到 main，Worktree 已保留。$/ }).waitFor()
    assert.equal(await git(workspace, 'rev-parse', 'HEAD'), retainedHead)
    assert.equal(await readFile(ignoredFile, 'utf8'), 'local data\n')

    const remove = button('移除 Worktree', cleanup)
    await remove.click()
    await cleanup.getByRole('alert').filter({ hasText: '工作树包含被忽略的本地文件' }).waitFor()
    assert.equal(await readFile(ignoredFile, 'utf8'), 'local data\n')
    const force = cleanup.getByRole('checkbox', { name: '强制清理（丢弃未提交及被忽略的文件）' })
    assert.equal(await force.isChecked(), false)
    await force.check()
    await remove.click()
    await cleanup.waitFor({ state: 'hidden' })
    await waitForBranch('main')
    await assert.rejects(stat(retained), { code: 'ENOENT' })
    assert.ok(!(await git(workspace, 'worktree', 'list', '--porcelain')).includes(retained))

    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'the mobile workspace must fit the viewport')
    assert.deepEqual(errors, [], 'browser page errors')
    console.log('PASS branch switching, scripts and PTY, file navigation, stage and commit, merge and automatic cleanup, ignored file protection and explicit force removal')
  } finally { await browser.close() }
})
