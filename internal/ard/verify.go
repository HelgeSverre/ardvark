package ard

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/helgesverre/ardvark/internal/httpx"
	"github.com/helgesverre/ardvark/internal/mediatype"
)

// Severity levels for verification checks.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// SubjectCatalog is the Check.Subject value for catalog-level checks (as
// opposed to checks scoped to a single entry's URN).
const SubjectCatalog = "catalog"

// Verdicts produced by the roll-up of a Report's checks.
const (
	VerdictValid             = "valid"
	VerdictValidWithWarnings = "valid_with_warnings"
	VerdictInvalid           = "invalid"
)

// specRef points at the section of the design doc that defines the
// verification pipeline and its checks.
const specRef = "docs/superpowers/specs/2026-07-15-ardvark-crawler-design.md#verification-pipeline"

// Check is a single verification result, one row of a catalog's "report
// card".
type Check struct {
	CheckID  string
	Severity string
	Passed   bool
	Message  string
	SpecRef  string
	// Subject is the entry URN the check applies to, or "catalog" for
	// catalog-wide checks.
	Subject string
	// EntryIndex is the zero-based position, in the catalog's entries array,
	// of the entry this check describes — or EntryIndexNone for catalog-wide
	// checks. Subject alone cannot identify an entry: a catalog may contain
	// duplicate identifiers (itself an identifier.unique violation), and then
	// the URN string is shared by two or more entries. EntryIndex is the
	// authoritative attribution; Subject remains the human-readable label.
	EntryIndex int
}

// EntryIndexNone is the Check.EntryIndex value for checks that describe the
// catalog as a whole rather than one of its entries.
const EntryIndexNone = -1

// Report is the full set of verification results for one catalog document,
// plus the rolled-up verdict.
type Report struct {
	Checks  []Check
	Verdict string
}

// ard-entry.schema.json is ARD v0.91's authoritative schema (Appendix D.1).
// It defines ArdEntry and ArdManifest, the /.well-known/ard.json document.
// The predecessor ai-catalog.schema.json is vendored for reference only and
// is not used for verification; see schema/PROVENANCE.md.
//
//go:embed schema/ard-entry.schema.json
var entrySchemaJSON []byte

// entrySchemaURL is the $id declared by the vendored schema; it doubles as
// the resource URL registered with the compiler.
const entrySchemaURL = "https://raw.githubusercontent.com/ards-project/ard-spec/main/spec/schemas/ard-entry.schema.json"

// manifestSchemaRef selects the ArdManifest definition: a document with an
// entries array whose items are each validated as an ArdEntry.
const manifestSchemaRef = entrySchemaURL + "#/$defs/ArdManifest"

var (
	catalogSchemaOnce sync.Once
	catalogSchema     *jsonschema.Schema
	catalogSchemaErr  error
)

// compiledCatalogSchema lazily compiles the ArdManifest definition of the
// vendored ard-entry.schema.json,
// caching the result for the process lifetime. Format assertions
// (AssertFormat) are always enabled: strict mode wants format failures
// reported as errors, and lenient mode wants them reported too, just
// downgraded to warnings (see validateSchema) — either way the compiler must
// actually assert formats for a leaf failure to exist to classify.
func compiledCatalogSchema() (*jsonschema.Schema, error) {
	catalogSchemaOnce.Do(func() {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(entrySchemaJSON))
		if err != nil {
			catalogSchemaErr = fmt.Errorf("ard: parse vendored schema: %w", err)
			return
		}
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		if err := c.AddResource(entrySchemaURL, doc); err != nil {
			catalogSchemaErr = fmt.Errorf("ard: register vendored schema: %w", err)
			return
		}
		sch, err := c.Compile(manifestSchemaRef)
		if err != nil {
			catalogSchemaErr = fmt.Errorf("ard: compile vendored schema: %w", err)
			return
		}
		catalogSchema = sch
	})
	return catalogSchema, catalogSchemaErr
}

// TransportChecks runs the verification pipeline's step-1 transport checks
// (all warning-severity): the response's Content-Type indicates JSON, the
// body is within maxBodyBytes (a non-positive maxBodyBytes disables this
// check), and the body is valid UTF-8. These are the caller's
// responsibility rather than Verify's, per Verify's doc comment, since they
// depend on HTTP transport metadata Verify does not have.
func TransportChecks(contentType string, body []byte, maxBodyBytes int64) []Check {
	contentTypeOK := httpx.IsJSONContentType(contentType)
	sizeOK := maxBodyBytes <= 0 || int64(len(body)) <= maxBodyBytes
	utf8OK := utf8.Valid(body)

	return []Check{
		newCheck("transport.content_type", SeverityWarning, SubjectCatalog, contentTypeOK,
			fmt.Sprintf("Content-Type %q indicates JSON", contentType),
			fmt.Sprintf("Content-Type %q does not indicate JSON", contentType)),
		newCheck("transport.size", SeverityWarning, SubjectCatalog, sizeOK,
			fmt.Sprintf("body size %d bytes is within the %d byte cap", len(body), maxBodyBytes),
			fmt.Sprintf("body size %d bytes exceeds the %d byte cap", len(body), maxBodyBytes)),
		newCheck("transport.utf8", SeverityWarning, SubjectCatalog, utf8OK,
			"body is valid UTF-8", "body is not valid UTF-8"),
	}
}

// newCheck builds a Check from its pass/fail outcome, picking passMsg or
// failMsg accordingly. Checks whose Message needs more than a binary
// pass/fail choice (e.g. schema.validation's per-leaf detail) construct
// Check directly instead.
func newCheck(id, severity, subject string, passed bool, passMsg, failMsg string) Check {
	msg := passMsg
	if !passed {
		msg = failMsg
	}
	return Check{
		CheckID:    id,
		Severity:   severity,
		Passed:     passed,
		Message:    msg,
		SpecRef:    specRef,
		Subject:    subject,
		EntryIndex: EntryIndexNone,
	}
}

// MergeChecks appends extra checks (e.g. from TransportChecks) to report
// and recomputes the rolled-up verdict.
func (r Report) MergeChecks(extra []Check) Report {
	r.Checks = append(r.Checks, extra...)
	r.Verdict = rollUp(r.Checks)
	return r
}

// Verify runs the ARD verification pipeline over a raw manifest (an
// ard.json or legacy ai-catalog.json document) in lenient mode (the ardvark
// default): JSON Schema validation against the vendored ArdManifest
// definition, which validates every entry as an ArdEntry — with several
// deliberate leniencies relative to the raw schema, documented at
// schema/PROVENANCE.md and at each leniency's implementation site below —
// followed by the semantic checks. Top-level members other than entries
// (specVersion, host, ...) are transport-defined and ignored, as ARD v0.91
// §5.1 requires. servingDomain is the host the catalog was fetched from, used by
// the urn.publisher_matches check; when empty (e.g. a local file), that
// check is skipped.
//
// Transport-level checks (content type, size, UTF-8 validity) are the
// caller's responsibility and are not repeated here.
func Verify(raw []byte, servingDomain string) Report {
	return verify(raw, servingDomain, false)
}

// VerifyStrict runs the same verification pipeline as Verify, but validates
// the raw document against the vendored spec schema exactly as published:
// no identifier/data normalization, and format assertion failures (e.g. a
// malformed uri or date-time) are reported as errors rather than downgraded
// to warnings. A legacy "urn:ai:" identifier, which Verify accepts, fails
// schema validation here since the raw schema's pattern only permits the
// "air" NID.
func VerifyStrict(raw []byte, servingDomain string) Report {
	return verify(raw, servingDomain, true)
}

// verify is the shared core of Verify and VerifyStrict.
func verify(raw []byte, servingDomain string, strict bool) Report {
	var report Report

	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		report.Checks = []Check{{
			CheckID:    "schema.parse",
			Severity:   SeverityError,
			Passed:     false,
			Message:    fmt.Sprintf("catalog is not valid JSON: %v", err),
			SpecRef:    specRef,
			Subject:    SubjectCatalog,
			EntryIndex: EntryIndexNone,
		}}
		report.Verdict = VerdictInvalid
		return report
	}

	schemaChecks := validateSchema(raw, strict)
	report.Checks = append(report.Checks, schemaChecks...)

	// Semantic checks re-derive several of the same failures JSON Schema
	// already caught (missing/malformed identifier, url and data both set),
	// which would double-report the same underlying defect as two rows. Once
	// schema validation has failed, skip semantic checks whose entire
	// purpose is expressible by the schema (value_or_reference, urn.format
	// via a missing/malformed identifier) and only keep the
	// checks that find genuinely additional problems the schema cannot
	// express (duplicate identifiers, publisher/domain mismatch, query
	// count, media type). See checkSchemaFailed docs for why we don't just
	// skip semantic checks outright: they still catch real, distinct issues
	// even on an otherwise-invalid catalog.
	//
	// A JSON type mismatch (for example a string where the Go type expects
	// an array) does not stop encoding/json: it decodes the rest of the
	// document and returns the first *json.UnmarshalTypeError. Semantic
	// checks still run on that partial result, because skipping them would
	// hide duplicate identifiers and other defects the schema cannot see.
	// The mismatch itself is reported by schema validation.
	if catalog, ok := DecodeCatalogPartial(raw); ok {
		report.Checks = append(report.Checks, semanticChecks(catalog, servingDomain, schemaFailed(schemaChecks))...)
	}

	report.Verdict = rollUp(report.Checks)
	return report
}

// DecodeCatalogPartial decodes raw into a Catalog. On success it returns
// the catalog and true. On a JSON type mismatch it still returns true, with
// every entry decoded as far as possible. On any other error it returns
// false.
//
// Entries are decoded one at a time after a mismatch because Go 1.26's
// encoding/json stops decoding an array at the first element whose
// UnmarshalJSON returns an error, which would drop every entry after it.
// Go 1.27 continues; this function gives the same result on both. verify
// and the crawler both use it, so neither drops entries after a mismatch.
func DecodeCatalogPartial(raw []byte) (Catalog, bool) {
	var c Catalog
	err := json.Unmarshal(raw, &c)
	if err == nil {
		return c, true
	}
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) {
		return c, false
	}
	var doc struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		// "entries" itself has the wrong type; keep what decoded.
		return c, true
	}
	c.Entries = make([]Entry, len(doc.Entries))
	for i, r := range doc.Entries {
		// Entry.UnmarshalJSON keeps the decoded fields on a type
		// mismatch; schema validation reports the mismatch itself.
		_ = json.Unmarshal(r, &c.Entries[i])
	}
	return c, true
}

// schemaFailed reports whether any error-severity JSON Schema validation
// check failed. Lenient mode downgrades some schema failures (format
// assertions) to warning severity rather than dropping them, and those
// downgraded rows must not trip the semantic-check skip logic below — a
// catalog failing only on a downgraded format warning should still get the
// full set of semantic checks.
func schemaFailed(checks []Check) bool {
	for _, c := range checks {
		if !c.Passed && c.Severity == SeverityError {
			return true
		}
	}
	return false
}

// normalizeIdentifierForSchema rewrites the "urn:<nid>:" prefix of a raw
// identifier string to the lowercase, canonical "urn:air:" form, then
// ASCII/punycode-normalizes its publisher segment, for JSON Schema
// validation purposes only. This folds two deliberate lenient-mode
// deviations from the raw vendored schema into one step:
//
//   - Legacy "urn:ai:" identifiers (seen on catalogs published in the wild
//     before the spec settled on "air") are rewritten to "urn:air:" so they
//     pass the schema's ASCII pattern, which only accepts "air". ParseURN
//     and everything downstream already accept both NIDs directly; this
//     rewrite exists purely so schema validation doesn't reject a document
//     ardvark otherwise treats as valid.
//   - An uppercase/mixed-case "URN:AIR:" (or "urn:Ai:") prefix is lowercased,
//     since the schema's pattern is a case-sensitive literal match on
//     "urn:air:" while URN schemes and NIDs are case-insensitive per RFC
//     8141.
//
// If s doesn't look like a recognized ARD URN, s is returned unchanged and
// schema validation reports whatever it would have reported anyway.
func normalizeIdentifierForSchema(s string) string {
	lower := strings.ToLower(s)
	for _, candidate := range urnNIDs {
		prefix := "urn:" + candidate + ":"
		if !strings.HasPrefix(lower, prefix) {
			continue
		}
		rewritten := "urn:air:" + s[len(prefix):]
		return normalizeIdentifierPublisherASCII(rewritten)
	}
	return s
}

// normalizeForLenientSchema returns raw with each entries[i] normalized for
// JSON Schema validation purposes only, applying two deliberate lenient-mode
// deviations from the raw vendored schema (see normalizeIdentifierForSchema
// and the "data": null case below, and schema/PROVENANCE.md for the full
// list). If raw doesn't parse as a document with an "entries" array, or
// nothing needs normalizing, raw is returned unchanged.
func normalizeForLenientSchema(raw []byte) []byte {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	entries, ok := doc["entries"].([]any)
	if !ok {
		return raw
	}

	changed := false
	for _, entryAny := range entries {
		entry, ok := entryAny.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := entry["identifier"].(string); ok {
			if normalized := normalizeIdentifierForSchema(id); normalized != id {
				entry["identifier"] = normalized
				changed = true
			}
		}
		// An explicit "data": null is, semantically, the same as data being
		// absent (checkValueOrReference already treats it that way); strip
		// the key so the schema's value-or-reference oneOf/not constraint
		// doesn't see both "url" and "data" present and reject the entry.
		if v, exists := entry["data"]; exists && v == nil {
			delete(entry, "data")
			changed = true
		}
	}
	if !changed {
		return raw
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// validateSchema runs JSON Schema validation and turns each leaf failure
// into a Check row carrying the instance location in its message. In strict
// mode, the raw document is validated as-is and every leaf failure is an
// error. In lenient mode, the instance is first normalized (see
// normalizeForLenientSchema), and a format-assertion failure is downgraded
// to a warning rather than dropped (there's no semantic check duplicating
// it, so it still needs to surface).
func validateSchema(raw []byte, strict bool) []Check {
	sch, err := compiledCatalogSchema()
	if err != nil {
		return []Check{{
			CheckID:    "schema.parse",
			Severity:   SeverityError,
			Passed:     false,
			Message:    fmt.Sprintf("internal error compiling vendored schema: %v", err),
			SpecRef:    specRef,
			Subject:    SubjectCatalog,
			EntryIndex: EntryIndexNone,
		}}
	}

	instanceBytes := raw
	if !strict {
		instanceBytes = normalizeForLenientSchema(raw)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(instanceBytes))
	if err != nil {
		return []Check{{
			CheckID:    "schema.parse",
			Severity:   SeverityError,
			Passed:     false,
			Message:    fmt.Sprintf("catalog is not valid JSON: %v", err),
			SpecRef:    specRef,
			Subject:    SubjectCatalog,
			EntryIndex: EntryIndexNone,
		}}
	}

	verr := sch.Validate(instance)
	if verr == nil {
		return nil
	}

	ve, ok := verr.(*jsonschema.ValidationError)
	if !ok {
		return []Check{{
			CheckID:    "schema.validation",
			Severity:   SeverityError,
			Passed:     false,
			Message:    verr.Error(),
			SpecRef:    specRef,
			Subject:    SubjectCatalog,
			EntryIndex: EntryIndexNone,
		}}
	}

	// DetailedOutput, not BasicOutput, is used deliberately: BasicOutput's
	// flattening collapses a $ref indirection (every ArdEntry is reached
	// through "entries.items" -> "$ref") into its parent node and, in doing
	// so, overwrites that leaf's ErrorKind with the wrapping *kind.Reference
	// — which would break the Kind-based classification below (isFormatFailure)
	// for every per-entry failure.
	// DetailedOutput preserves the real per-leaf ErrorKind and message;
	// collectLeaves walks its (possibly multi-level, for combinators like
	// oneOf) tree down to the true leaves itself.
	leaves := collectLeaves(*ve.DetailedOutput())

	checks := make([]Check, 0, len(leaves))
	for _, leaf := range leaves {
		severity := SeverityError
		if !strict && isFormatFailure(leaf) {
			severity = SeverityWarning
		}

		loc := leaf.InstanceLocation
		if loc == "" {
			loc = "(root)"
		}
		detail := "schema validation failed"
		if leaf.Error != nil {
			detail = leaf.Error.String()
		}
		subject, entryIdx := schemaEntryRef(leaf.InstanceLocation, raw)
		checks = append(checks, Check{
			CheckID:    "schema.validation",
			Severity:   severity,
			Passed:     false,
			Message:    fmt.Sprintf("at %s: %s", loc, detail),
			SpecRef:    specRef,
			Subject:    subject,
			EntryIndex: entryIdx,
		})
	}
	return checks
}

// collectLeaves recursively walks a jsonschema.OutputUnit tree (as produced
// by ValidationError.DetailedOutput) and returns its true leaves: units with
// no nested Errors. Combinator keywords (oneOf, anyOf, allOf, not, and $ref
// indirection) show up as intermediate units carrying their own (generally
// unhelpful, e.g. "'not' failed") Error alongside nested Errors for the
// actual cause; only the deepest units — which carry the real per-property
// ErrorKind and message — are returned.
func collectLeaves(unit jsonschema.OutputUnit) []jsonschema.OutputUnit {
	if len(unit.Errors) == 0 {
		if unit.Error == nil {
			return nil
		}
		return []jsonschema.OutputUnit{unit}
	}
	var leaves []jsonschema.OutputUnit
	for _, child := range unit.Errors {
		leaves = append(leaves, collectLeaves(child)...)
	}
	return leaves
}

// isFormatFailure reports whether leaf is a "format" keyword assertion
// failure (e.g. a malformed "uri" or "date-time"), as opposed to a
// structural schema failure.
func isFormatFailure(leaf jsonschema.OutputUnit) bool {
	if leaf.Error == nil {
		return false
	}
	_, ok := leaf.Error.Kind.(*kind.Format)
	return ok
}

// schemaEntryRef best-efforts the entry a JSON Schema failure describes, by
// resolving its RFC 6901 instance location against the raw document. It
// returns the entry's Subject (URN, or "catalog" when it has no identifier)
// and its index in the entries array. A failure that isn't inside /entries/
// resolves to (SubjectCatalog, EntryIndexNone).
//
// The index is returned alongside the URN because it, not the URN, is what
// uniquely identifies the entry: duplicate identifiers within one catalog
// are possible, and the location is the only evidence of which occurrence
// actually failed.
func schemaEntryRef(instanceLocation string, raw []byte) (string, int) {
	const prefix = "/entries/"
	if !strings.HasPrefix(instanceLocation, prefix) {
		return SubjectCatalog, EntryIndexNone
	}
	rest := strings.TrimPrefix(instanceLocation, prefix)
	idxStr := rest
	if i := strings.Index(rest, "/"); i >= 0 {
		idxStr = rest[:i]
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil {
		return SubjectCatalog, EntryIndexNone
	}

	var doc struct {
		Entries []struct {
			Identifier string `json:"identifier"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return SubjectCatalog, EntryIndexNone
	}
	if idx < 0 || idx >= len(doc.Entries) {
		return SubjectCatalog, EntryIndexNone
	}
	if id := doc.Entries[idx].Identifier; id != "" {
		return id, idx
	}
	return SubjectCatalog, idx
}

// semanticChecks runs the semantic checks that JSON Schema cannot express.
// schemaFailed indicates JSON Schema validation already failed for this
// document: in that case, checks whose entire purpose duplicates a
// constraint the schema itself already enforces (entry.value_or_reference,
// urn.format) are skipped
// so the same defect isn't reported twice. Checks that find genuinely
// additional problems the schema cannot express (duplicate identifiers,
// publisher/domain mismatch, representativeQueries count, unrecognized
// media type, missing or non-string trustManifest.identity) still run
// regardless.
func semanticChecks(c Catalog, servingDomain string, schemaFailed bool) []Check {
	checks := []Check{
		checkIdentifierUnique(c),
	}

	for i, e := range c.Entries {
		subject := entrySubject(e)
		// Every check appended below describes entry i. Stamping the index
		// once, after the fact, keeps the individual check constructors free
		// of an argument none of them actually reason about.
		entryStart := len(checks)

		if !schemaFailed {
			checks = append(checks, checkValueOrReference(e, subject))
		}

		urn, urnErr := ParseURN(e.Identifier)
		if !schemaFailed {
			checks = append(checks, checkURNFormat(urnErr, subject))
		}
		// An empty servingDomain means the catalog wasn't fetched from a
		// host (e.g. a local file), so there is nothing to compare the URN
		// publisher against and the check is skipped rather than warned.
		if urnErr == nil && servingDomain != "" {
			checks = append(checks, checkPublisherMatches(urn, servingDomain, subject))
		}

		mt := mediatype.Parse(e.Type)

		// representativeQueries describe a callable capability; they are not
		// meaningful for container/pointer entries (a nested catalog or a
		// registry endpoint), so don't warn on their absence there.
		if !mt.IsPointer() {
			checks = append(checks, checkQueriesCount(e, subject))
		}
		checks = append(checks, checkMediaType(e, mt, subject))
		if e.TrustManifest != nil {
			c := checkTrustIdentity(e, subject)
			checks = append(checks, c)
			if c.Passed {
				checks = append(checks, checkTrustIdentityType(e, subject))
			}
		}

		for j := entryStart; j < len(checks); j++ {
			checks[j].EntryIndex = i
		}
	}

	return checks
}

func entrySubject(e Entry) string {
	if e.Identifier != "" {
		return e.Identifier
	}
	return SubjectCatalog
}

// checkIdentifierUnique: identifier.unique (error) — no duplicate
// identifiers within a manifest. ARD v0.91 Appendix C compares identifiers
// as complete strings, case-sensitively and without normalization, and
// forbids substituting a generic URN equivalence function, so
// "urn:air:example.com:a" and "urn:air:Example.com:a" are different
// identifiers here.
func checkIdentifierUnique(c Catalog) Check {
	seen := make(map[string]int, len(c.Entries))
	var dups []string
	for _, e := range c.Entries {
		key := e.Identifier
		seen[key]++
		if seen[key] == 2 {
			dups = append(dups, e.Identifier)
		}
	}
	passed := len(dups) == 0
	msg := "all entry identifiers are unique"
	if !passed {
		msg = fmt.Sprintf("duplicate identifiers found: %s", strings.Join(dups, ", "))
	}
	return Check{
		CheckID:    "identifier.unique",
		Severity:   SeverityError,
		Passed:     passed,
		Message:    msg,
		SpecRef:    specRef,
		Subject:    SubjectCatalog,
		EntryIndex: EntryIndexNone,
	}
}

// checkValueOrReference: entry.value_or_reference (error) — exactly one of
// url / data.
func checkValueOrReference(e Entry, subject string) Check {
	hasURL := e.URL != ""
	hasData := len(e.Data) > 0 && string(e.Data) != "null"
	passed := hasURL != hasData
	msg := "exactly one of url or data is present"
	switch {
	case hasURL && hasData:
		msg = "both url and data are present; exactly one is required"
	case !hasURL && !hasData:
		msg = "neither url nor data is present; exactly one is required"
	}
	return Check{
		CheckID:    "entry.value_or_reference",
		Severity:   SeverityError,
		Passed:     passed,
		Message:    msg,
		SpecRef:    specRef,
		Subject:    subject,
		EntryIndex: EntryIndexNone,
	}
}

// checkURNFormat: urn.format (error) — urn:air:<publisher>:<name>[:<kind>]
// grammar (ARD v0.91 Appendix C).
func checkURNFormat(urnErr error, subject string) Check {
	passed := urnErr == nil
	msg := "identifier is a well-formed ARD URN"
	if !passed {
		msg = urnErr.Error()
	}
	return Check{
		CheckID:    "urn.format",
		Severity:   SeverityError,
		Passed:     passed,
		Message:    msg,
		SpecRef:    specRef,
		Subject:    subject,
		EntryIndex: EntryIndexNone,
	}
}

// checkPublisherMatches: urn.publisher_matches (warning) — URN publisher
// domain vs the serving domain, compared on registrable domain (eTLD+1)
// rather than exact host equality, so a catalog served from "www.example.com"
// with publisher "example.com" (or vice versa), or from a different
// subdomain of the same registrable domain, does not warn.
func checkPublisherMatches(u URN, servingDomain, subject string) Check {
	passed := registrableDomainEqual(u.Publisher, servingDomain)
	return newCheck("urn.publisher_matches", SeverityWarning, subject, passed,
		fmt.Sprintf("URN publisher %q matches serving domain %q", u.Publisher, servingDomain),
		fmt.Sprintf("URN publisher %q does not match serving domain %q (may be legitimate for aggregators)", u.Publisher, servingDomain))
}

// registrableDomainEqual reports whether a and b share the same registrable
// domain (eTLD+1, e.g. "example.com" for both "www.example.com" and
// "api.example.com"). Both inputs are ASCII/punycode-normalized first (via
// idna, falling back to the original string on conversion failure) so a
// Unicode-form IDN host compares equal to its punycode form. It falls back
// to exact case-insensitive host comparison when either input isn't a
// domain publicsuffix recognizes (e.g. a bare single-label host, an IP
// address, or an unlisted TLD), so behavior degrades to the old exact-match
// semantics rather than silently passing.
func registrableDomainEqual(a, b string) bool {
	a, b = asciiDomain(a), asciiDomain(b)
	if strings.EqualFold(a, b) {
		return true
	}
	aReg, aErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(a))
	bReg, bErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(b))
	if aErr != nil || bErr != nil {
		return false
	}
	return strings.EqualFold(aReg, bReg)
}

// asciiDomain best-effort converts a possibly-Unicode (U-label) domain to
// its ASCII/punycode (A-label) form; on failure it returns s unchanged.
func asciiDomain(s string) string {
	if ascii, err := idna.ToASCII(strings.ToLower(s)); err == nil {
		return ascii
	}
	return s
}

// checkQueriesCount: queries.count (warning) — 2-5 representativeQueries
// recommended.
func checkQueriesCount(e Entry, subject string) Check {
	n := len(e.RepresentativeQueries)
	passed := n >= 2 && n <= 5
	return Check{
		CheckID:    "queries.count",
		Severity:   SeverityWarning,
		Passed:     passed,
		Message:    fmt.Sprintf("%d representativeQueries present (recommended: 2-5)", n),
		SpecRef:    specRef,
		Subject:    subject,
		EntryIndex: EntryIndexNone,
	}
}

// checkMediaType: entry.media_type (warning). ARD v0.91 §3.3 makes type an
// open media-type string and lists the standard recognized types; the
// upstream conformance tool reports a well-formed application/* type outside
// that list as informational only. So the check passes for a type that maps
// to a Kind (the message names the kind and encoding hint) and for a
// well-formed application/* extension type (the message says so), and warns
// only for a malformed type or an unrecognized non-application type.
func checkMediaType(e Entry, mt mediatype.MediaType, subject string) Check {
	switch {
	case mt.IsKnown():
		return newCheck("entry.media_type", SeverityWarning, subject, true,
			fmt.Sprintf("type %q recognized as %s (format: %s)", e.Type, mt.Kind(), mt.Format()), "")
	case mt.IsWellFormed() && mt.Type == "application":
		return newCheck("entry.media_type", SeverityWarning, subject, true,
			fmt.Sprintf("type %q is an application extension media type, not one of the standard ARD types", e.Type), "")
	case !mt.IsWellFormed():
		return newCheck("entry.media_type", SeverityWarning, subject, false, "",
			fmt.Sprintf("type %q is not a syntactically valid media type", e.Type))
	default:
		return newCheck("entry.media_type", SeverityWarning, subject, false, "",
			fmt.Sprintf("type %q is not a recognized ARD media type (spec does not enforce this strictly)", e.Type))
	}
}

// checkTrustIdentity: entry.trust_identity (error) — a trustManifest must
// carry identity, the one member ARD requires (§4.5). The vendored schema
// cannot enforce this: it declares the property as "TrustManifest" while the
// spec text, the base context and published entries use "trustManifest", so
// its required:["identity"] never applies. The upstream conformance tool
// checks it in code the same way. Any non-null value passes here; the type
// is checked by checkTrustIdentityType.
func checkTrustIdentity(e Entry, subject string) Check {
	id := e.TrustManifest.Identity
	return newCheck("entry.trust_identity", SeverityError, subject, id.Present(),
		fmt.Sprintf("trustManifest.identity is %s", id.Raw()),
		"trustManifest is present but has no identity; ARD requires trustManifest.identity")
}

// checkTrustIdentityType: entry.trust_identity_type (warning) — the schema
// defines trustManifest.identity as a string (§4.5, $defs/TrustManifest).
// Because of the property-name bug described at checkTrustIdentity, the
// vendored schema does not apply that type either. ard-spec PR #116 fixes
// the name; after that, a non-string identity fails schema validation. This
// check warns publishers before then. It runs only when checkTrustIdentity
// passes, so one defect gives one failed row.
func checkTrustIdentityType(e Entry, subject string) Check {
	id := e.TrustManifest.Identity
	_, isString := id.String()
	return newCheck("entry.trust_identity_type", SeverityWarning, subject, isString,
		"trustManifest.identity is a string",
		fmt.Sprintf("trustManifest.identity is %s, not a string; the ARD schema requires a string identifier (SPIFFE ID, DID, or HTTPS URI)", jsonKind(id.Raw())))
}

// jsonKind names the JSON type of raw for messages: "an object", "an
// array", "a number", "a boolean", or "a value".
func jsonKind(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "a value"
	}
	switch raw[0] {
	case '{':
		return "an object"
	case '[':
		return "an array"
	case 't', 'f':
		return "a boolean"
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return "a number"
	}
	return "a value"
}

// rollUp derives the overall verdict: any failed error-severity check wins
// as invalid; failed warnings alone downgrade to valid_with_warnings;
// otherwise valid.
func rollUp(checks []Check) string {
	warnFailed := false
	for _, c := range checks {
		if c.Passed {
			continue
		}
		if c.Severity == SeverityError {
			return VerdictInvalid
		}
		warnFailed = true
	}
	if warnFailed {
		return VerdictValidWithWarnings
	}
	return VerdictValid
}
