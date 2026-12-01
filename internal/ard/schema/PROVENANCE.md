# Schema provenance

## Source

The files in this directory are vendored **verbatim**, byte for byte, from
the official ARD specification repository, pinned to one commit so the whole
spec surface stays in sync.

- Repository: https://github.com/ards-project/ard-spec
- Commit: `03063a3c15a16ddf26e9772211b73fec1883590a` (2026-11-24, "Merge pull
  request #119 from jdamick/adopt-ai-catalog-urn")
- Specification: ARD v0.91, dated 2026-08-26, status "Proposal"
  (`spec/ard.md` at that commit)
- Vendored: 2026-12-01

The repository has no tags or releases, so the commit hash is the only
immutable reference. Each file below was fetched from
`https://raw.githubusercontent.com/ards-project/ard-spec/03063a3c15a16ddf26e9772211b73fec1883590a/spec/schemas/<file>`.

| File | Role | SHA-256 |
|---|---|---|
| `ard-entry.schema.json` | **Authoritative** (Appendix D.1). Defines `ArdEntry` and `ArdManifest`. Compiled and used by `ard.Verify` / `ard.VerifyStrict`. | `b97545500e1d4f2771ac71e7d00b5065d66b552e688c68788fac8bb1692f4109` |
| `ard.context.jsonld` | The ARD base context (§4.1), served at `https://agenticresourcediscovery.org/context/v1`. Reference only. | `bd80a73de23c4279409a429f43edcf944e07c09511678511bc9467924067c093` |
| `ard.cddl` | CDDL restatement of the entry schema and the Registry API payloads. The JSON Schema wins where they disagree. Reference only. | `dcdc023a2f829c61e1541d03d79eba8f6fb64c5b87be60fb81df0740082e64c8` |
| `ard.openapi.yaml` | OpenAPI 3.1 description of `POST /search`, `POST /explore`, `GET /agents` (Appendix D.3). Reference only. | `f3a51fb9afd4cea67f3469f9b01576674903f3ef38f54fe7d4fa027ff6a716e2` |
| `ai-catalog.schema.json` | The predecessor catalog schema. **Not authoritative** for ARD entry conformance and not used for verification. Kept for reference, because documents at `/.well-known/ai-catalog.json` may still follow it. | `6227b05194780d56c8ef62b7ac633823865ef578b0fe27e7825a84a91f3e704c` |

No file contents were modified.

## How ardvark uses the schema

`internal/ard/verify.go` embeds `ard-entry.schema.json` and compiles
`#/$defs/ArdManifest`. That definition requires only an `entries` array and
validates every item as an `ArdEntry`. Top-level members other than
`entries` (`specVersion`, `host`, `collections`, ...) are transport-defined
and ignored, as §5.1 requires. This matches the upstream conformance tool
(`conformance/bin/conformance-test` at the same commit), which validates a
manifest as `ArdManifest` and each entry as `ArdEntry`.

### Known upstream schema inconsistency

`ard-entry.schema.json` declares the trust manifest property as
`TrustManifest` (capital T), while the spec text, `ard.context.jsonld`, the
CDDL, and published entries all use `trustManifest`. As a result the schema
never applies `TrustManifest.required: ["identity"]` to real entries. ardvark
enforces §4.5's `trustManifest.identity` requirement in code with the
`entry.trust_identity` check, as the upstream conformance tool also does,
and warns on a non-string identity with `entry.trust_identity_type`.
ards-project/ard-spec PR #116 (approved, not merged on 2026-12-01) fixes
the property name; after re-vendoring, a non-string identity fails schema
validation, and `entry.trust_identity_type` can be removed.
`TestSchema_MatchesGoTypes` maps the spelling explicitly so a fix upstream
shows up as a test failure to clean up.

## Deliberate leniency lives in code, not in the schema

The vendored schema is left untouched. ardvark's **default** verification
(`ard.Verify`) is more lenient than the raw schema, and that leniency is
implemented entirely in `internal/ard/verify.go`. **Strict** mode
(`ard.VerifyStrict`, or `--strict` on `ardvark verify`) validates the raw
document against the schema exactly as published, with format assertions
enabled as hard errors.

The lenient default's deviations from the raw schema, each called out at its
implementation site in `verify.go`:

1. **Legacy `urn:ai:` identifiers.** The schema's pattern only accepts the
   `air` NID. Catalogs published in the wild use the older `ai` NID (e.g.
   `urn:ai:unlimit.website:tool:x`). Before schema validation, the `urn:<nid>:`
   prefix is lowercased and a legacy `ai` NID is rewritten to `air`, for
   schema validation only. `ParseURN` accepts both NIDs directly.
2. **IDN publisher normalization.** A Unicode-form (U-label) IDN publisher
   (e.g. `café.example`) is converted to its ASCII/punycode form before
   schema validation, since the schema's identifier pattern is ASCII-only.
3. **`"data": null` treated as absent.** An entry with an explicit
   `"data": null` is treated like an entry with no `data` key, so a `url` +
   `"data": null` entry passes the schema's value-or-reference `oneOf`.
4. **Format assertions downgraded to warnings.** Strict mode reports a
   `format`-only failure (a malformed `uri` or `date-time`) as a
   `schema.validation` error. The lenient default runs the same checks but
   downgrades such a failure to a warning, so an otherwise clean manifest
   rolls up to `valid_with_warnings` rather than `invalid`.

The v0.9 leniency for the `representativeQueries` item count is gone: the
v0.91 schema no longer constrains the count, and `queries.count` reports a
count outside 2-5 as a warning in both modes (§4.2, §D.2).

## Behaviour that follows the v0.91 spec text

- **Identifier grammar** (Appendix C, ADR-0011):
  `urn:air:<publisher>:<name>[:<kind>]`. `ParseURN` rejects more than three
  components after `urn:<nid>:` and checks component characters against the
  schema's RFC 8141 character set.
- **Identifier comparison** (Appendix C): `identifier.unique` compares
  complete strings, case-sensitively and without normalization.
- **Media types** (§3.3): any syntactically valid media type is accepted.
  `entry.media_type` passes for the standard types, other recognized artifact
  types, and well-formed `application/*` extension types, and warns only for
  a malformed type or an unrecognized non-`application` type. The upstream
  conformance tool reports extension types as informational.
- **In-page markup** (§5.1): `ard.InlineCatalogs` accepts standalone entry
  nodes as well as manifests; see its doc comment for the recognition rules.
- **Registry URLs** (§5.3): a registry entry's `url` is a base URL; a
  referral's `url` is the complete search endpoint (`registry.NewSearchEndpoint`).

## Questions the v0.91 text leaves open

- How to extract the trust domain from `trustManifest.identity` for the
  §4.5.1 publisher-authority binding. The spec defers to the trust framework
  named in `trustSchema`. ardvark checks only that `identity` is present.
- How to decide that an `@id` IRI and `identifier` "denote the same
  resource" (Appendix C). No algorithm is given. ardvark does not check it.

## Re-vendoring

Run `just sync-schema <ref>` (default `main`) to re-fetch all five files and
print a diff against what is vendored. It does not commit. After reviewing
the diff, update the commit, date, and SHA-256 sums above, run `just check`,
and re-check whether each leniency above is still needed.
