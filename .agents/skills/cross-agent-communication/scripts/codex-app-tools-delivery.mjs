import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { createHash } from 'node:crypto';

const MAX_FRAME = 8 * 1024 * 1024;
const fault = code => Object.assign(new Error(code), { code });
export function discoverAppToolsPipes() {
  if (process.platform !== 'win32') return [];
  try {
    return fs.readdirSync('\\\\.\\pipe\\')
      .filter(n => /^codex-app-tools-[a-f0-9-]+$/i.test(n))
      .map(n => '\\\\.\\pipe\\' + n);
  } catch { return []; }
}

class DesktopPipe {
  constructor(pipePath, timeoutMs) {
    this.timeoutMs = timeoutMs; this.pending = new Map(); this.seq = 0; this.buffer = Buffer.alloc(0);
    this.socket = net.createConnection(pipePath);
    this.socket.on('error', e => this.fail(e));
    this.socket.on('close', () => this.fail(fault('native-pipe-closed')));
    this.socket.on('data', chunk => {
      this.buffer = Buffer.concat([this.buffer, chunk]);
      try {
        while (this.buffer.length >= 4) {
          const size = this.buffer.readUInt32LE(0);
          if (!size || size > MAX_FRAME) throw fault('invalid-native-frame');
          if (this.buffer.length < size + 4) return;
          const reply = JSON.parse(this.buffer.subarray(4, size + 4));
          this.buffer = this.buffer.subarray(size + 4);
          const pending = this.pending.get(reply.id);
          if (!pending) continue;
          this.pending.delete(reply.id); clearTimeout(pending.timer);
          if (reply.error) pending.reject(fault('native-request-rejected'));
          else pending.resolve(reply.result);
        }
      } catch { this.fail(fault('invalid-native-response')); this.socket.destroy(); }
    });
  }
  fail(error) {
    this.failure = error;
    for (const p of this.pending.values()) { clearTimeout(p.timer); p.reject(error); }
    this.pending.clear();
  }
  request(method, params, beforeWrite) {
    if (this.failure) return Promise.reject(this.failure);
    const id = ++this.seq;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id); reject(fault('native-request-timeout')); this.socket.destroy();
      }, this.timeoutMs);
      this.pending.set(id, { resolve, reject, timer });
      try {
        const body = Buffer.from(JSON.stringify({ jsonrpc: '2.0', id, method, params }));
        if (body.length > MAX_FRAME) throw fault('native-request-too-large');
        const frame = Buffer.alloc(body.length + 4); frame.writeUInt32LE(body.length); body.copy(frame, 4);
        beforeWrite?.(); this.socket.write(frame);
      } catch (e) { this.pending.delete(id); clearTimeout(timer); reject(e); }
    });
  }
  async call(tool, args, context, beforeWrite) {
    // Use the installed first-party MCP desktop contract. Context anchors this
    // user-authorized adapter to its configured receiving Codex thread; the
    // external sender remains explicit in the unchanged message body.
    const result = await this.request('tools/call', {
      callerSource: 'codex', hostId: 'local', threadId: context.threadId,
      turnId: context.turnId || `mcp-turn-${context.id}`, callId: context.id,
      namespace: 'codex_app', tool, arguments: args,
    }, beforeWrite);
    if (result?.success !== true) throw fault('native-tool-rejected');
    const text = result.contentItems?.find(i => i.type === 'inputText')?.text;
    try { return JSON.parse(text); } catch { throw fault('invalid-native-tool-response'); }
  }
  async inspect(threadId, id) {
    const response = await this.call('read_thread', {
      threadId, includeTurns: true, turnLimit: 1, includeOutputs: false, maxOutputCharsPerItem: 1,
    }, { threadId, id });
    // Do not return or persist message history, tool outputs or prompt previews.
    return { id: response.thread?.id, kind: response.thread?.kind, hostId: response.thread?.hostId,
      cwd: response.thread?.cwd, status: response.thread?.status?.type,
      turnId: response.turns?.find(t => t.status === 'inProgress')?.id };
  }
  close() { this.fail(fault('native-client-closed')); this.socket.destroy(); }
}

const samePath = (a, b) => typeof a === 'string' && typeof b === 'string' &&
  (process.platform === 'win32' ? path.win32.resolve(a).toLowerCase() === path.win32.resolve(b).toLowerCase()
    : path.resolve(a) === path.resolve(b));

/** Discover a current native desktop host, bind the exact thread, then deliver.
 * Queueing is allowed only for an explicitly idle host, never a missing IPC.
 * No daemon, executor, model, permissions, credentials or extra thread is started.
 */
export async function deliverViaAppTools({ threadId, message, cwd, deliveryId, queueExe,
  timeoutMs = 6000, queueMessage, discoverPipes = discoverAppToolsPipes } = {}) {
  if (!threadId || !message || !cwd) return { phase: 'failed', code: 'missing-delivery-input' };
  let paths;
  try { paths = [...new Set(await discoverPipes())]; }
  catch { return { phase: 'failed', code: 'desktop-discovery-failed' }; }
  if (!paths.length) return { phase: 'failed', code: 'desktop-native-endpoint-unavailable' };
  if (paths.length > 8) return { phase: 'failed', code: 'desktop-native-discovery-ambiguous' };
  const id = deliveryId || createHash('sha256').update(`${threadId}\0${message}`).digest('hex');
  const matches = [], clients = [];
  let sent = false;
  try {
    // Discovery is read-only. Never select the first pipe merely because it exists.
    for (const pipe of paths) {
      const client = new DesktopPipe(pipe, timeoutMs); clients.push(client);
      try {
        const list = await client.request('tools/list', { threadStartKind: 'all' });
        if (!['read_thread', 'send_message_to_thread'].every(name =>
          list?.tools?.some(t => t.namespace === 'codex_app' && t.name === name))) continue;
        const meta = await client.inspect(threadId, `${id}-discover`);
        if (meta.id === threadId && meta.kind === 'codex' && meta.hostId === 'local' && samePath(meta.cwd, cwd)) {
          matches.push({ client, meta });
        }
      } catch { /* An unavailable or unrelated host is not evidence of idleness. */ }
    }
    if (matches.length !== 1) return { phase: 'failed', code: matches.length ? 'desktop-owner-ambiguous' : 'desktop-owner-unavailable' };
    const { client } = matches[0];
    // Refresh immediately before deciding to send; discovery can outlive a turn.
    const before = await client.inspect(threadId, `${id}-before`);
    if (before.id !== threadId || before.kind !== 'codex' || before.hostId !== 'local' || !samePath(before.cwd, cwd)) {
      return { phase: 'failed', code: 'desktop-owner-changed' };
    }
    if ((before.status === 'idle' || before.status === 'notLoaded') && !before.turnId) {
      const delivered = await client.call('send_message_to_thread', { threadId, prompt: message },
        { threadId, id }, () => { sent = true; });
      if (delivered.threadId !== threadId) return { phase: 'unknown', code: 'native-delivery-target-mismatch' };
      return { phase: 'submitted', mode: 'queue-idle', transport: 'codex-app-tools', clientUserMessageId: id };
    }
    if (before.status !== 'active' || !before.turnId) return { phase: 'failed', code: 'desktop-active-turn-unavailable' };
    const delivered = await client.call('send_message_to_thread', { threadId, prompt: message },
      { threadId, turnId: before.turnId, id }, () => { sent = true; });
    if (delivered.threadId !== threadId) return { phase: 'unknown', code: 'native-delivery-target-mismatch' };
    const after = await client.inspect(threadId, `${id}-after`);
    if (after.id !== threadId || after.status !== 'active' || after.turnId !== before.turnId || !samePath(after.cwd, cwd)) {
      return { phase: 'unknown', code: 'native-delivery-turn-changed', turnId: before.turnId };
    }
    return { phase: 'submitted', mode: 'steer', transport: 'codex-app-tools', turnId: before.turnId,
      clientUserMessageId: id };
  } catch (e) {
    return { phase: sent ? 'unknown' : 'failed', code: e?.code || 'native-delivery-error' };
  } finally { for (const client of clients) client.close(); }
}
