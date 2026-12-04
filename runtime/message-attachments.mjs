import { mkdirSync, readFileSync, rmSync, writeFileSync, linkSync, unlinkSync, realpathSync } from 'node:fs'
import { join } from 'node:path'
import { randomUUID } from 'node:crypto'
import { imageType } from './image-generation.mjs'

const uuid = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i
const imageTypes = new Set(['image/png', 'image/jpeg', 'image/webp', 'image/gif'])
const maxBytes = 4 * 1024 * 1024

export function messageAttachments(home) {
  const previews = new Map()
  const directory = join(home, 'message-files')
  function filename(chat, turn) {
    if (!uuid.test(chat) || !uuid.test(turn)) throw new Error('附件标识无效')
    return join(directory, chat, turn + '.json')
  }
  function read(chat, turn) {
    if (!uuid.test(chat) || !uuid.test(turn)) return null
    try { return JSON.parse(readFileSync(filename(chat, turn), 'utf8')) }
    catch (e) { if (e.code === 'ENOENT') return null; throw e }
  }
  function prepare(q, model) {
    const files = q.attachments ?? []
    if (!Array.isArray(files) || files.length > 8) throw new Error('每条消息最多可附加 8 个文件')
    const images = [], attachments = []
    let bytes = 0
    for (const f of files) {
      if (!f || typeof f.name !== 'string' || !f.name.trim() || f.name.length > 320 || /[\x00-\x1f]/.test(f.name) || typeof f.data !== 'string') throw new Error('附件格式无效')
      if (f.type === 'image' && imageTypes.has(f.mime)) {
        if (!model.input?.includes('image')) throw new Error('当前模型无法读取图片，请切换支持视觉输入的模型')
        if (!/^[A-Za-z0-9+/]+={0,2}$/.test(f.data) || f.data.length % 4) throw new Error('图片数据无效')
        bytes += Buffer.byteLength(f.data,'base64')
        images.push({ data:f.data, mimeType:f.mime })
      } else if (f.type === 'text' && Buffer.byteLength(f.data) <= 128 * 1024 && !f.data.includes('\0')) {
        bytes += Buffer.byteLength(f.data)
        attachments.push({ type:'text', mimeType:'text/plain', title:f.name, text:'文件引用 · ' + f.name + '\n' + f.data })
      } else throw new Error('附件须为图片或不超过 128 KiB 的文本')
    }
    if (bytes > maxBytes) throw new Error('单条消息的附件总大小不能超过 4 MiB')
    if (!files.length) return {}
    const file = filename(q.chat, q.turn)
    const record = { text:q.text, files:files.map(({name,type,data,mime}) => ({name,type,data,mime})) }
    mkdirSync(join(directory, q.chat), { recursive:true, mode:0o700 })
    const tmp = file + '.' + randomUUID()
    writeFileSync(tmp, JSON.stringify(record), {flag:'wx', mode:0o600})
    try { linkSync(tmp,file) } catch (error) {
      if (error.code !== 'EEXIST') throw error
      if (JSON.stringify(read(q.chat,q.turn)) !== JSON.stringify(record)) throw new Error('本轮附件已变更，请重新发送')
    } finally { unlinkSync(tmp) }
    // Supply local paths alongside supported image attachments so an edit can
    // use the original bytes from this session.
    const imageDir = join(realpathSync(home), 'message-files', q.chat, q.turn)
    for (const [index, f] of files.entries()) {
      if (f.type !== 'image') continue
      const data = Buffer.from(f.data, 'base64')
      let format
      try { format = imageType(data) } catch { continue }
      mkdirSync(imageDir, { recursive: true, mode: 0o700 })
      if (realpathSync(imageDir) !== imageDir) throw new Error('会话附件目录无效')
      const path = join(imageDir, index + '.' + format.extension)
      const imageTemp = path + '.' + randomUUID()
      writeFileSync(imageTemp, data, { mode: 0o600, flag: 'wx' })
      try { linkSync(imageTemp, path) }
      catch (error) {
        if (error.code !== 'EEXIST' || realpathSync(path) !== path || !readFileSync(path).equals(data)) throw error
      } finally { unlinkSync(imageTemp) }
      attachments.push({ type: 'text', mimeType: 'text/plain', title: f.name, text: '生图参考图本机路径 · ' + path })
    }
    previews.delete(file)
    return { images, attachments }
  }
  function presentation(chat, item) {
    if (item.type !== 'user_message') return item.text
    const turn = item.clientMessageId ?? item.messageId
    if (!uuid.test(chat) || !uuid.test(turn)) return item.text
    const file = filename(chat,turn)
    if (!previews.has(file)) {
      const record = read(chat,turn)
      const text = record && record.text + '\n\n' + record.files.map((f,i) => '[附件 · ' + encodeURIComponent(f.name).replace(/[()]/g,c => c === '(' ? '%28' : '%29') + '](iagent-file:' + turn + '/' + i + ')').join('\n')
      if (previews.size >= 2048) previews.delete(previews.keys().next().value)
      previews.set(file,text)
    }
    return previews.get(file) ?? item.text
  }
  return { prepare, presentation, get(chat, turn, index) {
    const f = Number.isInteger(index) && index >= 0 && read(chat, turn)?.files[index]
    if (!f) throw new Error('此会话中找不到附件')
    return f
  }, forget(chat) { if (uuid.test(chat)) rmSync(join(directory,chat), {recursive:true,force:true}) } }
}
