import { randomBytes } from 'node:crypto';

// One HTTP API request; errors carry the server's code and message.
export class ApiError extends Error {
  constructor(public status: number, public code: string, message: string, public body: any) { super(message); }
}

export interface Request {
  method?: string;
  query?: Record<string, string | number | boolean | undefined>;
  body?: unknown;
  headers?: Record<string, string>;
  anonymous?: boolean;
}

export class Client {
  constructor(public site: string, public token?: string) {}

  url(path: string, query?: Request['query']): string {
    const u = new URL(this.site + path);
    for (const [k, v] of Object.entries(query || {})) if (v !== undefined && v !== '') u.searchParams.set(k, String(v));
    return u.toString();
  }

  async call<T = any>(path: string, req: Request = {}): Promise<T> {
    const headers: Record<string, string> = { Accept: 'application/json', 'User-Agent': 'sourcegraph-cli', ...(req.headers || {}) };
    if (this.token && !req.anonymous) headers.Authorization = 'Bearer ' + this.token;
    if (req.body !== undefined) headers['Content-Type'] = 'application/json';
    const ctl = new AbortController();
    const timer = setTimeout(() => ctl.abort(), 60_000);
    let res: Response;
    try {
      res = await fetch(this.url(path, req.query), { method: req.method || (req.body !== undefined ? 'POST' : 'GET'), headers, body: req.body === undefined ? undefined : JSON.stringify(req.body), signal: ctl.signal, redirect: 'manual' });
    } catch (e: any) {
      throw new ApiError(0, 'NETWORK_ERROR', `Cannot reach ${this.site}: ${e?.cause?.code || e?.message || e}`, null);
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
