import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { spawn, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { advise, diagnose, networkDetail, type Diagnosis } from './network.js';

const base = (addresses: Diagnosis['addresses'], https: Diagnosis['https'] = { ok: true, status: 200, ms: 1 }): Diagnosis =>
  ({ site: 'https://example.test', node: 'v20', family_fallback: true, addresses, https, advice: [] });

test('advise names the family that does not answer and what MCP clients need', () => {
  const d = base([{ address: '10.0.0.1', family: 4, ok: false, error: 'ETIMEDOUT' }, { address: 'fd00::1', family: 6, ok: true, ms: 5 }]);
  const out = advise(d);
  assert.match(out[0], /IPv4 addresses do not answer here; IPv6 does\. The CLI switches to IPv6 automatically/);
  assert.match(out[1], /NODE_OPTIONS=--network-family-autoselection/);
  assert.match(advise({ ...d, family_fallback: false })[0], /Remove --no-network-family-autoselection/);
});

test('advise suggests other sites when nothing answers, and reports a site that is not ready', () => {
  const down = base([{ address: 'fd00::1', family: 6, ok: false, error: 'ENETUNREACH' }], { ok: false, ms: 1, error: 'ENETUNREACH' });
  assert.match(advise(down, ['sg-prod'])[0], /No address .* sourcegraph doctor --site sg-prod/);
  assert.match(advise({ ...base([]), dns_error: 'ENOTFOUND' })[0], /does not resolve/);
  const busy = base([{ address: '127.0.0.1', family: 4, ok: true, ms: 1 }], { ok: false, status: 503, ms: 1 });
  assert.match(advise(busy)[0], /HTTP 503/);
  assert.deepEqual(advise(base([{ address: '127.0.0.1', family: 4, ok: true, ms: 1 }])), ['The site is reachable from here.']);
});

test('networkDetail lists every address that was tried', () => {
  const cause = Object.assign(new AggregateError([Object.assign(new Error('a'), { address: '10.0.0.1', code: 'ETIMEDOUT' }), Object.assign(new Error('b'), { address: 'fd00::1', code: 'ENETUNREACH' })]), { code: 'ETIMEDOUT' });
  assert.equal(networkDetail(Object.assign(new TypeError('fetch failed'), { cause })), 'ETIMEDOUT (tried 10.0.0.1 ETIMEDOUT, fd00::1 ENETUNREACH)');
  assert.equal(networkDetail(Object.assign(new TypeError('fetch failed'), { cause: { code: 'UND_ERR_CONNECT_TIMEOUT' } })), 'UND_ERR_CONNECT_TIMEOUT');
});

test('diagnose checks a live site end to end and the sign-in', async () => {
  const server = createServer((req, res) => { res.statusCode = req.url === '/readyz' ? 200 : 404; res.end('ok'); });
  await new Promise<void>(r => server.listen(0, '127.0.0.1', r));
  const url = `http://127.0.0.1:${(server.address() as any).port}`;
  try {
    const d = await diagnose(url, async () => ({ user: { name: 'u', role: 'user' } }));
    assert.equal(d.addresses.length, 1);
    assert.ok(d.addresses[0].ok);
    assert.equal(d.https.status, 200);
    assert.equal(d.sign_in?.user, 'u (user)');
    const bad = await diagnose(url, async () => { throw Object.assign(new Error('x'), { status: 401 }); });
    assert.match(bad.advice.join('\n'), /sourcegraph login/);
  } finally { server.close(); }
});

// The client under Node (its fetch and errors differ from Bun's): bundle
// api.ts and run a scenario in a node process; it prints JSON.
async function underNode(scenario: string, env: Record<string, string>): Promise<any> {
  const dir = mkdtempSync(join(tmpdir(), 'sg-net-'));
  const built = spawnSync(process.execPath, ['build', fileURLToPath(new URL('api.ts', import.meta.url)), '--target', 'node', '--outdir', dir]);
  assert.equal(built.status, 0, String(built.stderr));
  const script = `import { Client, ApiError } from ${JSON.stringify(join(dir, 'api.js'))};\nconst out = {};\ntry { ${scenario} } catch (e) { out.error = { code: e.code, unsent: e.unsent, message: e.message }; }\nconsole.log(JSON.stringify(out));`;
  const file = join(dir, 'run.mjs');
  writeFileSync(file, script);
  return new Promise((resolve, reject) => {
    const p = spawn('node', [file], { env: { ...process.env, ...env } });
    let out = '';
    p.stdout.on('data', d => { out += d; });
    p.stderr.on('data', d => { out += d; });
    p.on('close', () => { try { resolve(JSON.parse(out.trim().split('\n').pop()!)); } catch { reject(new Error(out)); } });
  });
}

async function listen(handler: (req: any, res: any) => void) {
  const server = createServer(handler);
  await new Promise<void>(r => server.listen(0, '127.0.0.1', r));
  return { url: `http://127.0.0.1:${(server.address() as any).port}`, close: () => server.close() };
}

async function deadUrl() {
  const s = await listen(() => {});
  s.close(); // nobody listens there any more: connection refused
  return s.url;
}

test('a site that cannot be reached is switched to the other entry of the same service', async () => {
  const seen: string[] = [];
  const live = await listen((req, res) => { seen.push(`${req.method} ${req.url} ${req.headers.authorization || ''}`); res.setHeader('Content-Type', 'application/json'); res.end('{"ok":true}'); });
  const dead = await deadUrl(), dead2 = await deadUrl();
  try {
    const r = await underNode(`
      const switched = [];
      const c = new Client(process.env.DEAD, undefined, { site: process.env.LIVE, token: 'sgk_alt', onSwitch: (to, why) => switched.push(to + ' ' + why) });
      out.first = await c.call('/v1/x', { body: { a: 1 } });
      await c.call('/v1/y');
      out.site = c.site; out.switched = switched;
      const both = new Client(process.env.DEAD, undefined, { site: process.env.DEAD2 });
      try { await both.call('/v1/x'); } catch (e) { out.both = { code: e.code, message: e.message }; }`, { DEAD: dead, DEAD2: dead2, LIVE: live.url });
    assert.deepEqual(r.first, { ok: true });
    assert.equal(r.site, live.url);
    assert.equal(r.switched.length, 1);
    assert.match(r.switched[0], /ECONNREFUSED/);
    assert.deepEqual(seen, ['POST /v1/x Bearer sgk_alt', 'GET /v1/y Bearer sgk_alt']);
    assert.equal(r.both.code, 'NETWORK_ERROR');
    assert.match(r.both.message, /cannot be reached either/);
  } finally { live.close(); }
});

test('a request the server may have received is never sent to the other entry', async () => {
  let other = 0;
  const drop = await listen(req => { req.socket.destroy(); });
  const live = await listen((_req, res) => { other++; res.end('{}'); });
  try {
    const r = await underNode(`const c = new Client(process.env.DROP, undefined, { site: process.env.LIVE }); await c.call('/v1/x', { body: {} });`, { DROP: drop.url, LIVE: live.url });
    assert.equal(r.error.code, 'NETWORK_ERROR');
    assert.equal(r.error.unsent, false);
    assert.equal(other, 0);
  } finally { drop.close(); live.close(); }
});

test('advise names a family that connects but does not complete TLS', () => {
  const d = base([
    { address: '10.0.0.1', family: 4, ok: true, ms: 5, tls: { ok: false, error: 'TLS_HANDSHAKE_TIMEOUT' } },
    { address: 'fd00::1', family: 6, ok: true, ms: 5, tls: { ok: true, ms: 20 } },
  ]);
  const out = advise(d);
  assert.match(out[0], /IPv4 addresses accept connections here but do not complete TLS; IPv6 does/);
  assert.match(out[1], /--dns-result-order=ipv6first/);
  const none = base([{ address: '10.0.0.1', family: 4, ok: true, ms: 5, tls: { ok: false, error: 'TLS_HANDSHAKE_TIMEOUT' } }], { ok: false, ms: 1, error: 'x' });
  assert.match(advise(none, ['cn'])[0], /no address completes TLS.*sourcegraph doctor --site cn/);
});
