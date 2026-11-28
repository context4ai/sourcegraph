// Repository settings: the API takes the complete state, so changes are
// merged into the current settings (same keys as the MCP repository_settings tool).
export const SETTING_KEYS = ['branches', 'default_branch', 'retention_days', 'retention_count', 'sync_interval_minutes', 'git_timeout_minutes', 'public_read', 'enabled', 'pinned_commits', 'max_storage_bytes', 'path_groups', 'index_symlinks', 'index_generated', 'manual_updates', 'tags'];

export function settingsUpdate(current: any, changes: Record<string, unknown>): Record<string, any> {
  const policy = current.policy || {};
  const p: Record<string, any> = { branches: policy.branches || [], default_branch: !!policy.default_branch, days: policy.days || 0, count: policy.count || 0 };
  const body: Record<string, any> = { enabled: !!current.enabled, deleted: false };
  for (const k of ['pinned_commits', 'max_storage_bytes', 'git_timeout_minutes', 'public_read', 'path_groups', 'sync_interval_minutes', 'index_symlinks', 'index_generated']) {
    if (current[k] !== undefined && current[k] !== null) body[k] = current[k];
  }
  // 0 means "unset": the default storage budget (1 TiB), or no recorded interval (older repositories); the API rejects 0.
  if (!body.max_storage_bytes) delete body.max_storage_bytes;
  if (!body.sync_interval_minutes) delete body.sync_interval_minutes;
  if (body.index_symlinks === undefined) body.index_symlinks = true;
  if (body.index_generated === undefined) body.index_generated = false;
  for (const [k, v] of Object.entries(changes)) {
    switch (k) {
      case 'branches': case 'default_branch': p[k] = v; break;
      case 'retention_days': p.days = v; p.count = 0; break;
      case 'retention_count': p.count = v; p.days = 0; break;
      default:
        if (!SETTING_KEYS.includes(k)) throw new Error(`Unknown setting "${k}". Settings: ${SETTING_KEYS.join(', ')}`);
        body[k] = v;
    }
  }
  body.policy = p;
  return body;
}

// key=value pairs: numbers, true/false, comma lists for branches/pinned_commits/tags,
// path_groups as name:dir1,dir2;name2:dir3.
export function parseAssignments(args: string[]): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const a of args) {
    const i = a.indexOf('=');
    if (i <= 0) throw new Error(`Expected key=value, got "${a}"`);
    const k = a.slice(0, i).replace(/-/g, '_'), v = a.slice(i + 1);
    if (k === 'branches' || k === 'pinned_commits' || k === 'tags') out[k] = v ? v.split(',').map(s => s.trim()).filter(Boolean) : [];
    else if (k === 'path_groups') out[k] = v.split(';').filter(Boolean).map(g => { const [name, dirs] = g.split(':'); return { name: name.trim(), paths: (dirs || '').split(',').map(s => s.trim()).filter(Boolean) }; });
    else if (v === 'true' || v === 'false') out[k] = v === 'true';
    else if (/^-?\d+$/.test(v)) out[k] = Number(v);
    else out[k] = v;
  }
  return out;
}
