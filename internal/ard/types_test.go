package ard

import (
	"testing"
)

func TestNormalizeIdentifierPublisherASCII(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "unicode publisher normalized to punycode, rest untouched",
			input: "urn:air:café.example:agents:a",
			want:  "urn:air:xn--caf-dma.example:agents:a",
		},
		{
			name:  "already-ASCII publisher left unchanged",
			input: "urn:air:example.com:agents:a",
			want:  "urn:air:example.com:agents:a",
		},
		{
			name:  "ai NID prefix is also handled",
			input: "urn:ai:café.example:agents:a",
			want:  "urn:ai:xn--caf-dma.example:agents:a",
		},
		{
			name:  "unrecognized prefix returned unchanged",
			input: "not-a-urn",
			want:  "not-a-urn",
		},
		{
			name:  "original prefix casing is preserved",
			input: "URN:AIR:café.example:agents:a",
			want:  "URN:AIR:xn--caf-dma.example:agents:a",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeIdentifierPublisherASCII(tt.input); got != tt.want {
				t.Fatalf("normalizeIdentifierPublisherASCII(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseURN(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    URN
		wantErr bool
	}{
		// ARD v0.91 Appendix C examples.
		{
			name:  "name only",
			input: "urn:air:example.com:weather-server",
			want:  URN{NID: "air", Publisher: "example.com", Name: "weather-server"},
		},
		{
			name:  "name with slash structure",
			input: "urn:air:example.com:engineering/code-review",
			want:  URN{NID: "air", Publisher: "example.com", Name: "engineering/code-review"},
		},
		{
			name:  "name and kind",
			input: "urn:air:example.com:engineering/code-review:skill",
			want:  URN{NID: "air", Publisher: "example.com", Name: "engineering/code-review", Kind: "skill"},
		},
		{
			name:  "former namespace form reads as name and kind",
			input: "urn:air:acme.com:finance:trader",
			want:  URN{NID: "air", Publisher: "acme.com", Name: "finance", Kind: "trader"},
		},
		{
			name:  "deep slash name",
			input: "urn:air:example.com:finance/trading/trader",
			want:  URN{NID: "air", Publisher: "example.com", Name: "finance/trading/trader"},
		},
		{
			name:  "RFC 8141 characters and percent-encoding",
			input: "urn:air:example.com:a.b~c!$&'()*+,;=@d%2F",
			want:  URN{NID: "air", Publisher: "example.com", Name: "a.b~c!$&'()*+,;=@d%2F"},
		},
		{
			name:    "more than three components",
			input:   "urn:air:example.com:tools:search:web-search",
			wantErr: true,
		},
		{
			name:    "character outside RFC 8141 set",
			input:   "urn:air:example.com:my agent",
			wantErr: true,
		},
		{
			name:    "malformed percent-encoding",
			input:   "urn:air:example.com:a%2",
			wantErr: true,
		},
		// Leniencies and normalization.
		{
			name:  "ai NID (seen in the wild)",
			input: "urn:ai:unlimit.website:tool:pagenode-cms",
			want:  URN{NID: "ai", Publisher: "unlimit.website", Name: "tool", Kind: "pagenode-cms"},
		},
		{
			name:  "uppercase urn scheme and NID (RFC 8141 case-insensitive)",
			input: "URN:AIR:example.com:my-agent",
			want:  URN{NID: "air", Publisher: "example.com", Name: "my-agent"},
		},
		{
			name:  "uppercase publisher is normalized, name case kept",
			input: "urn:air:Example.com:Agents:Name",
			want:  URN{NID: "air", Publisher: "example.com", Name: "Agents", Kind: "Name"},
		},
		{
			name:  "IDN publisher in Unicode (U-label) form is punycode-normalized",
			input: "urn:air:café.example:a",
			want:  URN{NID: "air", Publisher: "xn--caf-dma.example", Name: "a"},
		},
		{
			name:  "IDN publisher already in punycode (A-label) form is left as-is",
			input: "urn:air:xn--caf-dma.example:a",
			want:  URN{NID: "air", Publisher: "xn--caf-dma.example", Name: "a"},
		},
		// Structural errors.
		{name: "bad prefix", input: "urn:foo:example.com:name", wantErr: true},
		{name: "missing urn scheme entirely", input: "example.com:name", wantErr: true},
		{name: "empty component", input: "urn:air:example.com::name", wantErr: true},
		{name: "trailing colon (empty kind)", input: "urn:air:example.com:name:", wantErr: true},
		{name: "publisher without dot", input: "urn:air:localhost:name", wantErr: true},
		{name: "missing name (publisher only)", input: "urn:air:example.com", wantErr: true},
		{name: "empty string after prefix", input: "urn:air:", wantErr: true},
		{name: "completely empty", input: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseURN(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseURN(%q) expected error, got nil (result: %+v)", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURN(%q) unexpected error: %v", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("ParseURN(%q) = %+v, want %+v", tt.input, got, tt.want)
			}
		})
	}
}
