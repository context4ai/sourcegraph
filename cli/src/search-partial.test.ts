import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { spawn } from 'node:child_process';
import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

// A search API answering one partial result with its reason and hint.
async function partialServer(meta: Record<string, unknown>) {
  const server = createServer((_req, res) => {
    res.setHeader('Content-Type', 'application/json');
    res.end(JSON.stringify({ Meta: { Status: 'partial', Partial: true, Commit: 'a'.repeat(40), ...meta }, Result: { Files: [], FileCount: 0 } }));
  });
  await new Promise<void>(r => server.listen(0, '127.0.0.1', r));
  return { url: `http://127.0.0.1:${(server.address() as any).port}`, close: () => server.close() };
}

function cli(url: string, ...args: string[]) {
  const env = { ...process.env, XDG_CONFIG_HOME: mkdtempSync(join(tmpdir(), 'sg-cli-')) } as Record<string, string | undefined>;
  delete env.SOURCEGRAPH_API_TOKEN;
  delete env.SOURCEGRAPH_URL;
  return new Promise<{ status: number | null; stdout: string; stderr: string }>(resolve => {
    const child = spawn(process.execPath, [fileURLToPath(new URL('main.ts', import.meta.url)), '--url', url, ...args], { env });
    let stdout = '', stderr = '';
    child.stdout.on('data', (d: Buffer) => { stdout += d; });
    child.stderr.on('data', (d: Buffer) => { stderr += d; });
    child.on('close', (status: number | null) => resolve({ status, stdout, stderr }));
  });
}

test('search says why a result is partial and what to do', async () => {
  const s = await partialServer({ PartialReasons: ['deadline'], Hint: 'The search reached its time limit with 9465 candidate files unchecked.' });
  try {
    const r = await cli(s.url, 'search', '-r', 'org/repo', '-i', 'location.?auth');
    assert.equal(r.status, 0);
    assert.match(r.stderr, /note: partial result \(deadline\): The search reached its time limit with 9465 candidate files unchecked\./);
    const json = await cli(s.url, 'search', '-r', 'org/repo', '--json', 'x');
    assert.doesNotMatch(json.stderr, /partial result/);
  } finally { s.close(); }
});
