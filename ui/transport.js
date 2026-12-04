import nacl from 'tweetnacl'
import { encode, decode } from '@msgpack/msgpack'

const utf8 = new TextEncoder()
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
function to64(bytes) {
  let s = ''
  for (let i = 0; i < bytes.length; i += 8192) s += String.fromCharCode(...bytes.subarray(i, i + 8192))
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}
function from64(s) {
  return Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/')), (c) => c.charCodeAt(0))
}
async function createKeys(device) {
  if (!crypto.subtle) throw new Error('建立加密连接需要 HTTPS 或本机回环地址')
  const pair = nacl.box.keyPair()
  const secret = nacl.scalarMult(pair.secretKey, from64(device))
  if (!secret.some(Boolean)) throw new Error('设备公钥无效')
  const material = await crypto.subtle.importKey('raw', secret, 'HKDF', false, ['deriveKey'])
  const derive = (direction, action) =>
    crypto.subtle.deriveKey(
      {
        name: 'HKDF',
        hash: 'SHA-256',
        salt: utf8.encode('iagent-browser/v1'),
        info: utf8.encode(`workspace/${direction}`),
      },
      material,
      { name: 'AES-GCM', length: 256 },
      false,
      [action],
    )
  const [tx, rx] = await Promise.all([derive('out', 'encrypt'), derive('in', 'decrypt')])
  return {
    pub: to64(pair.publicKey),
    async seal(value) {
      const iv = crypto.getRandomValues(new Uint8Array(12))
      const ciphertext = new Uint8Array(
        await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, tx, encode(value)),
      )
      const b = new Uint8Array(iv.length + ciphertext.length)
      b.set(iv)
      b.set(ciphertext, iv.length)
      return b
    },
    async open(data) {
      const plain = await crypto.subtle.decrypt(
        { name: 'AES-GCM', iv: data.subarray(0, 12) },
        rx,
        data.subarray(12),
      )
      return decode(new Uint8Array(plain))
    },
  }
}
function timeout(promise, ms, label) {
  let timer
  return Promise.race([
    promise,
    new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error(label)), ms)
    }),
  ]).finally(() => clearTimeout(timer))
}
function waitEvent(target, name, ms) {
  let finish
  const promise = new Promise((resolve) => {
    finish = resolve
    target.addEventListener(name, finish, { once: true })
  })
  return timeout(promise, ms, '直连协商超时').finally(() => target.removeEventListener(name, finish))
}
export async function discover(port) {
  try {
    const r = await fetch(`http://127.0.0.1:${port}/presence`, {
      signal: AbortSignal.timeout(1000),
      cache: 'no-store',
    })
    return r.ok ? await r.json() : null
  } catch {
    return null
  }
}
// Each socket authenticates independently. A relay lane also owns its WebRTC
// signaling and data channel, so the loopback peer never grants remote privileges.
class Lane {
  constructor(owner, local) {
    this.owner = owner
    this.local = local
    this.pending = new Map()
    this.queue = Promise.resolve()
    this.incoming = Promise.resolve()
  }
  async start(token) {
    if (!this.local && window.RTCPeerConnection) {
      const authorization = new Promise(resolve => { this.authorizeRTC = resolve })
      this.initialDirect = this.negotiate(authorization)
      this.initialDirect.catch(() => {})
    }
    this.keys = await createKeys(this.owner.device.id)
    const relay = new URL('/wire', location.href)
    relay.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:'
    const url = this.local ? `ws://127.0.0.1:${this.owner.config.localPort}/local` : relay.href
    await this.socket(url, this.local ? null : token, this.local ? 1000 : 12000)
    const auth = await this.request('authorize', { token, activateSocket: true }, 'ws')
    this.trickle = auth?.parallelRTC === 1
    const activation = auth?.route ? auth : this.request('activate', {}, 'ws', 4000)
    this.authorizeRTC?.(!this.owner.current?.local)
    const { route } = await activation
    if (route !== (this.local ? 'loopback' : 'relay')) throw new Error('设备返回的线路无效')
    await this.owner.ready(this, route)
  }
  async socket(url, token, ms) {
    if (this.closed) throw new Error('连接已关闭')
    const ws = new WebSocket(url)
    this.ws = ws
    let ready = false
    try {
      await timeout(
        new Promise((resolve, reject) => {
          ws.onopen = () =>
            ws.send(
              JSON.stringify({
                kind: 'client',
                device: this.owner.device.id,
                pub: this.keys.pub,
                ...(token ? { token } : {}),
              }),
            )
          ws.onerror = () => { if (ready) this.socketLost(ws); else reject(new Error('无法连接设备')) }
          ws.onclose = () => {
            if (!ready) reject(new Error('目标设备未响应'))
            else this.socketLost(ws)
          }
          ws.onmessage = (e) => {
            try {
              const p = JSON.parse(e.data)
              if (p.kind === 'error') {
                if (!ready) reject(new Error(p.error))
                else this.socketLost(ws)
                return
              }
              if (p.kind === 'ready' && !ready) {
                ready = true
                resolve()
              } else if (p.kind === 'box' && ready) this.receive(from64(p.body))
            } catch {
              this.socketLost(ws)
            }
          }
        }),
        ms,
        '连接超时',
      )
    } catch (e) {
      ws.onclose = null
      ws.close()
      throw e
    }
    if (this.closed) {
      ws.close()
      throw new Error('连接已关闭')
    }
  }
  socketLost(ws) {
    if (this.ws !== ws || this.closed) return
    this.ws = null
    ws.close()
    if (this.owner.current === this && this.owner.path === 'rtc' && this.dc?.readyState === 'open') return
    this.owner.laneLost(this)
  }
  async negotiate(authorization) {
    const stun = this.owner.config.stun
    const pc = new RTCPeerConnection({ iceServers: stun ? [{ urls: stun }] : [] })
    this.pc = pc
    const negotiation = crypto.randomUUID()
    this.negotiation = negotiation
    this.remoteCandidates = []
    const localCandidates = []
    let answerReady = false
    const sendCandidate = candidate => this.request('ice.candidate', { negotiation, candidate }, 'ws', 5000)
    pc.onicecandidate = ({ candidate }) => {
      if (this.pc !== pc || !candidate) return
      if (!answerReady) localCandidates.push(candidate.toJSON())
      else if (this.trickle) void sendCandidate(candidate.toJSON()).catch(() => {})
    }
    const dc = pc.createDataChannel('workspace', { ordered: true })
    this.dc = dc
    dc.binaryType = 'arraybuffer'
    let chunks = [],
      length = 0
    dc.onmessage = (e) => {
      if (this.dc !== dc) return
      const b = new Uint8Array(e.data)
      if (b.length < 2 || b.length > 12289 || b[0] > 1 || (length += b.length - 1) > 16 * 1024 * 1024) {
        dc.close()
        return
      }
      chunks.push(b.subarray(1))
      if (!b[0]) {
        const data = new Uint8Array(length)
        let off = 0
        for (const part of chunks) {
          data.set(part, off)
          off += part.length
        }
        chunks = []
        length = 0
        this.receive(data)
      }
    }
    const disconnected = () => {
      if (this.dc !== dc) return
      this.dropRTC()
      this.owner.directLost(this)
    }
    dc.onclose = disconnected
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === 'failed' || pc.connectionState === 'closed') disconnected()
    }
    const description = await pc.createOffer()
    await pc.setLocalDescription(description)
    // Gather host and STUN candidates in parallel with both socket handshakes.
    // Signaling starts only after the remote socket authenticates the device.
    if ((authorization && !await authorization) || this.pc !== pc) throw new Error('直连协商已结束')
    const stage = this.trickle ? 'auto' : (stun ? 'wan' : 'lan')
    if (!this.trickle && pc.iceGatheringState !== 'complete') {
      await new Promise((resolve) => {
        const end = () => {
          clearTimeout(timer)
          pc.removeEventListener('icegatheringstatechange', check)
          resolve()
        }
        const check = () => {
          if (pc.iceGatheringState === 'complete') end()
        }
        const timer = setTimeout(end, stage === 'lan' ? 1000 : 2200)
        pc.addEventListener('icegatheringstatechange', check)
        check()
      })
    }
    const offer = { stage, sdp: this.trickle ? description.sdp : pc.localDescription.sdp }
    if (this.trickle) offer.negotiation = negotiation
    const answer = await this.request('offer', offer, 'ws', 7000)
    await pc.setRemoteDescription({ type: 'answer', sdp: answer.sdp })
    answerReady = true
    if (this.trickle) {
      const remote = this.remoteCandidates
      this.remoteCandidates = null
      await Promise.all([...remote.map(candidate => pc.addIceCandidate(candidate)), ...localCandidates.map(sendCandidate)])
    }
    if (dc.readyState !== 'open') await waitEvent(dc, 'open', stage === 'lan' ? 2200 : 8000)
  }
  dropRTC() {
    const pc = this.pc
    this.dc = null
    this.pc = null
    this.negotiation = null
    this.remoteCandidates = null
    pc?.close()
  }
  receive(bytes) {
    this.incoming = this.incoming.then(() => this.process(bytes)).catch(() => this.owner.laneLost(this))
  }
  async process(bytes) {
    const msg = await this.keys.open(bytes)
    if (this.closed) return
    if (msg.event === 'ice.candidate') {
      if (this.pc && this.negotiation === msg.negotiation && msg.candidate) {
        if (this.remoteCandidates) this.remoteCandidates.push(msg.candidate)
        else await this.pc.addIceCandidate(msg.candidate).catch(() => {})
      }
      return
    }
    if (msg.event) {
      if (msg.event === 'command.receipt' && msg.receipt) {
        for (const pending of this.pending.values()) {
          if (pending.decision && pending.decision.decision === msg.receipt.id && pending.decision.chat === msg.receipt.chat) {
            pending.resolve(msg.receipt)
          }
        }
      }
      if (this.owner.current === this) this.owner.event(msg)
      return
    }
    const item = this.pending.get(msg.id)
    if (item) {
      this.pending.delete(msg.id)
      msg.error ? item.reject(new Error(msg.error)) : item.resolve(msg.value)
    }
  }
  request(op, args, path, ms = 30000) {
    const id = crypto.randomUUID()
    const promise = new Promise((resolve, reject) => {
      if (this.closed) {
        reject(new Error('连接已断开'))
        return
      }
      const item = { resolve, reject }
      this.pending.set(id, item)
      const send = async () => {
        const data = await this.keys.seal({ op, id, ...args })
        if (this.closed || !this.pending.has(id)) throw new Error('连接已断开')
        if (path !== 'rtc') {
          if (this.ws?.readyState !== WebSocket.OPEN) throw new Error('设备连接已断开')
          this.ws.send(JSON.stringify({ kind: 'box', body: to64(data) }))
          return
        }
        const dc = this.dc
        const deadline = Date.now() + 8000
        for (let i = 0; i < data.length; i += 12288) {
          while (dc?.readyState === 'open' && dc.bufferedAmount > 524288 && Date.now() < deadline)
            await sleep(8)
          if (dc?.readyState !== 'open' || Date.now() >= deadline) throw new Error('直连发送失败')
          const part = data.subarray(i, i + 12288)
          const b = new Uint8Array(part.length + 1)
          b[0] = i + part.length < data.length ? 1 : 0
          b.set(part, 1)
          dc.send(b)
        }
        if (op === 'command.decide' && this.trickle && typeof args.decision === 'string' && typeof args.chat === 'string') {
          item.decision = { ...args }
        }
      }
      this.queue = this.queue.then(send).catch(reject)
    })
    return timeout(promise, ms, '设备暂未确认操作').finally(() => this.pending.delete(id))
  }
  recoverDecisions() {
    for (const item of this.pending.values()) {
      if (!item.decision || item.recovering) continue
      item.recovering = true
      // The device returns the saved outcome for the same chat and decision.
      void this.request('command.decide', item.decision, 'ws', 8000).then(item.resolve, item.reject)
    }
  }
  close() {
    this.closed = true
    this.authorizeRTC?.(false)
    this.dropRTC()
    if (this.ws) {
      this.ws.onclose = null
      this.ws.close()
    }
    for (const p of this.pending.values()) p.reject(new Error('连接已断开'))
    this.pending.clear()
  }
}

export class Connection extends EventTarget {
  constructor(device, config, callbacks) {
    super()
    this.device = device
    this.config = config
    this.cb = callbacks
    this.lanes = new Set()
    this.business = new Set()
    this.retryDelay = 2000
    this.resume = () => {
      if (!document.hidden && this.route === 'relay') this.probe(this.current)
    }
  }
  async start(token) {
    this.cb.status('正在连接设备')
    document.addEventListener('visibilitychange', this.resume)
    window.addEventListener('online', this.resume)
    const attempts = [true, false].map(async local => {
      const lane = new Lane(this, local)
      this.lanes.add(lane)
      try {
        await lane.start(token)
      } catch (error) {
        this.laneLost(lane)
        throw error
      }
    })
    try { await Promise.any(attempts) }
    catch (error) { throw error.errors.findLast(item => item instanceof Error) ?? error }
  }
  usable(lane) { return !this.closed && this.lanes.has(lane) && !lane.closed }
  async ready(lane, route) {
    if (!this.usable(lane)) throw new Error('连接已关闭')
    if (!this.current) {
      this.select(lane, 'ws', route)
    } else if (lane.local) {
      // A different device peer owns the loopback socket. Keep servicing the
      // remote lane while outstanding operations from that peer complete.
      while (this.usable(lane) && this.business.size) await Promise.allSettled([...this.business])
      await this.move(lane, 'ws', 'loopback')
    } else {
      this.discard(lane)
      return
    }
    if (!lane.local) this.probe(lane)
  }
  select(lane, path, route) {
    const previous = this.current
    this.current = lane
    this.path = path
    this.route = route
    this.cb.route?.(route)
    if (lane.local) {
      for (const other of this.lanes) if (other !== lane) this.discard(other)
    }
    if (previous) this.event({ event: 'invalidate' })
  }
  async move(lane, path, route) {
    // Pause new sends until the two endpoints agree on the active route.
    // Existing requests finish on the old path and are never replayed.
    while (this.switching) await this.switching.catch(() => {})
    if (!this.usable(lane) || (this.current?.local && !lane.local)) return
    if (this.current === lane && this.path === path) return
    const switching = (async () => {
      if (path === 'rtc' && lane.trickle) await lane.request('route.barrier', {}, 'ws', 3500)
      else if (route !== 'relay') await Promise.allSettled([...this.business])
      if (!this.usable(lane)) throw new Error('连接已断开')
      if (path === 'rtc' && lane.dc?.readyState !== 'open') throw new Error('直连已断开')
      if (!lane.local) {
        const result = await lane.request('activate', {}, path, 3500)
        route = result.route
      } else if (this.terminal) {
        await lane.request('terminal.attach', this.terminal, path)
      }
      if (!this.usable(lane)) throw new Error('连接已断开')
      if (path === 'rtc' && lane.dc?.readyState !== 'open') throw new Error('直连已断开')
      this.select(lane, path, route)
    })()
    this.switching = switching
    try { await switching } finally { if (this.switching === switching) this.switching = null }
  }
  probe(lane) {
    if (!this.usable(lane) || this.route !== 'relay' || lane.probing || !window.RTCPeerConnection) return
    clearTimeout(this.retry)
    lane.probing = true
    void (async () => {
      try {
        const attempt = lane.initialDirect || lane.negotiate()
        lane.initialDirect = null
        await attempt
        await this.move(lane, 'rtc')
        if (this.route === 'lan' || this.route === 'wan') this.retryDelay = 2000
      } catch {
        lane.dropRTC()
      } finally {
        lane.probing = false
        this.scheduleProbe(lane)
      }
    })()
  }
  scheduleProbe(lane) {
    clearTimeout(this.retry)
    if (!this.usable(lane) || this.route !== 'relay') return
    this.retry = setTimeout(() => this.probe(lane), this.retryDelay)
    this.retryDelay = Math.min(this.retryDelay * 2, 60000)
  }
  directLost(lane) {
    if (this.current !== lane || this.path !== 'rtc') return
    if (lane.ws?.readyState !== WebSocket.OPEN) return this.laneLost(lane)
    void this.move(lane, 'ws', 'relay').then(() => {
      if (this.current !== lane || this.route !== 'relay') return
      lane.recoverDecisions()
      this.scheduleProbe(lane)
    }).catch(() => this.laneLost(lane))
  }
  event(msg) {
    if (msg.event === 'delta') this.cb.delta(msg)
    if (['changed', 'invalidate'].includes(msg.event)) this.cb.changed()
    if (['fs', 'terminal', 'invalidate'].includes(msg.event))
      this.dispatchEvent(new CustomEvent(msg.event, { detail: msg }))
  }
  async request(op, args = {}, _path, ms = 30000) {
    while (this.switching) await this.switching.catch(() => {})
    const lane = this.current
    if (!lane || !this.usable(lane)) throw new Error('连接已断开')
    const reply = lane.request(op, args, this.path, ms)
    this.business.add(reply)
    try {
      const value = await reply
      if (op === 'terminal.open' || op === 'terminal.attach') this.terminal = { project: args.project, terminal: args.terminal }
      if (op === 'terminal.close') this.terminal = null
      return value
    } finally { this.business.delete(reply) }
  }
  discard(lane) {
    this.lanes.delete(lane)
    lane.close()
  }
  laneLost(lane) {
    if (!this.usable(lane)) return
    if (this.current === lane) this.lost()
    else this.discard(lane)
  }
  lost() {
    if (this.closed) return
    this.close()
    this.cb.lost()
  }
  close() {
    this.closed = true
    document.removeEventListener('visibilitychange', this.resume)
    window.removeEventListener('online', this.resume)
    clearTimeout(this.retry)
    for (const lane of this.lanes) this.discard(lane)
  }
}
