// Generates the distribution files that name this deployment from
// config/deployment.json: the Skill, the CLI README and the CLI package's name
// and registry. The website and the CLI read the profile when they are built.
// `--check` fails when a generated file differs from what the profile gives.
import { readFileSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');
const check = process.argv.includes('--check');
const d = JSON.parse(readFileSync(join(root, 'config/deployment.json'), 'utf8'));

const trim = u => String(u || '').replace(/\/+$/, '');
const sites = d.sites || [];
if (!sites.length) throw new Error('config/deployment.json: "sites" lists no site');
const def = sites.find(s => s.id === d.default_site) || sites[0];
const cli = d.cli || {};
if (!cli.package) throw new Error('config/deployment.json: "cli.package" is required');

const values = {
  'skill.name': (d.skill || {}).name || 'sourcegraph',
  'skill.sites_note': (d.skill || {}).sites_note || '',
  mcp_server_name: d.mcp_server_name || 'sourcegraph',
  'cli.package': cli.package,
  // cli.install overrides the npm command, e.g. a release tarball before the
  // package is on the registry.
  cli_install: cli.install || ('npm i -g ' + cli.package + (cli.registry ? ' --registry ' + trim(cli.registry) : '')),
  site_ids: sites.map(s => s.id).join('|'),
  default_site_label: def.label,
  default_site_url: trim(def.url),
  plugin_guide_clause: (d.docs || {}).plugin_guide ? '; with Context knowledge: ' + d.docs.plugin_guide : '',
  public_url_example: d.public_url ? ', e.g. ' + trim(d.public_url) : '',
  skill_sites_table: sites.map(s => {
    const k = s.skill || {};
    const also = (s.aliases || []).length ? ' (also ' + s.aliases.map(trim).join(', ') + ')' : '';
    return `| ${k.label || s.label} | ${trim(s.url)}${also} | ${k.use || ''} |`;
  }).join('\n'),
  readme_sites_table: sites.map(s => `| ${s.readme_label || s.label} | ${trim(s.url)} |`).join('\n'),
};

function render(template) {
  return template.replace(/\{\{([a-z_.]+)\}\}/g, (_, key) => {
    if (!(key in values)) throw new Error('Unknown placeholder {{' + key + '}}');
    return values[key];
  });
}

const outputs = [
  ['skills/' + values['skill.name'] + '/SKILL.md', render(readFileSync(join(root, 'scripts/deployment/skill.md'), 'utf8'))],
  ['cli/README.md', render(readFileSync(join(root, 'scripts/deployment/cli-readme.md'), 'utf8'))],
];
// The package's name and registry lines; the rest of package.json is kept as written.
const pkgPath = 'cli/package.json';
let pkgText = readFileSync(join(root, pkgPath), 'utf8');
const setField = (text, key, value) => {
  const re = new RegExp('("' + key + '":\\s*)"[^"]*"');
  if (!re.test(text)) throw new Error(pkgPath + ': no "' + key + '" field');
  return text.replace(re, (_, head) => head + JSON.stringify(value));
};
pkgText = setField(pkgText, 'name', cli.package);
pkgText = setField(pkgText, 'registry', trim(cli.registry || 'https://registry.npmjs.org') + '/');
outputs.push([pkgPath, pkgText]);

const stale = [];
for (const [path, text] of outputs) {
  const current = readFileSync(join(root, path), 'utf8');
  if (current === text) continue;
  if (check) stale.push(path);
  else { writeFileSync(join(root, path), text); console.log('updated ' + path); }
}
if (stale.length) {
  console.error('Out of date with config/deployment.json (run: node scripts/sync-deployment.mjs): ' + stale.join(', '));
  process.exit(1);
}
