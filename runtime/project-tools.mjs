import { randomUUID } from 'node:crypto'
import { Type } from 'typebox'

const pending = new Map()
const path = Type.String({ description: 'Path relative to the selected project directory' })
const definitions = [
  ['list_files', '列出目录', 'List files and folders in a project directory.', { path }],
  [
    'read_file',
    '读取文件',
    'Read UTF-8 file lines and its current version.',
    {
      path,
      offset: Type.Optional(Type.Integer({ minimum: 1 })),
      limit: Type.Optional(Type.Integer({ minimum: 1, maximum: 1000 })),
    },
  ],
  [
    'write_file',
    '保存文件',
    'Save UTF-8 text. For an existing file use the version returned by read_file. For a new file use new.',
    {
      path,
      text: Type.String(),
      version: Type.String(),
    },
  ],
  [
    'edit_file',
    '编辑文件',
    'Replace one unique exact occurrence in a project file.',
    { path, old: Type.String(), replacement: Type.String() },
  ],
  ['make_directory', '创建目录', 'Create a directory in the project.', { path }],
  [
    'run_command',
    '运行命令',
    'Propose a shell command on the bound computer in the selected project. The device enforces the selected approval policy. Returns exitCode and output.',
    { command: Type.String() },
  ],
]
export function defineProjectTools(invoke) {
  return definitions.map(([name, label, description, parameters]) => ({
    name,
    label,
    description,
    parameters: Type.Object(parameters, { additionalProperties: false }),
    async execute(_call, args, signal) {
      const value = await invoke(name, args, signal)
      const details = {}
      if (typeof args?.command === 'string') details.command = args.command
      if (typeof args?.path === 'string') details.path = args.path
      if (typeof args?.offset === 'number') details.offset = args.offset
      if (typeof args?.limit === 'number') details.limit = args.limit
      if (typeof value?.exitCode === 'number') details.exitCode = value.exitCode
      if (typeof value?.totalLines === 'number') details.totalLines = value.totalLines
      return { content: [{ type: 'text', text: JSON.stringify(value ?? { ok: true }) }], details }
    },
  }))
}

export function withProjectInstructions(invoke) {
  const seen = new Map()
  return async (tool, args, signal) => {
    const pathTool = ['list_files', 'read_file', 'write_file', 'edit_file', 'make_directory'].includes(tool)
    let rules
    if (pathTool && typeof args.path === 'string') {
      const dir = tool === 'list_files' ? args.path : args.path.split('/').slice(0, -1).join('/')
      if (dir && dir !== '.') {
        const text = await invoke('project.instructions', { path: dir }, signal)
        if (text && seen.get(dir) !== text) {
          seen.set(dir, text)
          if (!['read_file', 'list_files'].includes(tool)) {
            throw new Error('先阅读当前子目录的项目约定，再执行此操作。\n' + text)
          }
          rules = text
        }
      }
    }
    const result = await invoke(tool, args, signal)
    return rules ? { result, projectInstructions: rules } : result
  }
}

export function projectTools(chat, project, write) {
  return defineProjectTools(async (name, args, signal) => {
    const id = randomUUID()
    if (signal?.aborted) throw new Error('操作已取消')
    const cancel = () => {
      write({ event: 'tool.cancel', id })
      pending.get(id)?.reject(new Error('操作已取消'))
    }
    try {
      return await new Promise((resolve, reject) => {
        pending.set(id, { resolve, reject })
        signal?.addEventListener('abort', cancel, { once: true })
        write({ event: 'tool', value: { ...args, id, chat, project, tool: name } })
      })
    } finally {
      pending.delete(id)
      signal?.removeEventListener('abort', cancel)
    }
  })
}
export function finishTool(q) {
  const job = pending.get(q.id)
  if (job) {
    if (q.error) job.reject(new Error(q.error))
    else job.resolve(q.value)
  }
}
