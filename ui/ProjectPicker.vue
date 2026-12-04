<script setup>
import { onMounted, ref } from 'vue'
const props = defineProps({ connection: Object, projects: Array, initial: String, creating: Boolean })
const emit = defineEmits(['select', 'close'])
const dir = ref(null),
  path = ref(''),
  name = ref(''),
  create = ref(props.creating),
  busy = ref(false),
  error = ref('')
async function perform(fn) {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    await fn()
  } catch (e) {
    error.value = e.message
  } finally {
    busy.value = false
  }
}
function browse(value) {
  return perform(async () => {
    dir.value = await props.connection.request('projects.browse', { path: value })
    path.value = dir.value.path
  })
}
function child(n) {
  return dir.value.path.replace(/[\\/]+$/, '') + dir.value.separator + n
}
function choose() {
  return perform(async () => {
    const p = await props.connection.request(create.value ? 'projects.create' : 'projects.open', {
      path: path.value.trim(),
      name: create.value ? name.value.trim() : '',
    })
    emit('select', p)
  })
}
function pick() {
  return perform(async () => {
    const p = await props.connection.request('projects.pick', {}, undefined, 185000)
    emit('select', p)
  })
}
onMounted(() => browse(props.initial || ''))
</script>
<template>
  <div class="overlay" @click.self="emit('close')" @keydown.esc="emit('close')">
    <section class="project-dialog" role="dialog" aria-modal="true" aria-label="项目目录">
      <div class="panel-title">
        <h2>{{ create ? '创建项目目录' : '选择项目目录' }}</h2>
        <button class="quiet" aria-label="关闭目录窗口" @click="emit('close')">关闭</button>
      </div>
      <form class="path-form" @submit.prevent="browse(path.trim())">
        <label
          >绑定电脑上的目录<input v-model="path" aria-label="目录路径" spellcheck="false" autocomplete="off"
        /></label>
        <button class="secondary" :disabled="busy || !path.trim()">前往</button>
      </form>
      <div class="folder-shortcuts">
        <button v-for="p in projects" :key="p.id" class="quiet" :title="p.path" @click="browse(p.path)">
          {{ p.name }}
        </button>
      </div>
      <div class="folder-list" aria-label="子目录">
        <button v-if="dir?.parent" @click="browse(dir.parent)">↑ 上一级</button>
        <button v-for="n in dir?.directories" :key="n" @click="browse(child(n))">
          <span aria-hidden="true">▸</span> {{ n }}
        </button>
        <small v-if="dir && !dir.directories.length">此位置没有子目录</small>
      </div>
      <form v-if="create" class="folder-create" @submit.prevent="choose">
        <label>新目录名称<input v-model="name" aria-label="新目录名称" placeholder="my-project" /></label>
      </form>
      <p v-if="error" class="error" role="alert">{{ error }}</p>
      <div class="panel-actions">
        <button class="primary" :disabled="busy || !path.trim() || (create && !name.trim())" @click="choose">
          {{ create ? '创建并打开' : '打开此目录' }}
        </button>
        <button class="quiet" @click="create = !create">{{ create ? '选择已有目录' : '新建目录' }}</button>
        <button class="quiet" :disabled="busy" @click="pick">在电脑上选取…</button>
      </div>
    </section>
  </div>
</template>
