// Interop check: the official TypeScript MCP SDK client against a finemcp server.
// Usage: node interop/ts_client.mjs http://127.0.0.1:PORT/ [pin|auto|legacy]
// Requires: npm i @modelcontextprotocol/client@^2.4
import { Client, StreamableHTTPClientTransport } from '@modelcontextprotocol/client';
import assert from 'node:assert';

const mode = process.argv[3] ?? 'pin';
const negotiation = { pin: { pin: '2026-07-28' }, auto: 'auto', legacy: 'legacy' }[mode];
const want = mode === 'legacy' ? 'handshake' : '2026-07-28';
const client = new Client({ name: 'interop-ts', version: '0.0.0' }, { versionNegotiation: { mode: negotiation } });
await client.connect(new StreamableHTTPClientTransport(new URL(process.argv[2])));

const tools = await client.listTools();
assert.deepStrictEqual(tools.tools.map((t) => t.name).sort(), ['echo', 'progress', 'version']);

for (const region of ['eu-west', 'ünïcode']) {
  const r = await client.callTool({ name: 'echo', arguments: { text: 'hi', region } });
  assert.ok(!r.isError, JSON.stringify(r));
  console.log('echo:', JSON.stringify(r.content));
}
const v = await client.callTool({ name: 'version', arguments: {} });
assert.strictEqual(v.content[0].text, want);
const seen = [];
const r = await client.callTool({ name: 'progress', arguments: {} }, { onprogress: (p) => seen.push(p.progress) });
assert.ok(!r.isError, JSON.stringify(r));
console.log('progress:', seen);
await client.close();
console.log('OK', mode);
