<script setup>
import { nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import '@xterm/xterm/css/xterm.css'
const props = defineProps({ connection: Object, project: Object })
const host = ref(null),
  active = ref(false),
  opening = ref(false),
  exited = ref(false),
  error = ref(''),
  code = ref(null)
const cache = 'iagent.terminal.' + props.connection.device.id + '.' + props.project.id
let terminal,
  fit,
  observer,
  id = '',
  offset = 0,
  running = false,
  again = false,
  mounted = true,
  send = Promise.resolve()
const req = (op, args = {}, ms) =>
  props.connection.request(
    'terminal.' + op,
    { project: props.project.id, terminal: id, ...args },
    undefined,
    ms,
  )
function render(data) {
  if (!mounted) return
  if (data.from !== offset) terminal.reset()
  if (data.data) terminal.write(Uint8Array.from(atob(data.data), (c) => c.charCodeAt(0)))
  offset = data.next
  exited.value = data.exited
  code.value = data.code
}
async function read() {
  if (!active.value || !mounted) return
  if (running) {
    again = true
    return
  }
  running = true
  try {
    do {
      again = false
      render(await req('read', { offset }))
    } while (again && mounted)
  } catch (e) {
    if (mounted) error.value = e.message
  } finally {
    running = false
  }
}
function wake(event) {
  if (!event.detail.terminal || event.detail.terminal === id) void read()
}
async function open(existing = '') {
  if (opening.value) return
  id = existing || crypto.randomUUID()
  offset = 0
  error.value = ''
  opening.value = true
  try {
    await nextTick()
    fit.fit()
    const data = await req(
      existing ? 'attach' : 'open',
      { offset, cols: terminal.cols, rows: terminal.rows },
      185000,
    )
    if (!mounted) return
    active.value = true
    sessionStorage.setItem(cache, id)
    terminal.reset()
    render(data)
    terminal.focus()
    void read()
  } catch (e) {
    if (mounted) {
      active.value = false
      sessionStorage.removeItem(cache)
      error.value = e.message
    }
  } finally {
    opening.value = false
  }
}
async function close() {
  try {
    await req('close')
    await read()
  } catch (e) {
    error.value = e.message
  }
}
onMounted(() => {
  terminal = new Terminal({
    cursorBlink: true,
    scrollback: 2000,
    fontSize: 14,
    theme: { background: '#152422', foreground: '#edf6f2' },
    allowProposedApi: false,
  })
  fit = new FitAddon()
  terminal.loadAddon(fit)
  terminal.open(host.value)
  terminal.onData((text) => {
    if (!active.value || exited.value) return
    for (let i = 0; i < text.length; i += 8192) {
      const data = text.slice(i, i + 8192),
        turn = crypto.randomUUID()
      send = send
        .then(() => req('input', { text: data, turn }))
        .catch((e) => {
          error.value = e.message
        })
    }
  })
  observer = new ResizeObserver(() => {
    if (!host.value?.clientWidth) return
    fit.fit()
    if (active.value && !exited.value)
      req('resize', { cols: terminal.cols, rows: terminal.rows }).catch(() => {})
  })
  observer.observe(host.value)
  props.connection.addEventListener('terminal', wake)
  props.connection.addEventListener('invalidate', wake)
  const previous = sessionStorage.getItem(cache)
  if (previous) void open(previous)
})
onBeforeUnmount(() => {
  mounted = false
  observer?.disconnect()
  props.connection.removeEventListener('terminal', wake)
  props.connection.removeEventListener('invalidate', wake)
  terminal?.dispose()
})
</script>
<template>
  <section class="term-panel">
    <div class="edit-bar">
      <strong>{{ project.path }}</strong
      ><span v-if="exited">已退出 · {{ code }}</span>
      <button v-if="!active || exited" class="secondary" :disabled="opening" @click="open()">
        {{ opening ? '正在打开…' : exited ? '新建终端' : '打开终端' }}
      </button>
      <button v-else @click="close">结束终端</button>
    </div>
    <p v-if="error" role="alert" class="error">{{ error }}</p>
    <div ref="host" class="term-surface"></div>
  </section>
</template>
