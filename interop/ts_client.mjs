// Interop check: the official TypeScript MCP SDK client against a finemcp server.
// Usage: node interop/ts_client.mjs http://127.0.0.1:PORT/ [pin|auto|legacy]
// Requires: npm i @modelcontextprotocol/client@^2.4
import { Client, StreamableHTTPClientTransport } from '@modelcontextprotocol/client';
import assert from 'node:assert';

const mode = process.argv[3] ?? 'pin';
const negotiation = { pin: { pin: '2026-07-28' }, auto: 'auto', legacy: 'legacy' }[mode];
const want = mode === 'legacy' ? 'handshake' : '2026-07-28';
const client = new Client(
  { name: 'interop-ts', version: '0.0.0' },
  { versionNegotiation: { mode: negotiation }, capabilities: { elicitation: {}, roots: {}, sampling: {} } },
);
client.setRequestHandler('roots/list', async () => ({ roots: [{ uri: 'file:///work' }, { uri: 'file:///data' }] }));
client.setRequestHandler('sampling/createMessage', async () => ({
  role: 'assistant',
  content: { type: 'text', text: 'hi' },
  model: 'interop-model',
}));
client.setRequestHandler('elicitation/create', async (req) => {
  assert.strictEqual(req.params.message, 'Proceed?');
  return { action: 'accept', content: { proceed: true } };
});
await client.connect(new StreamableHTTPClientTransport(new URL(process.argv[2])));

const tools = await client.listTools();
assert.deepStrictEqual(tools.tools.map((t) => t.name).filter((n) => !n.startsWith('extra-')).sort(), ['confirm', 'echo', 'progress', 'roots', 'sample', 'touch', 'version']);

for (const region of ['eu-west', 'ünïcode']) {
  const r = await client.callTool({ name: 'echo', arguments: { text: 'hi', region } });
  assert.ok(!r.isError, JSON.stringify(r));
  console.log('echo:', JSON.stringify(r.content));
}
const v = await client.callTool({ name: 'version', arguments: {} });
assert.strictEqual(v.content[0].text, want);
// Legacy mode has no MRTR: the server asks over a server-to-client request,
// which this plain HTTP server cannot deliver, so only check the modern eras.
if (mode !== 'legacy') {
  const c = await client.callTool({ name: 'confirm', arguments: {} });
  assert.ok(!c.isError, JSON.stringify(c));
  assert.strictEqual(c.content[0].text, 'confirmed');
  console.log('confirm:', c.content[0].text);
  const roots = await client.callTool({ name: 'roots', arguments: {} });
  assert.deepStrictEqual(roots.content[0].text.split(',').sort(), ['file:///data', 'file:///work']);
  const smp = await client.callTool({ name: 'sample', arguments: {} });
  assert.strictEqual(smp.content[0].text, 'interop-model');
  console.log('roots+sample ok');
}
const seen = [];
const r = await client.callTool({ name: 'progress', arguments: {} }, { onprogress: (p) => seen.push(p.progress) });
assert.ok(!r.isError, JSON.stringify(r));
console.log('progress:', seen);
await client.close();
console.log('OK', mode);
