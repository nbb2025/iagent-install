import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createHash, randomBytes } from 'node:crypto'
import { copyFile, mkdir, readFile, rename, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'
import { chromium } from 'playwright-core'
import { withMobileWorkbench } from './fixtures/mobile-workbench.mjs'

const exec = promisify(execFile)
const digest = bytes => createHash('sha256').update(bytes).digest('hex')
const viewports = [{ width: 1440, height: 900 }, { width: 390, height: 844 }]
const runtime = "process.stdout.write(JSON.stringify({event:'ready'})+'\\n'); process.stdin.resume();\n"

await withMobileWorkbench(async ({ site, hub, user, token, root, binary, data, localPort, workspace, enrollDevice }) => {
  const browser = await chromium.launch(process.env.CHROME_PATH
    ? { executablePath: process.env.CHROME_PATH } : { channel: 'chrome' })
  const headers = { Authorization: 'Bearer ' + token }
  const local = 'http://127.0.0.1:' + localPort
  const home = join(root, 'profile')
  const install = join(root, 'managed')
  const archives = join(root, 'downloads')
  const source = join(root, 'package')
  const agent = `agent-${process.platform}-${process.arch === 'arm64' ? 'arm64' : 'amd64'}`
  const sha = digest(await readFile(binary))
  const oldRelease = join(install, 'releases', `${sha}-${'a'.repeat(64)}`)
  const executable = join(oldRelease, 'agent')
  const instanceToken = join(data, 'agent-control')
  const env = { ...process.env, HOME: home, IAGENT_WORKSPACE_ROOT: workspace }
  async function archive(name, member) {
    const path = join(archives, name)
    await exec('tar', ['-czf', path, '-C', source, member], { env: { ...process.env, COPYFILE_DISABLE: '1' } })
    return digest(await readFile(path))
  }
  async function instance(path, method = 'GET') {
    const secret = await readFile(instanceToken, 'utf8')
    return fetch(local + '/_iagent/' + path, { method, headers: { Authorization: 'Bearer ' + secret } })
  }
  try {
    for (const path of [home, archives, join(source, 'runtime'), join(source, 'node_modules'), join(oldRelease, 'runtime')]) {
      await mkdir(path, { recursive: true })
    }
    await copyFile(binary, executable)
    await copyFile(binary, join(archives, agent))
    await writeFile(join(oldRelease, 'runtime', 'pi.mjs'), runtime)
    await writeFile(join(source, 'node_modules', 'fixture.txt'), 'A verified dependency')
    await writeFile(join(source, 'runtime', 'fixture.bin'), randomBytes(7_500_000))
    const deps = await archive('runtime-deps.tar.gz', 'node_modules')

    const context = await browser.newContext({ locale: 'zh-CN', viewport: viewports[0] })
    await context.grantPermissions(['clipboard-read', 'clipboard-write'])
    const page = await context.newPage()
    page.setDefaultTimeout(15_000)
    console.log('Testing local workbench at', site + '/app/coding')
    await page.addInitScript(({ user, token }) => {
      localStorage.setItem('auth_token', token)
      localStorage.setItem('auth_user', JSON.stringify({ ...user, username: user.email, role: 'user' }))
      localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
      localStorage.setItem('iagent_locale', 'zh-CN')
    }, { user, token })
    await page.goto(site + '/app/coding')
    await page.getByRole('button', { name: '连接第一台设备' }).click()
    const steps = page.getByRole('list', { name: '设备安装进度' })
    const overflow = () => page.evaluate(async () => {
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))
      const panels = document.querySelectorAll('.agent-install-steps, .agent-upgrade-progress')
      const failures = [...panels].flatMap(panel => {
        const box = panel.getBoundingClientRect()
        return panel.scrollWidth > panel.clientWidth || box.left < 0 || box.right > innerWidth
          ? [panel.className + ': ' + Math.round(box.left) + '–' + Math.round(box.right)] : []
      })
      if (document.documentElement.scrollWidth > innerWidth) failures.push('page width: ' + document.documentElement.scrollWidth)
      return failures
    })
    async function assertEnrollment(index) {
      if (index < 3) await steps.getByRole('listitem').nth(index).and(steps.locator('[aria-current=step]')).waitFor()
      else await page.getByRole('heading', { name: '设备已上线' }).waitFor()
      assert.equal(await steps.locator('.is-done').count(), index)
      for (const viewport of viewports) {
        await page.setViewportSize(viewport)
        assert.deepEqual(await overflow(), [], `enrollment overflow at ${viewport.width}×${viewport.height}, step ${index + 1}`)
      }
    }
    await assertEnrollment(0)
    const command = await page.getByRole('textbox', { name: '设备安装命令' }).inputValue()
    await page.getByRole('button', { name: '复制安装命令' }).click()
    await assertEnrollment(1)
    await enrollDevice(/IAGENT_BIND_KEY='([^']+)'/.exec(command)?.[1])
    await assertEnrollment(2)
    await exec(executable, ['setup', '-update', '-install-root', install, '-data', data, '-release', oldRelease,
      '-node', process.execPath, '-web', hub], { env, timeout: 30_000 })
    await assertEnrollment(3)
    await page.getByRole('button', { name: '返回设备列表' }).click()

    for (const [index, viewport] of viewports.entries()) {
      await page.setViewportSize(viewport)
      await writeFile(join(source, 'runtime', 'pi.mjs'), runtime + '// release ' + index + '\n')
      const code = await archive('runtime-code.tar.gz', 'runtime')
      const release = sha.slice(0, 16) + '-' + digest(code + ' ' + deps).slice(0, 16)
      await writeFile(join(archives, 'sha256.tmp'),
        `${sha}  ${agent}\n${code}  runtime-code.tar.gz\n${deps}  runtime-deps.tar.gz\n`)
      await rename(join(archives, 'sha256.tmp'), join(archives, 'sha256.txt'))

      const [device] = await (await fetch(site + '/site-api/coding/devices', { headers })).json()
      const menu = page.getByRole('button', { name: '设备与会话', exact: true })
      if (await menu.isVisible()) await menu.click()
      await page.getByRole('button', { name: '管理设备 ' + device.name }).click()
      await page.getByRole('dialog', { name: '设备设置' }).getByRole('button', { name: '升级 iAgent' }).click()
      const dialog = page.getByRole('dialog', { name: '升级 iAgent' })
      await dialog.getByText('有可用更新').waitFor({ timeout: 20_000 })

      // Capture the DOM immediately after each update so fast local downloads
      // do not make the assertions depend on Playwright's polling cadence.
      await page.evaluate(() => {
        window.upgradeSamples = []
        window.upgradeObserver = new MutationObserver(() => {
          const box = document.querySelector('.agent-upgrade-progress')
          if (!box) return
          const text = box.textContent
          const percent = box.querySelector('[role=progressbar]').getAttribute('aria-valuenow')
          const bounds = box.getBoundingClientRect()
          const overflow = box.scrollWidth > box.clientWidth || bounds.left < 0 || bounds.right > innerWidth
          const previous = window.upgradeSamples.at(-1)
          if (!previous || previous.text !== text || previous.percent !== percent) window.upgradeSamples.push({ text, percent, overflow })
        })
        window.upgradeObserver.observe(document.body, { childList: true, subtree: true, characterData: true, attributes: true })
      })
      await dialog.getByRole('button', { name: '立即升级' }).click()
      try {
        await Promise.race([
          dialog.getByText('已重新连接，升级完成').waitFor({ timeout: 30_000 }),
          dialog.getByRole('alert').waitFor({ timeout: 30_000 }).then(async () => assert.fail(await dialog.getByRole('alert').innerText())),
        ])
      } catch (error) {
        console.log(await page.evaluate(() => window.upgradeSamples), await readFile(join(install, 'agent.log'), 'utf8'))
        throw error
      }
      assert.equal(await dialog.getByRole('progressbar').getAttribute('aria-valuenow'), '100')
      const samples = await page.evaluate(() => {
        window.upgradeObserver.disconnect()
        return window.upgradeSamples
      })
      assert.ok(samples.every(sample => !sample.overflow), JSON.stringify(samples))
      const percentages = samples.filter(sample => sample.percent !== null).map(sample => Number(sample.percent))
      assert.ok(percentages.some(value => value > 0 && value < 100))
      assert.deepEqual(percentages, [...percentages].sort((a, b) => a - b))
      const progress = samples.map(sample => sample.text).join('\n')
      assert.match(progress, /正在下载\s*运行时代码/)
      assert.match(progress, /\d+\.\d MB \/ \d+\.\d MB/)
      assert.match(progress, /正在解压\s*运行时代码/)
      assert.match(progress, /已复用 · Agent 主程序/)
      if (index > 0) assert.match(progress, /已复用 · Agent 主程序 · 运行时依赖/)
      assert.match(progress, /正在重启 Agent/)
      assert.deepEqual(await overflow(), [])
      const [upgraded] = await (await fetch(site + '/site-api/coding/devices', { headers })).json()
      assert.equal(upgraded.installation.release, release)
      await dialog.getByRole('button', { name: '关闭' }).click()
      const settings = page.getByRole('dialog', { name: '设备设置' })
      if (await settings.isVisible()) await settings.getByRole('button', { name: '关闭' }).click()
      console.log(`PASS ${viewport.width}×${viewport.height}: enrollment steps, live bytes and percentages, reused components, reconnect and no overflow`)
    }
  } finally {
    await browser.close()
    const response = await instance('stop', 'POST').catch(() => undefined)
    if (response?.ok) {
      for (let retries = 0; retries < 20; retries++) {
        if (!await instance('instance').catch(() => undefined)) break
        await sleep(100)
      }
    }
  }
}, { deferEnrollment: true })
