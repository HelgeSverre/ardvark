// Package ard defines Go types for Agentic Resource Discovery (ARD) v0.91
// manifests and entries, plus URN parsing for the
// urn:air:<publisher>:<name>[:<kind>] grammar (ARD Appendix C).
package ard

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/net/idna"
)

// Catalog is a manifest of entries: the document served at
// /.well-known/ard.json (ArdManifest) or the predecessor
// /.well-known/ai-catalog.json. ARD v0.91 requires only Entries; SpecVersion
// and Host are transport-defined members that ARD ignores. They are decoded
// so that legacy catalogs keep their stored metadata.
type Catalog struct {
	SpecVersion string   `json:"specVersion"`
	Host        HostInfo `json:"host"`
	Entries     []Entry  `json:"entries"`
}

// HostInfo describes the publisher of the catalog.
type HostInfo struct {
	DisplayName      string         `json:"displayName"`
	Identifier       string         `json:"identifier,omitempty"`
	DocumentationURL string         `json:"documentationUrl,omitempty"`
	LogoURL          string         `json:"logoUrl,omitempty"`
	TrustManifest    *TrustManifest `json:"trustManifest,omitempty"`
}

// Entry is a single agentic resource entry in a catalog.
type Entry struct {
	Identifier            string          `json:"identifier"`
	DisplayName           string          `json:"displayName"`
	Type                  string          `json:"type"`
	URL                   string          `json:"url,omitempty"`
	Data                  json.RawMessage `json:"data,omitempty"`
	Description           string          `json:"description,omitempty"`
	Tags                  []string        `json:"tags,omitempty"`
	Capabilities          []string        `json:"capabilities,omitempty"`
	RepresentativeQueries []string        `json:"representativeQueries,omitempty"`
	Version               string          `json:"version,omitempty"`
	UpdatedAt             string          `json:"updatedAt,omitempty"`
	Metadata              map[string]any  `json:"metadata,omitempty"`
	TrustManifest         *TrustManifest  `json:"trustManifest,omitempty"`

	// Raw is the entry's original JSON, captured verbatim when it was
	// decoded. An ARD entry is a JSON-LD node: it may carry @context, @id,
	// and terms from namespaces this struct knows nothing about. Decoding
	// into fixed fields must not be where that data is lost, because Raw is
	// what gets persisted and exported — re-marshaling the struct would
	// quietly drop every term ardvark does not model.
	//
	// It is capture-only ("-"): it never round-trips back out as a property.
	// It is empty for entries built in code rather than decoded from JSON.
	Raw json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes an entry's known fields while retaining the original
// document bytes in Raw.
//
// Note for embedders: a type embedding Entry inherits this method, which
// would then decode only Entry's own fields. Such a type must define its own
// UnmarshalJSON (see registry.Result).
func (e *Entry) UnmarshalJSON(data []byte) error {
	// entryFields drops the method set, so unmarshaling into it does not
	// recurse back into this function.
	type entryFields Entry
	//
	// On a JSON type mismatch, encoding/json still decodes the other fields
	// and returns *json.UnmarshalTypeError. Keep that partial result, as
	// plain encoding/json does, so a caller that tolerates type errors (see
	// verify) still sees the identifier and other fields. Return the error
	// either way.
	var fields entryFields
	err := json.Unmarshal(data, &fields)
	var typeErr *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &typeErr) {
		return err
	}
	*e = Entry(fields)
	e.Raw = append(json.RawMessage(nil), data...)
	return err
}

// TrustManifest carries verbatim trust/attestation data for a host or entry.
// Cryptographic verification is out of scope for v1; data is stored as-is.
type TrustManifest struct {
	Identity     TrustIdentity    `json:"identity"`
	IdentityType string           `json:"identityType,omitempty"`
	TrustSchema  *TrustSchema     `json:"trustSchema,omitempty"`
	Attestations []Attestation    `json:"attestations,omitempty"`
	Provenance   []ProvenanceLink `json:"provenance,omitempty"`
	Signature    string           `json:"signature,omitempty"`
}

// TrustIdentity holds trustManifest.identity as the raw JSON value. The
// schema requires a string, but published manifests also use objects. A
// plain string field would make decoding the whole Catalog fail on those,
// which would skip every semantic check and lose the value on storage.
type TrustIdentity struct {
	raw json.RawMessage
}

// NewTrustIdentity returns a TrustIdentity holding the string s.
func NewTrustIdentity(s string) TrustIdentity {
	b, _ := json.Marshal(s)
	return TrustIdentity{raw: b}
}

// String returns the identity and true when it is a JSON string. It
// returns "" and false when the identity is absent, null, or another JSON
// type.
func (t TrustIdentity) String() (string, bool) {
	var s string
	if len(t.raw) == 0 || json.Unmarshal(t.raw, &s) != nil {
		return "", false
	}
	return s, true
}

// Present reports whether the identity has a value: a non-blank string,
// or any JSON value other than null.
func (t TrustIdentity) Present() bool {
	if s, ok := t.String(); ok {
		return strings.TrimSpace(s) != ""
	}
	return len(t.raw) > 0 && string(t.raw) != "null"
}

// Raw returns the identity's JSON text, or "" when it is absent.
func (t TrustIdentity) Raw() string { return string(t.raw) }

// UnmarshalJSON stores any JSON value verbatim.
func (t *TrustIdentity) UnmarshalJSON(b []byte) error {
	t.raw = append(t.raw[:0], b...)
	return nil
}

// MarshalJSON writes the stored value verbatim, or "" when it is absent.
func (t TrustIdentity) MarshalJSON() ([]byte, error) {
	if len(t.raw) == 0 {
		return []byte(`""`), nil
	}
	return t.raw, nil
}

// TrustSchema describes the trust framework applied to the artifact.
type TrustSchema struct {
	Identifier          string   `json:"identifier"`
	Version             string   `json:"version"`
	GovernanceURI       string   `json:"governanceUri,omitempty"`
	VerificationMethods []string `json:"verificationMethods,omitempty"`
}

// Attestation is a single verifiable claim (SOC 2 audit, compliance
// statement, HIPAA check, etc.) referenced by a trust manifest.
type Attestation struct {
	Type      string `json:"type"`
	URI       string `json:"uri"`
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest,omitempty"`
}

// ProvenanceLink is a single lineage entry in a trust manifest's provenance
// trail.
type ProvenanceLink struct {
	Relation     string `json:"relation"`
	SourceID     string `json:"sourceId"`
	SourceDigest string `json:"sourceDigest,omitempty"`
}

// URN represents a parsed ARD identifier:
// urn:<nid>:<publisher>:<name>[:<kind>], where nid is "air" or the legacy
// "ai". <name> has publisher-defined structure and may contain "/" or ".";
// <kind> is an optional single component. Neither contains a colon.
type URN struct {
	NID       string // "air" or "ai" (lowercased)
	Publisher string // lowercased, ASCII/punycode form
	Name      string
	Kind      string // "" when the identifier has no kind component
}

// urnNIDs are the accepted namespace identifiers. "air" is the identifier in
// the ARD spec; "ai" appears on catalogs already published in the wild
// (e.g. unlimit.website), so we accept both.
var urnNIDs = []string{"air", "ai"}

// ParseURN parses an ARD identifier of the grammar
// urn:<nid>:<publisher>:<name>[:<kind>] (ARD v0.91 Appendix C, which adopts
// AI Catalog's urn:air grammar). nid is "air" or the legacy "ai", and the
// "urn:<nid>:" prefix is matched case-insensitively. publisher is a FQDN:
// everything between "urn:<nid>:" and the next colon. After the publisher
// come one or two components, each drawn from the characters RFC 8141
// permits in a namespace-specific string (unreserved, sub-delims, "@", "/",
// and %HH percent-encodings). An identifier with more than three components
// after "urn:<nid>:" is invalid.
//
// ParseURN normalizes the returned Publisher (lowercase, then IDNA A-label
// form) because it is compared against hosts. Identifier comparison itself
// is exact and case-sensitive (Appendix C); callers that compare
// identifiers use the raw string, not the parsed URN.
func ParseURN(s string) (URN, error) {
	lower := strings.ToLower(s)
	nid := ""
	rest := ""
	for _, candidate := range urnNIDs {
		prefix := "urn:" + candidate + ":"
		if strings.HasPrefix(lower, prefix) {
			nid = candidate
			rest = s[len(prefix):]
			break
		}
	}
	if nid == "" {
		return URN{}, fmt.Errorf("ard: invalid urn %q: must start with \"urn:air:\" or \"urn:ai:\"", s)
	}
	if rest == "" {
		return URN{}, fmt.Errorf("ard: invalid urn %q: missing publisher and name", s)
	}

	segments := strings.Split(rest, ":")
	for _, seg := range segments {
		if seg == "" {
			return URN{}, fmt.Errorf("ard: invalid urn %q: empty component not allowed", s)
		}
	}
	switch {
	case len(segments) < 2:
		return URN{}, fmt.Errorf("ard: invalid urn %q: requires a publisher and a name", s)
	case len(segments) > 3:
		return URN{}, fmt.Errorf("ard: invalid urn %q: has %d components after \"urn:%s:\"; the grammar is <publisher>:<name>[:<kind>] (move namespaces into the name, e.g. \"finance/trader\")", s, len(segments), nid)
	}
	for _, seg := range segments[1:] {
		if err := validateURNComponent(seg); err != nil {
			return URN{}, fmt.Errorf("ard: invalid urn %q: %w", s, err)
		}
	}

	// DNS names are case-insensitive, so normalize rather than reject — a
	// capitalized domain must not force the catalog to "invalid".
	publisher := strings.ToLower(segments[0])

	// IDN publishers may be published in Unicode (U-label) form (e.g.
	// "café.example"). Normalize to ASCII/punycode (A-label) so publisher
	// comparisons (schema validation, publisher_matches) are consistent
	// regardless of which form a catalog uses. A publisher that fails IDNA
	// conversion (not a valid IDN) is left as-is; validatePublisher below
	// still catches the obviously-broken cases.
	if asciiPublisher, err := idna.ToASCII(publisher); err == nil {
		publisher = asciiPublisher
	}
	if err := validatePublisher(publisher); err != nil {
		return URN{}, fmt.Errorf("ard: invalid urn %q: %w", s, err)
	}

	u := URN{NID: nid, Publisher: publisher, Name: segments[1]}
	if len(segments) == 3 {
		u.Kind = segments[2]
	}
	return u, nil
}

// validateURNComponent checks that a <name> or <kind> component uses only
// the characters the ARD schema's identifier pattern allows: RFC 3986
// unreserved and sub-delims characters, "@", "/", and %HH percent-encodings.
func validateURNComponent(c string) error {
	for i := 0; i < len(c); i++ {
		b := c[i]
		switch {
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		case strings.IndexByte("-._~!$&'()*+,;=@/", b) >= 0:
		case b == '%':
			if i+2 >= len(c) || !isHex(c[i+1]) || !isHex(c[i+2]) {
				return fmt.Errorf("component %q has a malformed percent-encoding", c)
			}
			i += 2
		default:
			return fmt.Errorf("component %q contains %q, which is not allowed in a URN", c, string(b))
		}
	}
	return nil
}

func isHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// normalizeIdentifierPublisherASCII rewrites just the publisher segment of a
// raw identifier string to its ASCII/punycode form, leaving everything else
// (including the original "urn:AIR:"-style prefix casing, and any malformed
// structure) untouched. Unlike ParseURN it doesn't validate or fully parse
// the identifier — it's a best-effort surface-level transform used to make
// Unicode (U-label) IDN publishers pass the vendored JSON Schema's
// ASCII-only identifier pattern before validation, so a catalog isn't
// wrongly marked invalid purely because its publisher domain is IDN. If s
// doesn't look like a recognized ARD URN, or the publisher segment doesn't
// convert cleanly, s is returned unchanged and schema validation reports
// whatever it would have reported anyway.
func normalizeIdentifierPublisherASCII(s string) string {
	lower := strings.ToLower(s)
	for _, candidate := range urnNIDs {
		prefix := "urn:" + candidate + ":"
		if !strings.HasPrefix(lower, prefix) {
			continue
		}
		rest := s[len(prefix):]
		publisher, remainder := rest, ""
		if i := strings.Index(rest, ":"); i >= 0 {
			publisher, remainder = rest[:i], rest[i:]
		}
		if publisher == "" {
			return s
		}
		ascii, err := idna.ToASCII(strings.ToLower(publisher))
		if err != nil || ascii == publisher {
			return s
		}
		return s[:len(prefix)] + ascii + remainder
	}
	return s
}

// validatePublisher does a light sanity check that publisher looks like an
// FQDN: at least one dot, no whitespace. Case is normalized by the caller.
func validatePublisher(publisher string) error {
	if !strings.Contains(publisher, ".") {
		return fmt.Errorf("publisher %q must be a fully-qualified domain name", publisher)
	}
	if strings.ContainsAny(publisher, " \t\n") {
		return fmt.Errorf("publisher %q must not contain whitespace", publisher)
	}
	return nil
}
