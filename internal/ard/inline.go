package ard

import (
	"encoding/json"
	"strings"
)

// maxInlineNestingDepth bounds how deep InlineCatalogs will descend through
// @graph wrappers and arrays. JSON-LD nests legitimately, but only shallowly;
// a deeper structure is malformed or hostile, and either way is not worth
// unbounded stack.
const maxInlineNestingDepth = 16

// BaseContextIRI is the ARD base context (ARD v0.91 §4.1). An entry that
// may be read by generic JSON-LD tooling, such as in-page markup, SHOULD
// carry it in its @context.
const BaseContextIRI = "https://agenticresourcediscovery.org/context/v1"

// InlineCatalogs extracts ARD manifests and entries embedded in one
// <script type="application/ld+json"> block.
//
// A block may hold a single node, an array of nodes, or a node wrapping an
// @graph array, and those forms nest. Two node shapes are recognized:
//
//   - A manifest: a node with an entries array that also has a specVersion
//     string (the predecessor catalog shape), the ARD base context in its
//     @context, or at least one item that is itself an entry node. Each
//     manifest is returned as its own candidate.
//   - An entry (ARD v0.91 §5.1 in-page markup): a node whose identifier is
//     a urn:air: or urn:ai: string, with a type string and a url or data
//     member — or any node with an identifier that carries the ARD base
//     context. All standalone entries in the block are returned together
//     as one synthetic manifest, {"entries": [...]}, so the rest of the
//     pipeline handles them exactly like a hosted ard.json.
//
// Each node is kept verbatim so its @context, @id, and namespaced extension
// terms survive into storage.
//
// Recognition is deliberately narrow. Most JSON-LD on the web is Schema.org
// markup (Organization, WebSite, BreadcrumbList), and Schema.org also has an
// "identifier" property, so treating "is JSON-LD" or "has an identifier" as
// "is ARD" would fill the index with pages that never published an entry.
//
// Malformed JSON yields no candidates rather than an error: a broken script
// block on an otherwise fine page is not a crawl failure.
func InlineCatalogs(raw []byte) []json.RawMessage {
	var node any
	if err := json.Unmarshal(raw, &node); err != nil {
		return nil
	}
	var manifests []json.RawMessage
	var entries []any
	collectInline(node, 0, &manifests, &entries)
	if len(entries) > 0 {
		if encoded, err := json.Marshal(map[string]any{"entries": entries}); err == nil {
			manifests = append(manifests, encoded)
		}
	}
	return manifests
}

// collectInline walks a decoded JSON-LD value, appending every manifest node
// to manifests and every standalone entry node to entries.
func collectInline(node any, depth int, manifests *[]json.RawMessage, entries *[]any) {
	if depth > maxInlineNestingDepth {
		return
	}

	switch v := node.(type) {
	case []any:
		for _, item := range v {
			collectInline(item, depth+1, manifests, entries)
		}
	case map[string]any:
		if isManifestNode(v) {
			// Re-marshal rather than slicing the original bytes: the decoded
			// map is the only handle we have on this node's extent, and JSON
			// object key order is not semantically meaningful.
			if encoded, err := json.Marshal(v); err == nil {
				*manifests = append(*manifests, encoded)
			}
			return
		}
		if isEntryNode(v) {
			*entries = append(*entries, v)
			return
		}
		if graph, ok := v["@graph"]; ok {
			collectInline(graph, depth+1, manifests, entries)
		}
	}
}

// isManifestNode reports whether a decoded JSON-LD node is an ARD manifest:
// an entries array plus a specVersion string, the ARD base context, or at
// least one entry-shaped item.
func isManifestNode(node map[string]any) bool {
	items, ok := node["entries"].([]any)
	if !ok {
		return false
	}
	if _, ok := node["specVersion"].(string); ok {
		return true
	}
	if hasBaseContext(node) {
		return true
	}
	for _, item := range items {
		if m, ok := item.(map[string]any); ok && isEntryNode(m) {
			return true
		}
	}
	return false
}

// isEntryNode reports whether a decoded JSON-LD node is an ARD entry: a
// urn:air: or urn:ai: identifier with a type and a url or data member, or
// any identifier on a node that carries the ARD base context.
func isEntryNode(node map[string]any) bool {
	id, ok := node["identifier"].(string)
	if !ok || id == "" {
		return false
	}
	if hasBaseContext(node) {
		return true
	}
	lower := strings.ToLower(id)
	if !strings.HasPrefix(lower, "urn:air:") && !strings.HasPrefix(lower, "urn:ai:") {
		return false
	}
	if _, ok := node["type"].(string); !ok {
		return false
	}
	_, hasURL := node["url"]
	_, hasData := node["data"]
	return hasURL || hasData
}

// hasBaseContext reports whether a node's @context is the ARD base context
// IRI, or an array that contains it.
func hasBaseContext(node map[string]any) bool {
	switch c := node["@context"].(type) {
	case string:
		return c == BaseContextIRI
	case []any:
		for _, item := range c {
			if s, ok := item.(string); ok && s == BaseContextIRI {
				return true
			}
		}
	}
	return false
}
