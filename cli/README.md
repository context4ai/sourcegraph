# @c4a/sourcegraph

Command-line client for [Sourcegraph](https://github.com/context4ai/sourcegraph): search and read code at a pinned commit, register and manage repositories, and change personal and site settings. It uses the site's HTTP API, so it can do what the website does, with the same permissions.

```bash
npm i -g @c4a/sourcegraph
sourcegraph login            # approve in the browser; a 90-day token is saved
sourcegraph search -r context4ai/sourcegraph -g '*.go' 'func main'
```

## Sites

| Site | Address |
| --- | --- |
| Context4AI (default) | https://context4ai.org/sourcegraph |

Choose with `--site default`, `--url <address>` (any https address, e.g. https://context4ai.org/sourcegraph), `SOURCEGRAPH_URL`, or `sourcegraph config set site <default|url>`. Sign-ins are kept per site.

## Sign-in

- `sourcegraph login` opens the site; after you approve, the CLI receives a personal API token (90 days) and stores it in `~/.config/sourcegraph/config.json` (mode 0600).
- `sourcegraph login --token sgk_…` stores a token created in User settings.
- `SOURCEGRAPH_API_TOKEN` overrides the stored token (CI, agents).
- `sourcegraph logout` revokes the token on the site and forgets it.

A token acts as its owner: it reads what you can read, manages repositories you manage, and — while you are a site administrator — administers the site.

## Commands

| Area | Commands |
| --- | --- |
| Query | `repos`, `search`, `read`, `read-many`, `list`, `diff`, `resolve`, `refs`, `status` |
| Repositories | `repo add/show/set/enable/disable/delete/purge/resume/managers` |
| Jobs | `jobs <repo> [list|cancel|sync|retry|index]` |
| Personal settings | `tokens [create|scope|delete]`, `credentials` |
| Tags | `tags`, `tags rename <old> <new>` |
| Site administration | `admin settings/users/role/credentials/query-errors/clear-jobs/cluster/instances/statistics/logs` |
| MCP | `mcp` prints a client configuration |
| Connection | `doctor` checks DNS, each IPv4/IPv6 address, HTTPS and the sign-in, and says what to do |

`sourcegraph admin logs [--hours N] [--level warn|error|info] [--msg TEXT] [--limit N]` shows service logs of all instances (default: warnings and errors, last 24 hours).

`sourcegraph read <repo> <path>` prints lines 1–200 by default; `--start N` alone reads 200 lines from line N, and `--start/--end` reads a range of up to 2000 lines per call. `--all` reads the whole file page by page at the commit of the first page, with continuous line numbers. It stops after 20000 lines and still exits 0: the command that continues is printed on stderr, and `--json` output keeps `HasMore: true` and `NextStartLine`.

Some networks reach a site over only IPv4 or only IPv6. When an address does not answer within 250 ms the CLI tries the next one, including the other family (on Node 18 too; the Node option `--no-network-family-autoselection` turns this off). If a command reports `NETWORK_ERROR`, `sourcegraph doctor` shows which addresses answer from this machine. MCP clients connect on their own: Node 20+ switches the same way; on Node 18 set `NODE_OPTIONS=--network-family-autoselection`.

Run `sourcegraph <command> --help` for flags. `--json` prints the API's raw output; `--yes` skips confirmations.

Repository settings use `key=value` (`sourcegraph repo set org/repo sync_interval_minutes=60 public_read=false`). Intervals under 30 minutes are for site administrators; others are raised to 30 minutes with a warning. `manual_updates=true` turns off automatic updates (scheduled checks); `tags=a,b` replaces the tags and `tags=` clears them.

`sourcegraph repo add <repo> [--tag T]... [--manual]` labels a new repository and optionally registers it without automatic updates. `sourcegraph repos --tag T` lists repositories with any of the given tags.
