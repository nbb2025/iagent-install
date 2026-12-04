<script setup>
import { onMounted, onBeforeUnmount, ref, watch } from 'vue'
import * as monaco from 'monaco-editor/editor/editor.api.js'
import 'monaco-editor/languages/definitions/javascript/register.js'
import 'monaco-editor/languages/definitions/typescript/register.js'
import 'monaco-editor/languages/definitions/python/register.js'
import 'monaco-editor/languages/definitions/go/register.js'
import 'monaco-editor/languages/definitions/shell/register.js'
import 'monaco-editor/languages/definitions/markdown/register.js'
import CoreWorker from 'monaco-editor/editor/editor.worker.js?worker'
self.MonacoEnvironment = { getWorker: () => new CoreWorker() }
const props = defineProps({ modelValue: String, original: String, path: String, diff: Boolean })
const emit = defineEmits(['update:modelValue', 'save'])
const host = ref(null)
let editor, model, original, listener
function dispose() {
  listener?.dispose()
  editor?.dispose()
  model?.dispose()
  original?.dispose()
}
function mount() {
  dispose()
  if (!host.value) return
  model = monaco.editor.createModel(
    props.modelValue,
    undefined,
    monaco.Uri.parse(
      'inmemory://project/' +
        encodeURIComponent(crypto.randomUUID()) +
        '/' +
        props.path.split('/').map(encodeURIComponent).join('/'),
    ),
  )
  const options = {
    automaticLayout: true,
    fontSize: 14,
    minimap: { enabled: false },
    scrollBeyondLastLine: false,
    tabSize: 2,
    ariaLabel: '文件内容',
    wordWrap: 'on',
    fixedOverflowWidgets: true,
  }
  if (props.diff) {
    original = monaco.editor.createModel(props.original, model.getLanguageId())
    editor = monaco.editor.createDiffEditor(host.value, {
      ...options,
      renderSideBySide: host.value.clientWidth > 560,
    })
    editor.setModel({ original, modified: model })
  } else {
    editor = monaco.editor.create(host.value, { ...options, model })
  }
  listener = model.onDidChangeContent(() => emit('update:modelValue', model.getValue()))
  const active = props.diff ? editor.getModifiedEditor() : editor
  active.addCommand(monaco.KeyMod.CtrlCmd | monaco.KeyCode.KeyS, () => emit('save'))
}
onMounted(mount)
watch(() => [props.path, props.diff], mount, { flush: 'post' })
watch(
  () => props.modelValue,
  (v) => {
    if (model && model.getValue() !== v) model.setValue(v)
  },
)
watch(
  () => props.original,
  (v) => {
    if (original && !original.isDisposed() && original.getValue() !== v) original.setValue(v)
  },
)
onBeforeUnmount(dispose)
</script>
<template><div class="code-surface" ref="host"></div></template>
