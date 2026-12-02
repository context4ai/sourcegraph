import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createServer as createTCP } from 'node:net';
import { createServer as createTLS } from 'node:https';
import { spawn, spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { order, useFetch } from './transport.js';

// A self-signed certificate for sg.test.
function certificate() {
  const dir = mkdtempSync(join(tmpdir(), 'sg-tls-'));
  const r = spawnSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1', '-subj', '/CN=sg.test', '-addext', 'subjectAltName=DNS:sg.test', '-keyout', join(dir, 'key.pem'), '-out', join(dir, 'cert.pem')]);
  assert.equal(r.status, 0, String(r.stderr));
  return { key: readFileSync(join(dir, 'key.pem'), 'utf8'), cert: readFileSync(join(dir, 'cert.pem'), 'utf8') };
}

// The same port on two addresses: 127.0.0.1 accepts TCP and never speaks TLS
// (the reported network), ::1 is a working HTTPS site.
async function sites(tls: { key: string; cert: string }) {
  const seen: string[] = [];
  const silent = createTCP(() => { /* accept, say nothing */ });
  await new Promise<void>(r => silent.listen(0, '127.0.0.1', r));
  const port = (silent.address() as any).port;
  const good = createTLS(tls, (req, res) => { seen.push(`${req.method} ${req.url} ${req.headers.authorization || ''}`); res.setHeader('Content-Type', 'application/json'); res.end('{"ok":true}'); });
  await new Promise<void>(r => good.listen({ host: '::1', port, ipv6Only: true }, r));
  return { port, seen, close: () => { silent.close(); good.close(); } };
}

// Runs a scenario with the bundled client under node; it prints JSON.
async function underNode(scenario: string, env: Record<string, string>): Promise<any> {
  const dir = mkdtempSync(join(tmpdir(), 'sg-tr-'));
  for (const f of ['api.ts', 'transport.ts']) {
    const built = spawnSync(process.execPath, ['build', fileURLToPath(new URL(f, import.meta.url)), '--target', 'node', '--outdir', dir]);
    assert.equal(built.status, 0, String(built.stderr));
  }
  const file = join(dir, 'run.mjs');
  writeFileSync(file, `import { Client } from ${JSON.stringify(join(dir, 'api.js'))};\nimport { connectTLS } from ${JSON.stringify(join(dir, 'transport.js'))};\nconst out = {};\ntry { ${scenario} } catch (e) { out.error = { code: e.code, unsent: e.unsent, message: e.message }; }\nconsole.log(JSON.stringify(out));`);
  return new Promise((resolve, reject) => {
    const p = spawn('node', [file], { env: { ...process.env, ...env } });
    let out = '';
    p.stdout.on('data', d => { out += d; });
    p.stderr.on('data', d => { out += d; });
    p.on('close', () => { try { resolve(JSON.parse(out.trim().split('\n').pop()!)); } catch { reject(new Error(out)); } });
  });
}

const transportFor = `const remembered = {};
const transport = (host = 'sg.test') => ({
  lookup: async () => [{ address: '127.0.0.1', family: 4 }, { address: '::1', family: 6 }],
  ca: process.env.CA, staggerMs: 200, attemptMs: 2000,
  preferred: { get: h => remembered[h], set: (h, f) => { remembered[h] = f; } },
});`;

test('a site whose IPv4 address connects but never completes TLS is reached over IPv6, which is remembered', async () => {
  const tls = certificate();
  const s = await sites(tls);
  try {
    const r = await underNode(`${transportFor}
      const c = new Client('https://sg.test:' + process.env.PORT, 'sgk_t', undefined, transport());
      let t = Date.now();
      out.first = await c.call('/v1/x', { body: { a: 1 } }); out.firstMs = Date.now() - t;
      out.remembered = remembered['sg.test'];
      t = Date.now();
      out.second = await c.call('/v1/y'); out.secondMs = Date.now() - t;`, { PORT: String(s.port), CA: tls.cert });
    assert.deepEqual(r.first, { ok: true }, JSON.stringify(r));
    assert.ok(r.firstMs < 1500, `first call took ${r.firstMs} ms`);
    assert.equal(r.remembered, 6);
    assert.ok(r.secondMs < 150, `remembered family still waited ${r.secondMs} ms`);
    assert.deepEqual(s.seen, ['POST /v1/x Bearer sgk_t', 'GET /v1/y Bearer sgk_t']);
  } finally { s.close(); }
});

test('the certificate is still verified for the site name', async () => {
  const tls = certificate();
  const s = await sites(tls);
  try {
    const r = await underNode(`${transportFor}
      await connectTLS('other.test', Number(process.env.PORT), transport('other.test'));`, { PORT: String(s.port), CA: tls.cert });
    assert.equal(r.error.code, 'ECONNECT_FAILED');
    assert.match(r.error.message, /::1 ERR_TLS_CERT_ALTNAME_INVALID/);
    assert.match(r.error.message, /127\.0\.0\.1 TLS_HANDSHAKE_TIMEOUT/);
  } finally { s.close(); }
});

test('when no address completes TLS the request is reported unsent and goes to the other entry', async () => {
  const tls = certificate();
  const s = await sites(tls);
  try {
    const r = await underNode(`${transportFor}
      const t = { ...transport(), lookup: async () => [{ address: '127.0.0.1', family: 4 }] };
      const c = new Client('https://sg.test:' + process.env.PORT, undefined, { site: 'https://sg.test:' + process.env.PORT, onSwitch: () => { out.switched = true; } }, t);
      try { await c.call('/v1/x'); } catch (e) { out.err = { code: e.code, unsent: e.unsent, message: e.message }; }`, { PORT: String(s.port), CA: tls.cert });
    assert.equal(r.err.code, 'NETWORK_ERROR');
    assert.equal(r.err.unsent, true);
    assert.match(r.err.message, /127\.0\.0\.1 TLS_HANDSHAKE_TIMEOUT/);
    assert.match(r.err.message, /cannot be reached either/);
  } finally { s.close(); }
});

test('addresses alternate between families, starting with the remembered one', () => {
  const a = [{ address: 'a4', family: 4 }, { address: 'b4', family: 4 }, { address: 'a6', family: 6 }];
  assert.deepEqual(order(a).map(x => x.address), ['a4', 'a6', 'b4']);
  assert.deepEqual(order(a, 6).map(x => x.address), ['a6', 'a4', 'b4']);
  assert.deepEqual(order(a, 6).length, 3);
});

test('fetch is kept only when it is told to use the environment proxy', () => {
  assert.equal(useFetch({}, []), false);
  assert.equal(useFetch({ HTTPS_PROXY: 'http://p:8080' }, []), false);
  assert.equal(useFetch({ HTTPS_PROXY: 'http://p:8080', NODE_USE_ENV_PROXY: '1' }, []), true);
  assert.equal(useFetch({ http_proxy: 'http://p:8080' }, ['--use-env-proxy']), true);
});
