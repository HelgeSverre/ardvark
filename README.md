<p align="center">
  <img src="mascots/ardvark-classic.svg" alt="ardvark mascot" width="220">
</p>

<h1 align="center">ardvark</h1>

<p align="center">
  Crawls the web for <a href="https://agenticresourcediscovery.org">ARD</a> <code>ai-catalog.json</code> documents,
  verifies them against the spec, and indexes every discovered agentic resource.
</p>

<p align="center"><a href="https://ardvark.no">ardvark.no</a></p>

---

Publishers advertise their AI agents, MCP servers, and skills in an `ai-catalog.json` at `/.well-known/`. ardvark finds those catalogs, checks them against the ARD specification, and records everything — hosts probed, catalogs found, entries, verification results — in SQLite/MySQL/Postgres plus a JSONL event log. The result is a clean, queryable dataset of the agentic resources the web is publishing — use it to track ARD adoption, feed a registry, or build whatever you want on top.

## Features

- **Domain harvesting** — crawl from seed URLs or URL lists, follow anchors to collect hosts, then probe each host once
- **Web ARD discovery** — `/.well-known/ard.json` (falling back to the legacy `/.well-known/ai-catalog.json`), `Agentmap:` directives in robots.txt, `<link rel="ard">` / `<link rel="ai-catalog">` tags, and ARD manifests or standalone entries embedded inline as `<script type="application/ld+json">`. DNS Service Binding discovery is not implemented.
- **Full catalog resolution** — recurses into nested catalogs, fetches referenced artifact documents (agent cards, MCP server cards), and harvests discovered registries via `GET /agents` (when offered) and `POST /search`, including registry referrals
- **Spec verification** — the official ARD v0.91 entry schema (`ArdManifest`/`ArdEntry`) plus semantic checks (URN grammar, value-or-reference exclusivity, query counts, …), each recorded pass/fail with a message; lenient by default toward real-world catalogs, with `verify --strict` for the exact published spec
- **Bootstrap seeding** — fill the frontier from Certificate Transparency logs, crt.sh, the Tranco top list, GitHub code search, the MCP registry, curated awesome-lists, or Common Crawl domain ranks (`ardvark seed ct|crtsh|tranco|github|mcp|curated|commoncrawl`)
- **Swappable storage** — SQLite by default; MySQL and Postgres via one config key; append-only JSONL event log alongside
- **Agent-ready** — `--json` on operational and query commands, plus an embedded stdio MCP server (`ardvark mcp`) that can crawl, search, and read indexed catalogs and entries
- **Resumable runs** — the crawl queue lives in the database; kill a run, start it again, it picks up where it stopped
- **Polite by default** — per-host rate limiting, robots.txt compliance, body-size caps, redirect caps, backoff on transient failures

## Install

```sh
# Homebrew
brew install helgesverre/tap/ardvark

# Go
go install github.com/helgesverre/ardvark/cmd/ardvark@latest
```

Or grab a binary from [releases](https://github.com/helgesverre/ardvark/releases).

## Quickstart

Crawl a site and everything it links to, probing each discovered host for ARD catalogs:

```sh
ardvark crawl https://example.com
```

Or skip crawling and probe hosts directly:

```sh
ardvark probe example.com huggingface.co
```

Seed the queue with 1000 freshly-certified domains from Certificate Transparency logs, then work through them:

```sh
ardvark seed ct --count 1000
ardvark crawl
```

Or start from `seeds/adopters.txt`, the hosts already confirmed to publish ARD catalogs:

```sh
ardvark crawl --list seeds/adopters.txt
```

Results land in `ardvark.db` (SQLite) and `ardvark.jsonl`. See what you caught:

```sh
ardvark stats
ardvark search "database agent" --verdict valid
ardvark export --format jsonl --out resources.jsonl
```

## Commands

| Command | What it does |
|---------|--------------|
| `ardvark crawl [url\|domain]... [--list file] [--force]` | Seed the frontier and run the crawler until the queue is empty. Resumes pending work from earlier runs. With a worker fleet configured, this process only drains its own shard, so pair it with `ardvark work` for the other worker indices. |
| `ardvark work [--worker i/n] [--force]` | Drain the shared frontier without seeding it. Multiple `work` processes can point at the same mysql/postgres database, each taking a disjoint `--worker` share of hosts (0-based index / total count) so they crawl cooperatively; sqlite is single-process only. Exits cleanly if the frontier is empty. |
| `ardvark probe <host>...` | Probe specific hosts for ARD documents, no crawling. |
| `ardvark seed ct [--count N] [--log oak\|argon\|nimbus\|all\|URL]` | Harvest domains from the newest Certificate Transparency log entries. Logs resolve live from the CT log list (Oak, Argon, and Nimbus by default), so shard URLs never go stale. |
| `ardvark seed crtsh [--count N] [--match keyword]` | Harvest domains from crt.sh, narrowed to certificate identities mentioning `--match` (e.g. `agent`, `mcp`); without `--match`, queries a curated agent/mcp/ai keyword set instead of an unfiltered wildcard, which crt.sh can't serve. |
| `ardvark seed tranco [--top N] [--url URL]` | Queue the top N domains from the Tranco list — the established web CT seeding misses. |
| `ardvark seed github [--count N] [--query q]` | Search GitHub code search for well-known ARD catalog files and queue the owning repositories' domains. Highest-precision source — a hit is a real deployed catalog. Requires `GITHUB_TOKEN`. |
| `ardvark seed mcp [--count N] [--registry URL]` | Harvest domains from the official MCP server registry: each server's remote endpoint host plus a domain decoded from its reverse-DNS-style name. |
| `ardvark seed curated [--count N] [--url U]...` | Extract candidate domains from curated awesome-lists (community MCP server lists by default), dropping hosting/badge/social infrastructure so only real product domains remain. Repeated `--url` replaces the default list set. |
| `ardvark seed commoncrawl [--top N] [--offset M] [--graph ID]` | Queue the top N domains from the latest Common Crawl web-graph domain ranks (~121M ranked domains vs Tranco's 1M). Streams the gzipped ranks file and stops reading as soon as N domains are collected; `--offset` skips the first M ranks to sample deeper slices. |
| `ardvark verify <path\|url>` | Verify one catalog — local file or remote URL — and print the check report. Exits 1 if invalid. `--strict` validates against the exact published spec schema (format assertions as errors); `--stored` re-verifies everything in the database. |
| `ardvark search [text] [filters]` | Search indexed entries by text, host, publisher, media type, tag, and catalog verdict. Supports stable cursor pagination and `--json`. |
| `ardvark get catalog <id\|url>` | Read one stored catalog, including its raw document, checks, and a cursor-paginated entry page. Supports `--json`. |
| `ardvark get entry <id\|urn>` | Read one stored entry with its catalog context, raw entry, and checks. Supports `--json`. |
| `ardvark export [--format jsonl\|csv] [--out file] [--overwrite]` | Dump discovered resources with their verification status. Existing files are rejected unless `--overwrite` is set. |
| `ardvark stats` | Summarize the dataset: hosts probed, catalogs by verdict, entries by type. |
| `ardvark info` | Show installation metadata: version, resolved config path, database and log locations. Never opens the database. |
| `ardvark migrate` | Create/update the database schema. |
| `ardvark mcp` | Serve crawl operations and read-only search/get operations as MCP tools over stdio. Catalogs and entries are also available as `ardvark://` resource templates. |

`crawl`, `work`, `probe`, every `seed` source, `verify`, `search`, both `get` subcommands, `stats`, and `info` also take `--json` to emit the result as pretty-printed JSON on stdout (diagnostics go to stderr; exit codes are unchanged) — the same typed structures the MCP tools return.

## Configuration

ardvark runs with sensible defaults and no config file. To change anything, drop an `ardvark.json` in the working directory, in your user config dir (`~/.config/ardvark/ardvark.json` on Linux/macOS — `$XDG_CONFIG_HOME` respected — or `%AppData%\ardvark\ardvark.json` on Windows), or pass `--config path`. Explicit `--config` wins, then the working directory, then the user config dir. Relative file paths in a config (`storage.dsn` for sqlite, `log.file`) resolve against the config file's directory, not the process's working directory — so a user-dir config keeps its database and event log in `~/.config/ardvark/` unless it says otherwise; with no config file at all, the defaults land in the working directory. The file is schema-validated — a typo'd key or bad value gets a precise error, not silent misbehavior.

```json
{
  "storage": { "driver": "sqlite", "dsn": "ardvark.db" },
  "log":     { "file": "ardvark.jsonl", "level": "info" },
  "crawler": {
    "concurrency": 8,
    "maxDepth": 2,
    "maxPagesPerDomain": 50,
    "perHostRequestsPerSecond": 1,
    "requestTimeoutSeconds": 15,
    "maxBodyBytes": 5242880,
    "userAgent": "ardvark (+https://github.com/helgesverre/ardvark)",
    "respectRobotsTxt": true,
    "refreshAfterHours": 168,
    "leaseSeconds": 600,
    "worker": { "index": 0, "count": 1 }
  },
  "ard":      { "maxCatalogDepth": 3, "fetchArtifacts": true },
  "registry": { "harvest": true, "maxReferralDepth": 2, "pageLimit": 20 },
  "seed": {
    "ct":     { "logListUrl": "https://www.gstatic.com/ct/log_list/v3/log_list.json", "logs": ["oak", "argon", "nimbus"], "entryCount": 1000 },
    "crtsh":  { "endpoint": "https://crt.sh", "count": 1000 },
    "tranco": { "listUrl": "https://tranco-list.eu/top-1m.csv.zip", "top": 1000 },
    "github": { "query": "filename:ai-catalog.json path:.well-known", "count": 100 },
    "mcp":    { "registryUrl": "https://registry.modelcontextprotocol.io", "count": 1000 },
    "curated": {
      "urls": [
        "https://raw.githubusercontent.com/punkpeye/awesome-mcp-servers/main/README.md",
        "https://raw.githubusercontent.com/wong2/awesome-mcp-servers/main/README.md",
        "https://raw.githubusercontent.com/appcypher/awesome-mcp-servers/main/README.md"
      ],
      "count": 500
    },
    "commoncrawl": {
      "graphInfoUrl": "https://index.commoncrawl.org/graphinfo.json",
      "graph": "",
      "top": 1000,
      "offset": 0
    }
  }
}
```

| Key | Default | Meaning |
|-----|---------|---------|
| `storage.driver` | `sqlite` | `sqlite`, `mysql`, or `postgres` |
| `storage.dsn` | `ardvark.db` | File path (sqlite; relative resolves against the config file's directory) or DSN (mysql/postgres) |
| `log.file` | `ardvark.jsonl` | JSONL event log path (relative resolves against the config file's directory) |
| `crawler.concurrency` | `8` | Parallel workers |
| `crawler.maxDepth` | `2` | Anchor-following depth from seeds |
| `crawler.maxPagesPerDomain` | `50` | Page budget per domain |
| `crawler.perHostRequestsPerSecond` | `1` | Politeness rate limit |
| `crawler.refreshAfterHours` | `168` | Skip hosts probed within this window |
| `crawler.leaseSeconds` | `600` | How long a claimed work item can stay in progress before it's treated as stalled and reclaimed (must outlast the slowest handler; distributed crawling only) |
| `crawler.worker.index` | `0` | This process's 0-based shard among `crawler.worker.count` cooperating workers (must be `< count`); overridden by `--worker i/n` |
| `crawler.worker.count` | `1` | Total workers sharing one mysql/postgres frontier; `1` disables sharding (single-process); max `8192`; changing it is fleet-wide — stop and drain every worker before restarting with a new value |
| `ard.maxCatalogDepth` | `3` | Nested-catalog recursion bound |
| `registry.maxReferralDepth` | `2` | Registry referral-following bound |
| `seed.crtsh.count` | `1000` | Default `seed crtsh` domain count (own key, not shared with `seed.ct.entryCount`) |
| `seed.tranco.top` | `1000` | Default `seed tranco` domain count |
| `seed.github.query` | `filename:ai-catalog.json path:.well-known` | GitHub code-search query for `seed github` |
| `seed.github.count` | `100` | Default `seed github` domain count |
| `seed.mcp.registryUrl` | `https://registry.modelcontextprotocol.io` | MCP registry API base URL for `seed mcp` |
| `seed.mcp.count` | `1000` | Default `seed mcp` domain count |
| `seed.curated.urls` | three awesome-mcp-servers READMEs | List documents scanned by `seed curated` |
| `seed.curated.count` | `500` | Default `seed curated` domain count |
| `seed.commoncrawl.graph` | `""` (latest) | Common Crawl web-graph release id for `seed commoncrawl` |
| `seed.commoncrawl.top` | `1000` | Default `seed commoncrawl` domain count |
| `seed.commoncrawl.offset` | `0` | Ranked domains skipped before collecting |

## What gets stored

Every raw document is kept verbatim alongside the extracted data, so you can re-process without re-crawling:

- **domains / probes** — every host probed, by which mechanism, with full probe history
- **catalogs / catalog_entries** — parsed catalogs with URN segments split out for filtering; registry-harvested entries live in the same table with provenance
- **artifacts** — the fetched agent cards and MCP server cards entries point at
- **verification_checks** — one row per check per catalog: a machine-readable spec report card

Invalid catalogs are stored too, flagged `invalid` — "found but broken" is useful data.

## Verification

A catalog's verdict is `valid`, `valid_with_warnings`, or `invalid`, rolled up from:

1. JSON Schema validation against the official ARD v0.91 entry schema (Draft 2020-12): the document as an `ArdManifest`, each entry as an `ArdEntry`. Only `entries` is required; other top-level members such as `specVersion` and `host` are ignored.
2. Semantic checks the schema can't express — errors: exactly one of `url`/`data` per entry, URN grammar (`urn:air:<publisher>:<name>[:<kind>]`, with the legacy `urn:ai:` accepted in lenient mode), unique identifiers (exact, case-sensitive comparison), `trustManifest.identity` present when a `trustManifest` is; warnings: URN publisher matching the serving domain, 2–5 representative queries, a malformed or unrecognized non-`application` media type

Run it standalone against anything:

```sh
ardvark verify ./my-catalog.json
ardvark verify https://example.com/.well-known/ard.json
```

ardvark.no publishes its own `ai-catalog.json` and dogfoods the CLI as an agent skill — see [SKILLS.md](SKILLS.md). The catalog also carries a server card for `ardvark mcp` at [`/.well-known/ardvark-mcp.json`](https://ardvark.no/.well-known/ardvark-mcp.json).

## MCP server

`ardvark mcp` runs a local stdio MCP server. Register the binary in an MCP client and pass an absolute config path so the server uses the intended database:

```json
{
  "mcpServers": {
    "ardvark": {
      "command": "ardvark",
      "args": ["mcp", "--config", "/absolute/path/to/ardvark.json"]
    }
  }
}
```

The server exposes crawl operations plus `ardvark_search`, `ardvark_get_catalog`, and `ardvark_get_entry`. Clients can also read `ardvark://catalog/{id}` and `ardvark://entry/{id}` resources. Catalog entry pages contain up to 50 entries by default and include `next_entry_cursor` when another page exists. A catalog resource returns the first page; use `ardvark_get_catalog` with `entry_cursor` for later pages. See the [MCP documentation](https://ardvark.no/docs.html#mcp) for the complete tool list and operational notes.

## Development

```sh
just            # list recipes
just build      # build to ./bin/ardvark
just check      # vet + fmt check + tests
just snapshot   # local goreleaser dry-run
```

## License

MIT
