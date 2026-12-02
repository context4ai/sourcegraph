import { randomBytes } from 'node:crypto';
import { networkDetail, unsent } from './network.js';
import { request, Response, TransportOptions } from './transport.js';

// One HTTP API request; errors carry the server's code and message.
export class ApiError extends Error {
  constructor(public status: number, public code: string, message: string, public body: any, public unsent = false) { super(message); }
}

export interface Request {
  method?: string;
  query?: Record<string, string | number | boolean | undefined>;
  body?: unknown;
  headers?: Record<string, string>;
  anonymous?: boolean;
}

// Another entry of the same service, used when the site cannot be reached.
export interface Alternate { site: string; token?: string; onSwitch?: (site: string, why: string) => void }

export class Client {
  constructor(public site: string, public token?: string, private alternate?: Alternate, private transport: TransportOptions = {}) {}

  url(path: string, query?: Request['query']): string {
    const u = new URL(this.site + path);
    for (const [k, v] of Object.entries(query || {})) if (v !== undefined && v !== '') u.searchParams.set(k, String(v));
    return u.toString();
  }

  // call sends a request. When the site cannot be reached at all (the request
  // never left this machine) and the service has another entry, the client
  // switches to that entry for this request and the rest of the command.
  async call<T = any>(path: string, req: Request = {}): Promise<T> {
    try { return await this.send<T>(path, req); } catch (e) {
      const alt = this.alternate;
      if (!alt || !(e instanceof ApiError) || !e.unsent) throw e;
      this.alternate = undefined;
      const from = this.site, token = this.token;
      this.site = alt.site;
      this.token = token ?? alt.token;
      try {
        const r = await this.send<T>(path, req);
        alt.onSwitch?.(alt.site, e.message.replace(/^Cannot reach \S+: /, ''));
        return r;
      } catch (e2) {
        this.site = from; this.token = token;
        if (e2 instanceof ApiError && e2.unsent) throw new ApiError(0, 'NETWORK_ERROR', `${e.message}; the same service at ${alt.site} cannot be reached either: ${e2.message.replace(/^Cannot reach \S+: /, '')}`, null, true);
        throw e2;
      }
    }
  }

  private async send<T>(path: string, req: Request): Promise<T> {
    const headers: Record<string, string> = { Accept: 'application/json', 'User-Agent': 'sourcegraph-cli', ...(req.headers || {}) };
    if (this.token && !req.anonymous) headers.Authorization = 'Bearer ' + this.token;
    if (req.body !== undefined) headers['Content-Type'] = 'application/json';
    const ctl = new AbortController();
    const timer = setTimeout(() => ctl.abort(), 60_000);
    let res: Response;
    try {
      res = await request(this.url(path, req.query), { method: req.method || (req.body !== undefined ? 'POST' : 'GET'), headers, body: req.body === undefined ? undefined : JSON.stringify(req.body), signal: ctl.signal }, this.transport);
    } catch (e: any) {
      throw new ApiError(0, 'NETWORK_ERROR', `Cannot reach ${this.site}: ${ctl.signal.aborted ? 'no response within 60 s' : networkDetail(e)}`, null, !ctl.signal.aborted && unsent(e));
    } finally { clearTimeout(timer); }
    const text = await res.text();
    let body: any = text;
    try { body = text ? JSON.parse(text) : {}; } catch { /* keep text */ }
    if (!res.ok) {
      const code = body?.Meta?.Code || body?.error || `HTTP_${res.status}`;
      const message = body?.Error || body?.message || (typeof body === 'string' && body.slice(0, 200)) || code;
      throw new ApiError(res.status, code, message, body);
    }
    return body as T;
  }
}

export function idempotencyKey(): string {
  return 'cli-' + randomBytes(12).toString('hex');
}
