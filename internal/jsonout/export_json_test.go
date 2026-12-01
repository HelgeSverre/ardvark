package jsonout

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

// nastyStrings covers every branch of appendJSONString: quotes, backslashes,
// control characters, HTML-unsafe runes, U+2028/U+2029, invalid UTF-8,
// multi-byte runes, and empties.
var nastyStrings = []string{
	"",
	"plain ascii",
	`quote " backslash \ done`,
	"newline\n tab\t carriage\r",
	"\x00\x01\x1f control chars",
	"html <script>&amp;</script> unsafe",
	"line sep ators",
	"invalid utf8: \xff\xfe raw bytes",
	"truncated rune: \xe2\x82",
	"emoji 🎉 and åccénts and 日本語",
	strings.Repeat("long ", 1000) + "<end>",
	"� already a replacement char",
}

func TestAppendJSONString_MatchesEncodingJSON(t *testing.T) {
	check := func(t *testing.T, s string) {
		t.Helper()
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", s, err)
		}
		got := appendJSONString(nil, s)
		if utf8.ValidString(s) {
			if string(got) != string(want) {
				t.Errorf("appendJSONString(%q)\n got %s\nwant %s", s, got, want)
			}
			return
		}
		// encoding/json writes invalid UTF-8 as "\ufffd" up to Go 1.26 and
		// as a raw U+FFFD from Go 1.27. Both decode to the same string, so
		// compare the decoded values for invalid input.
		var gotS, wantS string
		if err := json.Unmarshal(got, &gotS); err != nil {
			t.Fatalf("appendJSONString(%q) produced invalid JSON %s: %v", s, got, err)
		}
		if err := json.Unmarshal(want, &wantS); err != nil {
			t.Fatalf("json.Unmarshal(%s): %v", want, err)
		}
		if gotS != wantS {
			t.Errorf("appendJSONString(%q) decodes to %q, want %q", s, gotS, wantS)
		}
	}

	for _, s := range nastyStrings {
		check(t, s)
	}

	// Deterministic random byte strings sweep the branch combinations the
	// fixed cases might miss (including random invalid UTF-8).
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 500; i++ {
		n := rng.Intn(64)
		b := make([]byte, n)
		rng.Read(b)
		check(t, string(b))
	}
}

func TestAppendRowJSON_MatchesEncodingJSON(t *testing.T) {
	rows := []ExportRow{
		{},
		{
			Host:                  "höst-<1>.example",
			CatalogSourceURL:      "https://example.com/?a=1&b=2",
			VerificationStatus:    "valid",
			URN:                   `urn:air:example.com:tool:with"quote`,
			URNPublisher:          "example.com",
			DisplayName:           "Line Separated",
			MediaType:             "application/json",
			RefURL:                "https://example.com/x.json",
			Description:           "desc with \n newline and invalid \xff utf8",
			Version:               "1.0.0",
			Source:                "catalog",
			Tags:                  `["a","b"]`,
			RepresentativeQueries: `["what is <this>?"]`,
		},
	}
	for i, r := range rows {
		want, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		// Go 1.27 encoding/json writes invalid UTF-8 as a raw U+FFFD instead
		// of "\ufffd". These rows contain no literal U+FFFD, so mapping it
		// back gives the Go 1.26 form that appendRowJSON produces.
		wantS := strings.ReplaceAll(string(want), "\uFFFD", `\ufffd`)
		got := appendRowJSON(nil, &r)
		if string(got) != wantS+"\n" {
			t.Errorf("row %d:\n got %s\nwant %s\\n", i, got, wantS)
		}
	}
}
