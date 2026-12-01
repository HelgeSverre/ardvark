// Package registry implements a client for the ARD registry API (ARD v0.91
// §5.3): POST /search, the optional GET /agents list, pagination, and
// harvesting a registry's entries and referrals for a bounded number of
// pages.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/helgesverre/ardvark/internal/ard"
)

// DefaultSearchPath is appended to a registry's base URL to form the
// /search endpoint, unless the base URL's path already ends with
// DefaultSearchPath (a trailing slash on the base URL is ignored either
// way), in which case the base URL is used as-is.
const DefaultSearchPath = "/search"

// DefaultListPath is appended to a registry's base URL to form the optional
// GET /agents list endpoint (ARD v0.91 §5.3.4).
const DefaultListPath = "/agents"

// DefaultHarvestQueryText is the query text HarvestAll sends when
// HarvestOptions.QueryText is empty. ARD v0.91 §5.3.2 makes text required
// for Search, and live registries reject an empty string with 400 (or 500),
// so a harvest must send some text. A broad term surfaces as much as the
// registry's relevance cutoff allows.
const DefaultHarvestQueryText = "agent"

// maxListPageSize is the largest pageSize GET /agents accepts (§5.3.4).
const maxListPageSize = 100

// SearchRequest.Federation values.
const (
	// FederationNone asks the registry not to federate the query.
	FederationNone = "none"
	// FederationReferrals asks the registry to answer from its own index but
	// to include referrals to other registries it knows about. Federation is
	// optional in the spec: a registry may answer 501 Not Implemented, which
	// HarvestAll handles by retrying without it.
	FederationReferrals = "referrals"
)

// maxResponseBytes bounds how much of a /search response body is read,
// guarding against a misbehaving or malicious registry streaming an
// unbounded response.
const maxResponseBytes = 10 << 20

// Client queries an ARD registry's POST /search endpoint.
type Client struct {
	baseURL    string
	httpClient *http.Client
	// endpoint reports that baseURL is already the complete search
	// endpoint, so searchURL must not append DefaultSearchPath.
	endpoint bool
}

// New returns a Client for the registry at baseURL (e.g.
// "https://registry.example.com"). If httpClient is nil, http.DefaultClient
// is used.
func New(baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{baseURL: baseURL, httpClient: httpClient}
}

// NewSearchEndpoint returns a Client for a registry whose complete search
// endpoint is searchURL, used as-is. ARD v0.91 §5.3: the url of a
// RegistryReferral in a search response is the referred registry's search
// endpoint, and a client MUST NOT append /search to it. If httpClient is
// nil, http.DefaultClient is used.
func NewSearchEndpoint(searchURL string, httpClient *http.Client) *Client {
	c := New(searchURL, httpClient)
	c.endpoint = true
	return c
}

// QueryFilter narrows a registry search. All fields are optional.
type QueryFilter struct {
	Type string   `json:"type,omitempty"`
	Tags []string `json:"tags,omitempty"`
}

// Query is the "query" object of a /search request body.
type Query struct {
	Text   string       `json:"text"`
	Filter *QueryFilter `json:"filter,omitempty"`
}

// SearchRequest is the body of a POST /search request.
type SearchRequest struct {
	Query      Query  `json:"query"`
	Federation string `json:"federation"`
	PageSize   int    `json:"pageSize,omitempty"`
	PageToken  string `json:"pageToken,omitempty"`
}

// Result is a single search hit: a projection of a catalog entry, plus the
// registry's relevance score and source attribution.
//
// A projection is not a complete ARD entry — a registry may legitimately omit
// terms such as representativeQueries — so a Result must never be validated
// as though it were one. Score is relevance, not trust or safety.
type Result struct {
	ard.Entry
	Score  float64 `json:"score,omitempty"`
	Source string  `json:"source,omitempty"`
}

// UnmarshalJSON decodes the projection's entry terms (retaining unknown and
// namespaced ones in Entry.Raw) alongside the registry's own score/source.
//
// This is required, not incidental: embedding ard.Entry promotes its
// UnmarshalJSON to Result, and without this override that inherited method
// would decode only the entry fields and silently leave score and source at
// their zero values.
func (r *Result) UnmarshalJSON(data []byte) error {
	if err := r.Entry.UnmarshalJSON(data); err != nil {
		return err
	}
	var meta struct {
		Score  float64 `json:"score"`
		Source string  `json:"source"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return err
	}
	r.Score, r.Source = meta.Score, meta.Source
	return nil
}

// SearchResponse is the body of a POST /search response.
type SearchResponse struct {
	Results   []Result    `json:"results"`
	Referrals []ard.Entry `json:"referrals"`
	PageToken string      `json:"pageToken"`
}

// StatusError is returned when the registry responds with a non-200 status.
// The status code is preserved so callers can distinguish, e.g., a 501 Not
// Implemented federation request from a transient 5xx.
type StatusError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("registry: search: unexpected status %s", e.Status)
}

// Transient classifies retryable registry responses for the crawler's shared
// retry policy. A 501 is a permanent "feature unsupported" response handled
// separately by IsNotImplemented.
func (e *StatusError) Transient() bool {
	return e.StatusCode == http.StatusTooManyRequests ||
		(e.StatusCode >= 500 && e.StatusCode <= 599 && e.StatusCode != http.StatusNotImplemented)
}

// IsNotImplemented reports whether err is a StatusError for HTTP 501 (Not
// Implemented) — the status a registry returns when it does not support a
// requested feature, e.g. federation.
func IsNotImplemented(err error) bool {
	var serr *StatusError
	if !errors.As(err, &serr) {
		return false
	}
	return serr.StatusCode == http.StatusNotImplemented
}

// Search issues a single POST /search request and decodes the response.
func (c *Client) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if req.Federation == "" {
		req.Federation = FederationNone
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("registry: search: encoding request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.searchURL(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("registry: search: building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("registry: search: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("registry: search: reading response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       string(respBody),
		}
	}

	var out SearchResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("registry: search: decoding response: %w", err)
	}
	return &out, nil
}

// searchURL returns the resolved /search endpoint URL. A client built with
// NewSearchEndpoint uses its URL unchanged. Otherwise the base URL has a
// trailing slash trimmed and DefaultSearchPath appended, unless its path
// already ends with it.
func (c *Client) searchURL() string {
	if c.endpoint {
		return c.baseURL
	}
	base := strings.TrimSuffix(c.baseURL, "/")
	if strings.HasSuffix(base, DefaultSearchPath) {
		return base
	}
	return base + DefaultSearchPath
}

// ListResponse is the body of a GET /agents response (ARD v0.91 §5.3.4).
// Items are result entries: only identifier is guaranteed.
type ListResponse struct {
	Items     []Result `json:"items"`
	Total     int      `json:"total,omitempty"`
	PageToken string   `json:"pageToken,omitempty"`
}

// listURL returns the GET /agents URL for the registry, or "" when it
// cannot be derived. The list endpoint sits next to /search under the base
// URL, so a URL whose path ends in DefaultSearchPath (a referral endpoint,
// or an entry url that already names the search endpoint) has that suffix
// replaced. A referral endpoint with any other path gives no base URL.
func (c *Client) listURL() string {
	base := strings.TrimSuffix(c.baseURL, "/")
	if strings.HasSuffix(base, DefaultSearchPath) {
		return strings.TrimSuffix(base, DefaultSearchPath) + DefaultListPath
	}
	if c.endpoint {
		return ""
	}
	return base + DefaultListPath
}

// List issues a single GET /agents request. The endpoint is optional in the
// spec; a registry without it answers 404, 405, or 501, which List returns
// as a *StatusError (see IsListUnsupported).
func (c *Client) List(ctx context.Context, pageSize int, pageToken string) (*ListResponse, error) {
	u := c.listURL()
	if u == "" {
		return nil, &StatusError{StatusCode: http.StatusNotImplemented, Status: "list endpoint unknown for this search endpoint"}
	}
	q := url.Values{}
	if pageSize > 0 {
		q.Set("pageSize", strconv.Itoa(min(pageSize, maxListPageSize)))
	}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("registry: list: building request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("registry: list: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("registry: list: reading response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(respBody)}
	}

	var out ListResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("registry: list: decoding response: %w", err)
	}
	return &out, nil
}

// IsListUnsupported reports whether err means the registry does not offer
// GET /agents: HTTP 404, 405, or 501.
func IsListUnsupported(err error) bool {
	var serr *StatusError
	if !errors.As(err, &serr) {
		return false
	}
	switch serr.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	}
	return false
}

// HarvestOptions configures a HarvestAll run.
type HarvestOptions struct {
	// PageLimit bounds the number of pages fetched from each of GET /agents
	// and POST /search. Zero or negative means unlimited (paginate until
	// the registry stops returning a pageToken).
	PageLimit int
	// PageSize is the requested page size per /search call. Zero leaves
	// it unset, letting the registry choose its default.
	PageSize int
	// QueryText is the query text used for harvesting. Search is
	// relevance-ranked, so broad text surfaces as much as the registry
	// chooses to return — it is not a guarantee of a complete index export.
	// Empty means DefaultHarvestQueryText.
	QueryText string
	// Federation selects the federation mode requested per page. Empty
	// means FederationNone. Set FederationReferrals only when the caller
	// actually intends to follow HarvestResult.Referrals — asking a
	// registry to federate and then discarding the answer is wasted work
	// on both sides.
	Federation string
}

// HarvestResult accumulates everything collected across a HarvestAll run.
type HarvestResult struct {
	// Results holds list items and search results, de-duplicated by
	// identifier (first occurrence kept; list items come first).
	Results   []Result
	Referrals []ard.Entry
	// ListPages and Pages count the GET /agents and POST /search pages
	// fetched.
	ListPages int
	Pages     int
	// SearchErr is set when GET /agents produced results but POST /search
	// then failed. HarvestAll keeps the list results and returns no error
	// in that case; the caller decides whether to log SearchErr.
	SearchErr error
}

// HarvestAll collects a registry's entries and referrals.
//
// It first pages GET /agents (ARD v0.91 §5.3.4), the deterministic browse
// endpoint, when the registry offers it; a 404, 405, or 501 means it does
// not, and HarvestAll moves on. It then pages POST /search with
// opts.QueryText (DefaultHarvestQueryText when empty, since §5.3.2 requires
// text). Search is relevance-ranked, so it is a sample rather than a dump,
// but it is the only source of referrals. Results from both are
// de-duplicated by identifier.
//
// When opts.Federation requests referrals and the registry answers 501 Not
// Implemented, the search is retried once without federation: federation is
// optional in the spec, and losing every result over an unsupported optional
// feature would be worse than losing only the referrals.
//
// If the list produced results and the search then fails, HarvestAll
// returns the list results with SearchErr set and a nil error. Any other
// failure is returned as an error, along with whatever was collected.
func (c *Client) HarvestAll(ctx context.Context, opts HarvestOptions) (*HarvestResult, error) {
	out := &HarvestResult{}
	seen := map[string]bool{}
	add := func(results []Result) {
		for _, r := range results {
			if r.Identifier != "" {
				if seen[r.Identifier] {
					continue
				}
				seen[r.Identifier] = true
			}
			out.Results = append(out.Results, r)
		}
	}

	listToken := ""
	for opts.PageLimit <= 0 || out.ListPages < opts.PageLimit {
		resp, err := c.List(ctx, maxListPageSize, listToken)
		if err != nil {
			if IsListUnsupported(err) && out.ListPages == 0 {
				break
			}
			return out, fmt.Errorf("registry: harvest: list page %d: %w", out.ListPages+1, err)
		}
		add(resp.Items)
		out.ListPages++
		if resp.PageToken == "" || resp.PageToken == listToken {
			break
		}
		listToken = resp.PageToken
	}

	text := opts.QueryText
	if text == "" {
		text = DefaultHarvestQueryText
	}
	federation := opts.Federation
	if federation == "" {
		federation = FederationNone
	}

	pageToken := ""
	for {
		if opts.PageLimit > 0 && out.Pages >= opts.PageLimit {
			break
		}

		req := SearchRequest{
			Query:      Query{Text: text},
			Federation: federation,
			PageSize:   opts.PageSize,
			PageToken:  pageToken,
		}

		resp, err := c.Search(ctx, req)
		if err != nil && IsNotImplemented(err) && federation != FederationNone {
			// Distinguish "federation unsupported" from "/search
			// unsupported": only the retry can tell us which 501 this was.
			federation = FederationNone
			req.Federation = federation
			resp, err = c.Search(ctx, req)
		}
		if err != nil {
			err = fmt.Errorf("registry: harvest: page %d: %w", out.Pages+1, err)
			if len(out.Results) > 0 && out.ListPages > 0 {
				out.SearchErr = err
				return out, nil
			}
			return out, err
		}

		add(resp.Results)
		out.Referrals = append(out.Referrals, resp.Referrals...)
		out.Pages++

		if resp.PageToken == "" {
			break
		}
		if resp.PageToken == pageToken {
			// Guard against a misbehaving registry that echoes the same
			// token forever; treat it as exhausted rather than looping.
			break
		}
		pageToken = resp.PageToken
	}

	return out, nil
}
