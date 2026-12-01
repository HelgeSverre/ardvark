# Changelog

All notable changes to ardvark are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project
aims to follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.8.1] - 2026-12-01

Fixes verification of entries whose `trustManifest.identity` is not a
string, and adds a warning for them ahead of the upstream schema fix.

### Added

- **`entry.trust_identity_type` check (warning)** — warns when
  `trustManifest.identity` is not a JSON string. The schema requires a
  string, but its `TrustManifest` spelling stops it from checking. The
  upstream fix (ards-project/ard-spec PR #116) is approved; once it is
  vendored, a non-string identity fails schema validation.

### Fixed

- **A non-string `trustManifest.identity` hid every semantic check.**
  `TrustManifest.Identity` was a Go `string`, so an object identity made the
  catalog fail to decode. `verify` then skipped all semantic checks, and a
  document with duplicate identifiers or an unknown media type could roll
  up to `valid`. The crawler stored that entry's trust manifest with an
  empty identity. The identity is now kept as raw JSON (`ard.TrustIdentity`)
  and stored verbatim.
- **Other JSON type mismatches also hid semantic checks.** `verify` now runs
  semantic checks on the partly decoded catalog after a type mismatch, and
  `Entry.UnmarshalJSON` keeps the fields it could decode. Schema validation
  still reports the mismatch.
- **The crawler dropped entries after a type mismatch.** Go 1.26's
  `encoding/json` stops decoding the `entries` array at the first entry with
  a wrong-typed field, so the crawler stored only the entries before it.
  `verify` and the crawler now share `ard.DecodeCatalogPartial`, which
  decodes each entry on its own after a mismatch.

### Upgrading

- `ard.TrustManifest.Identity` is now an `ard.TrustIdentity`, not a
  `string`. Use `Identity.String()` to read a string identity. No stored
  data changes; run `ardvark verify --stored` to add the new check to stored
  verdicts.

## [0.8.0] - 2026-12-01

ARD v0.91 support. ardvark now verifies against the published v0.91 entry
schema (`ards-project/ard-spec` commit `03063a3`) instead of the predecessor
`ai-catalog.schema.json`.

### Added

- **v0.91 verification** — documents are validated as an `ArdManifest` and
  each entry as an `ArdEntry` from the vendored `ard-entry.schema.json`. A
  manifest needs only `entries`; `specVersion`, `host`, and other top-level
  members are ignored, as §5.1 requires.
- **`entry.trust_identity` check (error)** — an entry with a `trustManifest`
  must carry `identity` (§4.5). The published schema spells the property
  `TrustManifest`, so it never enforces this; ardvark checks it in code, as
  the upstream conformance tool does.
- **In-page ARD entries** — standalone entry nodes in
  `<script type="application/ld+json">` are ingested (§5.1). A node counts
  when it has a `urn:air:`/`urn:ai:` identifier with `type` and `url` or
  `data`, or carries the ARD base context. Manifests without `specVersion`
  are recognized too.
- **Media types from §3.3** — `application/agent-card+json` (kind `agent`)
  and `application/agent-plugins+zip`/`+gzip` (kind `plugin`).
- `urn_kind` in entry JSON output (`search`, `get`, MCP), and the
  `catalog_entries.urn_kind` and `registries.search_endpoint` columns.
- `just sync-schema <ref>` fetches all five spec files at a given ref.
- **Registry harvest through `GET /agents`** — the optional list endpoint
  (§5.3.4) is paged before Search when a registry offers it, giving a
  deterministic listing. Results from both are de-duplicated by identifier.
- Six hosts in `seeds/adopters.txt`, found in the `ards-project`
  repositories and verified live: `ora.ai`, `desvela.dev`, `desvela.ai`,
  `nevermined.app`, `huggingface-hf-discover.hf.space`, and
  `ai-catalog.outshift.io`. The list is regrouped by current verdict.

### Changed

- **URN grammar** — identifiers follow ARD v0.91 Appendix C:
  `urn:air:<publisher>:<name>[:<kind>]`. `<name>` may contain `/`; more
  than three components after `urn:air:` is invalid. The former
  `urn:air:acme.com:finance:trader` is now name `finance` and kind `trader`.
  The legacy `urn:ai:` NID is still accepted in lenient mode.
- **`identifier.unique`** compares identifiers as exact, case-sensitive
  strings (Appendix C), so `urn:air:Example.com:a` and
  `urn:air:example.com:a` are no longer reported as duplicates.
- **`entry.media_type`** passes for any well-formed `application/*`
  extension type (§3.3 accepts any valid media type; the upstream
  conformance tool reports these as informational). It warns only for a
  malformed type or an unrecognized non-`application` type.
- **`queries.count`** is a warning in strict mode too: the v0.91 schema no
  longer constrains the number of `representativeQueries`.
- **Registry referrals** — a referral's `url` is used as the complete search
  endpoint, without appending `/search` (§5.3). A registry entry's `url`
  is still a base URL.
- ardvark.no's own manifest uses `<name>:<kind>` identifiers,
  `application/agent-skills+md`, and the ARD base context on each entry.
- Vendored `ard.cddl`, `ard.openapi.yaml`, and `ai-catalog.schema.json`
  updated to the same commit; `ard.context.jsonld` added.

### Fixed

- **Registry harvests failed on every live ARD registry.** The harvester
  sent an empty `query.text`, which §5.3.2 forbids; desvela, ora, and
  nevermined answered 400 and Hugging Face 500. Search now sends
  `"agent"`. A live crawl of the seed list now harvests all of them with
  no errors.

### Removed

- The `catalog.spec_version` check.
- `urn_namespace` from entry JSON output. Use `urn_name` and `urn_kind`.

### Upgrading

- **Automatic migration on first open (all backends).** AutoMigrate adds
  `catalog_entries.urn_kind` and `registries.search_endpoint`, and widens
  `catalog_entries.urn_name` to 512 characters. Then ardvark recomputes
  `urn_name` and `urn_kind` for every stored entry from its `urn` column,
  once, under the schema-migration lock. The time is proportional to the
  number of stored entries. Identifiers the new grammar rejects get empty
  parts. The old `urn_namespace` column stays in place, unused.
- **Stored verdicts are not recomputed automatically.** Run
  `ardvark verify --stored` to re-verify stored catalogs under the v0.91
  rules. Expect: manifests without `specVersion` (or with a value other
  than `"1.0"`) to become valid; identifiers with four or more components
  to become invalid; entries with a `trustManifest` but no `identity` to
  become invalid; `application/*` extension types to stop warning.
- **Scripts reading entry JSON** must switch from `urn_namespace` to
  `urn_kind`, and expect `urn_name` to hold the v0.91 `<name>`.
- **Scripts matching check IDs** must drop `catalog.spec_version` and can
  expect `entry.trust_identity`.

### Known limitations

- Entries are not expanded with the ARD base context. `@context` and
  namespaced terms are preserved verbatim, but not resolved to IRIs.
- The §4.5.1 publisher-authority binding is not verified. The spec leaves
  the extraction of a domain from `trustManifest.identity` to the trust
  framework; ardvark only checks that `identity` is present.
- The Appendix C rule that `@id` and `identifier` denote the same resource
  is not checked; the spec gives no algorithm.
- Registry rows saved from referrals before 0.8.0 have
  `search_endpoint = false` and are still harvested with `/search`
  appended.
- On a registry without `GET /agents`, the harvest is whatever Search
  returns for the text `"agent"` within `registry.pageLimit` pages: a
  relevance-ranked sample, not a full export.
- DNS Service Binding discovery (§5.1) is still not implemented.

## [0.7.1] - 2026-12-01

### Added

- `humanshot.dev` in the adopter seed list (`seeds/adopters.txt`).

### Fixed

- `ardvark verify` no longer warns on `application/openapi+json` and
  `application/openapi+yaml` entries. The media type classifier now treats
  the `application/openapi` base as a generic artifact, like the vendor form
  `application/vnd.oai.openapi`.
- The `internal/jsonout` encoder tests pass on Go 1.27. Go 1.27
  `encoding/json` writes invalid UTF-8 as a raw U+FFFD instead of the
  `\ufffd` escape, and the tests compared bytes. Export output is unchanged.

### Changed

- Dependencies: `github.com/modelcontextprotocol/go-sdk` 1.7.0 → 1.9.0,
  `golang.org/x/net` 0.57.0 → 0.63.0, `golang.org/x/text` 0.40.0 → 0.44.0,
  `golang.org/x/time` 0.15.0 → 0.16.0, `gorm.io/driver/postgres` 1.6.0 →
  1.6.3, `github.com/google/certificate-transparency-go` 1.3.3 → 1.4.0,
  `github.com/santhosh-tekuri/jsonschema/v6` 6.0.2 → 6.0.3.
- MCP resource read errors that carry no code are now sent as JSON-RPC
  `-32603` (internal error) instead of code `0`, following go-sdk 1.9.0.

### Upgrading

- No operator action. No schema migration and no change in request volume.

## [0.7.0] - 2026-08-01

### Added

- **Indexed data lookup** — `ardvark search` finds catalog entries by text,
  host, publisher, media type, tag, and catalog verdict with stable cursor
  pagination. `ardvark get catalog` returns the stored document, checks, and
  cursor-paginated entries; `ardvark get entry` returns one complete entry.
  All three commands support `--json`.
- **MCP data access** — `ardvark_search`, `ardvark_get_catalog`, and
  `ardvark_get_entry` expose the same typed results to agents. Catalogs and
  entries are also readable through `ardvark://catalog/{id}` and
  `ardvark://entry/{id}` resource templates.
- **MCP safety annotations** — every tool now declares read-only,
  destructive, idempotent, and open-world hints.

### Changed

- `ardvark export --out` rejects an existing file by default. Pass
  `--overwrite` to replace it. The MCP export tool applies the same rule with
  its `overwrite` argument.

### Known limitations

- `ardvark://catalog/{id}` MCP resources return the first 50-entry page. Use
  `ardvark_get_catalog` with `entry_cursor` to read later pages.

## [0.6.0] - 2026-07-28

### Added

- **Preferred discovery aliases** — probes `/.well-known/ard.json` first and
  falls back to `/.well-known/ai-catalog.json`, and accepts `rel="ard"`
  alongside `rel="ai-catalog"` in HTML link tags. The two well-known paths are
  aliases, so the first hit wins and the second is not fetched.
- **In-page JSON-LD ingestion** — ARD catalog documents embedded in
  `<script type="application/ld+json">` are now discovered, verified, stored,
  and followed exactly like hosted documents, with the page URL plus a stable
  per-block fragment as provenance. Unrelated Schema.org markup is ignored,
  and malformed JSON-LD never interrupts ordinary link harvesting.
- **JSON-LD and extension terms are preserved** — an entry's original JSON is
  stored verbatim, so `@context`, `@id`, and namespaced terms such as
  `acme:serviceTier` survive crawl, storage, and export instead of being
  dropped when the entry is decoded into ardvark's struct.

### Fixed

- Worker fleets no longer die at startup on MySQL/Postgres. `store.Open` runs
  `AutoMigrate` on every open, and its per-model `CREATE TABLE`/`CREATE INDEX`
  statements are not atomic against an identical concurrent create: the loser
  got a hard error (`pg_class_relname_nsp_index` /`pg_type_typname_nsp_index`
  unique violations on Postgres, `Error 1050 table already exists` on MySQL)
  rather than a no-op. Starting 10 workers together against a fresh database
  failed 38/50 opens on Postgres and 9/10 on MySQL. Because `Open` runs before
  a command opens its event log, affected workers exited with nothing logged.
  Schema migration now holds a database advisory lock (`pg_advisory_lock` /
  `GET_LOCK`); the same race is 0/50 after the fix. SQLite is unaffected and
  takes no lock.
- Hosts that advertise a catalog served by a *different* host — a robots.txt
  `Agentmap` pointing at a sibling domain — are no longer reported as
  `unprobed`. `domains.ard_status` conflated two questions: whether a host
  advertises ARD (known when it is probed) and whether it serves a catalog
  that verified (attributed to whichever host serves the document). When those
  hosts differ, the advertising host was the subject of neither write. It now
  reports the new `advertised` status, which also replaces the misleading
  `unprobed` window between a probe hit and its catalog fetch completing.
  Statuses are only ever promoted, so a re-probe cannot demote a host that
  already has a verification verdict.
- Registry referral harvesting now actually requests referrals. Harvests sent
  `federation: "none"` while expecting referrals in the response, so a
  spec-compliant registry returned none and referral crawling never happened.
  A registry answering 501 to federation transparently falls back, so an
  unsupported optional feature costs referrals rather than every result.
- Verification checks for duplicate entry identifiers are attributed to the
  entry that produced them, instead of being split proportionally across
  occurrences by an approximation that could report a defect against a
  conformant entry.

- Preserve serving-host and per-reference provenance for nested catalogs,
  artifacts, and registries instead of collapsing shared URLs onto one parent.
- Retry indeterminate host probes and registry 429/5xx responses; robots.txt
  caches are now origin-scoped and never downgrade after an HTTP error.
- Crash-recovery fan-out now fills missing work without reactivating completed
  children or duplicating registry rows.
- `verify --stored`, explicit-port URL seeds, queue error propagation, public
  examples, MCP metadata, and documented defaults now match runtime behavior.

### Upgrading

- The frontier is cleared once when opening a database written with older
  URL-only dedup semantics. Re-run the original seed/crawl inputs to repopulate
  this derived queue. Stop older workers before upgrading so they cannot
  recreate obsolete frontier rows.
- Well-known probing can now issue two requests per host instead of one: a
  host publishing neither alias is probed at `/.well-known/ard.json` and then
  at `/.well-known/ai-catalog.json`. A host publishing the preferred path
  still costs a single request. Existing per-host rate limits and politeness
  settings apply unchanged.
- Catalogs discovered in page markup are recorded with probe method `in_page`
  and a `#ld+json=<block>.<node>` source-URL fragment. The value is additive;
  no migration is required and existing rows are untouched.
- `domains.ard_status` gains the `advertised` value. It is free text in an
  existing column, so no migration runs and existing rows keep their value;
  anything grouping by this column (`ardvark stats`) will show the new bucket.

### Known limitations

- `seed github` still searches only the legacy filename
  (`filename:ai-catalog.json path:.well-known`), so publishers that expose
  *only* `/.well-known/ard.json` are not surfaced by that seed source. Every
  other discovery path finds them. Left unchanged deliberately: covering both
  names needs a code-search query this release could not verify against the
  live GitHub API, and silently breaking a working seed source is worse than a
  documented gap.
- ARD v0.91 is not implemented. Its specification and authoritative schemas
  are still unpublished upstream, so the entry-centric migration remains
  blocked; see `internal/ard/schema/PROVENANCE.md`. This release is a
  compatibility and correctness release against the current published spec.

## [0.5.0] - 2026-07-27

### Added

- **`ardvark verify --strict`** — validates against the exact published spec
  schema, with format assertions (`uri`, `date-time`, …) enforced as errors.
  The default remains ardvark's lenient verification, which accepts a few
  deliberate deviations seen in real-world catalogs; every deviation is now
  documented in `internal/ard/schema/PROVENANCE.md`.
- **Verbatim schema vendoring** — `ai-catalog.schema.json` is restored
  byte-identical to the pinned upstream spec commit (the previous copy carried
  an undocumented local edit), and the sibling spec files `ard.cddl` and
  `ard.openapi.yaml` are now vendored alongside it. All leniency (legacy
  `urn:ai` NID, URN prefix casing, IDN publishers, explicit `data: null`) is
  implemented in code instead of schema edits. A schema↔types drift test turns
  a re-vendored schema change into a failing test, and `just sync-schema`
  re-fetches all three files from upstream and shows the diff.

### Changed

- **Format assertions are enforced** — malformed `format: uri` / `date-time`
  values (e.g. a garbage `updatedAt`) previously passed verification silently;
  they now surface as warnings by default and as errors under `--strict`.
- **`representativeQueries` count no longer hard-fails by default** — the
  schema's `minItems: 2` made a one-query catalog `invalid`, contradicting the
  design's warning-level `queries.count` check. Lenient mode now rolls this up
  to `valid_with_warnings`; `--strict` keeps the schema's hard error.
- **More specific schema failure messages** — schema validation now reports the
  actual leaf error (e.g. the violated pattern) instead of an occasional
  generic "validation failed" for `$ref`-nested failures.

### Fixed

- **Crash-resume no longer drops follow-on work** — killing a run between
  saving a catalog and completing its frontier item permanently lost the
  catalog's nested-catalog, registry-harvest, and artifact fetches on resume;
  follow-ups are now re-enqueued idempotently on the content-unchanged path.
- **Interrupted host probes recover all catalog hits** — probe hits are
  recorded one row per discovered catalog URL (not per method), so a crash
  midway through a multi-URL `Agentmap:` fan-out re-enqueues the remainder on
  resume instead of silently dropping it. A host whose probe hits but whose
  catalog fetch later fails now also emits its probe event.
- **Verification checks attach to the right entry** — with duplicate
  identifiers in one catalog, all per-entry check rows previously piled onto
  the last duplicate, leaving earlier ones with none.
- **robots.txt 429 is no longer cached as "allow everything"** — a rate-limited
  robots.txt fetch was treated as "no robots.txt exists" for the client's
  lifetime; 429 is now a transient error, while 4xx unavailability keeps its
  RFC 9309 allow semantics.
- **Seeders deliver the requested count** — `seed tranco` and `seed ct`
  computed budgets from raw rows before sanitization/dedup and silently
  returned fewer than `--count` domains.
- **MCP server no longer leaks a file handle per tool call** — the JSONL event
  log is now closed when each operation completes.

### Upgrading

- Default verdicts changed with the lenient rules above: catalogs previously
  `invalid` only for a `representativeQueries` count, and catalogs with
  malformed `uri`/`date-time` fields, now verify as `valid_with_warnings`.
  Run `ardvark verify --stored` to re-verify catalogs already in your
  database under the new pipeline.

## [0.4.1] - 2026-07-16

### Fixed

- **Frontier dedup key is hashed to a fixed 64-char width** — long URLs no
  longer overflow the `frontier_items.dedup_key` column on MySQL/Postgres,
  where a raw `kind:natural` key past the varchar limit would truncate and
  silently collide distinct pending URLs onto the unique index (SQLite was
  unaffected). The key is now a SHA-256 digest, so it is fixed-width and
  driver-independent regardless of URL length.
- **`crawler.worker.count` is capped at the host-shard space (8192)** — a count
  above 8192 with an index at or beyond it matched no shard and silently
  dequeued nothing forever; it is now rejected at config load and by the
  `--worker i/n` flag, matching the existing fail-fast validation for an
  out-of-range index.

### Upgrading from 0.4.0 on MySQL/Postgres

- The `dedup_key` column narrows from `varchar(512)` to `varchar(64)`. A
  populated 0.4.0 frontier almost always holds keys longer than 64 chars, which
  an in-place `ALTER` cannot narrow (strict `sql_mode` aborts; non-strict would
  truncate-and-collide), so **the first 0.4.1 start drops and recreates the
  `frontier_items` table automatically.** Pending frontier work is discarded and
  re-discovered from the seed/domain tables on the next crawl — no other tables
  are touched. Finish or drain any in-progress 0.4.0 crawl before upgrading if
  you need its pending queue preserved. SQLite deployments are unaffected.

## [0.4.0] - 2026-07-16

### Added

- **Distributed crawling** — several `ardvark work` processes can share one
  MySQL/Postgres database and drain a single frontier cooperatively. Hosts are
  partitioned across workers by hash (`crawler.worker.index`/`crawler.worker.count`
  or the `--worker i/n` flag), so exactly one worker ever talks to a given host —
  keeping per-host politeness correct with no cross-process coordination. The
  frontier now leases in-flight items (`crawler.leaseSeconds`, default 600s); a
  worker that dies has its items reclaimed by peers after the lease expires.
  Termination is global — a worker exits only when the whole shared frontier is
  empty — and per-domain page budgets are enforced in the database. SQLite
  remains single-process only.
- **`ardvark work [--worker i/n] [--force] [--json]`** — drains the shared
  frontier without seeding it, exiting cleanly with a friendly note when the
  frontier is empty. Pair it with a seeded `ardvark crawl` (or other `work`
  peers) when a worker fleet is configured.
- **Config keys** — `crawler.leaseSeconds` (600), `crawler.worker.index` (0),
  and `crawler.worker.count` (1); `index` must be less than `count`, validated
  at config load.
- **`tools/smoketest/`** — a Docker-based multi-worker test harness for
  exercising distributed crawling end-to-end.

### Changed

- **Work-item provenance is persisted** — nested-catalog, artifact, and
  registry attribution is now stored in the frontier, so crawls resume fully
  across restarts instead of losing attribution that only lived in process
  memory.
- **Recognized entry media types** — the crawler now matches catalog and
  registry entry media types by semantic kind rather than exact string suffix,
  via a dedicated internal media-type parsing package.
- **Registry search results are followed** — catalog and registry pointers
  returned in a registry's `POST /search` results are now followed (pointed-to
  catalogs fetched and verified, pointed-to registries harvested), matching how
  pointers in catalog entries are already resolved. Ordinary (non-pointer)
  results are not artifact-fetched.

## [0.3.0] - 2026-07-16

### Added

- **`ardvark info`** — installation metadata: version, resolved config path,
  storage backend with absolute sqlite location and size, and event log —
  without opening the database. Also exposed as the `ardvark_info` MCP tool.
- **Config resolution** — `--config` flag, then `./ardvark.json`, then the
  user config dir (`~/.config/ardvark/ardvark.json`, `%AppData%\ardvark`);
  relative `storage.dsn` and `log.file` resolve against the config file's
  directory.
- **`ardvark mcp`** — a stdio MCP (Model Context Protocol) server embedded in
  the binary, exposing `ardvark_probe`, `ardvark_verify`, `ardvark_crawl`,
  `ardvark_seed`, `ardvark_stats`, and `ardvark_export` as tools. Each tool
  returns the same typed JSON structure as the corresponding command's
  `--json` output; diagnostics go to stderr (stdout carries the protocol).
- **`--json`** flag on `crawl`, `probe`, every `seed` source, `verify`
  (including `--stored`), and `stats` — one pretty-printed JSON document on
  stdout instead of human-readable rows; exit codes unchanged.
- **Docs page** — single-page documentation at
  [ardvark.no/docs.html](https://ardvark.no/docs.html): command reference,
  JSON output, MCP server, seeding guide, verification checks, configuration,
  storage schema, and operational notes.
- **Dogfooding** — ardvark.no publishes its own
  `/.well-known/ai-catalog.json`, an `Agentmap:` directive in robots.txt, a
  SKILLS.md agent skill, and an MCP server card at
  `/.well-known/ardvark-mcp.json`.

### Changed

- **`export` streams** — rows flow from the database cursor straight to the
  output through a hand-rolled JSON serializer (byte-identical to
  `encoding/json`, equivalence pinned by test). On a 7.75M-entry dataset:
  134s / 9.6 GB peak memory before, 55s / 36 MB after. Output is unchanged.
- **Summary counts pluralize correctly** — `probe`, `crawl`, and `stats`
  summaries now say "1 hit", "1 page fetched", "1 entry" instead of "1 hits",
  "1 pages fetched", "1 entries".
- **`verify` on local files** — the `urn.publisher_matches` check is now
  skipped when the catalog wasn't fetched from a host (a local file has no
  serving domain to compare against). Catalogs that previously rolled up as
  `valid_with_warnings` purely from that check now report `valid`; exit
  codes are unchanged.
- **Recognized entry media types** — `application/ai-skill+md` (the spec's
  Markdown skill form) is now recognized by the `entry.media_type` check;
  `application/ai-skill+json` remains recognized as a form seen on
  published catalogs.

### Fixed

- **MySQL/MariaDB/Postgres portability**, found by live testing against all
  three: binary artifacts (skill tarballs) are stored in a byte column
  instead of text (Postgres and MySQL rejected non-UTF-8; MySQL capped at
  64 KB), large JSON columns use `LONGTEXT` on MySQL, `ardvark stats` no
  longer aliases a column as the reserved word `key`, and the export scan
  tolerates NULL text columns via portable `COALESCE`.

## [0.2.0] - 2026-07-15

### Added

- **`seed github`** — GitHub code search for well-known catalog files; the
  highest-precision seed source (requires `GITHUB_TOKEN`).
- **`seed mcp`** — the official MCP server registry: remote endpoint hosts
  plus domains decoded from reverse-DNS server names.
- **`seed curated`** — scans curated awesome-mcp-servers lists (or `--url`
  overrides) for candidate domains, dropping hosting/badge/social
  infrastructure.
- **`seed commoncrawl`** — streams the newest Common Crawl web-graph
  domain-ranks file (~121M ranked domains) with early stop; `--top`,
  `--offset`, and `--graph` select the slice.
- **`--color=auto|always|never`** global flag (NO_COLOR still respected).
- `seeds/adopters.txt` — starter list of hosts confirmed to publish ARD
  catalogs, for `ardvark crawl --list`.

### Changed

- **Continuous worker pool** — workers pull frontier items individually
  instead of in synchronized batches, so one slow host no longer stalls the
  rest. 1,700+ hosts probe in ~3 minutes at concurrency 24 in ~4 MB RSS.
- Verification hardening: identifier uniqueness compares normalized URNs,
  publisher matching compares registrable domains (eTLD+1), IDN publishers
  are punycode-normalized before schema validation, and semantic checks
  short-circuit after schema failure.
- crt.sh seeding without `--match` queries a curated agent/mcp/ai keyword
  set instead of an unservable bare wildcard; every seed source has its own
  count config key.
- Homebrew publishing moved off goreleaser's deprecated `brews` to a
  formula-rendering release job (macOS + Linux, arm64 + x86_64).

### Fixed

- Registries answering HTTP 501 to `/search` are now correctly detected as
  "search not supported" (the check previously failed on wrapped errors) and
  are skipped instead of retried.
- Registry base URLs ending in `/search` no longer produce
  `/search/search` request URLs.
- Catalog reference cycles under `--force` terminate (bounded by
  `ard.maxCatalogDepth`), with a regression test.
- Interrupted runs requeue in-flight work; crashed runs reclaim stranded
  items at startup.

## [0.1.0] - 2026-07-15

First release.

### Added

- **Crawler** — a resumable, DB-backed frontier drained by a polite worker
  pool. Five work-item types (page fetch, host probe, catalog fetch, artifact
  fetch, registry harvest); per-host rate limiting, robots.txt compliance,
  body-size and redirect caps, and exponential backoff on transient failures.
- **Discovery** — finds catalogs via `/.well-known/ai-catalog.json`,
  `Agentmap:` directives in robots.txt, and `<link rel="ai-catalog">` tags.
  Recurses into nested catalogs, fetches referenced artifact documents, and
  harvests discovered ARD registries including referrals.
- **Verification** — official JSON Schema plus seven semantic checks (URN
  grammar for both `urn:air:` and `urn:ai:`, value-or-reference exclusivity,
  identifier uniqueness, representative-query count, media types, …), each
  recorded pass/fail per catalog.
- **Seeding** — `seed ct` (Certificate Transparency logs, resolved live from
  the CT log list so shard URLs never go stale), `seed crtsh`, and
  `seed tranco`.
- **Storage** — SQLite by default; MySQL and Postgres via one config key.
  Raw documents kept verbatim alongside extracted columns; append-only JSONL
  event log.
- **CLI** — `crawl`, `probe`, `seed`, `verify`, `export`, `stats`, `migrate`,
  with live per-host result rows and a JSON config validated with friendly
  error messages.

[Unreleased]: https://github.com/helgesverre/ardvark/compare/v0.8.1...HEAD
[0.8.1]: https://github.com/helgesverre/ardvark/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/helgesverre/ardvark/compare/v0.7.1...v0.8.0
[0.7.1]: https://github.com/helgesverre/ardvark/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/helgesverre/ardvark/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/helgesverre/ardvark/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/helgesverre/ardvark/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/helgesverre/ardvark/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/helgesverre/ardvark/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/helgesverre/ardvark/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/helgesverre/ardvark/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/helgesverre/ardvark/releases/tag/v0.1.0
