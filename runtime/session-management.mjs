import { existsSync, mkdirSync, readFileSync, readdirSync, realpathSync, renameSync, unlinkSync, writeFileSync } from 'node:fs'
import { basename, dirname, join, resolve } from 'node:path'
import { randomUUID } from 'node:crypto'

const uuid = /^[a-f\d]{8}(?:-[a-f\d]{4}){3}-[a-f\d]{12}$/i

export function createSessionManagement({ daemon, driver, piHome, running, clearSessionFiles }) {
  const removed = join(piHome, 'removed')
  const sessions = resolve(piHome, 'sessions')
  mkdirSync(removed, { recursive: true, mode: 0o700 })
  const pending = new Set()
  const marker = chat => join(removed, chat + '.json')

  async function finishDeletion(chat, data) {
    if (data.done) return
    await driver.deleteAgent(chat)
    if (await daemon.agentStorage.get(chat)) throw new Error('删除尚未完成，请重试')
    if (data.nativeFile && data.sessionId) {
      if (basename(data.nativeFile) !== data.nativeFile || !uuid.test(data.sessionId) ||
          !data.nativeFile.endsWith('_' + data.sessionId + '.jsonl')) throw new Error('iAgent 会话路径无效')
      const others = await daemon.agentStorage.listByProviderSession('pi', data.sessionId)
      if (!others.length) {
        try { unlinkSync(join(sessions, data.nativeFile)) }
        catch (error) { if (error.code !== 'ENOENT') throw error }
      }
    }
    clearSessionFiles(chat)
    writeRecord(marker(chat), { done: true })
  }

  async function recover() {
    for (const name of readdirSync(removed)) {
      const chat = name.slice(0, -5)
      if (uuid.test(chat) && name === chat + '.json') await finishDeletion(chat, JSON.parse(readFileSync(marker(chat), 'utf8')))
    }
  }

  function ensureOpen(chat) {
    if (pending.has(chat) || existsSync(marker(chat))) throw new Error('会话已删除或正在变更，请刷新列表')
  }
  async function writable(chat) {
    ensureOpen(chat)
    if ((await daemon.agentStorage.get(chat))?.archivedAt) throw new Error('恢复归档后才能继续对话')
  }

  async function handle(q) {
    if (q.op === 'sessions.list') {
      const records = await daemon.agentStorage.listAll()
      return records.filter(r => !r.internal && r.provider === 'pi' && !existsSync(marker(r.id))).map(r => ({
        id: r.id, title: r.title || '新对话', updated: Date.parse(r.updatedAt || r.createdAt) || 0,
        archived: !!r.archivedAt, project: r.metadata?.['iagent.project'] || '', cwd: r.cwd || '',
      })).sort((a,b) => b.updated-a.updated)
    }
    const chat = q.chat
    if (!uuid.test(chat)) throw new Error('无效的会话标识')
    if (pending.has(chat)) throw new Error('正在处理该会话，请稍后重试')
    pending.add(chat)
    try {
      if (existsSync(marker(chat)) && q.op === 'sessions.delete') {
        await finishDeletion(chat, JSON.parse(readFileSync(marker(chat), 'utf8')))
        return { ok: true }
      }
      const record = await daemon.agentStorage.get(chat)
      if (!record || record.internal || record.provider !== 'pi') throw new Error('会话不存在')
      if (q.op === 'sessions.rename') {
        const title = String(q.name || '').trim()
        if (!title || Array.from(title).length > 160 || /[\u0000-\u001f]/.test(title)) throw new Error('请输入 1–160 字的会话名')
        await driver.updateAgent(chat, { name: title })
      } else {
        if (running.has(chat) || daemon.agentManager.getAgent(chat)?.activeTurnId) throw new Error('请先停止当前任务，再管理此会话')
        if (q.op === 'sessions.archive') {
          if (!record.archivedAt) await daemon.agentManager.archiveSnapshot(chat, new Date().toISOString())
        } else if (q.op === 'sessions.restore') {
          await daemon.agentManager.unarchiveSnapshot(chat)
        } else if (q.op === 'sessions.delete') {
          // Retain a content-free tombstone so stale browser sends cannot resurrect the conversation.
          const native = record.persistence?.nativeHandle
          const sessionId = record.persistence?.sessionId
          let nativeFile
          if (typeof native === 'string' && sessionId) {
            if (realpathSync(dirname(resolve(native))) !== realpathSync(sessions) || !uuid.test(sessionId) || !basename(native).endsWith('_' + sessionId + '.jsonl')) throw new Error('无法安全识别本机 iAgent 历史文件')
            nativeFile = basename(native)
          } else if (sessionId && uuid.test(sessionId) && existsSync(sessions)) {
            nativeFile = readdirSync(sessions).find(f => f.endsWith('_' + sessionId + '.jsonl'))
          }
          const data = { nativeFile, sessionId }
          writeRecord(marker(chat), data)
          await finishDeletion(chat, data)
        } else throw new Error('未知的会话操作')
      }
      return { ok: true }
    } finally { pending.delete(chat) }
  }
  return { handle, writable, ensureOpen, recover }
}

function writeRecord(file, value) {
  const temp = file + '.' + randomUUID() + '.tmp'
  writeFileSync(temp, JSON.stringify(value), { mode: 0o600 })
  renameSync(temp, file)
}
