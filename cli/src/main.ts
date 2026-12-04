#!/usr/bin/env node
// sourcegraph: command-line client for Sourcegraph.
import { parseArgs } from 'node:util';
import { hostname } from 'node:os';
import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline/promises';
import { Client, ApiError, idempotencyKey } from './api.js';
import { SITES, DEFAULT_SITE, DEPLOYMENT, loadConfig, saveConfig, resolveSite, resolveToken, normalizeSite, siteName, configPath, alternateSite, preferredFamily } from './config.js';
import { settingsUpdate, parseAssignments, SETTING_KEYS } from './settings.js';
import { VERSION } from './version.js';
import { enableFamilyFallback, diagnose, diagnosisText, advise } from './network.js';

type Opts = Record<string, any>;
interface Ctx { client: Client; site: string; json: boolean; yes: boolean }
interface Command { usage: string; summary: string; options?: Record<string, { type: 'string' | 'boolean'; short?: string; multiple?: boolean }>; run: (ctx: Ctx, args: string[], o: Opts) => Promise<unknown> }

// One page of query errors as a table, with the command for the next page.
function errorPage(r: any, again: string, detail: string): unknown {
  if (jsonOutput) return r;
  const rows = (r.items || []).map((e: any) => ({ time: String(e.time || '').slice(0, 19).replace('T', ' '), id: e.id, level: e.level || '-', code: e.code, operation: e.operation, repository: e.repository || '-', message: String(e.message || '').slice(0, 80) }));
  const head = `${r.total ?? rows.length} errors (kept: last ${r.retention_limit ?? '?'}; level warning = the caller's side: unregistered repository, sign-in required or outside the token's scope; not counted in the error rate). Details: ${detail}`;
  return [head, rows.length ? table(rows, ['time', 'id', 'level', 'code', 'operation', 'repository', 'message']) : '(none)', r.next_cursor ? `Next page: ${again} --after ${r.next_cursor}` : ''].filter(Boolean).join('\n');
}

// Generated from the deployment's sites (config/deployment.json).
const SITE_HELP = (() => {
  const sites = DEPLOYMENT.sites, ids = sites.map(s => s.id);
  const aliases = Object.entries(DEPLOYMENT.site_aliases || {});
  const lines = sites.map((s, i) => {
    const alias = aliases.filter(([, to]) => to === s.id).map(([a]) => a);
    const about = [s.cli, alias.length ? 'alias ' + alias.join(', ') : ''].filter(Boolean).join(', ');
    const def = SITES[s.id] === DEFAULT_SITE ? 'default, ' : '';
    return `${i ? '      ' : 'Site: '}--site ${s.id} (${def}${SITES[s.id]}${about ? '; ' + about : ''})${i === sites.length - 1 ? ', or --site/--url <https address>,' : ','}`;
  });
  if (DEPLOYMENT.public_url) lines.push(`      e.g. ${DEPLOYMENT.public_url}.`);
  lines.push(`      Also SOURCEGRAPH_URL, or save one with: sourcegraph config set site <${[...ids, 'url'].join('|')}>.`);
  return lines.join('\n') + `
Auth: sourcegraph login (browser approval, 90-day token saved per site),
      or SOURCEGRAPH_API_TOKEN. Tokens act as their owner on the site.`;
})();

// ---------- output helpers ----------
let jsonOutput = false;
function print(v: unknown): void {
  if (v === undefined) return;
  if (typeof v === 'string') { console.log(v); return; }
  console.log(JSON.stringify(v, null, 2));
}
// scopeText describes a token's visibility scope.
function scopeText(k: any): string {
  const tags = (k.tags || []).length ? 'tags ' + k.tags.join(',') : 'all tags';
  return tags + (k.exclude_public ? ', no public repositories' : ', public included');
}
// servedNote tells a human reader that a branch was answered from its newest
// indexed head because the newest head cannot be searched yet.
function servedNote(r: any) {
  const h = r?.ServedHead || r?.Meta?.ServedHead;
  if (h && !jsonOutput) console.error(`note: ${h.Branch} is at ${String(h.Latest).slice(0, 12)}, not ready yet; answered from ${String(h.Served).slice(0, 12)}`);
}
// unindexedNote tells a human reader that a commit without an index was
// searched by scanning its files, and what the scan covered, so an empty or
// short answer is not read as "not in the code".
function unindexedNote(r: any) {
  const m = r?.Meta;
  if (!m?.Unindexed || jsonOutput) return;
  console.error(`note: no index for this commit yet; searched by scanning files · stop ${m.StopReason} · scanned ${m.ScannedFiles}/${m.CandidateFiles} files, ${Math.round((m.ScannedBytes || 0) / 1048576)} MiB` +
    (m.SkippedLargeFiles || m.SkippedBinaryFiles || m.SkippedGeneratedFiles ? ` · skipped ${m.SkippedLargeFiles} large, ${m.SkippedBinaryFiles} binary, ${m.SkippedGeneratedFiles} generated` : ''));
  if (m.StopReason !== 'complete') console.error('note: the scan stopped early; files after that point were not searched. Narrow with PATH or -g and search again.');
  if (m.MissingObjects > 0) console.error(`note: ${m.MissingObjects} file(s) could not be read (objects missing locally) and were not searched`);
  if (m.UncoveredGroups?.length) console.error(`note: not searched (contents not local at this commit): ${m.UncoveredGroups.join(', ')}`);
}
// partialNote tells a human reader why an indexed search is incomplete and
// what to do, so a short or empty answer is not read as "not in the code".
function partialNote(r: any) {
  const m = r?.Meta;
  if (!m?.Partial || m.Unindexed || jsonOutput) return;
  console.error(`note: partial result${m.PartialReasons?.length ? ' (' + m.PartialReasons.join(', ') + ')' : ''}${m.Hint ? ': ' + m.Hint : ''}`);
}
// hybridNote tells a human reader that a commit without its own index was
// answered exactly from a nearby index plus the files changed since.
function hybridNote(r: any) {
  const h = r?.Meta?.Hybrid;
  if (h && !jsonOutput) console.error(`note: no index for this commit; answered from the index of ${String(h.Base).slice(0, 12)} plus ${h.ChangedFiles} changed file(s) (exact)`);
}
function table(rows: Record<string, unknown>[], cols: string[]): string {
  if (!rows.length) return '(none)';
  const cell = (v: unknown) => v === undefined || v === null ? '' : typeof v === 'object' ? JSON.stringify(v) : String(v);
  const widths = cols.map(c => Math.min(60, Math.max(c.length, ...rows.map(r => cell(r[c]).length))));
  const line = (vals: string[]) => vals.map((v, i) => v.slice(0, 60).padEnd(widths[i])).join('  ').trimEnd();
  return [line(cols.map(c => c.toUpperCase())), ...rows.map(r => line(cols.map(c => cell(r[c]))))].join('\n');
}
function warn(msg: string): void { console.error('warning: ' + msg); }
function warnings(v: any): void { for (const w of v?.warnings || []) warn(w.message || w.code); }
async function confirm(ctx: Ctx, question: string, expected = 'y'): Promise<boolean> {
  if (ctx.yes) return true;
  if (!process.stdin.isTTY) throw new Error(`${question} Pass --yes to confirm non-interactively.`);
  const rl = createInterface({ input: process.stdin, output: process.stderr });
  const answer = (await rl.question(`${question} [${expected === 'y' ? 'y/N' : 'type ' + expected}] `)).trim();
  rl.close();
  return expected === 'y' ? /^y(es)?$/i.test(answer) : answer === expected;
}
function openBrowser(url: string): void {
  // No shell: on Windows cmd would treat & in URLs as a command separator.
  const cmd = process.platform === 'darwin' ? 'open' : process.platform === 'win32' ? 'rundll32' : 'xdg-open';
  const args = process.platform === 'win32' ? ['url.dll,FileProtocolHandler', url] : [url];
  try { spawn(cmd, args, { stdio: 'ignore', detached: true }).on('error', () => {}).unref(); } catch { /* print only */ }
}
const sleep = (ms: number) => new Promise(r => setTimeout(r, ms));
// transient: gateway and server errors, rate limits and dropped connections, worth retrying.
function transient(e: unknown): boolean {
  return e instanceof ApiError && (e.status === 0 || e.status === 429 || e.status >= 500);
}
function need(v: string | undefined, what: string): string { if (!v) throw new Error(`Missing ${what}. See --help.`); return v; }
const repoQ = (repo: string) => ({ repo });

// ---------- auth ----------
async function login(ctx: Ctx, _a: string[], o: Opts) {
  const config = loadConfig();
  let token: string | undefined = o.token;
  if (!token) {
    const start = await ctx.client.call('/auth/cli/start', { body: { client: hostname().slice(0, 64) }, anonymous: true });
    const link = start.verification_uri_complete || start.verification_uri;
    console.error(`Open this link to authorize (code ${start.user_code}):\n  ${link}`);
    if (!o['no-browser']) openBrowser(link);
    const until = Date.now() + start.expires_in * 1000;
    // A gateway error or dropped connection while waiting is retried until the
    // request expires. The token is handed out once, so if the answer carrying
    // it was the one lost, the next poll reports the request as gone.
    let interrupted = false;
    for (;;) {
      if (Date.now() > until) throw new Error('The sign-in request expired; run sourcegraph login again.');
      await sleep((start.interval || 2) * 1000);
      let r: any;
      try {
        r = await ctx.client.call('/auth/cli/poll', { body: { device_code: start.device_code }, anonymous: true });
      } catch (e) {
        if (transient(e)) {
          if (!interrupted) console.error('Connection problem while waiting for approval; retrying…');
          interrupted = true;
          continue;
        }
        if (interrupted && e instanceof ApiError && e.code === 'LOGIN_EXPIRED') {
          throw new Error('The approval was probably received while the connection failed, and its token could not be delivered. Run sourcegraph login again; an unused "CLI ·" token may be listed under User settings → API Tokens and can be deleted.');
        }
        throw e;
      }
      if (r.status === 'approved') { token = r.token; break; }
    }
  }
  // Keep the token before anything else can fail: it is handed out only once.
  config.tokens = { ...(config.tokens || {}), [ctx.site]: token! };
  saveConfig(config);
  let me: any;
  for (let attempt = 1; ; attempt++) {
    try { me = await new Client(ctx.site, token).call('/auth/me'); break; } catch (e) {
      if (!transient(e) || attempt >= 4) {
        if (transient(e)) return `Token saved in ${configPath()}, but ${ctx.site} did not answer to confirm the account; run sourcegraph whoami later.`;
        throw e;
      }
      await sleep(attempt * 2000);
    }
  }
  return jsonOutput ? me : `Signed in to ${ctx.site} as ${me.user.name} (${me.user.role}). Token saved in ${configPath()}.`;
}
async function logout(ctx: Ctx) {
  const config = loadConfig(), site = ctx.site;
  const token = config.tokens?.[site];
  if (!token) return `Not signed in to ${site}.`;
  let revoked = false;
  try {
    const keys = await ctx.client.call('/auth/api-keys', { query: { limit: 100 } });
    const mine = (keys.items || []).find((k: any) => k.key_prefix && token.startsWith(k.key_prefix));
    if (mine) revoked = (await ctx.client.call('/auth/api-keys/' + encodeURIComponent(mine.id), { method: 'DELETE' })).deleted === true;
  } catch (e) { if (!(e instanceof ApiError) || e.status !== 401) throw e; }
  delete config.tokens![site];
  saveConfig(config);
  return revoked ? `Signed out of ${site}; the token was revoked.` : `Signed out of ${site}. The token could not be revoked here (already invalid, or not found); check User settings → API Tokens.`;
}

// ---------- read ----------
async function readFile(ctx: Ctx, repo: string, path: string, o: Opts) {
  if (o.all) return readAll(ctx, repo, path, o);
  const start = Number(o.start || 1);
  const r = await ctx.client.call('/v1/repo/read', { query: repoQ(repo), body: { Revision: o.rev || '', Path: path, StartLine: start, EndLine: o.end !== undefined ? Number(o.end) : start + 199 } });
  servedNote(r);
  return jsonOutput ? r : fileText(repo, r);
}
function fileText(repo: string, r: any): string {
  const lines = String(r.Content || '').replace(/\n$/, '').split('\n');
  return `# ${repo}@${String(r.Commit).slice(0, 12)} ${r.Path} lines ${r.ReturnedStartLine}-${r.ReturnedEndLine}${r.HasMore ? ` (more from ${r.NextStartLine})` : ''}\n` + lines.map((l, i) => `${String(r.ReturnedStartLine + i).padStart(5)}  ${l}`).join('\n');
}
// shellWord quotes a value for a POSIX shell command line when needed.
function shellWord(v: string): string {
  return /^[\w@%+=:,./-]+$/.test(v) ? v : `'${v.replace(/'/g, `'\\''`)}'`;
}
// readAll follows NextStartLine page by page, at most 2000 lines per request
// (older servers answer 500), pinned to the first page's commit, and stops
// after READ_ALL_LINES lines with the command that continues. Stopping there
// is not an error: the exit code stays 0 and HasMore remains true.
const READ_ALL_LINES = 20000;
async function readAll(ctx: Ctx, repo: string, path: string, o: Opts) {
  if (o.end !== undefined) throw new Error('--all reads to the end of the file; use --start/--end without --all for a range');
  const first = Number(o.start || 1);
  let start = first, rev = o.rev || '', file: any;
  for (;;) {
    const end = Math.min(start + 1999, first + READ_ALL_LINES - 1);
    const r = await ctx.client.call('/v1/repo/read', { query: repoQ(repo), body: { Revision: rev, Path: path, StartLine: start, EndLine: end } });
    if (r.ReturnedStartLine == null ? r.HasMore : r.ReturnedStartLine !== start) throw new Error(`the server answered from line ${r.ReturnedStartLine ?? '(none)'} when asked for line ${start}`);
    if (!file) { servedNote(r); file = r; rev = r.Commit; } else {
      file.Content += r.Content || '';
      if (r.ReturnedEndLine != null) file.ReturnedEndLine = r.ReturnedEndLine;
      file.Truncated = r.Truncated;
    }
    file.HasMore = r.HasMore;
    file.NextStartLine = r.NextStartLine;
    if (!r.HasMore) break;
    if (r.NextStartLine == null) throw new Error(`the server reported more content after line ${r.ReturnedEndLine ?? start} without NextStartLine`);
    if (!(r.NextStartLine > start)) throw new Error(`the server did not advance: NextStartLine ${r.NextStartLine} for a page starting at line ${start}`);
    if (r.ReturnedEndLine != null && r.NextStartLine !== r.ReturnedEndLine + 1) throw new Error(`the server skipped lines: NextStartLine ${r.NextStartLine} after a page ending at line ${r.ReturnedEndLine}`);
    if (r.NextStartLine > first + READ_ALL_LINES - 1) {
      if (!jsonOutput) console.error(`note: stopped after ${READ_ALL_LINES} lines; continue with: sourcegraph read --rev ${shellWord(rev)} --start ${r.NextStartLine} --all -- ${shellWord(repo)} ${shellWord(path)}`);
      break;
    }
    start = r.NextStartLine;
  }
  return jsonOutput ? file : fileText(repo, file);
}

// ---------- repository registration ----------
async function repoAdd(ctx: Ctx, a: string[], o: Opts) {
  const name = need(a[0], 'repository name (group/name)');
  const notice = DEPLOYMENT.site_notice;
  if (notice?.cli && siteName(ctx.site) === notice.site && SITES[notice.recommend]) warn(notice.cli.split('{url}').join(SITES[notice.recommend]));
  const policy: Record<string, unknown> = { branches: o.branch || [], default_branch: !(o.branch || []).length || !!o['default-branch'] };
  if (o.days) policy.days = Number(o.days);
  if (o.count) policy.count = Number(o.count);
  const body: Record<string, unknown> = { name, policy };
  if (o.provider) body.code_provider = o.provider;
  if (o.public !== undefined) body.public_read = !!o.public;
  if (o.private) body.public_read = false;
  if (o.monorepo || o.paths) { body.index_mode = 'monorepo'; body.path_groups = parseAssignments(['path_groups=' + need(o.paths, '--paths for a monorepo')]).path_groups; }
  if (o.interval) body.sync_interval_minutes = Number(o.interval);
  if (o.timeout) body.git_timeout_minutes = Number(o.timeout);
  if (o.tag?.length) body.tags = o.tag;
  if (o.manual) body.manual_updates = true;
  const key = idempotencyKey();
  {
    try {
      const r = await ctx.client.call('/api/admin/v1/repos', { body, headers: { 'Idempotency-Key': key } });
      warnings(r);
      return jsonOutput ? r : `Registered ${r.name}; the first sync is queued. Follow it with: sourcegraph jobs ${r.name}`;
    } catch (e) {
      if (e instanceof ApiError && e.body?.guidance) throw new Error(`${e.message}\n${e.body.guidance}${e.body.settings_url ? '\nSettings: ' + e.body.settings_url : ''}`);
      throw e;
    }
  }
}


// ---------- repository settings / management ----------
async function repoGet(ctx: Ctx, repo: string) { return ctx.client.call('/api/admin/v1/repo', { query: repoQ(repo) }); }
async function applySettings(ctx: Ctx, repo: string, changes: Record<string, unknown>) {
  const current = await repoGet(ctx, repo);
  const body = settingsUpdate(current, changes);
  const preview = await ctx.client.call('/api/admin/v1/repo/preview', { query: repoQ(repo), body });
  warnings(preview);
  if (!jsonOutput) console.error(`Impact: ${preview.note || ''} (${preview.retained_versions} versions now)`);
  if (!(await confirm(ctx, `Save these settings for ${repo}?`))) return 'Cancelled.';
  const saved = await ctx.client.call('/api/admin/v1/repo', { method: 'PATCH', query: repoQ(repo), headers: { 'If-Match': `"${preview.revision}"` }, body: { ...body, preview: preview.preview } });
  warnings(saved);
  return jsonOutput ? saved : `Saved settings for ${repo}.`;
}
async function repoDelete(ctx: Ctx, a: string[]) {
  const repo = need(a[0], 'repository');
  const preview = await ctx.client.call('/api/admin/v1/repo/delete/preview', { query: repoQ(repo), body: {} });
  console.error(`Deleting ${repo} cancels its queued jobs and permanently removes its registration, Git data and all indexes (${preview.reclaim_bytes ?? 0} bytes of indexes, ${preview.git_bytes ?? 0} bytes of Git).`);
  if (!(await confirm(ctx, `Type the repository name to delete ${repo}:`, repo))) return 'Cancelled.';
  const r = await ctx.client.call('/api/admin/v1/repo/delete', { query: repoQ(repo), headers: { 'If-Match': `"${preview.revision}"` }, body: { preview: preview.preview } });
  return jsonOutput ? r : `Deleted ${repo}.`;
}
// A deletion that could not finish leaves the repository marked deleted;
// purge retries removing it (as the website's "Retry permanent deletion").
async function repoPurge(ctx: Ctx, a: string[]) {
  const repo = need(a[0], 'repository');
  const r = await repoGet(ctx, repo);
  if (!r.deleted) throw new Error(`${repo} is not marked deleted; use: sourcegraph repo delete ${repo}`);
  if (!(await confirm(ctx, `Type the repository name to finish deleting ${repo}:`, repo))) return 'Cancelled.';
  const p = await ctx.client.call('/api/admin/v1/repo/purge', { query: repoQ(repo), headers: { 'If-Match': `"${r.revision}"` }, body: {} });
  return jsonOutput ? p : `Deleted ${repo} permanently.`;
}
async function managers(ctx: Ctx, a: string[]) {
  const [repo, action, who] = [need(a[0], 'repository'), a[1], a[2]];
  const r = await repoGet(ctx, repo);
  if (!action) return jsonOutput ? r.managers : table((r.managers || []).map((m: any) => ({ id: m.id, name: m.name, email: m.email })), ['id', 'name', 'email']);
  if (action !== 'add' && action !== 'remove') throw new Error('Use: sourcegraph repo managers <repo> [add|remove <user>]');
  let id = need(who, 'user (name, email or id)');
  const found = await ctx.client.call('/auth/users/search', { query: { q: id } });
  const match = (found.items || []).find((u: any) => u.id === id || u.email === id || u.name === id) || (found.items || [])[0];
  if (action === 'add') { if (!match) throw new Error(`No user matches "${who}"`); id = match.id; }
  else { const m = (r.managers || []).find((u: any) => u.id === id || u.email === id || u.name === id); if (m) id = m.id; }
  const out = await ctx.client.call('/api/admin/v1/repo/managers', { query: repoQ(repo), headers: { 'If-Match': `"${r.revision}"` }, body: { [action]: id } });
  return jsonOutput ? out : `${action === 'add' ? 'Added' : 'Removed'} manager ${match?.name || id} on ${repo}.`;
}

// ---------- jobs ----------
async function jobs(ctx: Ctx, a: string[], o: Opts) {
  const repo = need(a[0], 'repository');
  const action = a[1];
  const q = repoQ(repo);
  if (!action || action === 'list') {
    const r = await ctx.client.call('/v1/repo/availability', { query: q });
    if (jsonOutput) return { jobs: r.jobs, job_failures: r.job_failures };
    return table((r.jobs || []).map((j: any) => ({ job: j.job_id, kind: j.content_only ? 'content' : j.kind, state: j.state, group: j.group, commit: (j.commit || '').slice(0, 12), error: j.error, updated: j.updated_at })), ['job', 'kind', 'state', 'group', 'commit', 'error', 'updated']);
  }
  if (action === 'cancel') return ctx.client.call('/api/admin/v1/repo/jobs/cancel', { query: q, body: { job_id: need(a[2], 'job id') } });
  if (action === 'retry' || action === 'sync') {
    const body: Record<string, unknown> = { kind: o.kind || (action === 'sync' ? 'sync' : 'sync'), commit: o.commit || '' };
    if (o.group) body.group = o.group;
    const r = await ctx.client.call('/api/admin/v1/repo/prepare', { query: q, body, headers: { 'Idempotency-Key': idempotencyKey() } });
    return jsonOutput ? r : `Queued ${body.kind} for ${repo}.`;
  }
  if (action === 'index') {
    const branch = need(o.branch, '--branch'), commit = need(o.commit, '--commit');
    const p = await ctx.client.call('/api/admin/v1/repo/index/preview', { query: q, body: { branch, commit } });
    if (p.already_indexed) return `${commit.slice(0, 12)} is already indexed.`;
    return ctx.client.call('/api/admin/v1/repo/index', { query: q, headers: { 'If-Match': `"${p.revision}"`, 'Idempotency-Key': idempotencyKey() }, body: { branch, commit, preview: p.preview } });
  }
  throw new Error('Use: sourcegraph jobs <repo> [list|cancel <job>|retry|sync|index]');
}

// ---------- personal settings ----------
async function setCredential(ctx: Ctx, path: string, kind: string, clear: boolean, token?: string, expires?: string) {
  const all = await ctx.client.call(path);
  const cur = all[kind];
  if (!cur) throw new Error(`Unknown credential kind "${kind}". Kinds: ${Object.keys(all).join(', ')}`);
  const body: Record<string, unknown> = { kind, revision: cur.revision, clear };
  if (!clear) { body.token = need(token, 'token'); if (expires) body.expires_at = expires; }
  return ctx.client.call(path, { method: 'PUT', body });
}
async function readSecret(o: Opts, what: string): Promise<string> {
  if (o.token) return o.token;
  if (o.stdin || !process.stdin.isTTY) { let s = ''; for await (const c of process.stdin) s += c; return s.trim(); }
  const rl = createInterface({ input: process.stdin, output: process.stderr });
  const v = (await rl.question(`${what}: `)).trim(); rl.close(); return v;
}

// ---------- admin ----------
async function siteSettings(ctx: Ctx, a: string[]) {
  const all = await ctx.client.call('/api/admin/settings');
  if (a[0] !== 'set') return all;
  const section = need(a[1], 'section (repository_defaults, access or code_source)');
  const cur = all.sections?.[section];
  if (!cur) throw new Error(`Unknown section "${section}"`);
  const values = { ...cur.values, ...parseAssignments(a.slice(2)) };
  return ctx.client.call('/api/admin/settings/' + section, { method: 'PATCH', body: { revision: cur.revision, values } });
}

// ---------- command table ----------
const C: Record<string, Command> = {
  login: { usage: 'login [--token sgk_…] [--no-browser]', summary: 'Sign in: approve in the browser; a 90-day personal token is saved for this site', options: { token: { type: 'string' }, 'no-browser': { type: 'boolean' } }, run: login },
  logout: { usage: 'logout', summary: 'Revoke and forget the saved token for this site', run: logout },
  whoami: { usage: 'whoami', summary: 'Show who the token acts as', run: async ctx => { const me = await ctx.client.call('/auth/me'); return jsonOutput ? me : `${me.user.name} <${me.user.email || ''}> · ${me.user.role} on ${ctx.site}`; } },
  config: { usage: `config [get] | config set site <${[...Object.keys(SITES), 'url'].join('|')}>`, summary: 'Show or set the default site', run: async (_c, a) => {
    const c = loadConfig();
    if (a[0] === 'set' && a[1] === 'site') { c.site = normalizeSite(need(a[2], 'site')); saveConfig(c); return `Default site: ${c.site}`; }
    return { site: c.site || DEFAULT_SITE, signed_in: Object.keys(c.tokens || {}), file: configPath() };
  } },
  repos: { usage: 'repos [--mine] [--tag T]...   (--tag: repositories with any of the tags)', summary: 'List repositories you can see', options: { mine: { type: 'boolean' }, tag: { type: 'string', multiple: true } }, run: async (ctx, _a, o) => {
    const rows: any[] = [];
    let after = '';
    for (;;) { const page = await ctx.client.call('/v1/repos', { query: { after } }); rows.push(...page); if (page.length < 100) break; after = page[page.length - 1].repo_id; }
    const wanted = (o.tag || []).map((t: string) => t.toLowerCase());
    const list = rows.filter(r => (!o.mine || r.can_manage) && (!wanted.length || (r.tags || []).some((t: string) => wanted.includes(t.toLowerCase()))));
    return jsonOutput ? list : table(list.map(r => ({ name: r.name, public: r.public_read, mode: r.index_mode, versions: r.version_count, enabled: r.enabled, updates: r.manual_updates ? 'manual' : '', tags: (r.tags || []).join(','), manage: r.can_manage ? 'yes' : '' })), ['name', 'public', 'mode', 'versions', 'enabled', 'updates', 'tags', 'manage']);
  } },
  search: { usage: 'search -r <repo> [--rev REV] [-F] [-i] [-l] [-g GLOB]... PATTERN [PATH...]', summary: 'Search code like rg (RE2 pattern, line by line)', options: { repo: { type: 'string', short: 'r' }, rev: { type: 'string' }, F: { type: 'boolean', short: 'F' }, i: { type: 'boolean', short: 'i' }, l: { type: 'boolean', short: 'l' }, g: { type: 'string', short: 'g', multiple: true } }, run: async (ctx, a, o) => {
    const pattern = need(a[0], 'PATTERN');
    const r = await ctx.client.call('/api/search', { query: repoQ(need(o.repo, '-r <repo>')), body: { Revision: o.rev || '', Pattern: pattern, FixedStrings: !!o.F, IgnoreCase: !!o.i, Glob: o.g || [], Paths: a.slice(1), Output: o.l ? 'files' : 'content' } });
    servedNote(r);
    unindexedNote(r);
    hybridNote(r);
    partialNote(r);
    if (jsonOutput) return r;
    const files = r.Result?.Files || [];
    if (o.l) return files.map((f: any) => f.FileName).join('\n') || '(no matches)';
    const out: string[] = [`# ${o.repo}@${String(r.Meta?.Commit || '').slice(0, 12)} · ${files.length} files`];
    for (const f of files) for (const m of f.LineMatches || []) out.push(`${f.FileName}:${m.LineNumber}: ${Buffer.from(m.Line || '', 'base64').toString('utf8').replace(/\n$/, '')}`);
    return out.join('\n');
  } },
  read: { usage: 'read <repo> <path> [--rev REV] [--start N] [--end N]\n  read <repo> <path> --all [--rev REV] [--start N]\n\n  Without --end, reads 200 lines from --start (default 1); up to 2000 lines per call.\n  --all reads to the end of the file at the first page\'s commit and stops after\n  20000 lines with exit code 0: stderr notes the command that continues, and\n  --json output keeps HasMore/NextStartLine.', summary: 'Read lines of a file, or the whole file with --all', options: { rev: { type: 'string' }, start: { type: 'string' }, end: { type: 'string' }, all: { type: 'boolean' } }, run: (ctx, a, o) => readFile(ctx, need(a[0], 'repo'), need(a[1], 'path'), o) },
  'read-many': { usage: 'read-many <repo> --rev REV <path[:start-end]>...', summary: 'Read several files or ranges at one commit', options: { rev: { type: 'string' } }, run: async (ctx, a, o) => {
    const repo = need(a[0], 'repo'), out: unknown[] = [];
    for (const spec of a.slice(1)) { const [path, range] = spec.split(':'); const [s, e] = (range || '1-200').split('-'); out.push(await readFile(ctx, repo, path, { ...o, start: s, end: e })); }
    return jsonOutput ? out : out.join('\n\n');
  } },
  list: { usage: 'list <repo> [path] [--rev REV] [--first N] [--after CURSOR]', summary: 'List a directory', options: { rev: { type: 'string' }, first: { type: 'string' }, after: { type: 'string' } }, run: async (ctx, a, o) => {
    const r = await ctx.client.call('/v1/repo/list', { query: repoQ(need(a[0], 'repo')), body: { Revision: o.rev || '', Path: a[1] || '', First: Number(o.first || 100), After: o.after || '' } });
    servedNote(r);
    return jsonOutput ? r : (r.Entries || []).map((e: any) => `${e.Kind === 'tree' || e.Type === 'tree' ? 'd' : '-'} ${e.Path || e.Name}`).join('\n') + (r.HasMoreResults ? `\n… more: --after ${r.NextCursor}` : '');
  } },
  diff: { usage: 'diff <repo> <base> <head> [path...] [--names-only] [--first N] [--after CURSOR]', summary: 'Changed files between two commits (--names-only: paths, object IDs and modes only, up to 1000 per page)', options: { 'names-only': { type: 'boolean' }, first: { type: 'string' }, after: { type: 'string' } }, run: (ctx, a, o) => {
    const namesOnly = Boolean(o['names-only']);
    const body: Record<string, unknown> = { Base: need(a[1], 'base'), Head: need(a[2], 'head'), Paths: a.slice(3), First: Number(o.first || (namesOnly ? 1000 : 100)), After: o.after || '' };
    if (namesOnly) body.NamesOnly = true;
    return ctx.client.call('/v1/repo/diff', { query: repoQ(need(a[0], 'repo')), body });
  } },
  resolve: { usage: 'resolve <repo> <branch|tag|sha>', summary: 'Resolve a revision to a commit', run: (ctx, a) => ctx.client.call('/v1/repo/resolve', { query: repoQ(need(a[0], 'repo')), body: { Revision: need(a[1], 'revision') } }) },
  refs: { usage: 'refs <repo> [--kind branch|tag|all] [--query Q] [--first N]', summary: 'Find branches and tags', options: { kind: { type: 'string' }, query: { type: 'string' }, first: { type: 'string' } }, run: (ctx, a, o) => ctx.client.call('/v1/repo/refs', { query: { repo: need(a[0], 'repo'), kind: o.kind, query: o.query, first: o.first } }) },
  status: { usage: 'status <repo>', summary: "A repository's versions, jobs and readiness", run: async (ctx, a) => {
    const r = await ctx.client.call('/v1/repo/availability', { query: repoQ(need(a[0], 'repo')) });
    if (jsonOutput) return r;
    return [`${r.name} · ${r.enabled ? 'enabled' : 'disabled'} · ${r.public_read ? 'public' : 'not public'} · ${r.index_mode} · every ${r.sync_interval_minutes} min${r.can_manage ? ' · you manage it' : ''}`,
      'versions:', table((r.versions || []).map((v: any) => ({ commit: v.commit?.slice(0, 12), indexed: v.indexed, files: v.files, time: v.committer_time })), ['commit', 'indexed', 'files', 'time'])].join('\n');
  } },
  repo: { usage: `repo add <group/name> [--branch B]... [--days N|--count N] [--public|--private] [--provider ID]
                [--paths 'g:dir1,dir2;g2:dir3'] [--interval MIN|--manual] [--timeout MIN] [--tag T]...
                --manual: no automatic updates (update with: sourcegraph jobs <repo> sync)
  repo show <repo>
  repo set <repo> key=value... [--yes]     keys: ${SETTING_KEYS.join(', ')}
  repo enable|disable <repo>
  repo delete <repo> [--yes]               permanent: registration, Git data and indexes
  repo purge <repo> [--yes]                retry a deletion that did not finish
  repo resume <repo>                       resume paused automatic updates
  repo managers <repo> [add|remove <user>]
  repo errors <repo> [<id>] [--limit N] [--after CURSOR]   query errors of a repository you manage, newest first; with an id, one error in full`, summary: 'Register, configure and manage repositories', options: { branch: { type: 'string', multiple: true }, 'default-branch': { type: 'boolean' }, days: { type: 'string' }, count: { type: 'string' }, public: { type: 'boolean' }, private: { type: 'boolean' }, provider: { type: 'string' }, monorepo: { type: 'boolean' }, paths: { type: 'string' }, interval: { type: 'string' }, timeout: { type: 'string' }, after: { type: 'string' }, limit: { type: 'string' }, tag: { type: 'string', multiple: true }, manual: { type: 'boolean' }, 'without-app': { type: 'boolean' } }, run: async (ctx, a, o) => {
    const [sub, ...rest] = a;
    switch (sub) {
      case 'add': return repoAdd(ctx, rest, o);
      case 'show': return repoGet(ctx, need(rest[0], 'repo'));
      case 'set': return applySettings(ctx, need(rest[0], 'repo'), parseAssignments(rest.slice(1)));
      case 'enable': case 'disable': return applySettings(ctx, need(rest[0], 'repo'), { enabled: sub === 'enable' });
      case 'delete': return repoDelete(ctx, rest);
      case 'purge': return repoPurge(ctx, rest);
      case 'resume': return ctx.client.call('/api/admin/v1/repo/resume-updates', { query: { repo: need(rest[0], 'repo') }, body: {} });
      case 'managers': return managers(ctx, rest);
      case 'errors': {
        const repo = need(rest[0], 'repo');
        if (rest[1]) return ctx.client.call('/api/admin/v1/repo/query-errors', { query: { repo, id: rest[1] } });
        return errorPage(await ctx.client.call('/api/admin/v1/repo/query-errors', { query: { repo, limit: o.limit, after: o.after } }), 'sourcegraph repo errors ' + repo, `sourcegraph repo errors ${repo} <id>`);
      }
    }
    throw new Error('Unknown repo command. See: sourcegraph repo --help');
  } },
  jobs: { usage: `jobs <repo> [list]
  jobs <repo> cancel <job-id>
  jobs <repo> sync [--group G]
  jobs <repo> retry --kind sync|index|content [--commit SHA] [--group G]   (content: download a full SHA's files without indexing)
  jobs <repo> index --branch B --commit SHA`, summary: "List, cancel, retry and start a repository's jobs", options: { kind: { type: 'string' }, commit: { type: 'string' }, group: { type: 'string' }, branch: { type: 'string' } }, run: jobs },
  tokens: { usage: `tokens [list]
  tokens create <name> [--expires RFC3339] [--tag T]... [--exclude-public]
  tokens scope <id> [--tag T]... | --all-tags  [--exclude-public|--include-public]
  tokens delete <id>
                --tag: only repositories with any of these tags (default: all tags); --exclude-public: leave out public repositories`, summary: 'Your personal API tokens and what each one can see', options: { expires: { type: 'string' }, tag: { type: 'string', multiple: true }, 'all-tags': { type: 'boolean' }, 'exclude-public': { type: 'boolean' }, 'include-public': { type: 'boolean' } }, run: async (ctx, a, o) => {
    if (a[0] === 'create') return ctx.client.call('/auth/api-keys', { body: { name: need(a[1], 'name'), ...(o.expires ? { expires_at: o.expires } : {}), tags: o.tag || [], exclude_public: !!o['exclude-public'] } });
    if (a[0] === 'delete') return ctx.client.call('/auth/api-keys/' + encodeURIComponent(need(a[1], 'id')), { method: 'DELETE' });
    if (a[0] === 'scope') {
      const id = need(a[1], 'id');
      if (o.tag && o['all-tags']) throw new Error('Use either --tag or --all-tags');
      if (o['exclude-public'] && o['include-public']) throw new Error('Use either --exclude-public or --include-public');
      const r = await ctx.client.call('/auth/api-keys', { query: { limit: 100 } });
      const key = (r.items || []).find((k: any) => k.id === id);
      if (!key) throw new Error(`No token with id ${id}; see "sourcegraph tokens"`);
      const tags = o['all-tags'] ? [] : (o.tag || key.tags || []);
      const excludePublic = o['exclude-public'] ? true : o['include-public'] ? false : !!key.exclude_public;
      const out = await ctx.client.call('/auth/api-keys/' + encodeURIComponent(id), { method: 'PATCH', body: { tags, exclude_public: excludePublic } });
      return jsonOutput ? out : `Token ${key.name}: ${scopeText(out)}`;
    }
    const r = await ctx.client.call('/auth/api-keys', { query: { limit: 100 } });
    return jsonOutput ? r : table((r.items || []).map((k: any) => ({ id: k.id, name: k.name, kind: k.temporary ? 'temporary, read-only' : 'personal', prefix: k.key_prefix, scope: scopeText(k), created: k.created_at, expires: k.expires_at })), ['id', 'name', 'kind', 'prefix', 'scope', 'created', 'expires']);
  } },
  tags: { usage: `tags                       tags on repositories you can see, with counts
  tags rename <old> <new>    rename on every repository with the tag (you must manage all of them, or be a site administrator); token scopes follow`, summary: 'List and rename repository tags', run: async (ctx, a) => {
    if (a[0] === 'rename') {
      const out = await ctx.client.call('/v1/tags/rename', { body: { from: need(a[1], 'old'), to: need(a[2], 'new') } });
      if (jsonOutput) return out;
      const lines = [`Renamed ${out.from} → ${out.to} on ${out.renamed.length} repositories.`];
      if (out.tokens_updated) lines.push(`${out.tokens_updated} token scopes now include ${out.to}.`);
      return lines.join('\n');
    }
    const rows = await ctx.client.call('/v1/tags');
    return jsonOutput ? rows : table(rows.map((t: any) => ({ tag: t.tag, repositories: t.repositories, you_manage: t.manageable })), ['tag', 'repositories', 'you_manage']);
  } },
  credentials: { usage: 'credentials [get] | credentials set <kind> [--token T|--stdin] [--expires RFC3339] | credentials clear <kind>', summary: 'Your code-host tokens (PAT); kinds come from "credentials get"', options: { token: { type: 'string' }, stdin: { type: 'boolean' }, expires: { type: 'string' } }, run: async (ctx, a, o) => {
    if (a[0] === 'set') return setCredential(ctx, '/auth/code-credentials', need(a[1], 'kind'), false, await readSecret(o, 'Token'), o.expires);
    if (a[0] === 'clear') return setCredential(ctx, '/auth/code-credentials', need(a[1], 'kind'), true);
    return ctx.client.call('/auth/code-credentials');
  } },
  admin: { usage: `admin settings [get] | admin settings set <repository_defaults|access|code_source> key=value...
  admin users [--query Q] | admin role <user-id> <admin|user>
  admin credentials [get] | admin credentials set <kind> [--token T|--stdin] | admin credentials clear <kind>
  admin query-errors [ID] [--repo R] [--limit N] [--after CURSOR] | admin clear-jobs [--success] [--failed]
  admin cluster | admin instances | admin statistics [--window MIN]
  admin logs [--hours N] [--level warn|error|info] [--msg TEXT] [--contains TEXT] [--limit N] [--access]
                service logs of all instances (default: warnings and errors, last 24 hours);
                --access: the request log (one line per request: route, method, status, duration);
                --contains: lines containing TEXT, e.g. a request id`, summary: 'Site administration (administrators)', options: { query: { type: 'string' }, token: { type: 'string' }, stdin: { type: 'boolean' }, after: { type: 'string' }, success: { type: 'boolean' }, failed: { type: 'boolean' }, window: { type: 'string' }, repo: { type: 'string' }, limit: { type: 'string' }, hours: { type: 'string' }, level: { type: 'string' }, msg: { type: 'string' }, contains: { type: 'string' }, access: { type: 'boolean' } }, run: async (ctx, a, o) => {
    const [sub, ...rest] = a;
    switch (sub) {
      case 'settings': return siteSettings(ctx, rest);
      case 'users': { const r = await ctx.client.call('/auth/admin/users', { query: { limit: 100, q: o.query } }); return jsonOutput ? r : table((r.items || []).map((u: any) => ({ id: u.id, name: u.name, email: u.email, role: u.role, last_login: u.last_login_at })), ['id', 'name', 'email', 'role', 'last_login']); }
      case 'role': { const role = need(rest[1], 'role'); return ctx.client.call('/auth/admin/users/' + encodeURIComponent(need(rest[0], 'user id')) + '/role', { method: 'PATCH', body: { role, expected_role: role === 'admin' ? 'user' : 'admin' } }); }
      case 'credentials':
        if (rest[0] === 'set') return setCredential(ctx, '/api/admin/settings/code-credentials', need(rest[1], 'kind'), false, await readSecret(o, 'Token'));
        if (rest[0] === 'clear') return setCredential(ctx, '/api/admin/settings/code-credentials', need(rest[1], 'kind'), true);
        return ctx.client.call('/api/admin/settings/code-credentials');
      case 'query-errors': {
        if (rest[0]) return ctx.client.call('/api/admin/settings/query-errors', { query: { id: rest[0] } });
        return errorPage(await ctx.client.call('/api/admin/settings/query-errors', { query: { repo: o.repo, limit: o.limit, after: o.after } }), 'sourcegraph admin query-errors' + (o.repo ? ' --repo ' + o.repo : ''), 'sourcegraph admin query-errors <id>');
      }
      case 'clear-jobs': { if (!o.success && !o.failed) throw new Error('Pass --success and/or --failed'); if (!(await confirm(ctx, 'Remove finished jobs from every repository?'))) return 'Cancelled.'; return ctx.client.call('/api/admin/settings/jobs/clear', { body: { confirm: 'CLEAR_FINISHED_JOBS', success: !!o.success, failed: !!o.failed } }); }
      case 'cluster': return ctx.client.call('/api/admin/v1/cluster');
      case 'instances': return ctx.client.call('/api/admin/v1/instances');
      case 'statistics': return ctx.client.call('/api/admin/v1/statistics', { query: { window: o.window } });
      case 'logs': {
        const r = await ctx.client.call('/api/admin/v1/logs', { query: { hours: o.hours, level: o.level, msg: o.msg, limit: o.limit, contains: o.contains, category: o.access ? 'access' : undefined } });
        if (jsonOutput) return r;
        const head = `${r.category === 'access' ? 'request log · ' : ''}${r.from} .. ${r.to} · ${r.level} and above · ${r.scanned_lines} lines scanned`;
        const sum = table((r.summary || []).map((x: any) => ({ count: x.count, level: x.level, msg: x.msg, code: x.code || '', last: x.last })), ['count', 'level', 'msg', 'code', 'last']);
        const lines = (r.lines || []).map((l: any) => { const { time, level, msg, instance, ...rest } = l; return `${time} ${level} ${instance} ${msg} ${JSON.stringify(rest)}`; }).join('\n');
        return [head, '', sum, '', lines, r.truncated ? '\n(newest lines only; raise --limit or narrow with --msg)' : ''].join('\n');
      }
    }
    throw new Error('Unknown admin command. See: sourcegraph admin --help');
  } },
  doctor: { usage: 'doctor', summary: 'Check the connection to the site: DNS, IPv4/IPv6 addresses, HTTPS and sign-in', run: async ctx => {
    const others = Object.keys(SITES).filter(id => id !== siteName(ctx.site));
    const d = await diagnose(ctx.site, ctx.client.token ? () => ctx.client.call('/auth/me') : undefined, others, { preferred: preferredFamily });
    const alt = alternateSite(ctx.site);
    if (alt && !d.https.ok) {
      const a = (await diagnose(alt)).https;
      d.alternate = { site: siteName(alt), ok: a.ok, status: a.status, error: a.error };
      d.advice = advise(d, others);
    }
    if (d.https.ok && d.sign_in?.ok !== false) return jsonOutput ? d : diagnosisText(d);
    print(jsonOutput ? d : diagnosisText(d));
    throw new Error(!d.https.status ? 'the site cannot be reached from here' : !d.https.ok ? 'the site is not ready' : 'the sign-in failed');
  } },
  mcp: { usage: 'mcp', summary: 'Print an MCP client configuration for this site and token', run: async ctx => {
    const token = resolveToken(ctx.site);
    return { mcpServers: { [DEPLOYMENT.mcp_server_name || 'sourcegraph']: { type: 'http', url: ctx.site + '/mcp?plugins=auto', ...(token ? { headers: { Authorization: 'Bearer <your token: sourcegraph tokens create mcp>' } } : {}) } } };
  } },
};


function help(name?: string): string {
  if (name && C[name]) return `Usage: sourcegraph ${C[name].usage.replace(/\n  (?=[a-z])/g, '\n       sourcegraph ')}\n\n${C[name].summary}.\n\n${SITE_HELP}\nGlobal: --json (raw API output), --yes (skip confirmations), -h/--help, -v/--version.`;
  const lines = Object.entries(C).map(([k, c]) => `  ${k.padEnd(12)} ${c.summary}`);
  return `sourcegraph ${VERSION} — Sourcegraph from the command line\n\nUsage: sourcegraph <command> [options]\n\nCommands:\n${lines.join('\n')}\n\n${SITE_HELP}\nGlobal: --json (raw API output), --yes (skip confirmations), -h/--help, -v/--version.\nRun sourcegraph <command> --help for details.`;
}

export async function main(argv: string[]): Promise<number> {
  enableFamilyFallback();
  // The command is the first positional once the global flags (and their values) are set aside.
  const name = parseArgs({ args: argv, options: { site: { type: 'string' }, url: { type: 'string' } }, allowPositionals: true, strict: false }).positionals[0];
  const cmd = name ? C[name] : undefined;
  const options = { site: { type: 'string' as const }, url: { type: 'string' as const }, json: { type: 'boolean' as const }, yes: { type: 'boolean' as const, short: 'y' }, help: { type: 'boolean' as const, short: 'h' }, version: { type: 'boolean' as const, short: 'v' }, ...(cmd?.options || {}) };
  let parsed;
  try { parsed = parseArgs({ args: argv, options, allowPositionals: true, strict: true }); }
  catch (e: any) { console.error(`${e.message}\n\n${help(name)}`); return 2; }
  const o = parsed.values as Opts;
  if (o.version) { console.log(VERSION); return 0; }
  if (o.help || !cmd) { console.log(help(cmd ? name : undefined)); return cmd || o.help ? 0 : 2; }
  jsonOutput = !!o.json;
  try {
    const site = resolveSite(o.url || o.site);
    const alt = alternateSite(site);
    const ctx: Ctx = { site, client: new Client(site, resolveToken(site), alt ? { site: alt, token: resolveToken(alt), onSwitch: (to, why) => {
      ctx.site = to;
      console.error(`note: ${site} cannot be reached from here (${why}); used ${to}, the same service with the same data. To use it by default: sourcegraph config set site ${siteName(to)}`);
    } } : undefined, { preferred: preferredFamily }), json: jsonOutput, yes: !!o.yes };
    print(await cmd.run(ctx, parsed.positionals.slice(1), o));
    return 0;
  } catch (e: any) {
    if (e instanceof ApiError) {
      console.error(`error: ${e.message === e.code ? e.code : `${e.message} (${e.code})`}${e.status ? ` [HTTP ${e.status}]` : ''}`);
      if (e.status === 401) console.error('Sign in with: sourcegraph login');
      if (e.code === 'NETWORK_ERROR') console.error('Check the connection with: sourcegraph doctor');
      if (e.code === 'REPOSITORY_OUTSIDE_TOKEN_SCOPE') console.error('See the scope with: sourcegraph tokens; change it with: sourcegraph tokens scope <id> --all-tags --include-public');
      if (jsonOutput && e.body) console.log(JSON.stringify(e.body, null, 2));
    } else console.error('error: ' + (e?.message || e));
    return 1;
  }
}

// Exit only after stdout and stderr have drained: process.exit() right after a
// large write to a pipe drops everything past the first 64 KB.
main(process.argv.slice(2)).then(code => {
  process.exitCode = code;
  let pending = 2;
  const done = () => { if (--pending === 0) process.exit(code); };
  process.stdout.write('', done);
  process.stderr.write('', done);
});
