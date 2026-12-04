import { createHmac, randomBytes } from 'node:crypto'

const secret = randomBytes(32)

// Scans are performed against fixed paths by the bound agent. A selection refers
// to an exact snapshot and scope, even if another client edits a source file.
export async function handleDeviceImports(q, { describe, entries, save }) {
  if (!q.scan || !Array.isArray(q.scan.candidates)) throw new Error('请重新扫描设备配置')
  const project = q.project || ''
  const items = new Map()
  let skipped = q.scan.skipped || 0
  const occupied = () => new Set(entries().filter(row => row.project === project).map(row => row.kind + '/' + row.name))
  const names = occupied()
  for (const candidate of q.scan.candidates) {
    try {
      const entry = candidate.entry
      const info = describe(entry)
      const id = createHmac('sha256', secret).update(JSON.stringify([project, candidate.key, entry])).digest('hex')
      const conflict = names.has(entry.kind + '/' + info.name)
      items.set(id, { entry, preview: { id, source: candidate.source, ...info, conflict } })
    } catch { skipped++ }
  }
  if (q.op === 'extensions.scan') {
    const candidates = [...items.values()].map(item => item.preview)
      .sort((a,b) => a.name.localeCompare(b.name) || a.source.localeCompare(b.source))
    return { candidates, skipped, limited: q.scan.limited === true }
  }
  if (!Array.isArray(q.ids) || !q.ids.length || q.ids.length > 128) throw new Error('请选择要导入的配置')
  const ids = [...new Set(q.ids)]
  if (ids.some(id => !items.has(id))) throw new Error('设备配置已变化，请重新扫描后选择')
  let imported = 0, existing = 0
  for (const id of ids) {
    const { entry, preview } = items.get(id)
    const name = entry.kind + '/' + preview.name
    if (occupied().has(name)) { existing++; continue }
    try { await save({ ...entry, enabled: entry.kind === 'skill' }); imported++ }
    catch { throw new Error('已导入 ' + imported + ' 项。「' + preview.name + '」保存失败，请刷新后重试') }
  }
  return { imported, existing }
}
