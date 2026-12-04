<script setup>
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, onMounted, ref, shallowRef } from 'vue'
import ProjectPicker from './ProjectPicker.vue'
import MarkdownIt from 'markdown-it'
const markdown = new MarkdownIt({ html: false, linkify: false, breaks: true }).disable('image')
const ProjectFiles = defineAsyncComponent(() => import('./ProjectFiles.vue'))
const TerminalPanel = defineAsyncComponent(() => import('./TerminalPanel.vue'))
import * as account from './account.js'
import { Connection, discover } from './transport.js'

const user = ref(null),
  ready = ref(false),
  email = ref(''),
  password = ref(''),
  code = ref(''),
  challenge = ref(''),
  error = ref(''),
  signing = ref(false)
const config = ref({ localPort: 17890 }),
  devices = ref([]),
  refreshing = ref(false),
  installation = ref(null),
  generating = ref(false),
  copied = ref(false),
  selected = ref(null),
  connection = shallowRef(null),
  state = ref(''),
  route = ref(''),
  connecting = ref(false)
const chats = ref([]),
  current = ref(''),
  messages = ref([]),
  more = ref(false),
  busy = ref(false),
  storage = ref(''),
  models = ref([]),
  modelKey = ref(''),
  draft = ref(''),
  sending = ref(false),
  menu = ref(false),
  feed = ref(null)
const projects = ref([]),
  projectId = ref(''),
  boundProject = ref(''),
  capabilities = ref(null)
const panel = ref('chat'),
  picker = ref(''),
  approvals = ref([]),
  deciding = ref(''),
  fileRecovery = shallowRef(null)
const usedFiles = ref(false),
  usedTerminal = ref(false)
const installOS = ref(/Windows/i.test(navigator.userAgent) ? 'windows' : 'unix')
const shownCommand = computed(() =>
  installOS.value === 'windows' ? installation.value?.windowsCommand : installation.value?.command,
)
const project = computed(() => projects.value.find((p) => p.id === projectId.value))
function allowSwitch() {
  return !fileRecovery.value || confirm('放弃当前文件未保存的修改并切换工作区？')
}
function changeProject(id) {
  if (id !== projectId.value) {
    fileRecovery.value = null
    usedFiles.value = false
    usedTerminal.value = false
  }
  projectId.value = id
}
function chooseProject(p) {
  if (p.id !== projectId.value && !allowSwitch()) return
  if (!projects.value.some((v) => v.id === p.id)) projects.value.push(p)
  if (boundProject.value && boundProject.value !== p.id) newChat()
  changeProject(p.id)
  picker.value = ''
  menu.value = false
  sessionStorage.setItem('iagent.project.' + selected.value.id, p.id)
}
function selectPanel(name) {
  if (name === 'files') usedFiles.value = true
  if (name === 'terminal') usedTerminal.value = true
  panel.value = name
  menu.value = false
}
async function decide(cmd, allow) {
  const c = connection.value
  deciding.value = cmd.id
  try {
    await c.request('command.decide', { chat: cmd.chat, decision: cmd.id, allow }, undefined, 185000)
    await refreshState()
  } catch (e) {
    showError(e)
  } finally {
    deciding.value = ''
  }
}
async function stop() {
  try {
    await connection.value.request('chat.stop', { chat: current.value })
    await refreshState()
  } catch (e) {
    showError(e)
  }
}
function beforeUnload(e) {
  if (fileRecovery.value) {
    e.preventDefault()
    e.returnValue = ''
  }
}
const routeNames = { loopback: '同机回环', lan: '局域网直连', wan: '外网直连', relay: '云中继' }
const currentTitle = computed(() => chats.value.find((c) => c.id === current.value)?.title || '新对话')
const keyFor = (m) => `${m.group_id}:${m.id}`
const selectedModel = computed(() => models.value.find((m) => keyFor(m) === modelKey.value))
const groups = computed(() => {
  const grouped = new Map()
  for (const m of models.value) {
    if (!grouped.has(m.group_id)) grouped.set(m.group_id, { id: m.group_id, name: m.group_name, models: [] })
    grouped.get(m.group_id).models.push(m)
  }
  return [...grouped.values()]
})
let generation = 0,
  refreshTimer,
  reconnectTimer,
  renewTimer,
  deviceTimer,
  refreshingState = false,
  refreshAgain = false,
  pendingTurn
const showError = (e) => {
  error.value = e?.message || String(e)
}
async function signIn() {
  if (signing.value) return
  signing.value = true
  error.value = ''
  try {
    if (challenge.value) {
      user.value = await account.secondFactor(challenge.value, code.value)
    } else {
      const result = await account.login(email.value, password.value)
      if (result.challenge) {
        challenge.value = result.challenge
        password.value = ''
        return
      }
      user.value = result.user
    }
    code.value = ''
    password.value = ''
    await loadDevices()
  } catch (e) {
    showError(e)
  } finally {
    signing.value = false
  }
}
async function loadDevices() {
  if (!user.value || refreshing.value) return
  const owner = user.value.id
  refreshing.value = true
  try {
    const [remote, local] = await Promise.allSettled([account.devices(), discover(config.value.localPort)])
    if (user.value?.id !== owner) return
    const list = new Map((remote.status === 'fulfilled' ? remote.value : []).map((d) => [d.id, d]))
    const here = local.status === 'fulfilled' ? local.value : null
    if (here && list.has(here.id)) list.set(here.id, { ...list.get(here.id), here: true })
    devices.value = [...list.values()].sort((a, b) => Number(!!b.here) - Number(!!a.here))
    if (remote.status === 'rejected') showError(remote.reason)
  } finally {
    refreshing.value = false
  }
}
function setInstallOS(os) {
  installOS.value = os
  copied.value = false
}
function showUpdate() {
  if (generating.value || !config.value.agentUpdate) return
  installation.value = { ...config.value.agentUpdate, update: true }
  copied.value = false
  error.value = ''
}
function upgradeDevice() {
  selectDevice()
  if (!selected.value) showUpdate()
}
async function addDevice() {
  if (generating.value) return
  const owner = user.value
  generating.value = true
  copied.value = false
  error.value = ''
  try {
    const result = await account.addDevice()
    if (user.value === owner) installation.value = result
  } catch (e) {
    if (user.value === owner) showError(e)
  } finally {
    generating.value = false
  }
}
async function copyCommand() {
  try {
    await navigator.clipboard.writeText(shownCommand.value)
    copied.value = true
  } catch {
    const range = document.createRange()
    range.selectNodeContents(document.querySelector('.install-command'))
    const selection = window.getSelection()
    selection.removeAllRanges()
    selection.addRange(range)
    error.value = '已选中安装命令，请复制。'
  }
}
function resetConnection(clearChat = true) {
  generation++
  clearTimeout(reconnectTimer)
  clearTimeout(refreshTimer)
  refreshTimer = undefined
  clearInterval(renewTimer)
  connection.value?.close()
  connection.value = null
  route.value = ''
  state.value = ''
  connecting.value = false
  refreshAgain = false
  if (clearChat) {
    projects.value = []
    changeProject('')
    boundProject.value = ''
    capabilities.value = null
    approvals.value = []
    picker.value = ''
    selectPanel('chat')
    current.value = ''
    messages.value = []
    chats.value = []
    models.value = []
    modelKey.value = ''
    storage.value = ''
    pendingTurn = undefined
    draft.value = ''
    busy.value = false
    more.value = false
  }
}
function selectDevice() {
  if (!allowSwitch()) return
  resetConnection()
  selected.value = null
  menu.value = false
  error.value = ''
  void loadDevices()
}
async function connect(device, retry = false) {
  resetConnection(!retry)
  const gen = generation
  selected.value = device
  connecting.value = true
  error.value = ''
  state.value = '正在验证账号'
  let c
  try {
    const token = await account.access()
    if (gen !== generation) return
    c = new Connection(device, config.value, {
      status: (s) => {
        if (gen === generation) state.value = s
      },
      route: (next) => {
        if (gen === generation) route.value = next
      },
      changed: () => {
        if (gen === generation) scheduleRefresh()
      },
      delta: (d) => {
        if (gen === generation) appendDelta(d)
      },
      lost: () => {
        if (gen !== generation) return
        state.value = '连接中断，正在重连'
        route.value = ''
        connecting.value = true
        clearTimeout(reconnectTimer)
        reconnectTimer = setTimeout(() => void connect(device, true), 1500)
      },
    })
    connection.value = c
    await c.start(token)
    if (gen !== generation) return
    installation.value = null
    route.value = c.route
    state.value = ''
    connecting.value = false
    await refreshState()
    await loadModels(c)
    renewTimer = setInterval(async () => {
      try {
        const t = await account.access()
        if (gen === generation) await c.request('authorize', { token: t }, c.path)
      } catch (e) {
        if (gen === generation) {
          showError(e)
          c.lost()
        }
      }
    }, 60000)
  } catch (e) {
    c?.close()
    if (gen === generation) {
      connection.value = null
      connecting.value = false
      showError(e)
      if (retry) {
        state.value = '等待设备重新上线'
        reconnectTimer = setTimeout(() => void connect(device, true), 4500)
      } else {
        selected.value = null
        state.value = ''
        void loadDevices()
      }
    }
  }
}
function appendDelta(d) {
  if (d.chat !== current.value) return
  let last = messages.value.at(-1)
  if (!last || last.status !== 'streaming') {
    scheduleRefresh()
    return
  }
  if (d.offset < last.text.length) return
  if (d.offset !== last.text.length) {
    scheduleRefresh()
    return
  }
  const stick = feed.value && feed.value.scrollHeight - feed.value.scrollTop - feed.value.clientHeight < 100
  last.text += d.text
  if (stick)
    void nextTick().then(() => {
      if (feed.value) feed.value.scrollTop = feed.value.scrollHeight
    })
}
function scheduleRefresh() {
  if (!refreshTimer) {
    refreshTimer = setTimeout(() => {
      refreshTimer = undefined
      void refreshState().catch(showError)
    }, 75)
  }
}
async function refreshState() {
  const c = connection.value
  if (!c?.path || !route.value) return
  if (refreshingState) {
    refreshAgain = true
    return
  }
  refreshingState = true
  try {
    do {
      refreshAgain = false
      const data = await c.request('state')
      if (c !== connection.value) return
      chats.value = data.chats || []
      capabilities.value = data.workspaceVersion || 0
      projects.value = data.projects || []
      if (!project.value && projects.value.length) {
        const stored = sessionStorage.getItem('iagent.project.' + selected.value.id)
        const initial =
          projects.value.find((p) => p.id === stored) ||
          projects.value.find((p) => p.path === data.defaultPath) ||
          projects.value[0]
        changeProject(initial.id)
      }
      storage.value = data.storage
      if (data.choice) {
        const key = keyFor(JSON.parse(data.choice))
        if (!models.value.length || models.value.some((m) => keyFor(m) === key)) modelKey.value = key
      }
      if (!current.value) current.value = chats.value[0]?.id || crypto.randomUUID()
      await readHistory(c, current.value)
    } while (refreshAgain && c === connection.value)
  } finally {
    refreshingState = false
    if (refreshAgain && c !== connection.value) scheduleRefresh()
  }
}
async function readHistory(c, chat, before = 0) {
  const stick = !feed.value || feed.value.scrollHeight - feed.value.scrollTop - feed.value.clientHeight < 100
  const result = await c.request('history', { chat, before })
  if (c !== connection.value || current.value !== chat) return
  if (before) {
    messages.value = [...result.messages, ...messages.value.filter((m) => m.seq >= before)]
  } else if (messages.value.length && messages.value[0].seq < result.messages[0]?.seq) {
    messages.value = [...messages.value.filter((m) => m.seq < result.messages[0].seq), ...result.messages]
  } else {
    messages.value = result.messages
  }
  more.value = (messages.value[0]?.seq ?? 1) > 1
  if (result.project && result.project !== projectId.value) changeProject(result.project)
  boundProject.value = result.project || ''
  approvals.value = result.approvals || []
  busy.value = result.busy
  if (stick && !before) {
    await nextTick()
    if (feed.value) feed.value.scrollTop = feed.value.scrollHeight
  }
}
async function loadModels(c = connection.value) {
  if (!c) return
  try {
    const list = await c.request('models')
    if (c !== connection.value) return
    models.value = list
    if (!selectedModel.value) modelKey.value = list.length ? keyFor(list[0]) : ''
    if (!list.length) error.value = '此账号暂无可用的 Responses 对话模型。'
  } catch (e) {
    if (c === connection.value) showError(e)
  }
}
async function chooseModel() {
  const model = selectedModel.value
  if (!model) return
  try {
    await connection.value.request('choose', { model: model.id, group: model.group_id })
  } catch (e) {
    showError(e)
    void refreshState()
  }
}
function newChat() {
  boundProject.value = ''
  approvals.value = []
  selectPanel('chat')
  current.value = crypto.randomUUID()
  messages.value = []
  more.value = false
  busy.value = false
  draft.value = ''
  pendingTurn = undefined
  menu.value = false
  error.value = ''
}
async function openChat(chat) {
  if (chat.id !== current.value && !allowSwitch()) return
  approvals.value = []
  boundProject.value = ''
  selectPanel('chat')
  current.value = chat.id
  messages.value = []
  more.value = false
  busy.value = false
  draft.value = ''
  pendingTurn = undefined
  menu.value = false
  error.value = ''
  try {
    await readHistory(connection.value, chat.id)
  } catch (e) {
    showError(e)
  }
}
async function send() {
  const text = draft.value.trim(),
    model = selectedModel.value,
    c = connection.value,
    chat = current.value
  if (!text || !model || !route.value || busy.value || sending.value) return
  sending.value = true
  error.value = ''
  const fingerprint = JSON.stringify([chat, projectId.value, modelKey.value, text])
  if (pendingTurn?.fingerprint !== fingerprint) pendingTurn = { fingerprint, id: crypto.randomUUID() }
  try {
    await c.request(
      'send',
      { chat, project: projectId.value, turn: pendingTurn.id, text, group: model.group_id, model: model.id },
      c.path,
      65000,
    )
    if (c === connection.value && current.value === chat && draft.value.trim() === text) {
      draft.value = ''
      pendingTurn = undefined
    }
    await refreshState()
  } catch (e) {
    if (c === connection.value) showError(e)
  } finally {
    sending.value = false
  }
}
function enter(e) {
  if (
    e.key === 'Enter' &&
    !e.shiftKey &&
    !e.isComposing &&
    e.keyCode !== 229 &&
    matchMedia('(pointer:fine)').matches
  ) {
    e.preventDefault()
    void send()
  }
}
function backToLogin() {
  challenge.value = ''
  code.value = ''
  error.value = ''
}
function signOut() {
  if (!allowSwitch()) return
  resetConnection()
  selected.value = null
  devices.value = []
  installation.value = null
  user.value = null
  error.value = ''
  challenge.value = ''
  code.value = ''
  password.value = ''
  account.logout()
}
onMounted(async () => {
  window.addEventListener('beforeunload', beforeUnload)
  try {
    const r = await fetch('/api/config')
    config.value = await r.json()
    user.value = await account.restore()
    if (user.value) await loadDevices()
    let ticks = 0
    deviceTimer = setInterval(() => {
      ticks++
      if (user.value && !selected.value && (installation.value || ticks % 4 === 0)) void loadDevices()
    }, 3000)
  } catch (e) {
    showError(e)
  } finally {
    ready.value = true
  }
})
onBeforeUnmount(() => {
  window.removeEventListener('beforeunload', beforeUnload)
  resetConnection()
  clearInterval(deviceTimer)
})
</script>

<template>
  <div v-if="!ready" class="gate"><div class="gate-card">正在打开工作台…</div></div>
  <div v-else-if="!user" class="gate">
    <main class="gate-card">
      <div class="brand">
        <span class="mark" aria-hidden="true">i</span> iAgent <span class="brand-sub">本地工作台</span>
      </div>
      <h1>{{ challenge ? '二次验证' : '登录 iAgent' }}</h1>
      <p class="hint">
        {{ challenge ? '输入身份验证器中的六位验证码。' : '使用 ai.iagent.dev 账号连接你的电脑。' }}
      </p>
      <form @submit.prevent="signIn">
        <template v-if="!challenge"
          ><label
            >邮箱<input
              v-model="email"
              type="email"
              autocomplete="username"
              required
              placeholder="name@example.com" /></label
          ><label
            >密码<input v-model="password" type="password" autocomplete="current-password" required /></label
        ></template>
        <label v-else
          >验证码<input
            v-model="code"
            inputmode="numeric"
            autocomplete="one-time-code"
            required
            pattern="[0-9]{6}"
            maxlength="6"
        /></label>
        <p v-if="error" role="alert" class="error">{{ error }}</p>
        <button class="primary wide" :disabled="signing">
          {{ signing ? '验证中…' : challenge ? '确认登录' : '登录' }}</button
        ><button v-if="challenge" type="button" class="quiet" @click="backToLogin">返回账号登录</button>
      </form>
    </main>
  </div>
  <div v-else-if="!selected || !route" class="gate">
    <main class="gate-card devices">
      <div class="brand">
        <span class="mark" aria-hidden="true">i</span> iAgent <span class="brand-sub">本地工作台</span>
      </div>
      <h1>{{ selected ? '连接电脑' : '选择设备' }}</h1>
      <p class="hint">{{ selected ? selected.name : '对话由所选电脑上的 iAgent 保存。' }}</p>
      <template v-if="selected"
        ><div class="progress" role="status"><span class="dot"></span>{{ state }}</div>
        <button class="quiet" @click="selectDevice">返回设备列表</button></template
      >
      <template v-else
        ><ul class="device-list">
          <li v-for="d in devices" :key="d.id">
            <span class="pc-icon" aria-hidden="true"></span
            ><span class="device-name"
              >{{ d.name }}<small>{{ d.here ? '本机' : d.online === false ? '离线' : '在线设备' }}</small></span
            ><button class="secondary" :disabled="d.online === false" @click="connect(d)">连接</button>
          </li>
        </ul>
        <p v-if="!devices.length" class="empty-info">
          {{ refreshing ? '正在查找在线设备…' : '还没有在线设备。添加一台电脑后，即可连接它开始对话。' }}
        </p>
        <div class="device-actions">
          <button
            v-if="!installation || installation.update"
            class="primary"
            :disabled="generating"
            @click="addDevice"
          >
            {{ generating ? '生成命令中…' : '添加设备' }}
          </button>
          <button
            v-if="config.agentUpdate && !installation?.update"
            class="quiet"
            :disabled="generating"
            @click="showUpdate"
          >
            升级 Agent
          </button>
          <button class="quiet" :disabled="refreshing" @click="loadDevices">刷新设备</button>
        </div>
        <section
          v-if="installation"
          class="install-panel"
          :aria-label="installation.update ? '升级 Agent' : '安装设备'"
        >
          <h2>{{ installation.update ? '升级已绑定的 Agent' : '在目标电脑执行安装命令' }}</h2>
          <div class="os-tabs">
            <button :aria-pressed="installOS === 'unix'" @click="setInstallOS('unix')">macOS / Linux</button
            ><button :aria-pressed="installOS === 'windows'" @click="setInstallOS('windows')">
              Windows PowerShell
            </button>
          </div>
          <p v-if="installation.update">在原系统账号下执行，保留设备绑定和本地会话。</p>
          <p v-else>在目标电脑的{{ installOS === 'windows' ? ' PowerShell' : '终端' }}中粘贴并执行。</p>
          <code class="install-command" tabindex="0">{{ shownCommand }}</code>
          <p v-if="!installation.update">
            绑定 key 仅限一台设备使用，{{
              new Date(installation.expiresAt).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
            }}
            到期。
          </p>
          <div class="device-actions">
            <button class="secondary" @click="copyCommand">{{ copied ? '已复制' : '复制命令' }}</button>
            <button v-if="!installation.update" class="quiet" :disabled="generating" @click="addDevice">
              生成新命令
            </button>
            <button class="quiet" @click="installation = null">收起</button>
          </div>
        </section></template
      >
      <p v-if="error" role="alert" class="error">{{ error }}</p>
      <div class="gate-footer">
        <span>{{ user.email }}</span
        ><button class="quiet" @click="signOut">退出登录</button>
      </div>
    </main>
  </div>
  <div v-else class="workspace">
    <button v-if="menu" class="scrim" aria-label="关闭侧栏" @click="menu = false"></button>
    <aside :class="{ open: menu }">
      <div class="brand"><span class="mark" aria-hidden="true">i</span> iAgent</div>
      <button class="new-chat" @click="newChat"><span aria-hidden="true">＋</span> 新建对话</button>
      <div v-if="capabilities" class="side-folders">
        <button @click="picker = 'open'">选择目录</button><button @click="picker = 'create'">创建目录</button>
      </div>
      <h2 class="side-label">本机会话</h2>
      <nav aria-label="本机会话">
        <button
          v-for="chat in chats"
          :key="chat.id"
          :class="{ active: current === chat.id }"
          @click="openChat(chat)"
        >
          {{ chat.title }}
        </button>
        <p v-if="!chats.length" class="nav-empty">还没有会话</p>
      </nav>
      <div class="account">
        <small>{{ user.email }}</small>
        <div><button @click="selectDevice">切换设备</button><button @click="signOut">退出登录</button></div>
      </div>
    </aside>
    <main class="chat">
      <header>
        <button aria-label="打开会话列表" class="hamburger quiet" @click="menu = true">☰</button>
        <div class="header-title">{{ currentTitle }}</div>
        <button class="route" @click="selectDevice"><i></i>{{ routeNames[route] }}</button>
      </header>
      <div class="work-nav" v-if="capabilities">
        <button class="work-path" :title="project?.path" @click="picker = 'open'">
          {{ project?.name || '选择项目目录' }} <span aria-hidden="true">⌄</span>
        </button>
        <div class="work-tabs">
          <button
            v-for="tab in [
              { id: 'chat', title: '对话' },
              { id: 'files', title: '文件' },
              { id: 'terminal', title: '终端' },
            ]"
            :key="tab.id"
            :aria-pressed="tab.id === panel"
            @click="selectPanel(tab.id)"
          >
            {{ tab.title }}
          </button>
        </div>
      </div>
      <div v-else-if="capabilities === 0" class="upgrade">
        当前设备运行聊天版 Agent。<button class="quiet" @click="upgradeDevice">查看升级命令</button>
      </div>
      <div v-show="panel === 'chat'" ref="feed" class="feed" role="log" aria-label="对话记录">
        <div class="transcript">
          <button
            v-if="more"
            class="quiet earlier"
            @click="readHistory(connection, current, messages[0].seq).catch(showError)"
          >
            加载更早的消息
          </button>
          <div v-if="!messages.length" class="welcome">
            <span class="mark large" aria-hidden="true">i</span>
            <h1>开始本地对话</h1>
            <p>在 {{ selected.name }} 上使用 iAgent。</p>
          </div>
          <article v-for="m in messages" :key="m.id" :class="['message', m.role]">
            <div class="speaker">
              {{ m.role === 'user' ? '你' : m.role === 'tool' ? m.tool : 'iAgent'
              }}<small v-if="m.role === 'assistant'">{{ m.model }}</small>
            </div>
            <div
              v-if="m.role === 'assistant' && m.text"
              class="bubble markdown"
              v-html="markdown.render(m.text)"
            ></div>
            <details v-else-if="m.role === 'tool'" class="tool-output" open>
              <summary>执行结果</summary>
              <pre>{{ m.text }}</pre>
            </details>
            <div v-else class="bubble">{{ m.text || (m.status === 'streaming' ? '正在思考…' : '') }}</div>
            <details v-for="(call, i) in m.calls" :key="i" class="tool-output">
              <summary>调用 {{ call.name }}</summary>
              <pre>{{ JSON.stringify(call.args, null, 2) }}</pre>
            </details>
            <p v-if="m.error" class="error">{{ m.error }}</p>
          </article>
        </div>
      </div>
      <ProjectFiles
        v-if="usedFiles && project"
        v-show="panel === 'files'"
        :key="'f' + project.id"
        :connection="connection"
        :project="project"
        :recovery="fileRecovery"
        @draft="fileRecovery = $event"
      />
      <TerminalPanel
        v-if="usedTerminal && project"
        v-show="panel === 'terminal'"
        :key="'t' + project.id"
        :connection="connection"
        :project="project"
      />
      <footer v-show="panel === 'chat'" class="compose-area">
        <div class="compose-wrap">
          <p v-if="error" role="alert" class="error dismiss">
            {{ error }}<button class="quiet" aria-label="关闭提示" @click="error = ''">×</button>
          </p>
          <section v-for="cmd in approvals" :key="cmd.id" class="approval">
            <strong>iAgent 请求执行命令</strong><small>{{ cmd.directory }}</small>
            <pre>{{ cmd.command }}</pre>
            <button class="secondary" :disabled="!!deciding" @click="decide(cmd, true)">
              {{ deciding === cmd.id ? '提交中…' : '允许执行' }}
            </button>
            <button class="quiet" :disabled="!!deciding" @click="decide(cmd, false)">拒绝</button>
          </section>
          <form class="composer" @submit.prevent="send">
            <textarea
              v-model="draft"
              aria-label="消息"
              placeholder="给 iAgent 发消息…"
              rows="2"
              @keydown="enter"
            ></textarea>
            <div class="composer-tools">
              <select v-if="models.length" v-model="modelKey" aria-label="选择模型" @change="chooseModel">
                <optgroup v-for="g in groups" :key="g.id" :label="g.name">
                  <option v-for="m in g.models" :key="keyFor(m)" :value="keyFor(m)">
                    {{ m.name || m.id }} · {{ g.name }}
                  </option>
                </optgroup></select
              ><button v-else type="button" class="quiet" @click="loadModels()">加载可用模型</button
              ><button v-if="busy && capabilities" type="button" class="secondary" @click="stop">停止</button
              ><button v-else class="primary" :disabled="!draft.trim() || !selectedModel || busy || sending">
                {{ busy || sending ? '生成中…' : '发送' }}
              </button>
            </div>
          </form>
          <details class="storage">
            <summary>本机存储 · {{ selected.name }}</summary>
            <code>{{ storage }}</code
            ><span>iAgent 本地会话</span>
          </details>
        </div>
      </footer>
    </main>
    <ProjectPicker
      v-if="picker && connection"
      :connection="connection"
      :projects="projects"
      :initial="project?.path"
      :creating="picker === 'create'"
      @select="chooseProject"
      @close="picker = ''"
    />
  </div>
</template>
