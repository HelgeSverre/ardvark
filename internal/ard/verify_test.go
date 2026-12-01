package ard

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/helgesverre/ardvark/internal/mediatype"
)

func checkByID(checks []Check, id, subject string) (Check, bool) {
	for _, c := range checks {
		if c.CheckID == id && (subject == "" || c.Subject == subject) {
			return c, true
		}
	}
	return Check{}, false
}

func TestVerify_MalformedJSON(t *testing.T) {
	report := Verify([]byte(`{not json`), "example.com")

	if report.Verdict != VerdictInvalid {
		t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictInvalid)
	}
	if len(report.Checks) != 1 || report.Checks[0].CheckID != "schema.parse" {
		t.Fatalf("Checks = %+v, want single schema.parse check", report.Checks)
	}
	if report.Checks[0].Severity != SeverityError || report.Checks[0].Passed {
		t.Fatalf("schema.parse check = %+v, want failed error", report.Checks[0])
	}
}

func TestVerify_SchemaValidation(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "missing required entries",
			raw:  `{"specVersion": "1.0"}`,
		},
		{
			name: "entries is not an array",
			raw:  `{"entries": {}}`,
		},
		{
			name: "entry missing required fields",
			raw:  `{"specVersion": "1.0", "entries": [{"url": "https://example.com/a.json"}]}`,
		},
		{
			name: "entry has both url and data",
			raw: `{"specVersion": "1.0", "entries": [{
				"identifier": "urn:air:example.com:agents:a",
				"displayName": "A",
				"type": "application/a2a-agent-card+json",
				"url": "https://example.com/a.json",
				"data": {}
			}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := Verify([]byte(tt.raw), "example.com")
			if _, ok := checkByID(report.Checks, "schema.validation", ""); !ok {
				t.Fatalf("expected a schema.validation check, got %+v", report.Checks)
			}
			if report.Verdict != VerdictInvalid {
				t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictInvalid)
			}
		})
	}
}

func TestVerify_SchemaValidationPasses(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:air:example.com:agents:a",
			"displayName": "A",
			"type": "application/a2a-agent-card+json",
			"url": "https://example.com/a.json",
			"representativeQueries": ["one", "two"]
		}]
	}`
	report := Verify([]byte(raw), "example.com")
	if _, ok := checkByID(report.Checks, "schema.validation", ""); ok {
		t.Fatalf("did not expect schema.validation failures, got %+v", report.Checks)
	}
}

// ARD v0.91 §5.1: a manifest needs only an entries array; every other
// top-level member (specVersion, host, ...) is transport-defined and ignored.
func TestVerify_TopLevelMembersIgnored(t *testing.T) {
	entry := `{"identifier":"urn:air:example.com:server/weather","displayName":"W",
		"type":"application/mcp-server-card+json","url":"https://example.com/w.json",
		"representativeQueries":["one","two"]}`
	docs := map[string]string{
		"entries only (v0.91 ard.json)": `{"entries":[` + entry + `]}`,
		"specVersion 1.0 and host":      `{"specVersion":"1.0","host":{"displayName":"H"},"entries":[` + entry + `]}`,
		"specVersion 0.9":               `{"specVersion":"0.9","entries":[` + entry + `]}`,
		"unknown top-level member":      `{"collections":[],"entries":[` + entry + `]}`,
		"empty entries":                 `{"entries":[]}`,
	}
	for name, raw := range docs {
		t.Run(name, func(t *testing.T) {
			for _, report := range []Report{Verify([]byte(raw), "example.com"), VerifyStrict([]byte(raw), "example.com")} {
				if report.Verdict != VerdictValid {
					t.Fatalf("Verdict = %q, want %q; checks: %+v", report.Verdict, VerdictValid, report.Checks)
				}
			}
		})
	}
}

func TestCheckIdentifierUnique(t *testing.T) {
	tests := []struct {
		name string
		ids  []string
		want bool
	}{
		{"all unique", []string{"a", "b", "c"}, true},
		{"one duplicate", []string{"a", "b", "a"}, false},
		{"no entries", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var entries []Entry
			for _, id := range tt.ids {
				entries = append(entries, Entry{Identifier: id})
			}
			c := checkIdentifierUnique(Catalog{Entries: entries})
			if c.CheckID != "identifier.unique" || c.Severity != SeverityError || c.Subject != "catalog" {
				t.Fatalf("check = %+v, want identifier.unique/error/catalog", c)
			}
			if c.Passed != tt.want {
				t.Fatalf("Passed = %v, want %v", c.Passed, tt.want)
			}
		})
	}
}

func TestCheckValueOrReference(t *testing.T) {
	tests := []struct {
		name string
		url  string
		data []byte
		want bool
	}{
		{"url only", "https://example.com/a.json", nil, true},
		{"data only", "", []byte(`{"a":1}`), true},
		{"neither", "", nil, false},
		{"null data treated as absent, url present", "https://example.com/a.json", []byte(`null`), true},
		{"both present", "https://example.com/a.json", []byte(`{"a":1}`), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := Entry{URL: tt.url, Data: tt.data}
			c := checkValueOrReference(e, "urn:air:example.com:name")
			if c.CheckID != "entry.value_or_reference" || c.Severity != SeverityError {
				t.Fatalf("check = %+v, want entry.value_or_reference/error", c)
			}
			if c.Passed != tt.want {
				t.Fatalf("Passed = %v, want %v", c.Passed, tt.want)
			}
		})
	}
}

func TestCheckURNFormat(t *testing.T) {
	_, badErr := ParseURN("not-a-urn")
	c := checkURNFormat(badErr, "not-a-urn")
	if c.CheckID != "urn.format" || c.Severity != SeverityError || c.Passed {
		t.Fatalf("check = %+v, want failed urn.format/error", c)
	}

	c = checkURNFormat(nil, "urn:air:example.com:name")
	if !c.Passed {
		t.Fatalf("check = %+v, want passed", c)
	}
}

func TestCheckPublisherMatches(t *testing.T) {
	tests := []struct {
		name          string
		publisher     string
		servingDomain string
		want          bool
	}{
		{"exact match", "example.com", "example.com", true},
		{"case insensitive match", "Example.com", "example.com", true},
		{"mismatch (aggregator)", "example.com", "aggregator.net", false},
		{"apex publisher vs www serving domain", "example.com", "www.example.com", true},
		{"www publisher vs apex serving domain", "www.example.com", "example.com", true},
		{"different subdomains of the same registrable domain", "api.example.com", "www.example.com", true},
		{"different registrable domains, both with subdomains, still warn", "www.example.com", "www.other.com", false},
		{"unresolvable eTLD falls back to exact match: single-label host", "example.com", "localhost", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := URN{Publisher: tt.publisher, Name: "x"}
			c := checkPublisherMatches(u, tt.servingDomain, "urn:air:"+tt.publisher+":x")
			if c.CheckID != "urn.publisher_matches" || c.Severity != SeverityWarning {
				t.Fatalf("check = %+v, want urn.publisher_matches/warning", c)
			}
			if c.Passed != tt.want {
				t.Fatalf("Passed = %v, want %v", c.Passed, tt.want)
			}
		})
	}
}

func TestCheckQueriesCount(t *testing.T) {
	tests := []struct {
		name    string
		queries []string
		want    bool
	}{
		{"zero queries", nil, false},
		{"one query", []string{"a"}, false},
		{"two queries", []string{"a", "b"}, true},
		{"five queries", []string{"a", "b", "c", "d", "e"}, true},
		{"six queries", []string{"a", "b", "c", "d", "e", "f"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := checkQueriesCount(Entry{RepresentativeQueries: tt.queries}, "subject")
			if c.CheckID != "queries.count" || c.Severity != SeverityWarning {
				t.Fatalf("check = %+v, want queries.count/warning", c)
			}
			if c.Passed != tt.want {
				t.Fatalf("Passed = %v, want %v", c.Passed, tt.want)
			}
		})
	}
}

func TestCheckMediaType(t *testing.T) {
	tests := []struct {
		name string
		typ  string
		want bool
	}{
		{"a2a agent card", "application/a2a-agent-card+json", true},
		{"mcp server card", "application/mcp-server-card+json", true},
		{"ai catalog", "application/ai-catalog+json", true},
		{"ai registry", "application/ai-registry+json", true},
		{"ai skill", "application/ai-skill", true},
		{"ai skill markdown", "application/ai-skill+md", true},
		{"ai skill json wild form", "application/ai-skill+json", true},
		{"agent card (v0.91 §3.3)", "application/agent-card+json", true},
		{"agent plugins zip (v0.91 §3.3)", "application/agent-plugins+zip", true},
		{"agent plugins gzip (v0.91 §3.3)", "application/agent-plugins+gzip", true},
		{"agent skills zip (v0.91 §3.3)", "application/agent-skills+zip", true},
		{"markdown skill profile (v0.91 §3.3)", `text/markdown; profile="urn:air:agent-skills"`, true},
		{"application extension type passes", "application/x-custom+json", true},
		{"octet-stream is an application extension type", "application/octet-stream", true},
		{"unknown non-application type", "x-custom/thing", false},
		{"malformed type", "not a media type", false},
		{"empty type", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := checkMediaType(Entry{Type: tt.typ}, mediatype.Parse(tt.typ), "subject")
			if c.CheckID != "entry.media_type" || c.Severity != SeverityWarning {
				t.Fatalf("check = %+v, want entry.media_type/warning", c)
			}
			if c.Passed != tt.want {
				t.Fatalf("Passed = %v, want %v", c.Passed, tt.want)
			}
		})
	}
}

func TestRollUp(t *testing.T) {
	tests := []struct {
		name   string
		checks []Check
		want   string
	}{
		{"all passed", []Check{{Severity: SeverityError, Passed: true}, {Severity: SeverityWarning, Passed: true}}, VerdictValid},
		{"warning failed only", []Check{{Severity: SeverityError, Passed: true}, {Severity: SeverityWarning, Passed: false}}, VerdictValidWithWarnings},
		{"error failed", []Check{{Severity: SeverityError, Passed: false}, {Severity: SeverityWarning, Passed: true}}, VerdictInvalid},
		{"both failed", []Check{{Severity: SeverityError, Passed: false}, {Severity: SeverityWarning, Passed: false}}, VerdictInvalid},
		{"no checks", nil, VerdictValid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rollUp(tt.checks); got != tt.want {
				t.Fatalf("rollUp() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTransportChecks(t *testing.T) {
	tests := []struct {
		name         string
		contentType  string
		body         []byte
		maxBodyBytes int64
		wantPassed   map[string]bool
	}{
		{
			name:         "all pass",
			contentType:  "application/ai-catalog+json",
			body:         []byte(`{"ok":true}`),
			maxBodyBytes: 1000,
			wantPassed:   map[string]bool{"transport.content_type": true, "transport.size": true, "transport.utf8": true},
		},
		{
			name:         "wrong content type",
			contentType:  "text/plain",
			body:         []byte(`{"ok":true}`),
			maxBodyBytes: 1000,
			wantPassed:   map[string]bool{"transport.content_type": false, "transport.size": true, "transport.utf8": true},
		},
		{
			name:         "oversized body",
			contentType:  "application/json",
			body:         []byte(`{"ok":true}`),
			maxBodyBytes: 5,
			wantPassed:   map[string]bool{"transport.content_type": true, "transport.size": false, "transport.utf8": true},
		},
		{
			name:         "invalid utf8",
			contentType:  "application/json",
			body:         []byte{0xff, 0xfe, 0xfd},
			maxBodyBytes: 1000,
			wantPassed:   map[string]bool{"transport.content_type": true, "transport.size": true, "transport.utf8": false},
		},
		{
			name:         "non-positive maxBodyBytes disables the size check",
			contentType:  "application/json",
			body:         []byte(`{"ok":true}`),
			maxBodyBytes: 0,
			wantPassed:   map[string]bool{"transport.content_type": true, "transport.size": true, "transport.utf8": true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checks := TransportChecks(tt.contentType, tt.body, tt.maxBodyBytes)
			if len(checks) != 3 {
				t.Fatalf("expected 3 transport checks, got %d", len(checks))
			}
			for _, c := range checks {
				if c.Severity != SeverityWarning {
					t.Errorf("check %s: expected warning severity, got %q", c.CheckID, c.Severity)
				}
				if want, ok := tt.wantPassed[c.CheckID]; ok && c.Passed != want {
					t.Errorf("check %s: passed = %v, want %v", c.CheckID, c.Passed, want)
				}
			}
		})
	}
}

func TestReport_MergeChecks(t *testing.T) {
	report := Report{
		Checks:  []Check{{Severity: SeverityError, Passed: true}},
		Verdict: VerdictValid,
	}
	merged := report.MergeChecks([]Check{{Severity: SeverityWarning, Passed: false}})
	if len(merged.Checks) != 2 {
		t.Fatalf("expected 2 checks after merge, got %d", len(merged.Checks))
	}
	if merged.Verdict != VerdictValidWithWarnings {
		t.Fatalf("expected verdict to be recomputed to valid_with_warnings, got %q", merged.Verdict)
	}
}

func TestVerify_DuplicateIdentifiers(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [
			{
				"identifier": "urn:air:example.com:agents:a",
				"displayName": "A",
				"type": "application/a2a-agent-card+json",
				"url": "https://example.com/a.json",
				"representativeQueries": ["one", "two"]
			},
			{
				"identifier": "urn:air:example.com:agents:a",
				"displayName": "A dup",
				"type": "application/a2a-agent-card+json",
				"url": "https://example.com/a2.json",
				"representativeQueries": ["one", "two"]
			}
		]
	}`
	report := Verify([]byte(raw), "example.com")
	c, ok := checkByID(report.Checks, "identifier.unique", "catalog")
	if !ok {
		t.Fatalf("expected identifier.unique check, got %+v", report.Checks)
	}
	if c.Passed {
		t.Fatalf("identifier.unique check = %+v, want failed", c)
	}
	if report.Verdict != VerdictInvalid {
		t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictInvalid)
	}
}

// ARD v0.91 Appendix C compares identifiers as complete strings,
// case-sensitively and without normalization, and forbids substituting a
// generic URN equivalence function. Identifiers that differ only in case are
// therefore different identifiers, not duplicates.
func TestCheckIdentifierUnique_ExactStringComparison(t *testing.T) {
	distinct := []Entry{
		{Identifier: "urn:air:example.com:agents/a"},
		{Identifier: "urn:air:Example.com:agents/a"},
		{Identifier: "URN:AIR:example.com:agents/a"},
		{Identifier: "urn:air:example.com:Agents/a"},
		{Identifier: "urn:air:example.com:agents/a:skill"},
	}
	if c := checkIdentifierUnique(Catalog{Entries: distinct}); !c.Passed {
		t.Fatalf("checkIdentifierUnique(case variants) = %+v, want passed", c)
	}

	dup := append(distinct, Entry{Identifier: "urn:air:example.com:agents/a:skill"})
	c := checkIdentifierUnique(Catalog{Entries: dup})
	if c.Passed || !strings.Contains(c.Message, "urn:air:example.com:agents/a:skill") {
		t.Fatalf("checkIdentifierUnique(exact duplicate) = %+v, want failed naming the duplicate", c)
	}
}

// urn.publisher_matches must compare on registrable domain (eTLD+1), so a
// catalog served from "www.example.com" whose entries declare publisher
// "example.com" (or vice versa) does not warn.
func TestVerify_PublisherMatches_WWWvsApex(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:air:example.com:agents:a",
			"displayName": "A",
			"type": "application/a2a-agent-card+json",
			"url": "https://www.example.com/a.json",
			"representativeQueries": ["one", "two"]
		}]
	}`
	report := Verify([]byte(raw), "www.example.com")
	c, ok := checkByID(report.Checks, "urn.publisher_matches", "urn:air:example.com:agents:a")
	if !ok {
		t.Fatalf("expected urn.publisher_matches check, got %+v", report.Checks)
	}
	if !c.Passed {
		t.Fatalf("urn.publisher_matches = %+v, want passed (www vs apex is the same registrable domain)", c)
	}
	if report.Verdict != VerdictValid {
		t.Fatalf("Verdict = %q, want %q; checks: %+v", report.Verdict, VerdictValid, report.Checks)
	}
}

// With no serving domain (local-file verification), urn.publisher_matches
// has nothing to compare against and must be skipped, not warned, so a
// spec-clean catalog verified from disk still rolls up to "valid".
func TestVerify_PublisherMatches_SkippedWithoutServingDomain(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:air:example.com:agents:a",
			"displayName": "A",
			"type": "application/a2a-agent-card+json",
			"url": "https://www.example.com/a.json",
			"representativeQueries": ["one", "two"]
		}]
	}`
	report := Verify([]byte(raw), "")
	if c, ok := checkByID(report.Checks, "urn.publisher_matches", "urn:air:example.com:agents:a"); ok {
		t.Fatalf("urn.publisher_matches = %+v, want skipped when serving domain is empty", c)
	}
	if report.Verdict != VerdictValid {
		t.Fatalf("Verdict = %q, want %q; checks: %+v", report.Verdict, VerdictValid, report.Checks)
	}
}

// IDN publishers in Unicode (U-label) form must not be marked schema-invalid
// purely because of encoding, and the parsed URN's ASCII-normalized
// publisher must match a serving domain given in either Unicode or punycode
// form.
func TestVerify_IDNPublisherUnicodeForm(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:air:café.example:agents:a",
			"displayName": "A",
			"type": "application/a2a-agent-card+json",
			"url": "https://café.example/a.json",
			"representativeQueries": ["one", "two"]
		}]
	}`

	for _, servingDomain := range []string{"café.example", "xn--caf-dma.example"} {
		t.Run("serving domain "+servingDomain, func(t *testing.T) {
			report := Verify([]byte(raw), servingDomain)

			if c, ok := checkByID(report.Checks, "schema.validation", ""); ok {
				t.Fatalf("did not expect schema.validation failures for a Unicode-form IDN publisher, got %+v", c)
			}
			if c, ok := checkByID(report.Checks, "urn.format", "urn:air:café.example:agents:a"); ok && !c.Passed {
				t.Fatalf("urn.format = %+v, want passed", c)
			}
			if c, ok := checkByID(report.Checks, "urn.publisher_matches", "urn:air:café.example:agents:a"); !ok || !c.Passed {
				t.Fatalf("urn.publisher_matches = %+v, want passed", c)
			}
			if report.Verdict != VerdictValid {
				t.Fatalf("Verdict = %q, want %q; checks: %+v", report.Verdict, VerdictValid, report.Checks)
			}
		})
	}
}

// Once JSON Schema validation has already failed for a catalog, semantic
// checks that duplicate a schema-expressible constraint (value_or_reference,
// urn.format) must not also emit a row for the same
// defect, while checks that find genuinely additional problems (duplicate
// identifiers, publisher mismatch, queries count, media type) still run.
func TestVerify_SemanticChecksDoNotDoubleReportSchemaFailures(t *testing.T) {
	raw := `{
		"entries": [{
			"identifier": "urn:air:example.com:agents:a",
			"displayName": "A",
			"type": "x-custom/thing",
			"url": "https://example.com/a.json",
			"data": {}
		}]
	}`
	report := Verify([]byte(raw), "aggregator.net")

	if report.Verdict != VerdictInvalid {
		t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictInvalid)
	}
	if _, ok := checkByID(report.Checks, "schema.validation", ""); !ok {
		t.Fatalf("expected a schema.validation check for url and data both present, got %+v", report.Checks)
	}
	// entry.value_or_reference and urn.format duplicate what
	// schema.validation already reported; they must be skipped once schema
	// validation has failed.
	if c, ok := checkByID(report.Checks, "entry.value_or_reference", ""); ok {
		t.Fatalf("entry.value_or_reference should be skipped once schema validation fails, got %+v", c)
	}
	if c, ok := checkByID(report.Checks, "urn.format", ""); ok {
		t.Fatalf("urn.format should be skipped once schema validation fails, got %+v", c)
	}
	// identifier.unique, urn.publisher_matches, and entry.media_type find
	// genuinely additional problems the schema can't express and must still
	// run.
	if _, ok := checkByID(report.Checks, "identifier.unique", "catalog"); !ok {
		t.Fatalf("identifier.unique should still run even after a schema failure, got %+v", report.Checks)
	}
	if c, ok := checkByID(report.Checks, "urn.publisher_matches", "urn:air:example.com:agents:a"); !ok || c.Passed {
		t.Fatalf("urn.publisher_matches should still run and warn, got %+v", c)
	}
	if c, ok := checkByID(report.Checks, "entry.media_type", "urn:air:example.com:agents:a"); !ok || c.Passed {
		t.Fatalf("entry.media_type should still run and warn, got %+v", c)
	}
}

// unlimit.website-style catalogs (the "ai" URN NID and the
// "application/mcp-server+json" media type predating the spec's "-card"
// suffix, both seen in the wild) must still verify valid after the
// identifier.unique/publisher_matches/IDN/short-circuit changes above.
func TestVerify_UnlimitWebsiteStyleCatalogStillValid(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"host": {"displayName": "Unlimit"},
		"entries": [{
			"identifier": "urn:ai:unlimit.website:tool:pagenode-cms",
			"displayName": "PageNode CMS",
			"type": "application/mcp-server+json",
			"url": "https://unlimit.website/mcp/pagenode-cms.json",
			"representativeQueries": ["create a page", "publish a draft"]
		}]
	}`
	report := Verify([]byte(raw), "unlimit.website")
	if report.Verdict != VerdictValid {
		t.Fatalf("Verdict = %q, want %q; checks: %+v", report.Verdict, VerdictValid, report.Checks)
	}
	for _, c := range report.Checks {
		if !c.Passed {
			t.Fatalf("expected all checks to pass, got failing check: %+v", c)
		}
	}

	// Same catalog, served from "www.unlimit.website": publisher_matches
	// must not warn since it's the same registrable domain.
	reportWWW := Verify([]byte(raw), "www.unlimit.website")
	if reportWWW.Verdict != VerdictValid {
		t.Fatalf("Verdict (www serving domain) = %q, want %q; checks: %+v", reportWWW.Verdict, VerdictValid, reportWWW.Checks)
	}
}

func TestVerify_WarningsOnlyIsValidWithWarnings(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:air:aggregator.net:agents:a",
			"displayName": "A",
			"type": "x-custom/thing",
			"url": "https://example.com/a.json",
			"representativeQueries": ["one", "two"]
		}]
	}`
	report := Verify([]byte(raw), "example.com")

	if report.Verdict != VerdictValidWithWarnings {
		t.Fatalf("Verdict = %q, want %q (checks: %+v)", report.Verdict, VerdictValidWithWarnings, report.Checks)
	}

	if c, ok := checkByID(report.Checks, "urn.publisher_matches", "urn:air:aggregator.net:agents:a"); !ok || c.Passed {
		t.Fatalf("urn.publisher_matches = %+v, want failed warning", c)
	}
	if c, ok := checkByID(report.Checks, "queries.count", "urn:air:aggregator.net:agents:a"); !ok || !c.Passed {
		t.Fatalf("queries.count = %+v, want passed", c)
	}
	if c, ok := checkByID(report.Checks, "entry.media_type", "urn:air:aggregator.net:agents:a"); !ok || c.Passed {
		t.Fatalf("entry.media_type = %+v, want failed warning", c)
	}
}

func TestVerify_GoldenCorpus(t *testing.T) {
	t.Run("enterprise catalog is valid", func(t *testing.T) {
		raw, err := os.ReadFile("testdata/enterprise-catalog.json")
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		report := Verify(raw, "acme.example")
		if report.Verdict != VerdictValid {
			t.Fatalf("Verdict = %q, want %q; checks: %+v", report.Verdict, VerdictValid, report.Checks)
		}
		for _, c := range report.Checks {
			if !c.Passed {
				t.Fatalf("expected all checks to pass, got failing check: %+v", c)
			}
		}
	})

	t.Run("solo dev catalog verifies", func(t *testing.T) {
		raw, err := os.ReadFile("testdata/solo-dev-catalog.json")
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		report := Verify(raw, "jane.dev")
		if report.Verdict != VerdictValid {
			t.Fatalf("Verdict = %q, want %q; checks: %+v", report.Verdict, VerdictValid, report.Checks)
		}
		for _, c := range report.Checks {
			if !c.Passed {
				t.Fatalf("expected all checks to pass, got failing check: %+v", c)
			}
		}
	})
}

func TestVerify_MediaType_KnownFamiliesNoWarning(t *testing.T) {
	raw := []byte(`{"specVersion":"1.0","host":{"displayName":"H"},"entries":[
		{"identifier":"urn:air:example.com:skills:s","displayName":"S","type":"application/agent-skills+md","url":"https://example.com/s.md"},
		{"identifier":"urn:air:example.com:arch:a","displayName":"A","type":"application/ai-skill-archive+gzip","url":"https://example.com/a.tar.gz"},
		{"identifier":"urn:air:example.com:api:o","displayName":"O","type":"application/vnd.oai.openapi","url":"https://example.com/o.yaml"},
		{"identifier":"urn:air:example.com:api:json","displayName":"OpenAPI JSON","type":"application/openapi+json","url":"https://example.com/openapi.json"},
		{"identifier":"urn:air:example.com:api:yaml","displayName":"OpenAPI YAML","type":"application/openapi+yaml","url":"https://example.com/openapi.yaml"}
	]}`)
	report := Verify(raw, "example.com")
	for _, c := range report.Checks {
		if c.CheckID == "entry.media_type" && !c.Passed {
			t.Errorf("unexpected failed entry.media_type check: %+v", c)
		}
	}
}

func TestVerify_MediaType_UnsuffixedRegistryIsPointer(t *testing.T) {
	raw := []byte(`{"specVersion":"1.0","host":{"displayName":"H"},"entries":[
		{"identifier":"urn:air:example.com:registry:r","displayName":"R","type":"application/ai-registry","url":"https://example.com/api"}
	]}`)
	report := Verify(raw, "example.com")
	// Pointer entries must not be nagged about representativeQueries.
	if _, ok := checkByID(report.Checks, "queries.count", "urn:air:example.com:registry:r"); ok {
		t.Error("queries.count should be skipped for an unsuffixed application/ai-registry pointer")
	}
	c, ok := checkByID(report.Checks, "entry.media_type", "urn:air:example.com:registry:r")
	if !ok {
		t.Fatal("expected entry.media_type check for urn:air:example.com:registry:r")
	}
	if !c.Passed {
		t.Errorf("expected entry.media_type check to pass for unsuffixed application/ai-registry pointer, got %+v", c)
	}
}

func TestVerify_MediaType_MessageIncludesKindAndFormat(t *testing.T) {
	raw := []byte(`{"specVersion":"1.0","host":{"displayName":"H"},"entries":[
		{"identifier":"urn:air:example.com:mcp:m","displayName":"M","type":"application/mcp-server-card+json","url":"https://example.com/m.json"}
	]}`)
	report := Verify(raw, "example.com")
	c, ok := checkByID(report.Checks, "entry.media_type", "urn:air:example.com:mcp:m")
	if !ok {
		t.Fatal("expected entry.media_type check for urn:air:example.com:mcp:m")
	}
	if !c.Passed {
		t.Errorf("expected entry.media_type check to pass, got %+v", c)
	}
	if !strings.Contains(c.Message, "recognized as mcp-server (format: json)") {
		t.Errorf("Message = %q, want substring %q", c.Message, "recognized as mcp-server (format: json)")
	}
}

func TestVerify_MediaType_UnknownStillWarns(t *testing.T) {
	raw := []byte(`{"specVersion":"1.0","host":{"displayName":"H"},"entries":[
		{"identifier":"urn:air:example.com:x:y","displayName":"Y","type":"video/x-custom","url":"https://example.com/y.bin"}
	]}`)
	report := Verify(raw, "example.com")
	c, ok := checkByID(report.Checks, "entry.media_type", "urn:air:example.com:x:y")
	if !ok || c.Passed {
		t.Errorf("expected failed entry.media_type warning for unknown type, got ok=%v check=%+v", ok, c)
	}
}

// --- strict/lenient verification mode tests ---

// A legacy "urn:ai:" identifier is a deliberate lenient-mode acceptance:
// Verify must validate it against the schema, while VerifyStrict — the raw
// vendored schema, which only accepts the "air" NID — must reject it.
func TestVerify_LenientAcceptsLegacyAiNID_StrictRejects(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:ai:example.com:tool:x",
			"displayName": "X",
			"type": "application/mcp-server-card+json",
			"url": "https://example.com/x.json",
			"representativeQueries": ["one", "two"]
		}]
	}`

	lenient := Verify([]byte(raw), "example.com")
	if _, ok := checkByID(lenient.Checks, "schema.validation", ""); ok {
		t.Fatalf("lenient Verify: expected no schema.validation failures for urn:ai:, got %+v", lenient.Checks)
	}
	if lenient.Verdict != VerdictValid {
		t.Fatalf("lenient Verdict = %q, want %q; checks: %+v", lenient.Verdict, VerdictValid, lenient.Checks)
	}

	strict := VerifyStrict([]byte(raw), "example.com")
	if strict.Verdict != VerdictInvalid {
		t.Fatalf("strict Verdict = %q, want %q; checks: %+v", strict.Verdict, VerdictInvalid, strict.Checks)
	}
	if _, ok := checkByID(strict.Checks, "schema.validation", ""); !ok {
		t.Fatalf("strict VerifyStrict: expected a schema.validation failure for urn:ai:, got %+v", strict.Checks)
	}
}

// An uppercase "URN:AIR:" prefix must validate leniently (the schema pattern
// is case-sensitive; lenient mode lowercases the prefix before validating)
// but fail strict validation against the raw schema.
func TestVerify_LenientAcceptsUppercasePrefix_StrictRejects(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "URN:AIR:example.com:tool:x",
			"displayName": "X",
			"type": "application/mcp-server-card+json",
			"url": "https://example.com/x.json",
			"representativeQueries": ["one", "two"]
		}]
	}`

	lenient := Verify([]byte(raw), "example.com")
	if _, ok := checkByID(lenient.Checks, "schema.validation", ""); ok {
		t.Fatalf("lenient Verify: expected no schema.validation failures for URN:AIR:, got %+v", lenient.Checks)
	}

	strict := VerifyStrict([]byte(raw), "example.com")
	if strict.Verdict != VerdictInvalid {
		t.Fatalf("strict Verdict = %q, want %q; checks: %+v", strict.Verdict, VerdictInvalid, strict.Checks)
	}
}

// A "url" entry with an explicit "data": null is a deliberate lenient-mode
// acceptance (data: null is treated as absent, matching
// checkValueOrReference); strict mode sees both "url" and "data" present and
// rejects the entry against the raw schema's value-or-reference oneOf/not.
func TestVerify_LenientAcceptsExplicitNullData_StrictRejects(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:air:example.com:tool:x",
			"displayName": "X",
			"type": "application/mcp-server-card+json",
			"url": "https://example.com/x.json",
			"data": null,
			"representativeQueries": ["one", "two"]
		}]
	}`

	lenient := Verify([]byte(raw), "example.com")
	if _, ok := checkByID(lenient.Checks, "schema.validation", ""); ok {
		t.Fatalf("lenient Verify: expected no schema.validation failures for url + data:null, got %+v", lenient.Checks)
	}
	if lenient.Verdict != VerdictValid {
		t.Fatalf("lenient Verdict = %q, want %q; checks: %+v", lenient.Verdict, VerdictValid, lenient.Checks)
	}

	strict := VerifyStrict([]byte(raw), "example.com")
	if strict.Verdict != VerdictInvalid {
		t.Fatalf("strict Verdict = %q, want %q; checks: %+v", strict.Verdict, VerdictInvalid, strict.Checks)
	}
}

// A malformed "uri" (entry.url) and a malformed "date-time"
// (entry.updatedAt) are format-assertion failures: lenient mode downgrades
// them to warnings (valid_with_warnings), strict mode reports them as
// errors (invalid). A malformed host.documentationUrl is not reported at
// all: host is a transport-defined member that ARD ignores.
func TestVerify_MalformedFormats_LenientWarnsStrictInvalid(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"host": {"displayName": "H", "documentationUrl": "not a uri"},
		"entries": [{
			"identifier": "urn:air:example.com:tool:x",
			"displayName": "X",
			"type": "application/mcp-server-card+json",
			"url": "not a uri",
			"updatedAt": "not-a-date-time",
			"representativeQueries": ["one", "two"]
		}]
	}`

	lenient := Verify([]byte(raw), "example.com")
	if lenient.Verdict != VerdictValidWithWarnings {
		t.Fatalf("lenient Verdict = %q, want %q; checks: %+v", lenient.Verdict, VerdictValidWithWarnings, lenient.Checks)
	}
	var sawWarning bool
	for _, c := range lenient.Checks {
		if c.CheckID == "schema.validation" && !c.Passed {
			if c.Severity != SeverityWarning {
				t.Fatalf("lenient schema.validation check = %+v, want warning severity for a format failure", c)
			}
			sawWarning = true
		}
	}
	if !sawWarning {
		t.Fatalf("lenient Verify: expected at least one downgraded schema.validation warning, got %+v", lenient.Checks)
	}
	for _, c := range lenient.Checks {
		if strings.Contains(c.Message, "/host") {
			t.Fatalf("host is ignored by ARD; got check %+v", c)
		}
	}

	strict := VerifyStrict([]byte(raw), "example.com")
	if strict.Verdict != VerdictInvalid {
		t.Fatalf("strict Verdict = %q, want %q; checks: %+v", strict.Verdict, VerdictInvalid, strict.Checks)
	}
	for _, c := range strict.Checks {
		if c.CheckID == "schema.validation" && !c.Passed && c.Severity != SeverityError {
			t.Fatalf("strict schema.validation check = %+v, want error severity", c)
		}
	}
}

// ARD v0.91 §4.2/§D.2: representativeQueries outside 2-5 is a conformance
// warning, not a schema failure, so a single query is valid_with_warnings in
// both lenient and strict mode.
func TestVerify_QueriesCountBelowMinimum_WarnsInBothModes(t *testing.T) {
	raw := `{
		"specVersion": "1.0",
		"entries": [{
			"identifier": "urn:air:example.com:tool:x",
			"displayName": "X",
			"type": "application/mcp-server-card+json",
			"url": "https://example.com/x.json",
			"representativeQueries": ["only one"]
		}]
	}`

	for mode, report := range map[string]Report{
		"lenient": Verify([]byte(raw), "example.com"),
		"strict":  VerifyStrict([]byte(raw), "example.com"),
	} {
		if report.Verdict != VerdictValidWithWarnings {
			t.Fatalf("%s Verdict = %q, want %q; checks: %+v", mode, report.Verdict, VerdictValidWithWarnings, report.Checks)
		}
		if c, ok := checkByID(report.Checks, "schema.validation", ""); ok {
			t.Fatalf("%s: unexpected schema.validation failure %+v", mode, c)
		}
		if c, ok := checkByID(report.Checks, "queries.count", "urn:air:example.com:tool:x"); !ok || c.Passed {
			t.Fatalf("%s: expected a failed queries.count warning, got %+v", mode, c)
		}
	}
}

// A fully spec-clean catalog must verify valid under both modes.
func TestVerify_FullyValidCatalog_ValidInBothModes(t *testing.T) {
	raw, err := os.ReadFile("testdata/enterprise-catalog.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	lenient := Verify(raw, "acme.example")
	if lenient.Verdict != VerdictValid {
		t.Fatalf("lenient Verdict = %q, want %q; checks: %+v", lenient.Verdict, VerdictValid, lenient.Checks)
	}

	strict := VerifyStrict(raw, "acme.example")
	if strict.Verdict != VerdictValid {
		t.Fatalf("strict Verdict = %q, want %q; checks: %+v", strict.Verdict, VerdictValid, strict.Checks)
	}
}

// --- schema drift test ---

// jsonFieldNames reflects the json struct tags of t's exported fields,
// returning each field's tag name (the part before any ",omitempty" etc.),
// or its Go field name when untagged.
func jsonFieldNames(t reflect.Type) []string {
	var names []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name := f.Name
		if tag != "" {
			if comma := strings.Index(tag, ","); comma >= 0 {
				tag = tag[:comma]
			}
			if tag == "-" {
				continue
			}
			if tag != "" {
				name = tag
			}
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// schemaPropertyNames returns the sorted key set of obj["properties"], for
// obj a JSON Schema object node (unmarshaled into map[string]any).
func schemaPropertyNames(t *testing.T, obj map[string]any) []string {
	t.Helper()
	props, ok := obj["properties"].(map[string]any)
	if !ok {
		t.Fatalf("node has no \"properties\" object: %+v", obj)
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func assertPropertyNamesMatch(t *testing.T, label string, schemaProps []string, goType reflect.Type) {
	t.Helper()
	want := jsonFieldNames(goType)
	if !reflect.DeepEqual(schemaProps, want) {
		t.Fatalf("%s: vendored schema properties %v do not match %s's json struct tags %v — the schema was "+
			"re-vendored with a shape change; update the corresponding Go type", label, schemaProps, goType.Name(), want)
	}
}

// TestSchema_MatchesGoTypes walks the embedded ard-entry.schema.json and
// asserts its EntryFields, TrustManifest, trustSchema, attestation, and
// provenance property sets exactly match the json struct tags reflected off
// the corresponding ard Go types. A re-vendored schema whose shape has
// drifted from the Go types turns this test red instead of silently
// producing a mismatch at runtime.
//
// Two known differences are applied before comparing: "@context" and "@id"
// are JSON-LD members kept verbatim in Entry.Raw rather than modeled as
// fields, and the schema spells the trust manifest property "TrustManifest"
// where the spec text, base context, and published entries use
// "trustManifest" (an upstream inconsistency; see checkTrustIdentity).
func TestSchema_MatchesGoTypes(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal(entrySchemaJSON, &schema); err != nil {
		t.Fatalf("unmarshal embedded schema: %v", err)
	}

	defs, ok := schema["$defs"].(map[string]any)
	if !ok {
		t.Fatalf("schema has no $defs object: %+v", schema)
	}
	def := func(name string) map[string]any {
		d, ok := defs[name].(map[string]any)
		if !ok {
			t.Fatalf("$defs has no %q object", name)
		}
		return d
	}
	nodeProp := func(obj map[string]any, name string) map[string]any {
		props, ok := obj["properties"].(map[string]any)
		if !ok {
			t.Fatalf("node has no \"properties\" object: %+v", obj)
		}
		p, ok := props[name].(map[string]any)
		if !ok {
			t.Fatalf("properties has no %q object", name)
		}
		return p
	}
	itemsOf := func(arr map[string]any) map[string]any {
		items, ok := arr["items"].(map[string]any)
		if !ok {
			t.Fatalf("array node has no \"items\" object: %+v", arr)
		}
		return items
	}

	var entryProps []string
	for _, name := range schemaPropertyNames(t, def("EntryFields")) {
		switch name {
		case "@context", "@id":
			continue
		case "TrustManifest":
			name = "trustManifest"
		}
		entryProps = append(entryProps, name)
	}
	sort.Strings(entryProps)
	assertPropertyNamesMatch(t, "$defs.EntryFields (Entry)", entryProps, reflect.TypeOf(Entry{}))

	trustManifest := def("TrustManifest")
	assertPropertyNamesMatch(t, "$defs.TrustManifest (TrustManifest)", schemaPropertyNames(t, trustManifest), reflect.TypeOf(TrustManifest{}))

	trustSchema := nodeProp(trustManifest, "trustSchema")
	assertPropertyNamesMatch(t, "$defs.TrustManifest.trustSchema (TrustSchema)", schemaPropertyNames(t, trustSchema), reflect.TypeOf(TrustSchema{}))

	attestationItems := itemsOf(nodeProp(trustManifest, "attestations"))
	assertPropertyNamesMatch(t, "$defs.TrustManifest.attestations items (Attestation)", schemaPropertyNames(t, attestationItems), reflect.TypeOf(Attestation{}))

	provenanceItems := itemsOf(nodeProp(trustManifest, "provenance"))
	assertPropertyNamesMatch(t, "$defs.TrustManifest.provenance items (ProvenanceLink)", schemaPropertyNames(t, provenanceItems), reflect.TypeOf(ProvenanceLink{}))

	// ArdManifest requires only entries; Catalog's other fields are legacy
	// transport members that ARD ignores.
	if got := schemaPropertyNames(t, def("ArdManifest")); !reflect.DeepEqual(got, []string{"entries"}) {
		t.Fatalf("$defs.ArdManifest properties = %v, want [entries]", got)
	}
}

// queries.count must not fire for container/pointer entries (nested catalogs
// and registry endpoints), which legitimately have no representativeQueries.
func TestVerify_QueriesCountSkipsPointerEntries(t *testing.T) {
	doc := []byte(`{
		"specVersion": "1.0",
		"host": {"displayName": "T"},
		"entries": [
			{"identifier": "urn:air:example.com:registry:main", "displayName": "R", "type": "application/ai-registry+json", "url": "https://example.com/api"},
			{"identifier": "urn:air:example.com:bundle:x", "displayName": "B", "type": "application/ai-catalog+json", "url": "https://example.com/nested.json"}
		]
	}`)
	report := Verify(doc, "example.com")
	for _, c := range report.Checks {
		if c.CheckID == "queries.count" {
			t.Fatalf("queries.count should be skipped for pointer entries, got check on %q", c.Subject)
		}
	}
	if report.Verdict == VerdictInvalid {
		t.Fatalf("pointer-only catalog should not be invalid, got %s", report.Verdict)
	}
}

// A manifest written to ARD v0.91 — no specVersion or host, "/" in names, an
// optional <kind>, @context on entries, namespaced extension terms — must
// verify valid in both modes. Entries are taken from the spec's §4.4 and
// Appendix C examples.
func TestVerify_ARDv091Manifest_ValidInBothModes(t *testing.T) {
	raw, err := os.ReadFile("testdata/ard-v091-manifest.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	for mode, report := range map[string]Report{
		"lenient": Verify(raw, "acme.com"),
		"strict":  VerifyStrict(raw, "acme.com"),
	} {
		if report.Verdict != VerdictValid {
			var failed []Check
			for _, c := range report.Checks {
				if !c.Passed {
					failed = append(failed, c)
				}
			}
			t.Fatalf("%s Verdict = %q, want %q; failed checks: %+v", mode, report.Verdict, VerdictValid, failed)
		}
	}
}

// Appendix C: an identifier with more than three components after
// "urn:air:" is invalid. This was the pre-v0.91 multi-segment namespace form.
func TestVerify_FourComponentIdentifierInvalid(t *testing.T) {
	raw := []byte(`{"entries":[{"identifier":"urn:air:example.com:tools:search:web","displayName":"W",
		"type":"application/mcp-server-card+json","url":"https://example.com/w.json",
		"representativeQueries":["one","two"]}]}`)
	for mode, report := range map[string]Report{
		"lenient": Verify(raw, "example.com"),
		"strict":  VerifyStrict(raw, "example.com"),
	} {
		if report.Verdict != VerdictInvalid {
			t.Fatalf("%s Verdict = %q, want %q; checks: %+v", mode, report.Verdict, VerdictInvalid, report.Checks)
		}
	}
	// Without schema validation in the way, urn.format names the cause.
	_, err := ParseURN("urn:air:example.com:tools:search:web")
	c := checkURNFormat(err, "s")
	if c.Passed || !strings.Contains(c.Message, "4 components") {
		t.Fatalf("urn.format = %+v, want failure naming the component count", c)
	}
}

// §4.5: ARD requires trustManifest.identity. The vendored schema does not
// enforce it (it declares "TrustManifest", not "trustManifest"), so the
// entry.trust_identity check does.
func TestVerify_TrustManifestIdentity(t *testing.T) {
	doc := func(trust string) []byte {
		return []byte(`{"entries":[{"identifier":"urn:air:example.com:a","displayName":"A",
			"type":"application/mcp-server-card+json","url":"https://example.com/a.json",
			"representativeQueries":["one","two"],"trustManifest":` + trust + `}]}`)
	}
	missing := Verify(doc(`{"identityType":"https"}`), "example.com")
	if c, ok := checkByID(missing.Checks, "entry.trust_identity", "urn:air:example.com:a"); !ok || c.Passed || c.Severity != SeverityError || c.EntryIndex != 0 {
		t.Fatalf("missing identity: entry.trust_identity = %+v (found %v), want failed error on entry 0", c, ok)
	}
	if missing.Verdict != VerdictInvalid {
		t.Fatalf("missing identity: Verdict = %q, want %q", missing.Verdict, VerdictInvalid)
	}

	present := Verify(doc(`{"identity":"https://example.com"}`), "example.com")
	if c, ok := checkByID(present.Checks, "entry.trust_identity", ""); !ok || !c.Passed {
		t.Fatalf("identity present: entry.trust_identity = %+v (found %v), want passed", c, ok)
	}
	if present.Verdict != VerdictValid {
		t.Fatalf("identity present: Verdict = %q, want %q", present.Verdict, VerdictValid)
	}

	if c, ok := checkByID(present.Checks, "entry.trust_identity_type", ""); !ok || !c.Passed {
		t.Fatalf("string identity: entry.trust_identity_type = %+v (found %v), want passed", c, ok)
	}

	null := Verify(doc(`{"identity":null}`), "example.com")
	if c, ok := checkByID(null.Checks, "entry.trust_identity", ""); !ok || c.Passed {
		t.Fatalf("null identity: entry.trust_identity = %+v (found %v), want failed", c, ok)
	}
	if c, ok := checkByID(null.Checks, "entry.trust_identity_type", ""); ok {
		t.Fatalf("null identity: unexpected entry.trust_identity_type %+v (one defect, one row)", c)
	}

	absent := Verify(doc(`null`), "example.com")
	if c, ok := checkByID(absent.Checks, "entry.trust_identity", ""); ok {
		t.Fatalf("no trustManifest: unexpected entry.trust_identity %+v", c)
	}
}

// A non-string trustManifest.identity is present (so entry.trust_identity
// passes) but has the wrong type for the schema, which ard-spec PR #116 will
// start enforcing. It must warn, in both modes, and must not stop the other
// semantic checks from running.
func TestVerify_TrustManifestIdentityType(t *testing.T) {
	doc := func(identity string) []byte {
		return []byte(`{"entries":[
			{"identifier":"urn:air:example.com:a","displayName":"A",
			 "type":"application/mcp-server-card+json","url":"https://example.com/a.json",
			 "representativeQueries":["one","two"],"trustManifest":{"identity":` + identity + `}},
			{"identifier":"urn:air:example.com:a","displayName":"Duplicate",
			 "type":"application/mcp-server-card+json","url":"https://example.com/b.json",
			 "representativeQueries":["one","two"]}]}`)
	}
	cases := []struct {
		identity, kind string
	}{
		{`{"spiffe":"spiffe://example.com/a"}`, "an object"},
		{`["spiffe://example.com/a"]`, "an array"},
		{`42`, "a number"},
		{`true`, "a boolean"},
	}
	for _, tc := range cases {
		for _, mode := range []struct {
			name   string
			verify func([]byte, string) Report
		}{{"lenient", Verify}, {"strict", VerifyStrict}} {
			r := mode.verify(doc(tc.identity), "example.com")
			if c, ok := checkByID(r.Checks, "entry.trust_identity", ""); !ok || !c.Passed {
				t.Errorf("%s %s: entry.trust_identity = %+v (found %v), want passed", mode.name, tc.kind, c, ok)
			}
			c, ok := checkByID(r.Checks, "entry.trust_identity_type", "")
			if !ok || c.Passed || c.Severity != SeverityWarning || c.EntryIndex != 0 {
				t.Errorf("%s %s: entry.trust_identity_type = %+v (found %v), want failed warning on entry 0", mode.name, tc.kind, c, ok)
			} else if !strings.Contains(c.Message, tc.kind) {
				t.Errorf("%s %s: message %q does not name the JSON type", mode.name, tc.kind, c.Message)
			}
			// Regression: a string-typed Go field made the Catalog decode
			// fail here, which skipped every semantic check and rolled the
			// document up to "valid".
			if c, ok := checkByID(r.Checks, "identifier.unique", ""); !ok || c.Passed {
				t.Errorf("%s %s: identifier.unique = %+v (found %v), want failed", mode.name, tc.kind, c, ok)
			}
			if r.Verdict != VerdictInvalid {
				t.Errorf("%s %s: Verdict = %q, want %q", mode.name, tc.kind, r.Verdict, VerdictInvalid)
			}
		}
	}

	single := Verify([]byte(`{"entries":[{"identifier":"urn:air:example.com:a","displayName":"A",
		"type":"application/mcp-server-card+json","url":"https://example.com/a.json",
		"representativeQueries":["one","two"],"trustManifest":{"identity":{"did":"did:web:example.com"}}}]}`), "example.com")
	if single.Verdict != VerdictValidWithWarnings {
		t.Fatalf("object identity alone: Verdict = %q, want %q", single.Verdict, VerdictValidWithWarnings)
	}
}

// A JSON type mismatch the schema reports (tags as a string) must not stop
// the semantic checks: encoding/json decodes the rest of the document, and
// duplicate identifiers are only found by identifier.unique.
func TestVerify_TypeMismatchKeepsSemanticChecks(t *testing.T) {
	raw := []byte(`{"entries":[
		{"identifier":"urn:air:example.com:a","displayName":"A","tags":"not-an-array",
		 "type":"application/mcp-server-card+json","url":"https://example.com/a.json",
		 "representativeQueries":["one","two"]},
		{"identifier":"urn:air:example.com:a","displayName":"B",
		 "type":"application/mcp-server-card+json","url":"https://example.com/b.json",
		 "representativeQueries":["one","two"]}]}`)
	r := Verify(raw, "example.com")
	if c, ok := checkByID(r.Checks, "schema.validation", ""); !ok || c.Passed {
		t.Fatalf("schema.validation = %+v (found %v), want failed", c, ok)
	}
	if c, ok := checkByID(r.Checks, "identifier.unique", ""); !ok || c.Passed {
		t.Fatalf("identifier.unique = %+v (found %v), want failed", c, ok)
	}
}

// The crawler stores the trust manifest by re-marshaling the decoded value,
// so the identity must round-trip verbatim whatever its JSON type.
func TestTrustIdentity_RoundTrip(t *testing.T) {
	for _, in := range []string{
		`{"identity":"https://example.com"}`,
		`{"identity":{"spiffe":"spiffe://example.com/a"}}`,
		`{"identity":42}`,
		`{"identity":null}`,
	} {
		var tm TrustManifest
		if err := json.Unmarshal([]byte(in), &tm); err != nil {
			t.Fatalf("Unmarshal(%s): %v", in, err)
		}
		out, err := json.Marshal(tm)
		if err != nil {
			t.Fatalf("Marshal(%s): %v", in, err)
		}
		if string(out) != in {
			t.Errorf("round trip: got %s, want %s", out, in)
		}
	}
	if s, ok := NewTrustIdentity("did:web:example.com").String(); !ok || s != "did:web:example.com" {
		t.Errorf("NewTrustIdentity: String() = %q, %v", s, ok)
	}
	if b, _ := json.Marshal(TrustManifest{}); string(b) != `{"identity":""}` {
		t.Errorf("zero TrustManifest marshals to %s, want {\"identity\":\"\"}", b)
	}
}

// A type mismatch in one entry must not drop the entries after it. Go
// 1.26's encoding/json stops decoding the array at that entry; Go 1.27
// continues. DecodeCatalogPartial must give all three entries on both.
func TestDecodeCatalogPartial_KeepsLaterEntries(t *testing.T) {
	raw := []byte(`{"entries":[
		{"identifier":"urn:air:example.com:a"},
		{"identifier":"urn:air:example.com:b","tags":"not-an-array"},
		{"identifier":"urn:air:example.com:c"}]}`)
	c, ok := DecodeCatalogPartial(raw)
	if !ok {
		t.Fatal("DecodeCatalogPartial: ok = false, want true on a type mismatch")
	}
	var got []string
	for _, e := range c.Entries {
		got = append(got, e.Identifier)
	}
	want := []string{"urn:air:example.com:a", "urn:air:example.com:b", "urn:air:example.com:c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("identifiers = %v, want %v", got, want)
	}

	if _, ok := DecodeCatalogPartial([]byte(`{"entries":`)); ok {
		t.Fatal("DecodeCatalogPartial(truncated JSON): ok = true, want false")
	}
	if c, ok := DecodeCatalogPartial([]byte(`{"entries":"nope","host":{"displayName":"H"}}`)); !ok || len(c.Entries) != 0 {
		t.Fatalf("entries of wrong type: ok=%v entries=%d, want true and 0", ok, len(c.Entries))
	}
}
