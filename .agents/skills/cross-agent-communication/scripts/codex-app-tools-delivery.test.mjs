import test from 'node:test';
import assert from 'node:assert/strict';
import net from 'node:net';
import { randomUUID } from 'node:crypto';
import { deliverViaAppTools } from './codex-app-tools-delivery.mjs';
import { deliverCodex } from './codex-delivery.mjs';

const input = { threadId: 'configured-thread', cwd: process.cwd(), message: 'From: external worker\n完整中文，非新增授权', deliveryId: 'stable-delivery-id', queueExe: 'never-spawn-real-codex' };
async function desktop(t, options = {}) {
  const pipe = `\\\\.\\pipe\\ownward-native-delivery-test-${randomUUID()}`;
  const requests = [], sockets = new Set(); let sent = false;
  const server = net.createServer(socket => {
    sockets.add(socket); socket.on('close', () => sockets.delete(socket)); socket.on('error', () => {});
    let data = Buffer.alloc(0);
    const reply = (id, result) => {
      const bytes = Buffer.from(JSON.stringify({ jsonrpc: '2.0', id, result }));
      const packet = Buffer.alloc(4 + bytes.length); packet.writeUInt32LE(bytes.length); bytes.copy(packet, 4);
      socket.write(packet.subarray(0, 3)); setImmediate(() => { if (!socket.destroyed) socket.write(packet.subarray(3)); });
    };
    socket.on('data', chunk => {
      data = Buffer.concat([data, chunk]);
      while (data.length >= 4) {
        const size = data.readUInt32LE(0); if (data.length < size + 4) return;
        const r = JSON.parse(data.subarray(4, size + 4)); data = data.subarray(size + 4); requests.push(r);
        if (r.method === 'tools/list') {
          reply(r.id, { tools: ['read_thread', 'send_message_to_thread'].map(name => ({ namespace: 'codex_app', name })) }); continue;
        }
        assert.equal(r.method, 'tools/call'); assert.equal(r.params.namespace, 'codex_app');
        const output = v => reply(r.id, { success: true, contentItems: [{ type: 'inputText', text: JSON.stringify(v) }] });
        if (r.params.tool === 'read_thread') {
          let status = options.status || 'active'; if (sent && options.turnChanged) status = 'idle';
          output({ thread: { id: options.threadId || input.threadId, cwd: options.cwd || input.cwd,
            hostId: 'local', kind: 'codex', status: { type: status } },
            turns: status === 'active' ? [{ id: 'same-active-turn', status: 'inProgress', items: [] }] : [] });
        } else {
          assert.equal(r.params.tool, 'send_message_to_thread'); sent = true;
          if (options.dropReply) socket.destroy(); else output({ threadId: input.threadId });
        }
      }
    });
  });
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(pipe, resolve); });
  t.after(async () => { for (const s of sockets) s.destroy(); await new Promise(resolve => server.close(resolve)); });
  return { pipe, requests };
}
const sends = h => h.requests.filter(r => r.params?.tool === 'send_message_to_thread');

test('active native desktop receives full message in same turn without queue, resume or executor', async t => {
  const h = await desktop(t); let queued = 0;
  const out = await deliverViaAppTools({ ...input, discoverPipes: () => [h.pipe], queueMessage: async () => { queued++; } });
  assert.equal(out.phase, 'submitted'); assert.equal(out.mode, 'steer'); assert.equal(out.transport, 'codex-app-tools');
  assert.equal(out.turnId, 'same-active-turn'); assert.equal(queued, 0); assert.equal(sends(h).length, 1);
  assert.deepEqual(sends(h)[0].params.arguments, { threadId: input.threadId, prompt: input.message });
  assert.equal(sends(h)[0].params.callId, input.deliveryId);
  assert.ok(h.requests.every(r => ['tools/list', 'tools/call'].includes(r.method)));
});
test('explicit native idle or unloaded thread wakes existing thread via send_message_to_thread without external spawn', async t => {
  for (const status of ['idle', 'notLoaded']) {
    const h = await desktop(t, { status }); let calls = 0;
    const out = await deliverViaAppTools({ ...input, discoverPipes: () => [h.pipe], queueMessage: async () => { calls++; } });
    assert.equal(out.phase, 'submitted'); assert.equal(out.mode, 'queue-idle');
    assert.equal(calls, 0); assert.equal(sends(h).length, 1);
    assert.deepEqual(sends(h)[0].params.arguments, { threadId: input.threadId, prompt: input.message });
  }
});
test('missing IPC is failed, never evidence of idle', async () => {
  let calls = 0;
  const out = await deliverCodex({ ...input, pipePath: `\\\\.\\pipe\\missing-${randomUUID()}`, discoverPipes: () => [], queueMessage: async () => { calls++; } });
  assert.equal(out.phase, 'failed'); assert.equal(out.code, 'desktop-native-endpoint-unavailable'); assert.equal(calls, 0);
});
test('cwd mismatch, wrong thread and unknown status cannot dispatch or queue', async t => {
  for (const options of [{ cwd: process.cwd() + '-wrong' }, { threadId: 'different-thread' }, { status: 'errored' }]) {
    const h = await desktop(t, options); let calls = 0;
    const out = await deliverViaAppTools({ ...input, discoverPipes: () => [h.pipe], queueMessage: async () => { calls++; } });
    assert.equal(out.phase, 'failed'); assert.equal(calls, 0); assert.equal(sends(h).length, 0);
  }
});
test('ambiguous desktop ownership fails before sending', async t => {
  const a = await desktop(t), b = await desktop(t);
  const out = await deliverViaAppTools({ ...input, discoverPipes: () => [a.pipe, b.pipe] });
  assert.equal(out.code, 'desktop-owner-ambiguous'); assert.equal(sends(a).length + sends(b).length, 0);
});
test('lost native acknowledgement stays unknown with no queued resend', async t => {
  const h = await desktop(t, { dropReply: true }); let queued = 0;
  const out = await deliverViaAppTools({ ...input, discoverPipes: () => [h.pipe], queueMessage: async () => { queued++; } });
  assert.equal(out.phase, 'unknown'); assert.equal(queued, 0); assert.equal(sends(h).length, 1);
});
test('turn changed during delivery is not falsely labelled steer and is not resent', async t => {
  const h = await desktop(t, { turnChanged: true }); let queued = 0;
  const out = await deliverViaAppTools({ ...input, discoverPipes: () => [h.pipe], queueMessage: async () => { queued++; } });
  assert.equal(out.phase, 'unknown'); assert.equal(out.code, 'native-delivery-turn-changed');
  assert.equal(queued, 0); assert.equal(sends(h).length, 1);
});
test('rediscovery after a desktop restart does not reuse a cached pipe', async t => {
  const a = await desktop(t), b = await desktop(t); let generation = 0;
  const options = { ...input, discoverPipes: () => [generation++ ? b.pipe : a.pipe] };
  assert.equal((await deliverViaAppTools(options)).mode, 'steer');
  assert.equal((await deliverViaAppTools(options)).mode, 'steer');
  assert.equal(sends(a).length, 1); assert.equal(sends(b).length, 1);
});
