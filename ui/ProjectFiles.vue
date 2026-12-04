<script setup>
import { computed, defineAsyncComponent, onBeforeUnmount, onMounted, ref } from 'vue'
const CodeEditor = defineAsyncComponent(() => import('./CodeEditor.vue'))
const props = defineProps({ connection: Object, project: Object, recovery: Object })
const emit = defineEmits(['draft'])
const dirs = ref({}),
  expanded = ref({ '.': true }),
  selected = ref(null)
const file = ref(''),
  saved = ref(''),
  draft = ref(''),
  version = ref(''),
  conflict = ref(null)
const diff = ref(false),
  error = ref(''),
  action = ref(''),
  name = ref(''),
  working = ref(false)
const dirty = computed(() => Boolean(file.value && draft.value !== saved.value))
const parent = (path) => (path.includes('/') ? path.slice(0, path.lastIndexOf('/')) : '.')
const join = (dir, child) => (dir === '.' ? child : dir + '/' + child)
const rows = computed(() => {
  const lines = []
  function walk(dir, depth) {
    for (const item of dirs.value[dir] || []) {
      const path = join(dir, item.name)
      lines.push({ ...item, path, depth })
      if (item.dir && expanded.value[path]) walk(path, depth + 1)
    }
  }
  walk('.', 0)
  return lines
})
const req = (op, args) => props.connection.request('files.' + op, { project: props.project.id, ...args })
let openSeq = 0
async function loadDir(path) {
  dirs.value[path] = await req('list', { path })
}
function publishDraft() {
  emit(
    'draft',
    dirty.value ? { file: file.value, saved: saved.value, text: draft.value, version: version.value } : null,
  )
}
function edit(value) {
  draft.value = value
  publishDraft()
}
function accept(data) {
  saved.value = data.text
  version.value = data.version
  edit(data.text)
  conflict.value = null
}
async function open(item) {
  error.value = ''
  action.value = ''
  if (item.dir) {
    selected.value = item
    expanded.value[item.path] = !expanded.value[item.path]
    if (expanded.value[item.path]) await loadDir(item.path)
    return
  }
  if (file.value === item.path) {
    selected.value = item
    return
  }
  if (dirty.value && !confirm('放弃当前文件未保存的修改？')) return
  const seq = ++openSeq
  const data = await req('read', { path: item.path })
  if (seq !== openSeq) return
  selected.value = item
  file.value = item.path
  diff.value = false
  accept(data)
}
async function refreshFile() {
  const path = file.value,
    prior = version.value
  if (!path) return
  const disk = await req('read', { path })
  if (file.value !== path || version.value !== prior || disk.version === prior) return
  if (dirty.value) conflict.value = disk
  else accept(disk)
}
async function save() {
  if (!dirty.value || conflict.value || working.value) return
  const text = draft.value,
    path = file.value
  working.value = true
  try {
    const data = await req('write', { path, text, version: version.value })
    if (file.value === path) {
      saved.value = text
      version.value = data.version
      conflict.value = null
      publishDraft()
    }
    error.value = ''
  } catch (e) {
    error.value = e.message
    await refreshFile().catch(() => {})
  } finally {
    working.value = false
  }
}
function resolveConflict(keep) {
  const pending = draft.value
  accept(conflict.value)
  if (keep) {
    edit(pending)
    diff.value = true
  }
  error.value = ''
}
function selectRoot() {
  selected.value = null
  action.value = ''
}
function startAction(kind) {
  action.value = kind
  name.value = kind === 'rename' ? selected.value.name : ''
  error.value = ''
}
async function apply() {
  if (working.value) return
  const item = selected.value,
    kind = action.value
  const dir = !item ? '.' : item.dir ? item.path : parent(item.path)
  const leaf = name.value.trim()
  if (!leaf || leaf === '.' || leaf === '..' || /[/\\]/.test(leaf)) {
    error.value = '请输入单个名称'
    return
  }
  if (dirty.value && (kind === 'file' || kind === 'rename') && !confirm('放弃当前文件未保存的修改？')) return
  working.value = true
  try {
    const path = join(kind === 'rename' ? parent(item.path) : dir, leaf)
    if (kind === 'rename') {
      await req('rename', { path: item.path, target: path })
      if (file.value === item.path || file.value.startsWith(item.path + '/')) {
        file.value = path + file.value.slice(item.path.length)
        accept(await req('read', { path: file.value }))
      }
      selected.value = { ...item, name: leaf, path }
      await loadDir(parent(path))
    } else {
      if (kind === 'file') await req('write', { path, text: '', version: 'new' })
      else await req('mkdir', { path })
      expanded.value[dir] = true
      await loadDir(dir)
      if (kind === 'file') {
        selected.value = { name: leaf, path, dir: false }
        file.value = path
        diff.value = false
        accept(await req('read', { path }))
      }
    }
    action.value = ''
    error.value = ''
  } catch (e) {
    error.value = e.message
  } finally {
    working.value = false
  }
}
async function remove() {
  const item = selected.value
  if (!item || !confirm('从绑定电脑删除 ' + item.path + '？目录必须为空。')) return
  await req('remove', { path: item.path })
  if (file.value === item.path) {
    file.value = ''
    edit('')
    conflict.value = null
  }
  selected.value = null
  await loadDir(parent(item.path))
}
function guard(fn) {
  return Promise.resolve()
    .then(fn)
    .catch((e) => {
      error.value = e.message
    })
}
let filesRefresh = Promise.resolve()
function changed(event) {
  const e = event.detail
  if (e.project && e.project !== props.project.id) return
  filesRefresh = filesRefresh.then(() =>
    guard(async () => {
      if (e.path) {
        if (expanded.value[e.path]) await loadDir(e.path)
      } else
        await Promise.all(
          Object.keys(expanded.value)
            .filter((k) => expanded.value[k])
            .map(loadDir),
        )
      if (!e.path || (file.value && parent(file.value) === e.path)) await refreshFile()
    }),
  )
}
onMounted(() => {
  props.connection.addEventListener('fs', changed)
  props.connection.addEventListener('invalidate', changed)
  const recover = props.recovery
  if (recover) {
    file.value = recover.file
    saved.value = recover.saved
    draft.value = recover.text
    version.value = recover.version
    selected.value = { name: recover.file.split('/').at(-1), path: recover.file, dir: false }
  }
  guard(async () => {
    await loadDir('.')
    if (recover) await refreshFile()
  })
})
onBeforeUnmount(() => {
  props.connection.removeEventListener('fs', changed)
  props.connection.removeEventListener('invalidate', changed)
})
</script>
<template>
  <section class="files-panel">
    <div class="file-nav">
      <button
        class="project-root quiet"
        :title="project.path"
        @click="selectRoot"
      >
        {{ project.name }} /
      </button>
      <div class="file-actions">
        <button @click="startAction('file')">新建文件</button
        ><button @click="startAction('dir')">新建子目录</button>
      </div>
      <div class="file-actions" v-if="selected">
        <button @click="startAction('rename')">重命名</button><button @click="guard(remove)">删除</button>
      </div>
      <form v-if="action" class="file-form" @submit.prevent="apply">
        <input v-model="name" aria-label="文件或目录名称" placeholder="名称" autofocus /><button
          :disabled="working"
        >
          确定</button
        ><button type="button" @click="action = ''">取消</button>
      </form>
      <div role="tree" aria-label="项目文件" class="file-tree">
        <button
          v-for="item in rows"
          :key="item.path"
          role="treeitem"
          :aria-selected="selected?.path === item.path"
          :aria-expanded="item.dir ? !!expanded[item.path] : undefined"
          :style="{ paddingLeft: 8 + 14 * item.depth + 'px' }"
          @click="guard(() => open(item))"
        >
          <span aria-hidden="true">{{ item.dir ? (expanded[item.path] ? '▾' : '▸') : '·' }}</span>
          {{ item.name }}
        </button>
        <small v-if="dirs['.'] && !rows.length">此目录为空</small>
      </div>
    </div>
    <div class="file-work">
      <div v-if="file" class="edit-bar">
        <strong>{{ file }}{{ dirty ? ' *' : '' }}</strong
        ><button @click="diff = !diff">{{ diff ? '返回编辑' : '查看差异' }}</button
        ><button class="secondary" :disabled="!dirty || working || !!conflict" @click="save">保存</button>
      </div>
      <p v-if="error" role="alert" class="error">{{ error }}</p>
      <div v-if="conflict" class="conflict" role="status">
        磁盘版本已更新。<button @click="resolveConflict(true)">对比我的修改</button
        ><button @click="resolveConflict(false)">使用磁盘版本</button>
      </div>
      <CodeEditor
        v-if="file"
        :model-value="draft"
        :original="saved"
        :path="file"
        :diff="diff"
        @update:model-value="edit"
        @save="save"
      />
      <div v-else class="panel-empty">选择一个文件开始编辑。</div>
    </div>
  </section>
</template>
