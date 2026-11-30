import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { spawn } from 'node:child_process';
import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const SHA = 'a'.repeat(40);

// A read API over a file of `total` lines that pages at `page` lines, like
// older (500) and current (2000) servers; it records each request body.
async function fakeServer(total: number, page: number, tweak: (q: any, r: any, n: number) => void = () => {}) {
  const requests: any[] = [];
  const server = createServer((req, res) => {
    let body = '';
    req.on('data', c => { body += c; });
    req.on('end', () => {
      const q = JSON.parse(body);
      requests.push(q);
      const start = q.StartLine, last = Math.min(q.EndLine, start + page - 1, total);
      const lines = [];
      for (let n = start; n <= last; n++) lines.push(`line ${n}\n`);
      const more = last < total;
      const r = { Path: q.Path, Commit: SHA, Content: lines.join(''), ReturnedStartLine: start, ReturnedEndLine: last, HasMore: more, NextStartLine: more ? last + 1 : null, Truncated: more && last < q.EndLine };
      tweak(q, r, requests.length);
      res.setHeader('Content-Type', 'application/json');
      res.end(JSON.stringify(r));
    });
  });
  await new Promise<void>(r => server.listen(0, '127.0.0.1', r));
  const port = (server.address() as any).port;
  return { url: `http://127.0.0.1:${port}`, requests, close: () => server.close() };
}

function cli(url: string, ...args: string[]) {
  const env = { ...process.env, XDG_CONFIG_HOME: mkdtempSync(join(tmpdir(), 'sg-cli-')) };
  delete env.SOURCEGRAPH_API_TOKEN;
  delete env.SOURCEGRAPH_URL;
  // The server runs in this process, so the CLI must not block it.
  return new Promise<{ status: number | null; stdout: string; stderr: string }>(resolve => {
    const child = spawn(process.execPath, [fileURLToPath(new URL('main.ts', import.meta.url)), '--url', url, ...args], { env });
    let stdout = '', stderr = '';
    child.stdout.on('data', (d: Buffer) => { stdout += d; });
    child.stderr.on('data', (d: Buffer) => { stderr += d; });
    child.on('close', (status: number | null) => resolve({ status, stdout, stderr }));
  });
}

for (const page of [500, 2000]) {
  test(`read --all reads every line at one commit (${page}-line pages)`, async () => {
    const s = await fakeServer(4321, page);
    try {
      const r = await cli(s.url, 'read', 'org/repo', 'a.txt', '--all', '--rev', 'main');
      assert.equal(r.status, 0, r.stderr);
      const rows = r.stdout.trim().split('\n');
      assert.match(rows[0], /lines 1-4321$/);
      assert.equal(rows.length, 4322);
      rows.slice(1).forEach((row, i) => assert.equal(row, `${String(i + 1).padStart(5)}  line ${i + 1}`));
      assert.equal(s.requests[0].Revision, 'main');
      for (const q of s.requests.slice(1)) assert.equal(q.Revision, SHA);
      for (const q of s.requests) assert.equal(q.EndLine, q.StartLine + 1999);
      assert.equal(s.requests.length, Math.ceil(4321 / page));
    } finally { s.close(); }
  });
}

test('read --all stops at 20000 lines and says where to continue', async () => {
  const s = await fakeServer(25000, 2000);
  try {
    const r = await cli(s.url, 'read', 'org/repo', 'a.txt', '--all', '--start', '11');
    assert.equal(r.status, 0, r.stderr);
    assert.match(r.stdout.split('\n')[0], /lines 11-20010 \(more from 20011\)$/);
    assert.ok(r.stderr.includes(`continue with: sourcegraph read --rev ${SHA} --start 20011 --all -- org/repo a.txt`), r.stderr);
    assert.equal(s.requests.at(-1).EndLine, 20010);
  } finally { s.close(); }
});

test('read --all with an exactly 20000-line file prints no stop note', async () => {
  const s = await fakeServer(20000, 2000);
  try {
    const r = await cli(s.url, 'read', 'org/repo', 'a.txt', '--all');
    assert.equal(r.status, 0, r.stderr);
    assert.match(r.stdout.split('\n')[0], /lines 1-20000$/);
    assert.equal(r.stderr, '');
  } finally { s.close(); }
});

test('read --all quotes the repository and path in the continue command', async () => {
  const s = await fakeServer(25000, 2000);
  try {
    const r = await cli(s.url, 'read', 'org/repo', "dir/it's a.txt", '--all');
    assert.equal(r.status, 0, r.stderr);
    assert.ok(r.stderr.includes(`sourcegraph read --rev ${SHA} --start 20001 --all -- org/repo 'dir/it'\\''s a.txt'`), r.stderr);
    // The printed command runs as is, also for a path starting with '-'.
    const dash = await cli(s.url, 'read', '--all', '--', 'org/repo', '-x.txt');
    assert.equal(dash.status, 0, dash.stderr);
    const command = dash.stderr.split('continue with: sourcegraph ')[1].trim();
    assert.equal(command, `read --rev ${SHA} --start 20001 --all -- org/repo -x.txt`);
    const again = await cli(s.url, ...command.split(' '));
    assert.equal(again.status, 0, again.stderr);
    assert.equal(s.requests.at(-1).Path, '-x.txt');
    assert.equal(s.requests.at(-1).Revision, SHA);
    assert.match(again.stdout.split('\n')[0], /lines 20001-25000$/);
  } finally { s.close(); }
});

test('read --all --json returns one merged file and no stop note', async () => {
  for (const [total, more] of [[4321, false], [25000, true]] as const) {
    const s = await fakeServer(total, 500);
    try {
      const r = await cli(s.url, '--json', 'read', 'org/repo', 'a.txt', '--all');
      assert.equal(r.status, 0, r.stderr);
      assert.equal(r.stderr, '');
      const f = JSON.parse(r.stdout);
      const last = Math.min(total, 20000);
      assert.equal(f.Commit, SHA);
      assert.equal(f.ReturnedStartLine, 1);
      assert.equal(f.ReturnedEndLine, last);
      assert.equal(f.HasMore, more);
      assert.equal(f.NextStartLine, more ? 20001 : null);
      assert.equal(f.Content.split('\n').length - 1, last);
      assert.ok(f.Content.endsWith(`line ${last}\n`));
    } finally { s.close(); }
  }
});

test('read --all rejects --end', async () => {
  const s = await fakeServer(10, 2000);
  try {
    const r = await cli(s.url, 'read', 'org/repo', 'a.txt', '--all', '--end', '5');
    assert.equal(r.status, 1);
    assert.match(r.stderr, /--all reads to the end of the file/);
    assert.equal(s.requests.length, 0);
  } finally { s.close(); }
});

test('read --all stops with a clear error when the server misbehaves', async () => {
  for (const [tweak, message] of [
    [(q: any, r: any) => { r.NextStartLine = q.StartLine; }, /did not advance: NextStartLine 1 for a page starting at line 1/],
    [(_q: any, r: any) => { r.NextStartLine = null; }, /more content after line 500 without NextStartLine/],
    [(_q: any, r: any, n: number) => { if (n === 2) r.ReturnedStartLine += 1; }, /answered from line 502 when asked for line 501/],
    [(_q: any, r: any) => { if (r.NextStartLine) r.NextStartLine += 3; }, /skipped lines: NextStartLine 504 after a page ending at line 500/],
  ] as const) {
    const s = await fakeServer(4321, 500, tweak);
    try {
      const r = await cli(s.url, 'read', 'org/repo', 'a.txt', '--all');
      assert.equal(r.status, 1);
      assert.match(r.stderr, message);
    } finally { s.close(); }
  }
});

test('read --start alone reads 200 lines from that line', async () => {
  const s = await fakeServer(4321, 2000);
  try {
    const r = await cli(s.url, 'read', 'org/repo', 'a.txt', '--start', '300');
    assert.equal(r.status, 0, r.stderr);
    assert.deepEqual([s.requests[0].StartLine, s.requests[0].EndLine], [300, 499]);
  } finally { s.close(); }
});

test('read without --all keeps the 200-line default', async () => {
  const s = await fakeServer(4321, 2000);
  try {
    const r = await cli(s.url, 'read', 'org/repo', 'a.txt');
    assert.equal(r.status, 0, r.stderr);
    assert.equal(s.requests.length, 1);
    assert.equal(s.requests[0].EndLine, 200);
  } finally { s.close(); }
});
