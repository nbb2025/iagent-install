// Loaded only by a disposable fixture's index.html and its simulator tab.
(async () => {
  const config = window.__mobileSafariFixture
  if (!config || location.origin !== config.site) return
  const tag = 'iagent.safari.fixture.' + config.run
  if (new URLSearchParams(location.search).get('qa') !== config.run && !sessionStorage.getItem(tag)) return
  sessionStorage.setItem(tag, '1')
  localStorage.setItem('auth_token', config.token)
  localStorage.setItem('auth_user', JSON.stringify({ ...config.user, username: config.user.email, role: 'user' }))
  localStorage.setItem('token_expires_at', String(Date.now() + 3600000))
  localStorage.setItem('iagent_locale', 'zh-CN')

  const report = async (event, data) => {
    const response = await fetch(config.callback, { method: 'POST', body: JSON.stringify({ event, data }) })
    if (!response.ok) throw new Error('test coordinator unavailable')
  }
  const pause = ms => new Promise(done => setTimeout(done, ms))
  async function waitFor(check, label, timeout = 45000) {
    const deadline = performance.now() + timeout
    do {
      const result = check()
      if (result) return result
      await pause(100)
    } while (performance.now() < deadline)
    throw new Error(label + ': ' + document.body.innerText.slice(-850))
  }
  const control = (selector, label) => [...document.querySelectorAll(selector)].find(e => {
    const rect = e.getBoundingClientRect()
    return rect.width && rect.height && !e.disabled && (e.getAttribute('aria-label') === label || e.textContent.trim() === label)
  })
  const click = async name => (await waitFor(() => control('button', name), name)).click()
  const input = () => control('textarea', '给 iAgent 发消息')
  const fill = async text => {
    const target = await waitFor(input, 'composer')
    target.value = text
    target.dispatchEvent(new Event('input', { bubbles: true }))
  }
  const text = part => document.body.innerText.includes(part)
  const draft = 'Safari draft ' + config.run
  const prompt = 'APPROVAL_FIXTURE SAFARI'
  const stageKey = tag + '.phase'
  const phase = () => sessionStorage.getItem(stageKey)
  const connected = () => ['同机回环', '局域网直连', '外网直连', '加密云中继'].some(text) && !text('设备连接已断开')
  async function recovered() {
    await waitFor(() => connected() && input()?.value === draft && text(prompt) && text('已经写入本地'), 'restore conversation and draft')
  }
  try {
    if (document.readyState !== 'complete') await new Promise(done => addEventListener('load', done, { once: true }))
    if (phase() === 'reload') {
      await recovered()
      const { scrollWidth, clientWidth } = document.documentElement
      if (scrollWidth > clientWidth + 1) throw new Error('horizontal overflow: ' + scrollWidth + ' > ' + clientWidth)
      await report('verified', { userAgent: navigator.userAgent, clientWidth, route: document.querySelector('.chat-heading-meta')?.innerText.trim() })
      return
    }
    const roundTrip = () => new Promise(done => {
      let wasHidden = document.hidden
      const changed = () => {
        if (document.hidden) wasHidden = true
        else if (wasHidden) {
          document.removeEventListener('visibilitychange', changed)
          done()
        }
      }
      document.addEventListener('visibilitychange', changed)
    })
    if (phase() !== 'background') {
      if (phase() !== 'working') {
        await waitFor(() => connected() || control('button', config.deviceName), 'device or recovered connection')
        if (!connected()) await click(config.deviceName)
        await waitFor(connected, 'connect device')
        if (!text(prompt)) await click('新建对话')
        await waitFor(input, 'composer')
        sessionStorage.setItem(stageKey, 'working')
        // XCTest types the prompt and taps send and approval on the device screen.
        await report('composerReady')
      }
      await waitFor(() => !control('button', '允许执行') && text('已经写入本地'), 'acknowledged command', 180000)
      await fill(draft)
      sessionStorage.setItem(stageKey, 'background')
    }
    await report('readyForBackground')
    while (!(await (await fetch(config.callback)).json()).prepareBackground) await pause(200)
    const returned = roundTrip()
    await report('armed')
    await returned
    await recovered()
    sessionStorage.setItem(stageKey, 'reload')
    location.reload()
  } catch (error) { await report('error', String(error)) }
})()
