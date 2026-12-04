const sessionKey = 'iagent-browser.account'
let session
try {
  session = JSON.parse(sessionStorage.getItem(sessionKey))
} catch {}
let renewing

async function request(path, body, token) {
  const headers = { Accept: 'application/json' }
  if (body) headers['Content-Type'] = 'application/json'
  if (token) headers.Authorization = `Bearer ${token}`
  const res = await fetch(`/api/account/${path}`, {
    method: body ? 'POST' : 'GET',
    headers,
    body: body ? JSON.stringify(body) : undefined,
    cache: 'no-store',
    signal: AbortSignal.timeout(25000),
  })
  const packet = await res.json()
  if (!res.ok || packet.code !== 0)
    throw new Error(packet.message || packet.error || `iAgent 返回 HTTP ${res.status}`)
  return packet.data
}
function remember(data, previous) {
  if (!data.access_token || !(data.user || previous?.user)?.id) throw new Error('iAgent 登录响应缺少账号信息')
  session = {
    user: data.user || previous.user,
    access: data.access_token,
    refresh: data.refresh_token || previous?.refresh,
    expires: Date.now() + (data.expires_in || 3600) * 1000,
  }
  sessionStorage.setItem(sessionKey, JSON.stringify(session))
  return session.user
}
export async function login(email, password) {
  const data = await request('login', { email: email.trim(), password })
  return data.requires_2fa ? { challenge: data.temp_token } : { user: remember(data) }
}
export async function secondFactor(challenge, code) {
  return remember(await request('login/2fa', { temp_token: challenge, totp_code: code.trim() }))
}
export async function access(force = false) {
  if (!session) throw new Error('请登录 iAgent 账号')
  if (!force && session.expires > Date.now() + 30000) return session.access
  if (!session.refresh) throw new Error('登录已过期，请重新登录')
  if (!renewing) {
    const current = session
    renewing = request('refresh', { refresh_token: current.refresh })
      .then((data) => {
        if (session !== current) throw new Error('账号已切换')
        remember(data, current)
        return session.access
      })
      .finally(() => {
        renewing = undefined
      })
  }
  return renewing
}
export async function restore() {
  if (!session) return null
  try {
    return await request('me', null, await access())
  } catch {
    try {
      return await request('me', null, await access(true))
    } catch {
      clearAccount()
      return null
    }
  }
}
function clearAccount() {
  session = undefined
  sessionStorage.removeItem(sessionKey)
}
export function logout() {
  const refresh = session?.refresh
  clearAccount()
  if (refresh) void request('logout', { refresh_token: refresh }).catch(() => {})
}
async function deviceRequest(path, method = 'GET') {
  function send(token) {
    return fetch(path, {
      method,
      headers: { Authorization: `Bearer ${token}` },
      cache: 'no-store',
      signal: AbortSignal.timeout(25000),
    })
  }
  let r = await send(await access())
  if (r.status === 401) r = await send(await access(true))
  if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || '设备请求失败，请重试')
  return r.json()
}
export const devices = () => deviceRequest('/api/devices')
export const addDevice = () => deviceRequest('/api/device-keys', 'POST')
