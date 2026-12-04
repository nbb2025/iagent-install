import { Client } from '@modelcontextprotocol/sdk/client/index.js'
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js'
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js'

export async function withMcp(config, cwd, outerSignal, task, authProvider) {
  const signal = AbortSignal.any([AbortSignal.timeout(60000), ...(outerSignal ? [outerSignal] : [])])
  signal.throwIfAborted()
  const client = new Client({ name: 'iAgent', version: '1.0.0' })
  const transport = config.transport === 'stdio'
    ? new StdioClientTransport({ command: config.command, args: config.args, env: config.env, cwd, stderr: 'ignore' })
    : new StreamableHTTPClientTransport(new URL(config.url), {
      authProvider, requestInit: { headers: config.headers, redirect: 'error' },
      fetch: (input, init) => fetch(input, { ...init, signal: AbortSignal.any([signal, ...(init?.signal ? [init.signal] : [])]) }),
    })
  try {
    await client.connect(transport, { signal, timeout: 12000 })
    return await task(client, signal)
  } catch (error) {
    if (signal.aborted) throw new Error('MCP 请求已取消或超时')
    // SDK errors from a remote server or failed spawn can contain URLs, arguments or credentials.
    const code = error?.status ?? error?.code
    const suffix = /^(-?\d{1,6}|ENOENT|EACCES|ECONNREFUSED|ENOTFOUND)$/.test(String(code)) ? ' (' + code + ')' : ''
    throw new Error('MCP 通信失败，请检查设备上的命令、连接地址与认证配置' + suffix)
  } finally {
    if (config.transport === 'http' && transport.sessionId && !signal.aborted) await transport.terminateSession().catch(() => {})
    await transport.close().catch(() => {})
    await client.close().catch(() => {})
  }
}

export function discoverMcp(config, cwd, authProvider) {
  return withMcp(config, cwd, AbortSignal.timeout(18000), async (client, signal) => {
    const tools = []
    const cursors = new Set()
    let cursor
    do {
      const page = await client.listTools({ cursor }, { signal, timeout: 10000 })
      for (const tool of page.tools) {
        if (!tool.name || tool.name.length > 256 || !tool.inputSchema || tool.inputSchema.type !== 'object') throw new Error('工具格式无效')
        tools.push({ name: tool.name, description: tool.description?.slice(0, 2048) || '', inputSchema: tool.inputSchema })
      }
      cursor = page.nextCursor
      if (tools.length > 128 || cursors.has(cursor) || JSON.stringify(tools).length > 512000) throw new Error('工具列表过大或无效')
      cursors.add(cursor)
    } while (cursor)
    return tools
  }, authProvider)
}
