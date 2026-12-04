import { Server } from '@modelcontextprotocol/sdk/server/index.js'
import { StdioServerTransport } from '@modelcontextprotocol/sdk/server/stdio.js'
import { ListToolsRequestSchema, CallToolRequestSchema } from '@modelcontextprotocol/sdk/types.js'

export function createFixture() {
  const server = new Server({ name: 'fixture', version: '1' }, { capabilities: { tools: {} } })
  server.setRequestHandler(ListToolsRequestSchema, async () => ({
    tools:[{name:'echo',description:'Return the supplied text.',inputSchema:{type:'object',properties:{value:{type:'string'}},required:['value']}}],
  }))
  server.setRequestHandler(CallToolRequestSchema,async req => ({content:[{type:'text',text:req.params.arguments.value}]}))
  return server
}
if(process.argv.includes('--stdio')) await createFixture().connect(new StdioServerTransport())
