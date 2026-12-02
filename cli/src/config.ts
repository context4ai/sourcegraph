// Site selection and the stored sign-in, one token per site.
import { mkdirSync, readFileSync, writeFileSync, chmodSync } from 'node:fs';
import { homedir } from 'node:os';
import { join, dirname } from 'node:path';

import deployment from '../../config/deployment.json' with { type: 'json' };

// The sites come from the deployment profile (config/deployment.json), bundled
// at build time: a private deployment builds a CLI that knows its own sites.
export interface Site { id: string; label: string; url: string; aliases?: string[]; cli?: string; production_entry?: { site: string } }
export const DEPLOYMENT = deployment as unknown as {
  sites: Site[]; default_site: string; site_aliases?: Record<string, string>; public_url?: string;
  site_notice?: { site: string; recommend: string; cli?: string };
  mcp_server_name?: string;
};
const trim = (u: string) => u.replace(/\/+$/, '');
export const SITES: Record<string, string> = Object.fromEntries(DEPLOYMENT.sites.map(s => [s.id, trim(s.url)]));
const ALIASES: Record<string, string> = DEPLOYMENT.site_aliases || {};
export const DEFAULT_SITE = SITES[DEPLOYMENT.default_site] || trim(DEPLOYMENT.sites[0].url);
const SITE_IDS = DEPLOYMENT.sites.map(s => s.id);

export interface Config { site?: string; tokens?: Record<string, string>; routes?: Record<string, { family: number; at: string }> }

// The address family (4 or 6) whose TLS handshake last completed for a host,
// so later commands try it first. Kept for a week; refreshed at most daily.
const ROUTE_TTL = 7 * 24 * 3600_000, ROUTE_REFRESH = 24 * 3600_000;
export const preferredFamily = {
  get(host: string): number | undefined {
    const r = loadConfig().routes?.[host];
    return r && Date.now() - Date.parse(r.at) < ROUTE_TTL ? r.family : undefined;
  },
  set(host: string, family: number): void {
    const c = loadConfig(), r = c.routes?.[host];
    if (r && r.family === family && Date.now() - Date.parse(r.at) < ROUTE_REFRESH) return;
    try { saveConfig({ ...c, routes: { ...(c.routes || {}), [host]: { family, at: new Date().toISOString() } } }); } catch { /* read-only home: just do not remember */ }
  },
};

export function configPath(): string {
  const base = process.env.XDG_CONFIG_HOME || join(homedir(), '.config');
  return join(base, 'sourcegraph', 'config.json');
}

export function loadConfig(): Config {
  try { return JSON.parse(readFileSync(configPath(), 'utf8')) as Config; } catch { return {}; }
}

export function saveConfig(c: Config): void {
  const p = configPath();
  mkdirSync(dirname(p), { recursive: true, mode: 0o700 });
  writeFileSync(p, JSON.stringify(c, null, 2) + '\n', { mode: 0o600 });
  chmodSync(p, 0o600);
}

// A site is a site id (or an alias of one) of the deployment, or an https URL.
export function normalizeSite(value: string): string {
  const v = value.trim();
  const name = ALIASES[v.toLowerCase()] ?? v.toLowerCase();
  if (SITES[name]) return SITES[name];
  let u: URL;
  try { u = new URL(v); } catch { throw new Error(`Unknown site "${value}": use ${SITE_IDS.join(', ')} or an https:// address`); }
  if (u.protocol !== 'https:' && !(u.protocol === 'http:' && ['localhost', '127.0.0.1', '[::1]'].includes(u.hostname))) throw new Error('The site address must use https://');
  if (u.username || u.password || u.search || u.hash) throw new Error('The site address must not contain credentials, a query or a fragment');
  return (u.origin + u.pathname).replace(/\/+$/, '');
}

export function siteName(url: string): string {
  for (const [k, v] of Object.entries(SITES)) if (v === url) return k;
  for (const s of DEPLOYMENT.sites) if ((s.aliases || []).map(trim).includes(url)) return s.id;
  return url;
}

// alternateSite is the other entry of the same service (a site and its
// production entry): same data and same tokens, reached over another network
// path. Undefined for a site without one.
export function alternateSite(url: string): string | undefined {
  const id = siteName(url);
  for (const s of DEPLOYMENT.sites) {
    const other = s.production_entry?.site;
    if (!other || !SITES[other]) continue;
    if (s.id === id) return SITES[other];
    if (other === id) return SITES[s.id];
  }
  return undefined;
}

// --site/--url, then SOURCEGRAPH_URL, then the saved site, then the default site.
export function resolveSite(flag: string | undefined): string {
  if (flag) return normalizeSite(flag);
  if (process.env.SOURCEGRAPH_URL) return normalizeSite(process.env.SOURCEGRAPH_URL);
  const saved = loadConfig().site;
  return saved ? normalizeSite(saved) : DEFAULT_SITE;
}

// SOURCEGRAPH_API_TOKEN, then the token saved for this site.
export function resolveToken(site: string): string | undefined {
  if (process.env.SOURCEGRAPH_API_TOKEN) return process.env.SOURCEGRAPH_API_TOKEN;
  return loadConfig().tokens?.[site];
}
