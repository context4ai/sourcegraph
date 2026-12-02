// HTTPS requests that fall back across a site's addresses until TLS completes.
//
// Some networks connect to an address but never finish the TLS handshake on it
// (seen for a site's private IPv4 addresses from another region, while its
// IPv6 addresses work). Node's fetch picks the first address whose TCP
// connection opens and then waits for TLS until it times out, so falling back
// between IPv4 and IPv6 (autoSelectFamily) does not help. Here an address only
// wins once its TLS handshake completes, with certificate and host name
// verified as usual; a slow address gets company from the next one after a
// short delay, and the first to finish is used. The address family that worked
// is remembered per host so later commands start with it.
import http from 'node:http';
import https from 'node:https';
import net from 'node:net';
import tls from 'node:tls';
import { lookup as dnsLookup } from 'node:dns/promises';

export interface Address { address: string; family: number }
export interface TransportOptions {
  lookup?: (host: string) => Promise<Address[]>;
  /** Extra trusted CA (tests). */
  ca?: string | Buffer;
  /** Delay before trying the next address while one is still connecting. */
  staggerMs?: number;
  /** Time each address may take for TCP plus TLS. */
  attemptMs?: number;
  /** Remembered family for a host (read) and the family that worked (write). */
  preferred?: { get(host: string): number | undefined; set(host: string, family: number): void };
}

export interface Attempt { address: string; family: number; code: string }

// ConnectError: no address completed TLS. The request was not sent.
export class ConnectError extends Error {
  code = 'ECONNECT_FAILED';
  unsent = true;
  constructor(public host: string, public errors: Attempt[]) {
    super(errors.length ? `no address completed TLS (${errors.map(e => `${e.address} ${e.code}`).join(', ')})` : `${host} has no address`);
  }
}

const defaultLookup = async (host: string): Promise<Address[]> => dnsLookup(host, { all: true, verbatim: true });

// order interleaves the families, starting with the preferred one (else the
// resolver's first answer), as RFC 8305 does.
export function order(addresses: Address[], preferred?: number): Address[] {
  const first = preferred && addresses.some(a => a.family === preferred) ? preferred : addresses[0]?.family;
  const a = addresses.filter(x => x.family === first), b = addresses.filter(x => x.family !== first);
  const out: Address[] = [];
  for (let i = 0; i < Math.max(a.length, b.length); i++) {
    if (a[i]) out.push(a[i]);
    if (b[i]) out.push(b[i]);
  }
  return out;
}

// connectTLS returns a socket whose TLS handshake with host completed.
export async function connectTLS(host: string, port: number, opts: TransportOptions = {}, signal?: AbortSignal): Promise<tls.TLSSocket> {
  let addrs: Address[];
  if (net.isIP(host)) addrs = [{ address: host, family: net.isIP(host) }];
  else {
    try { addrs = await (opts.lookup || defaultLookup)(host); } catch (e: any) { throw Object.assign(e, { unsent: true }); }
  }
  const list = order(addrs, opts.preferred?.get(host));
  if (!list.length) throw new ConnectError(host, []);
  const stagger = opts.staggerMs ?? 1000, attemptMs = opts.attemptMs ?? 10_000;
  return new Promise((resolve, reject) => {
    const errors: Attempt[] = [], live = new Set<tls.TLSSocket>();
    let next = 0, done = false, timer: NodeJS.Timeout | undefined;
    const finish = (err?: Error, sock?: tls.TLSSocket) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      signal?.removeEventListener('abort', onAbort);
      for (const s of live) if (s !== sock) s.destroy();
      if (sock) resolve(sock); else reject(err);
    };
    const onAbort = () => finish(Object.assign(new Error('aborted'), { name: 'AbortError' }));
    signal?.addEventListener('abort', onAbort);
    const start = () => {
      clearTimeout(timer);
      if (done || next >= list.length) return;
      const a = list[next++];
      const s = tls.connect({ host: a.address, port, servername: host, ca: opts.ca ? [...tls.rootCertificates, String(opts.ca)] : undefined, ALPNProtocols: ['http/1.1'] });
      live.add(s);
      let tcp = false;
      s.once('connect', () => { tcp = true; });
      const fail = (code: string) => {
        if (!live.delete(s)) return;
        s.destroy();
        errors.push({ address: a.address, family: a.family, code });
        if (next < list.length) start();
        else if (!live.size) finish(new ConnectError(host, errors));
      };
      s.setTimeout(attemptMs, () => fail(tcp ? 'TLS_HANDSHAKE_TIMEOUT' : 'ETIMEDOUT'));
      s.once('error', (e: any) => fail(e.code || e.message));
      s.once('secureConnect', () => {
        s.setTimeout(0);
        live.delete(s);
        opts.preferred?.set(host, a.family);
        finish(undefined, s);
      });
      if (next < list.length) timer = setTimeout(start, stagger);
    };
    start();
  });
}

export interface Response { status: number; ok: boolean; headers: http.IncomingHttpHeaders; text(): Promise<string> }
export interface RequestInit { method?: string; headers?: Record<string, string>; body?: string; signal?: AbortSignal }

// useFetch: when Node's fetch is told to use the environment's proxy
// (NODE_USE_ENV_PROXY=1 or --use-env-proxy), keep fetch so the proxy is used;
// otherwise fetch connects directly too, and this transport does it better.
export function useFetch(env: NodeJS.ProcessEnv = process.env, argv: string[] = process.execArgv): boolean {
  const proxy = ['HTTPS_PROXY', 'https_proxy', 'HTTP_PROXY', 'http_proxy'].some(k => env[k]);
  const honoured = env.NODE_USE_ENV_PROXY === '1' || [...argv, ...(env.NODE_OPTIONS || '').split(/\s+/)].includes('--use-env-proxy');
  return proxy && honoured;
}

// request sends one HTTP request; https URLs connect with connectTLS.
export async function request(url: string, init: RequestInit = {}, opts: TransportOptions = {}): Promise<Response> {
  const u = new URL(url);
  if (u.protocol === 'https:' && useFetch()) return fetchResponse(url, init);
  const secure = u.protocol === 'https:';
  const host = u.hostname.replace(/^\[|\]$/g, '');
  const port = Number(u.port || (secure ? 443 : 80));
  const socket = secure ? await connectTLS(host, port, opts, init.signal) : undefined;
  return new Promise((resolve, reject) => {
    const headers: Record<string, string> = { ...(init.headers || {}) };
    if (init.body !== undefined) headers['Content-Length'] = String(Buffer.byteLength(init.body));
    // Without an agent and with createConnection, Node uses the connected socket.
    const options: https.RequestOptions = { method: init.method || 'GET', host, port, path: u.pathname + u.search, headers, signal: init.signal };
    if (socket) options.createConnection = () => socket;
    else options.agent = false;
    const req = (secure ? https : http).request(options, res => {
      const chunks: Buffer[] = [];
      res.on('data', (c: Buffer) => chunks.push(c));
      const status = res.statusCode || 0;
      const body = new Promise<string>((ok, bad) => { res.on('end', () => ok(Buffer.concat(chunks).toString('utf8'))); res.on('error', bad); });
      body.catch(() => {});
      resolve({ status, ok: status >= 200 && status < 300, headers: res.headers, text: () => body });
    });
    req.on('error', reject);
    req.end(init.body);
  });
}

async function fetchResponse(url: string, init: RequestInit): Promise<Response> {
  const r = await fetch(url, { method: init.method, headers: init.headers, body: init.body, signal: init.signal, redirect: 'manual' });
  const headers: http.IncomingHttpHeaders = {};
  r.headers.forEach((v, k) => { headers[k] = v; });
  return { status: r.status, ok: r.ok, headers, text: () => r.text() };
}
