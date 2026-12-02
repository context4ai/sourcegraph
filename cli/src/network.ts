// Reaching a site over IPv4 or IPv6, and explaining why it cannot be reached.
import net from 'node:net';
import tls from 'node:tls';
import { lookup } from 'node:dns/promises';
import { request, TransportOptions } from './transport.js';

// Some networks reach a site over only one address family: private IPv4
// addresses of another region are often not routed while IPv6 is. Node 20+
// tries the next address (and family) when one does not answer within 250 ms;
// Node 18 waits on the first address until the connection times out. Turn the
// Node 20 behaviour on for Node 18 too, unless the user switched it off.
export function enableFamilyFallback(): void {
  const flags = [...process.execArgv, ...(process.env.NODE_OPTIONS || '').split(/\s+/)];
  if (flags.includes('--no-network-family-autoselection')) return;
  if (typeof net.setDefaultAutoSelectFamily === 'function') net.setDefaultAutoSelectFamily(true);
}

export function familyFallback(): boolean {
  return typeof net.getDefaultAutoSelectFamily === 'function' ? net.getDefaultAutoSelectFamily() : false;
}

// networkDetail names why a request failed: the error code and, when several
// addresses were tried, each address with its own error.
export function networkDetail(e: any): string {
  if (e?.name === 'TimeoutError' || e?.name === 'AbortError') return 'no response in time';
  const c = e?.cause ?? e;
  const tried = (c?.errors || []).filter((x: any) => x?.address).map((x: any) => `${x.address} ${x.code || x.message}`);
  const code = c?.code || c?.message || e?.message || String(e);
  return tried.length ? `${code} (tried ${tried.join(', ')})` : code;
}

// unsent tells whether a failed request never reached the server: the name did
// not resolve or no connection could be opened. Only then is it safe to send
// the same request to another entry of the service.
export function unsent(e: any): boolean {
  const c = e?.cause ?? e;
  if (c?.unsent === true || c?.code === 'UND_ERR_CONNECT_TIMEOUT') return true;
  if (c instanceof AggregateError && Array.isArray(c.errors) && c.errors.every((x: any) => x?.syscall === 'connect' || x?.address)) return true;
  return ['connect', 'getaddrinfo'].includes(c?.syscall) && ['ECONNREFUSED', 'ENETUNREACH', 'EHOSTUNREACH', 'ETIMEDOUT', 'ENOTFOUND', 'EAI_AGAIN'].includes(c?.code);
}

export interface Probe { address: string; family: 4 | 6; ok: boolean; ms?: number; error?: string; tls?: { ok: boolean; ms?: number; error?: string } }
export interface Diagnosis {
  site: string; node: string; family_fallback: boolean;
  dns_error?: string; addresses: Probe[];
  https: { ok: boolean; status?: number; ms: number; error?: string };
  sign_in?: { ok: boolean; user?: string; error?: string; skipped?: boolean };
  alternate?: { site: string; ok: boolean; status?: number; error?: string };
  advice: string[];
}

// usable: the address completes what a request needs (TLS for https sites).
const usable = (a: Probe) => (a.tls ? a.tls.ok : a.ok);

// probeTLS completes a TLS handshake with one address for host name servername.
function probeTLS(address: string, port: number, servername: string, timeout: number, ca?: string | Buffer): Promise<NonNullable<Probe['tls']>> {
  const started = Date.now();
  return new Promise(resolve => {
    const s = tls.connect({ host: address, port, servername, ca: ca ? [...tls.rootCertificates, String(ca)] : undefined, ALPNProtocols: ['http/1.1'] });
    let tcp = false;
    const done = (r: NonNullable<Probe['tls']>) => { s.destroy(); resolve(r); };
    s.once('connect', () => { tcp = true; });
    s.setTimeout(timeout, () => done({ ok: false, error: tcp ? 'TLS_HANDSHAKE_TIMEOUT' : 'ETIMEDOUT' }));
    s.once('secureConnect', () => done({ ok: true, ms: Date.now() - started }));
    s.once('error', (e: any) => done({ ok: false, error: e.code || e.message }));
  });
}

// probe opens one TCP connection to one address, without falling back.
function probe(address: string, family: 4 | 6, port: number, timeout: number): Promise<Probe> {
  const started = Date.now();
  return new Promise(resolve => {
    const s = net.connect({ host: address, port, autoSelectFamily: false } as net.NetConnectOpts);
    const done = (p: Partial<Probe>) => { s.destroy(); resolve({ address, family, ok: false, ...p }); };
    s.setTimeout(timeout, () => done({ error: 'ETIMEDOUT' }));
    s.once('connect', () => done({ ok: true, ms: Date.now() - started }));
    s.once('error', (e: any) => done({ error: e.code || e.message }));
  });
}

// diagnose checks a site the way a request reaches it: name resolution, a TCP
// connection to each address, an HTTPS request and, with a token, the sign-in.
export async function diagnose(site: string, whoami?: () => Promise<any>, otherSites: string[] = [], transport: TransportOptions = {}): Promise<Diagnosis> {
  const u = new URL(site), port = Number(u.port || (u.protocol === 'http:' ? 80 : 443));
  const d: Diagnosis = { site, node: process.version, family_fallback: familyFallback(), addresses: [], https: { ok: false, ms: 0 }, advice: [] };
  let found: { address: string; family: number }[] = [];
  try { found = await lookup(u.hostname.replace(/^\[|\]$/g, ''), { all: true, verbatim: true }); } catch (e: any) { d.dns_error = e.code || e.message; }
  const host = u.hostname.replace(/^\[|\]$/g, '');
  d.addresses = await Promise.all(found.map(async a => {
    const p = await probe(a.address, a.family === 6 ? 6 : 4, port, 3000);
    if (p.ok && u.protocol === 'https:') p.tls = await probeTLS(a.address, port, host, 5000, transport.ca);
    return p;
  }));
  const started = Date.now();
  try {
    const r = await request(site + '/readyz', { signal: AbortSignal.timeout(15_000), headers: { 'User-Agent': 'sourcegraph-cli' } }, transport);
    await r.text();
    d.https = { ok: r.ok, status: r.status, ms: Date.now() - started };
  } catch (e) { d.https = { ok: false, ms: Date.now() - started, error: networkDetail(e) }; }
  if (whoami && !d.https.status) d.sign_in = { ok: false, skipped: true };
  else if (whoami) {
    try { const me = await whoami(); d.sign_in = { ok: true, user: `${me.user.name} (${me.user.role})` }; }
    catch (e: any) { d.sign_in = { ok: false, error: e.status === 401 ? 'the token is invalid or expired' : e.message }; }
  }
  d.advice = advise(d, otherSites);
  return d;
}

// advise turns a diagnosis into what to do next.
export function advise(d: Diagnosis, otherSites: string[] = []): string[] {
  const out: string[] = [];
  const by = (f: 4 | 6) => d.addresses.filter(a => a.family === f);
  const up = (f: 4 | 6) => by(f).some(usable), down = (f: 4 | 6) => by(f).length > 0 && !up(f);
  const tlsOnly = (f: 4 | 6) => by(f).some(a => a.ok && a.tls && !a.tls.ok);
  const others = otherSites.length ? ` Or try another site: ${otherSites.map(s => `sourcegraph doctor --site ${s}`).join(', ')}.` : '';
  if (d.dns_error) out.push(`The site name does not resolve on this network (${d.dns_error}). Check DNS, VPN or the office network.${others}`);
  else if (!d.addresses.some(a => a.ok)) out.push(`No address of the site accepts connections from here. Check VPN, the office network or a firewall.${others}`);
  else if (!d.addresses.some(usable)) out.push(`Connections open but no address completes TLS: a proxy, firewall or TLS inspection is in the way.${others}`);
  else for (const [bad, good] of [[4, 6], [6, 4]] as const) {
    if (!down(bad) || !up(good)) continue;
    if (tlsOnly(bad)) {
      out.push(`IPv${bad} addresses accept connections here but do not complete TLS; IPv${good} does. The CLI uses IPv${good} automatically and remembers it.`);
      out.push(`MCP clients and other programs keep the first address that connects: start them with NODE_OPTIONS=--dns-result-order=ipv${good}first (Node), or point them at another site that answers.`);
      continue;
    }
    out.push(d.family_fallback
      ? `IPv${bad} addresses do not answer here; IPv${good} does. The CLI switches to IPv${good} automatically.`
      : `IPv${bad} addresses do not answer here; IPv${good} does. Remove --no-network-family-autoselection so the CLI can switch to IPv${good}.`);
    out.push(`MCP clients and other programs connect on their own: on Node 20+ they switch the same way; on Node 18 set NODE_OPTIONS=--network-family-autoselection.`);
  }
  if (d.addresses.some(usable) && !d.https.ok) out.push(d.https.status
    ? `The site answered HTTP ${d.https.status}: it is reachable but not ready; try again later or use another site.`
    : `Connections open but the HTTPS request failed (${d.https.error}): a proxy or TLS inspection may be in the way.`);
  if (d.alternate?.ok) out.unshift(`${d.alternate.site} answers from here: it is another entry of the same service, with the same data and tokens. Other commands switch to it automatically; to use it by default: sourcegraph config set site ${d.alternate.site}`);
  if (d.sign_in && !d.sign_in.ok && !d.sign_in.skipped) out.push(`Sign-in: ${d.sign_in.error}. Sign in again with: sourcegraph login`);
  if (!out.length) out.push('The site is reachable from here.');
  return out;
}

export function diagnosisText(d: Diagnosis): string {
  const lines = [`site      ${d.site}`, `node      ${d.node} · switch between IPv4 and IPv6: ${d.family_fallback ? 'on' : 'off'}`];
  if (d.dns_error) lines.push(`dns       failed: ${d.dns_error}`);
  else {
    lines.push(`dns       ${d.addresses.length} address${d.addresses.length === 1 ? '' : 'es'}`);
    for (const a of d.addresses) {
      const tlsText = !a.tls ? '' : a.tls.ok ? `, TLS in ${a.tls.ms} ms` : `, TLS fails: ${a.tls.error}`;
      lines.push(`  IPv${a.family}  ${a.address.padEnd(40)} ${a.ok ? `connects in ${a.ms} ms${tlsText}` : `fails: ${a.error}`}`);
    }
  }
  lines.push(`https     ${d.https.status ? `/readyz answered ${d.https.status}` : `failed: ${d.https.error}`} in ${d.https.ms} ms`);
  if (d.alternate) lines.push(`same service ${d.alternate.site}: ${d.alternate.ok ? 'answers' : d.alternate.status ? `answered ${d.alternate.status}` : 'failed: ' + d.alternate.error}`);
  lines.push(`sign-in   ${!d.sign_in ? 'not signed in (public repositories only)' : d.sign_in.ok ? d.sign_in.user : d.sign_in.skipped ? 'not checked (the site cannot be reached)' : 'failed: ' + d.sign_in.error}`);
  return [...lines, '', ...d.advice].join('\n');
}
