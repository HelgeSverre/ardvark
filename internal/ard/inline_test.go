package ard

import (
	"strings"
	"testing"
)

func TestInlineCatalogs(t *testing.T) {
	const catalogNode = `{"specVersion":"1.0","host":{"displayName":"X"},"entries":[{"identifier":"urn:air:example.com:agents:a","displayName":"A","type":"application/mcp-server-card","url":"https://example.com/a"}]}`
	const entryNode = `{"@context":{"acme":"https://acme.com/v#"},"identifier":"urn:air:example.com:server/weather","displayName":"W","type":"application/mcp-server-card+json","url":"https://example.com/w.json","acme:tier":"gold"}`

	tests := []struct {
		name string
		raw  string
		want int
	}{
		{"single catalog node", catalogNode, 1},
		{"array containing a catalog", `[{"@type":"Organization","name":"X"}, ` + catalogNode + `]`, 1},
		{"graph containing a catalog", `{"@context":"https://schema.org","@graph":[{"@type":"WebSite"}, ` + catalogNode + `]}`, 1},
		{"two catalogs in one array", `[` + catalogNode + `,` + catalogNode + `]`, 2},

		// ARD v0.91 shapes.
		{"manifest without specVersion, entry-shaped item", `{"entries":[` + entryNode + `]}`, 1},
		{"manifest with base context, no specVersion", `{"@context":"` + BaseContextIRI + `","entries":[]}`, 1},
		{"standalone entry", entryNode, 1},
		{"standalone entry with base context only", `{"@context":"` + BaseContextIRI + `","identifier":"x"}`, 1},
		{"base context in context array", `{"@context":["` + BaseContextIRI + `",{"acme":"https://acme.com/v#"}],"identifier":"x"}`, 1},
		{"two standalone entries become one manifest", `[` + entryNode + `,` + entryNode + `]`, 1},
		{"entry inside graph", `{"@context":"https://schema.org","@graph":[{"@type":"WebSite"},` + entryNode + `]}`, 1},
		{"manifest and standalone entry", `[` + catalogNode + `,` + entryNode + `]`, 2},

		// Everything below must produce no candidates: an ARD ingest that
		// fires on ordinary web markup would flood the index with junk.
		{"schema.org organization", `{"@context":"https://schema.org","@type":"Organization","name":"Example"}`, 0},
		{"schema.org graph", `{"@graph":[{"@type":"WebSite","url":"https://example.com"},{"@type":"Person","name":"A"}]}`, 0},
		{"entries without specVersion or entry-shaped items", `{"entries":[{"identifier":"urn:air:example.com:agents:a"}]}`, 0},
		{"schema.org identifier", `{"@context":"https://schema.org","@type":"Product","identifier":"sku-123","url":"https://example.com/p"}`, 0},
		{"urn identifier without type", `{"identifier":"urn:air:example.com:a","url":"https://example.com/a"}`, 0},
		{"urn identifier without url or data", `{"identifier":"urn:air:example.com:a","type":"application/json"}`, 0},
		{"specVersion without entries", `{"specVersion":"1.0"}`, 0},
		{"entries not an array", `{"specVersion":"1.0","entries":"nope"}`, 0},
		{"malformed json", `{ not json at all`, 0},
		{"empty", ``, 0},
		{"json null", `null`, 0},
		{"bare string", `"hello"`, 0},
		{"array of scalars", `[1,2,3]`, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := InlineCatalogs([]byte(tt.raw))
			if len(got) != tt.want {
				t.Fatalf("InlineCatalogs() returned %d candidates, want %d: %q", len(got), tt.want, got)
			}
		})
	}
}

// A candidate must be returned verbatim so the entry-level JSON-LD and
// extension terms inside it survive into storage.
func TestInlineCatalogs_ReturnsNodeVerbatim(t *testing.T) {
	const raw = `{"@graph":[{"specVersion":"1.0","@id":"https://example.com/cat","entries":[{"identifier":"urn:air:example.com:agents:a","displayName":"A","type":"t","url":"https://example.com/a","acme:tier":"gold"}]}]}`

	got := InlineCatalogs([]byte(raw))
	if len(got) != 1 {
		t.Fatalf("returned %d candidates, want 1", len(got))
	}
	for _, term := range []string{`"@id"`, `acme:tier`} {
		if !strings.Contains(string(got[0]), term) {
			t.Errorf("candidate lost %s: %s", term, got[0])
		}
	}
	if strings.Contains(string(got[0]), "@graph") {
		t.Errorf("candidate should be the inner node, not the wrapper: %s", got[0])
	}
}

// Deeply nested or self-referential structures must not cause unbounded
// recursion.
func TestInlineCatalogs_BoundsNesting(t *testing.T) {
	raw := strings.Repeat(`{"@graph":[`, 200) + `{"specVersion":"1.0","entries":[]}` + strings.Repeat(`]}`, 200)
	// Must return rather than overflow the stack; the exact count is not the
	// point, only that it terminates.
	_ = InlineCatalogs([]byte(raw))
}

// Standalone in-page entries are wrapped in one synthetic manifest whose
// entries keep their JSON-LD and extension terms, and which verifies like a
// hosted ard.json.
func TestInlineCatalogs_WrapsStandaloneEntries(t *testing.T) {
	const raw = `[{"@context":"` + BaseContextIRI + `","identifier":"urn:air:example.com:server/weather","displayName":"W",
		"type":"application/mcp-server-card+json","url":"https://example.com/w.json","representativeQueries":["a","b"],"acme:tier":"gold"},
		{"identifier":"urn:air:example.com:code-review:skill","displayName":"S","type":"application/agent-skills+md",
		"url":"https://example.com/s.md","representativeQueries":["a","b"]}]`

	got := InlineCatalogs([]byte(raw))
	if len(got) != 1 {
		t.Fatalf("returned %d candidates, want 1", len(got))
	}
	for _, term := range []string{`"entries"`, `"@context"`, `acme:tier`, `code-review:skill`} {
		if !strings.Contains(string(got[0]), term) {
			t.Errorf("synthetic manifest lost %s: %s", term, got[0])
		}
	}
	if report := Verify(got[0], "example.com"); report.Verdict != VerdictValid {
		t.Fatalf("synthetic manifest Verdict = %q, want valid; checks: %+v", report.Verdict, report.Checks)
	}
}
