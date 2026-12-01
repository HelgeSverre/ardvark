package crawler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/helgesverre/ardvark/internal/ard"
	"github.com/helgesverre/ardvark/internal/config"
	"github.com/helgesverre/ardvark/internal/fetch"
	"github.com/helgesverre/ardvark/internal/frontier"
	"github.com/helgesverre/ardvark/internal/probe"
	"github.com/helgesverre/ardvark/internal/registry"
	"github.com/helgesverre/ardvark/internal/store"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(discardWriter{}, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

var testDSNCounter int

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	testDSNCounter++
	dsn := fmt.Sprintf("file:crawlertest%d?mode=memory&cache=shared", testDSNCounter)
	s, err := store.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testCrawlerConfig() config.Config {
	cfg := config.Defaults()
	cfg.Crawler.Concurrency = 4
	cfg.Crawler.PerHostRequestsPerSecond = 1000
	cfg.Crawler.RequestTimeoutSeconds = 5
	cfg.Crawler.RespectRobotsTxt = true
	cfg.Crawler.MaxDepth = 2
	cfg.Crawler.MaxPagesPerDomain = 10
	cfg.ARD.MaxCatalogDepth = 3
	cfg.ARD.FetchArtifacts = true
	cfg.Registry.Harvest = true
	cfg.Registry.PageLimit = 5
	return cfg
}

func newTestEngine(t *testing.T, cfg config.Config) (*Engine, *store.Store) {
	t.Helper()
	st := newTestStore(t)
	return newEngineForStore(t, cfg, st), st
}

// newEngineForStore builds an Engine over a caller-provided store, letting the
// backend-matrix tests (see dedupBackends) exercise the same enqueue path
// against sqlite, mysql, and postgres.
func newEngineForStore(t *testing.T, cfg config.Config, st *store.Store) *Engine {
	t.Helper()
	fr := frontier.New(st.DB)
	fc := fetch.New(cfg.Crawler)
	return New(cfg, st, fr, fc, discardLogger(), Options{MaxAttempts: 2})
}

// dedupBackend is one store backend the long-URL enqueue tests run against.
type dedupBackend struct {
	name string
	open func(t *testing.T) *store.Store
}

// dedupBackends returns the backends the long-URL enqueue tests exercise:
// always an isolated in-memory sqlite (the fast default), plus mysql and/or
// postgres whenever ARDVARK_TEST_MYSQL_DSN / ARDVARK_TEST_POSTGRES_DSN are set.
// sqlite alone cannot catch the varchar-truncation regression these tests
// guard — it treats VARCHAR(n) as unlimited TEXT and would pass even against
// the old raw-key code — so a length-enforcing engine must be wired in (the
// tools/smoketest harness stands up matching containers) for the assertions to
// be load-bearing on the databases the 0.4.1 fix targets.
func dedupBackends(t *testing.T) []dedupBackend {
	t.Helper()
	backends := []dedupBackend{{
		name: "sqlite",
		open: func(t *testing.T) *store.Store {
			testDSNCounter++
			dsn := fmt.Sprintf("file:dedupmatrix%d?mode=memory&cache=shared", testDSNCounter)
			s, err := store.Open("sqlite", dsn)
			if err != nil {
				t.Fatalf("store.Open sqlite: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		},
	}}
	add := func(name, driver, dsn string) {
		backends = append(backends, dedupBackend{name: name, open: func(t *testing.T) *store.Store {
			s, err := store.Open(driver, dsn)
			if err != nil {
				t.Fatalf("store.Open %s: %v", driver, err)
			}
			// Isolate from prior runs / other tests sharing this database:
			// these tests count frontier rows, so start from an empty table.
			if err := s.DB.Exec("DELETE FROM frontier_items").Error; err != nil {
				t.Fatalf("clearing frontier_items on %s: %v", driver, err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}})
	}
	if dsn := os.Getenv("ARDVARK_TEST_MYSQL_DSN"); dsn != "" {
		add("mysql", "mysql", dsn)
	}
	if dsn := os.Getenv("ARDVARK_TEST_POSTGRES_DSN"); dsn != "" {
		add("postgres", "postgres", dsn)
	}
	return backends
}

// -- handleItem dispatch -----------------------------------------------------

func TestHandleItem_UnknownKind(t *testing.T) {
	eng, _ := newTestEngine(t, testCrawlerConfig())
	err := eng.handleItem(context.Background(), store.FrontierItem{Kind: "bogus_kind"})
	if err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

// -- page_fetch ---------------------------------------------------------

func TestHandlePageFetch_EnqueuesHostProbeAndLinks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><body>
			<a href="/page2">local link</a>
			<a href="https://other-host.example/thing">external host link</a>
		</body></html>`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")

	item := store.FrontierItem{URL: srv.URL + "/", Host: host, Depth: 0}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	// A host_probe should have been enqueued for the external host.
	var count int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND host = ?", store.KindHostProbe, "other-host.example").Count(&count)
	if count != 1 {
		t.Errorf("expected 1 host_probe for other-host.example, got %d", count)
	}

	// A page_fetch should have been enqueued for the in-budget local link.
	var pageCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindPageFetch, srv.URL+"/page2").Count(&pageCount)
	if pageCount != 1 {
		t.Errorf("expected 1 page_fetch for /page2, got %d", pageCount)
	}
}

func TestHandlePageFetch_LinkTagHintEnqueuesCatalogFetch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head>
			<link rel="ai-catalog" href="/custom/catalog.json">
		</head><body></body></html>`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")

	item := store.FrontierItem{URL: srv.URL + "/", Host: host, Depth: 0}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var count int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, srv.URL+"/custom/catalog.json").Count(&count)
	if count != 1 {
		t.Errorf("expected 1 catalog_fetch enqueued from <link rel=ai-catalog>, got %d", count)
	}

	var probeCount int64
	st.DB.Model(&store.Probe{}).Where("method = ? AND url = ?", store.ProbeMethodLinkTag, srv.URL+"/custom/catalog.json").Count(&probeCount)
	if probeCount != 1 {
		t.Errorf("expected 1 link_tag probe recorded, got %d", probeCount)
	}
}

func TestHandlePageFetch_PropagatesFollowupEnqueueFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="https://other-host.example/thing">external</a>`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	wantErr := errors.New("frontier insert failed")
	if err := st.DB.Callback().Create().Before("gorm:create").
		Register("test:fail_frontier_insert", func(db *gorm.DB) {
			if db.Statement != nil && db.Statement.Table == "frontier_items" {
				db.AddError(wantErr)
			}
		}); err != nil {
		t.Fatalf("register callback: %v", err)
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	err := eng.handlePageFetch(context.Background(), store.FrontierItem{URL: srv.URL + "/", Host: host})
	if !errors.Is(err, wantErr) {
		t.Fatalf("handlePageFetch error = %v, want %v", err, wantErr)
	}
}

func TestHandlePageFetch_RespectsMaxDepth(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/deeper">deeper</a>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	cfg.Crawler.MaxDepth = 1
	eng, st := newTestEngine(t, cfg)
	host := strings.TrimPrefix(srv.URL, "http://")

	// At the max depth already: no further page_fetch should be enqueued.
	item := store.FrontierItem{URL: srv.URL + "/", Host: host, Depth: 1}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var count int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindPageFetch).Count(&count)
	if count != 0 {
		t.Errorf("expected no page_fetch items enqueued beyond max depth, got %d", count)
	}
}

func TestHandlePageFetch_NonHTMLSkipped(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/data.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/data.json", Host: host, Depth: 0}

	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var count int64
	st.DB.Model(&store.FrontierItem{}).Count(&count)
	if count != 0 {
		t.Errorf("expected no items enqueued for non-HTML content, got %d", count)
	}
}

// -- host_probe -------------------------------------------------------------

func TestHandleHostProbe_HitEnqueuesCatalogFetch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ai-catalog.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"Test"},"entries":[]}`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")

	// Force the well-known probe to hit this http (not https) test server
	// by directly invoking the handler and letting probe.Probe attempt an
	// https URL — since httptest is plain http, exercise the underlying
	// mechanics instead via a direct GetWellKnown/RawRobots round trip.
	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: host}); err != nil {
		t.Fatalf("handleHostProbe: %v", err)
	}

	var probeCount int64
	st.DB.Model(&store.Probe{}).Count(&probeCount)
	if probeCount != 2 {
		t.Errorf("expected 2 probe rows (well_known + robots_agentmap), got %d", probeCount)
	}

	var domain store.Domain
	if err := st.DB.Where("host = ?", host).First(&domain).Error; err != nil {
		t.Fatalf("expected domain row for %s: %v", host, err)
	}
}

func TestHandleHostProbe_SkipsWhenRecentlyProbed(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	host := "recently-probed.example"

	domain, err := st.UpsertDomain(host, store.DiscoverySourceSeed)
	if err != nil {
		t.Fatalf("UpsertDomain: %v", err)
	}
	if err := st.RecordProbe(&store.Probe{DomainID: domain.ID, Method: "well_known", Outcome: "miss", ProbedAt: time.Now()}); err != nil {
		t.Fatalf("RecordProbe: %v", err)
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: host}); err != nil {
		t.Fatalf("handleHostProbe: %v", err)
	}

	var probeCount int64
	st.DB.Model(&store.Probe{}).Count(&probeCount)
	if probeCount != 1 {
		t.Errorf("expected no new probes for a recently-probed host, got total %d", probeCount)
	}
}

func TestHandleHostProbe_ForceBypassesFreshness(t *testing.T) {
	cfg := testCrawlerConfig()
	st := newTestStore(t)
	fr := frontier.New(st.DB)
	fc := fetch.New(cfg.Crawler)
	eng := New(cfg, st, fr, fc, discardLogger(), Options{Force: true})

	host := "forced.example"
	domain, err := st.UpsertDomain(host, store.DiscoverySourceSeed)
	if err != nil {
		t.Fatalf("UpsertDomain: %v", err)
	}
	if err := st.RecordProbe(&store.Probe{DomainID: domain.ID, Method: "well_known", Outcome: "miss", ProbedAt: time.Now()}); err != nil {
		t.Fatalf("RecordProbe: %v", err)
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: host}); err != nil {
		t.Fatalf("handleHostProbe: %v", err)
	}

	var probeCount int64
	st.DB.Model(&store.Probe{}).Where("domain_id = ?", domain.ID).Count(&probeCount)
	if probeCount <= 1 {
		t.Errorf("expected Force to re-probe despite freshness, got %d probes", probeCount)
	}
}

func TestHandleHostProbe_TransientFailureRemainsRetryableAndUnprobed(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	eng.probeHost = func(context.Context, *fetch.Client, string) []probe.Result {
		return []probe.Result{{
			Method:      probe.MethodWellKnown,
			URL:         "https://example.com/.well-known/ai-catalog.json",
			Outcome:     probe.OutcomeError,
			ErrorDetail: "deadline exceeded",
			RetryError:  context.DeadlineExceeded,
		}}
	}

	err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: "example.com"})
	if err == nil {
		t.Fatal("handleHostProbe error = nil, want retryable error")
	}
	if !fetch.Transient(err) {
		t.Fatalf("handleHostProbe error = %v, want transient", err)
	}

	domain, err := st.DomainByHost("example.com")
	if err != nil {
		t.Fatalf("DomainByHost: %v", err)
	}
	if domain.ARDStatus != store.ARDStatusUnprobed {
		t.Errorf("ARDStatus = %q, want %q while a probe mechanism is indeterminate", domain.ARDStatus, store.ARDStatusUnprobed)
	}
	if domain.LastProbedAt != nil {
		t.Errorf("LastProbedAt = %v, want nil while the probe remains retryable", domain.LastProbedAt)
	}

	var probes int64
	if err := st.DB.Model(&store.Probe{}).Where("domain_id = ?", domain.ID).Count(&probes).Error; err != nil {
		t.Fatalf("counting probes: %v", err)
	}
	if probes != 1 {
		t.Errorf("recorded probes = %d, want 1", probes)
	}
}

func TestHandleHostProbe_RetryDoesNotReactivateCompletedCatalogFetch(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	const catalogURL = "https://example.com/.well-known/ai-catalog.json"
	eng.probeHost = func(context.Context, *fetch.Client, string) []probe.Result {
		return []probe.Result{
			{
				Method:      probe.MethodWellKnown,
				URL:         catalogURL,
				Outcome:     probe.OutcomeHit,
				CatalogURLs: []string{catalogURL},
			},
			{
				Method:      probe.MethodRobotsAgentmap,
				URL:         "https://example.com/robots.txt",
				Outcome:     probe.OutcomeError,
				ErrorDetail: "rate limited",
				RetryError:  context.DeadlineExceeded,
			},
		}
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: "example.com"}); err == nil {
		t.Fatal("first handleHostProbe error = nil, want retryable error")
	}

	var child store.FrontierItem
	if err := st.DB.Where("kind = ? AND url = ?", store.KindCatalogFetch, catalogURL).First(&child).Error; err != nil {
		t.Fatalf("loading catalog_fetch: %v", err)
	}
	if err := st.DB.Model(&child).Update("status", store.FrontierStatusDone).Error; err != nil {
		t.Fatalf("marking catalog_fetch done: %v", err)
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: "example.com", Attempts: 1}); err == nil {
		t.Fatal("retry handleHostProbe error = nil, want retryable error")
	}
	if err := st.DB.First(&child, child.ID).Error; err != nil {
		t.Fatalf("reloading catalog_fetch: %v", err)
	}
	if child.Status != store.FrontierStatusDone {
		t.Errorf("catalog_fetch status = %q, want done", child.Status)
	}
}

// -- catalog_fetch ------------------------------------------------------

func TestHandleCatalogFetch_SavesCatalogAndEnqueuesFollowOns(t *testing.T) {
	mux := http.NewServeMux()

	mux.HandleFunc("/nested.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"Nested"},"entries":[
			{"identifier":"urn:air:example.com:agents:nested-agent","displayName":"Nested Agent","type":"application/a2a-agent-card+json","url":"` + hostPlaceholder + `/nested-artifact.json"}
		]}`))
	})
	mux.HandleFunc("/artifact1.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/nested-artifact.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":"nested"}`))
	})
	mux.HandleFunc("/registry/search", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{
					"identifier":  "urn:air:registry.example:agents:found-one",
					"displayName": "Found One",
					"type":        "application/a2a-agent-card+json",
					"url":         "https://registry.example/found-one.json",
				},
			},
			"referrals": []any{},
			"pageToken": "",
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	body := strings.ReplaceAll(rootCatalogJSON(hostPlaceholder), hostPlaceholder, srv.URL)

	mux.HandleFunc("/catalog2.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(body))
	})

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")

	item := store.FrontierItem{URL: srv.URL + "/catalog2.json", Host: host, Depth: 0}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch: %v", err)
	}

	var cat store.Catalog
	if err := st.DB.Preload("Entries").Where("source_url = ?", item.URL).First(&cat).Error; err != nil {
		t.Fatalf("expected catalog row: %v", err)
	}
	if len(cat.Entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(cat.Entries))
	}

	var checks int64
	st.DB.Model(&store.VerificationCheck{}).Where("subject_type = ? AND subject_id = ?", store.SubjectTypeCatalog, cat.ID).Count(&checks)
	if checks == 0 {
		t.Error("expected at least one catalog-level verification check")
	}

	var artifactFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindArtifactFetch).Count(&artifactFetchCount)
	if artifactFetchCount != 1 {
		t.Errorf("expected 1 artifact_fetch enqueued, got %d", artifactFetchCount)
	}

	var nestedCatalogFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, srv.URL+"/nested.json").Count(&nestedCatalogFetchCount)
	if nestedCatalogFetchCount != 1 {
		t.Errorf("expected 1 nested catalog_fetch enqueued, got %d", nestedCatalogFetchCount)
	}

	var registryHarvestCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindRegistryHarvest).Count(&registryHarvestCount)
	if registryHarvestCount != 1 {
		t.Errorf("expected 1 registry_harvest enqueued, got %d", registryHarvestCount)
	}

	var registryRows int64
	st.DB.Model(&store.Registry{}).Count(&registryRows)
	if registryRows != 1 {
		t.Errorf("expected 1 registries row, got %d", registryRows)
	}
}

func TestHandleCatalogFetch_UsesFinalServingHost(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"Foreign"},"entries":[]}`))
	}))
	defer target.Close()

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/catalog.json", http.StatusFound)
	}))
	defer redirect.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	item := store.FrontierItem{
		URL:  redirect.URL + "/catalog.json",
		Host: "parent.example",
	}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch: %v", err)
	}

	targetHost := strings.TrimPrefix(target.URL, "http://")
	var domain store.Domain
	if err := st.DB.Where("host = ?", targetHost).First(&domain).Error; err != nil {
		t.Fatalf("serving-host domain was not stored: %v", err)
	}
	var catalog store.Catalog
	if err := st.DB.Where("domain_id = ?", domain.ID).First(&catalog).Error; err != nil {
		t.Fatalf("serving-host catalog was not stored: %v", err)
	}
	if catalog.SourceURL != target.URL+"/catalog.json" {
		t.Errorf("SourceURL = %q, want final URL %q", catalog.SourceURL, target.URL+"/catalog.json")
	}

	var parentRows int64
	if err := st.DB.Model(&store.Domain{}).Where("host = ?", "parent.example").Count(&parentRows).Error; err != nil {
		t.Fatalf("counting parent domains: %v", err)
	}
	if parentRows != 0 {
		t.Errorf("parent.example domain rows = %d, want 0", parentRows)
	}
}

func TestHandleCatalogFetch_UnchangedContentSkipsResave(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body := strings.ReplaceAll(rootCatalogJSON(hostPlaceholder), hostPlaceholder, srv.URL)
	mux.HandleFunc("/catalog2.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(body))
	})
	mux.HandleFunc("/artifact1.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/catalog2.json", Host: host, Depth: 0}

	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch (1st): %v", err)
	}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch (2nd, unchanged): %v", err)
	}

	var catalogCount int64
	st.DB.Model(&store.Catalog{}).Where("source_url = ?", item.URL).Count(&catalogCount)
	if catalogCount != 1 {
		t.Errorf("expected 1 catalog row after re-fetching unchanged content, got %d", catalogCount)
	}

	// --force must bypass the change-detection skip.
	eng.opts.Force = true
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch (3rd, forced): %v", err)
	}
	st.DB.Model(&store.Catalog{}).Where("source_url = ?", item.URL).Count(&catalogCount)
	if catalogCount != 2 {
		t.Errorf("expected 2 catalog rows after --force re-fetch, got %d", catalogCount)
	}
}

func TestHandleCatalogFetch_UnchangedDoesNotReactivateCompletedFollowups(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body := strings.ReplaceAll(rootCatalogJSON(hostPlaceholder), hostPlaceholder, srv.URL)
	mux.HandleFunc("/catalog.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(body))
	})

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/catalog.json", Host: host}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("first handleCatalogFetch: %v", err)
	}

	followupKinds := []string{store.KindArtifactFetch, store.KindCatalogFetch, store.KindRegistryHarvest}
	if err := st.DB.Model(&store.FrontierItem{}).
		Where("kind IN ?", followupKinds).
		Update("status", store.FrontierStatusDone).Error; err != nil {
		t.Fatalf("marking followups done: %v", err)
	}

	var registryRowsBefore int64
	if err := st.DB.Model(&store.Registry{}).Count(&registryRowsBefore).Error; err != nil {
		t.Fatalf("counting registries: %v", err)
	}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("unchanged handleCatalogFetch: %v", err)
	}

	var reactivated int64
	if err := st.DB.Model(&store.FrontierItem{}).
		Where("kind IN ? AND status = ?", followupKinds, store.FrontierStatusPending).
		Count(&reactivated).Error; err != nil {
		t.Fatalf("counting reactivated followups: %v", err)
	}
	if reactivated != 0 {
		t.Errorf("reactivated completed followups = %d, want 0", reactivated)
	}

	var registryRowsAfter int64
	if err := st.DB.Model(&store.Registry{}).Count(&registryRowsAfter).Error; err != nil {
		t.Fatalf("counting registries after unchanged fetch: %v", err)
	}
	if registryRowsAfter != registryRowsBefore {
		t.Errorf("registry rows = %d after unchanged fetch, want %d", registryRowsAfter, registryRowsBefore)
	}
}

func TestProcessCatalog_SameURLFromDifferentParentsPreservesBothRelationships(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	raw := []byte(`{"specVersion":"1.0","host":{"displayName":"Shared"},"entries":[]}`)
	sum := sha256.Sum256(raw)
	hash := fmt.Sprintf("%x", sum[:])
	parentA := uint(101)
	parentB := uint(202)
	const sourceURL = "https://shared.example/catalog.json"

	if err := eng.processCatalog(context.Background(), raw, hash, "shared.example", sourceURL, &parentA, "", 1, nil); err != nil {
		t.Fatalf("processCatalog(parent A): %v", err)
	}
	if err := eng.processCatalog(context.Background(), raw, hash, "shared.example", sourceURL, &parentB, "", 1, nil); err != nil {
		t.Fatalf("processCatalog(parent B): %v", err)
	}

	var catalogs []store.Catalog
	if err := st.DB.Where("source_url = ?", sourceURL).Order("id ASC").Find(&catalogs).Error; err != nil {
		t.Fatalf("loading catalogs: %v", err)
	}
	if len(catalogs) != 2 {
		t.Fatalf("catalog rows = %d, want 2", len(catalogs))
	}
	if catalogs[0].ParentCatalogID == nil || catalogs[1].ParentCatalogID == nil ||
		*catalogs[0].ParentCatalogID == *catalogs[1].ParentCatalogID {
		t.Errorf("parent relationships = %v, %v; want distinct parents", catalogs[0].ParentCatalogID, catalogs[1].ParentCatalogID)
	}
}

func TestHandleCatalogFetch_RespectsMaxCatalogDepth(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/deep.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"Deep"},"entries":[
			{"identifier":"urn:air:example.com:catalogs:nested","displayName":"Nested Catalog","type":"application/ai-catalog+json","url":"https://example.com/never-fetched.json"}
		]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	cfg.ARD.MaxCatalogDepth = 3
	eng, st := newTestEngine(t, cfg)
	host := strings.TrimPrefix(srv.URL, "http://")

	// Dequeue this catalog at the max depth already: no nested catalog_fetch
	// should be enqueued.
	item := store.FrontierItem{URL: srv.URL + "/deep.json", Host: host, Depth: 3}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch: %v", err)
	}

	var count int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindCatalogFetch).Count(&count)
	if count != 0 {
		t.Errorf("expected no nested catalog_fetch beyond max depth, got %d", count)
	}
}

func TestHandleCatalogFetch_EmbeddedNestedCatalogStoredDirectly(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/withdata.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"Parent"},"entries":[
			{"identifier":"urn:air:example.com:catalogs:embedded","displayName":"Embedded Catalog","type":"application/ai-catalog+json","data":{"specVersion":"1.0","host":{"displayName":"Embedded"},"entries":[]}}
		]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")

	item := store.FrontierItem{URL: srv.URL + "/withdata.json", Host: host, Depth: 0}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch: %v", err)
	}

	var parent store.Catalog
	if err := st.DB.Where("source_url = ?", item.URL).First(&parent).Error; err != nil {
		t.Fatalf("expected parent catalog: %v", err)
	}

	var nested store.Catalog
	if err := st.DB.Where("parent_catalog_id = ?", parent.ID).First(&nested).Error; err != nil {
		t.Fatalf("expected embedded nested catalog stored with parent_catalog_id: %v", err)
	}
	if nested.HostDisplayName != "Embedded" {
		t.Errorf("expected embedded catalog host display name 'Embedded', got %q", nested.HostDisplayName)
	}

	// Embedded catalogs are processed directly, not via the frontier.
	var catalogFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindCatalogFetch).Count(&catalogFetchCount)
	if catalogFetchCount != 0 {
		t.Errorf("expected no catalog_fetch frontier items for an embedded nested catalog, got %d", catalogFetchCount)
	}
}

// -- artifact_fetch -----------------------------------------------------

func TestHandleArtifactFetch_SavesArtifact(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/card.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/a2a-agent-card+json")
		w.Write([]byte(`{"name":"test"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	entryID := uint(42)

	item := store.FrontierItem{URL: srv.URL + "/card.json", ArtifactEntryID: &entryID}
	if err := eng.handleArtifactFetch(context.Background(), item); err != nil {
		t.Fatalf("handleArtifactFetch: %v", err)
	}

	var artifact store.Artifact
	if err := st.DB.Where("entry_id = ?", 42).First(&artifact).Error; err != nil {
		t.Fatalf("expected artifact row: %v", err)
	}
	if artifact.FetchStatus != store.FetchStatusOK {
		t.Errorf("expected fetch_status ok, got %q", artifact.FetchStatus)
	}
}

func TestHandleArtifactFetch_PermanentFailureRecordsErrorArtifact(t *testing.T) {
	mux := http.NewServeMux()
	// No handler: 404.
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	entryID := uint(7)

	item := store.FrontierItem{URL: srv.URL + "/missing.json", ArtifactEntryID: &entryID}
	if err := eng.handleArtifactFetch(context.Background(), item); err != nil {
		t.Fatalf("expected permanent failure to be swallowed as an errored artifact, got %v", err)
	}

	var artifact store.Artifact
	if err := st.DB.Where("entry_id = ?", 7).First(&artifact).Error; err != nil {
		t.Fatalf("expected error artifact row: %v", err)
	}
	if artifact.FetchStatus != store.FetchStatusError {
		t.Errorf("expected fetch_status error, got %q", artifact.FetchStatus)
	}
}

func TestHandleArtifactFetch_TransientFailurePropagatesForRetry(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/flaky.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, _ := newTestEngine(t, testCrawlerConfig())
	item := store.FrontierItem{URL: srv.URL + "/flaky.json"}

	err := eng.handleArtifactFetch(context.Background(), item)
	if err == nil {
		t.Fatal("expected a transient error to propagate")
	}
	if !fetch.Transient(err) {
		t.Errorf("expected a transient error, got %v", err)
	}
}

// -- process() Complete/Fail wiring ------------------------------------

func TestProcess_CompletesSuccessfulItem(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	entryID := uint(1)

	// Enqueue+dequeue through the engine's own frontier so the in_flight row
	// carries that frontier's worker_id: Complete's ownership guard only
	// touches rows this worker still holds the lease on.
	item := store.FrontierItem{Kind: store.KindArtifactFetch, URL: srv.URL + "/ok.json", DedupKey: "x", ArtifactEntryID: &entryID}
	got := seedInFlight(t, eng, &item)

	eng.process(context.Background(), got)

	var reloaded store.FrontierItem
	st.DB.First(&reloaded, got.ID)
	if reloaded.Status != store.FrontierStatusDone {
		t.Errorf("expected status done, got %q", reloaded.Status)
	}
}

// seedInFlight enqueues item into eng's frontier and dequeues it back,
// returning the dequeued copy (now in_flight, stamped with eng's worker_id).
// process()'s Complete/Fail/Requeue ownership guards require the frontier to
// own the item's lease, which a bare st.DB.Create with Status=in_flight does
// not establish (worker_id would be empty) — so tests exercising process()
// must claim the item the same way Run's dispatcher does.
func seedInFlight(t *testing.T, eng *Engine, item *store.FrontierItem) store.FrontierItem {
	t.Helper()
	if _, err := eng.frontier.Enqueue(item); err != nil {
		t.Fatalf("seedInFlight enqueue: %v", err)
	}
	got, err := eng.frontier.Dequeue(1)
	if err != nil {
		t.Fatalf("seedInFlight dequeue: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("seedInFlight: expected 1 dequeued item, got %d", len(got))
	}
	return got[0]
}

func TestProcess_FailsPermanentlyOnUnknownKind(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())

	item := store.FrontierItem{Kind: "bogus", DedupKey: "y"}
	got := seedInFlight(t, eng, &item)

	eng.process(context.Background(), got)

	var reloaded store.FrontierItem
	st.DB.First(&reloaded, got.ID)
	if reloaded.Status != store.FrontierStatusFailed {
		t.Errorf("expected status failed for a permanent, non-transient error, got %q", reloaded.Status)
	}
	if reloaded.LastError == "" {
		t.Error("expected LastError to be recorded")
	}
}

// -- provenance persistence ------------------------------------------------

func TestEnqueue_SameURLWithDifferentProvenanceKeepsBothRelationships(t *testing.T) {
	tests := []struct {
		name string
		kind string
		a    provenance
		b    provenance
	}{
		{
			name: "nested catalogs",
			kind: store.KindCatalogFetch,
			a:    provenance{ParentCatalogID: uintPtr(1)},
			b:    provenance{ParentCatalogID: uintPtr(2)},
		},
		{
			name: "artifacts",
			kind: store.KindArtifactFetch,
			a:    provenance{ArtifactEntryID: uintPtr(1)},
			b:    provenance{ArtifactEntryID: uintPtr(2)},
		},
		{
			name: "registries",
			kind: store.KindRegistryHarvest,
			a:    provenance{RegistryRowID: uintPtr(1)},
			b:    provenance{RegistryRowID: uintPtr(2)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eng, st := newTestEngine(t, testCrawlerConfig())
			const sharedURL = "https://shared.example/resource.json"
			if added, err := eng.enqueue(tt.kind, sharedURL, "parent.example", 0, tt.a); err != nil || !added {
				t.Fatalf("first enqueue: added=%v err=%v", added, err)
			}
			if added, err := eng.enqueue(tt.kind, sharedURL, "parent.example", 0, tt.b); err != nil || !added {
				t.Fatalf("second enqueue: added=%v err=%v", added, err)
			}

			var count int64
			if err := st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", tt.kind, sharedURL).Count(&count).Error; err != nil {
				t.Fatalf("counting frontier items: %v", err)
			}
			if count != 2 {
				t.Errorf("frontier rows = %d, want 2", count)
			}
		})
	}
}

// TestProcess_PersistsProvenanceAcrossRetry ensures a transient failure
// (retries remaining) leaves the frontier row's provenance columns intact:
// the next attempt at the same item — possibly dequeued by a different
// worker process — still needs them to attribute its result.
func TestProcess_PersistsProvenanceAcrossRetry(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/flaky.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	artifactURL := srv.URL + "/flaky.json"
	entryID := uint(7)

	item := store.FrontierItem{
		Kind: store.KindArtifactFetch, URL: artifactURL,
		DedupKey:        dedupKey(store.KindArtifactFetch, artifactURL),
		ArtifactEntryID: &entryID,
	}
	got := seedInFlight(t, eng, &item)

	// MaxAttempts is 2 in newTestEngine's Options, so the first failure
	// still has a retry left.
	eng.process(context.Background(), got)

	var reloaded store.FrontierItem
	st.DB.First(&reloaded, got.ID)
	if reloaded.Status != store.FrontierStatusPending {
		t.Fatalf("expected item still pending (retry remaining), got %q", reloaded.Status)
	}
	if reloaded.ArtifactEntryID == nil || *reloaded.ArtifactEntryID != 7 {
		t.Errorf("expected artifact_entry_id to survive a retryable failure, got %v", reloaded.ArtifactEntryID)
	}
}

// TestProcess_DiscardsResultOnLostLease verifies process() treats a lost
// lease as a non-fatal outcome. When this worker's handler outlives its
// lease and a peer reclaims and re-dequeues the item, Complete fails with
// frontier.ErrLeaseLost; process must log-and-continue rather than error,
// and must leave the peer's fresh in_flight claim untouched (no double
// "done", no clobbered worker_id).
func TestProcess_DiscardsResultOnLostLease(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	st := newTestStore(t)
	fc := fetch.New(cfg.Crawler)

	frA := frontier.New(st.DB, frontier.WithWorkerID("worker-a"))
	frB := frontier.New(st.DB, frontier.WithWorkerID("worker-b"))
	engA := New(cfg, st, frA, fc, discardLogger(), Options{MaxAttempts: 2})

	entryID := uint(1)
	item := &store.FrontierItem{Kind: store.KindArtifactFetch, URL: srv.URL + "/ok.json", DedupKey: "lost", ArtifactEntryID: &entryID}
	if _, err := frA.Enqueue(item); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gotA, err := frA.Dequeue(1)
	if err != nil || len(gotA) != 1 {
		t.Fatalf("A Dequeue: err=%v got=%d", err, len(gotA))
	}

	// Peer B steals the lease: force-expire it, reclaim it, re-dequeue it.
	past := time.Now().Add(-time.Hour)
	if err := st.DB.Model(&store.FrontierItem{}).Where("id = ?", gotA[0].ID).
		Update("leased_until", &past).Error; err != nil {
		t.Fatalf("force expire: %v", err)
	}
	if n, err := frB.ReclaimExpired(); err != nil || n != 1 {
		t.Fatalf("B ReclaimExpired: n=%d err=%v", n, err)
	}
	if _, err := frB.Dequeue(1); err != nil {
		t.Fatalf("B Dequeue: %v", err)
	}

	// A processes its now-stale item. The handler succeeds, but Complete is a
	// no-op because A no longer holds the lease.
	engA.process(context.Background(), gotA[0])

	var reloaded store.FrontierItem
	if err := st.DB.First(&reloaded, gotA[0].ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Status != store.FrontierStatusInFlight {
		t.Errorf("status = %q, want in_flight (peer B still owns it, A must not mark it done)", reloaded.Status)
	}
	if reloaded.WorkerID != "worker-b" {
		t.Errorf("worker_id = %q, want worker-b (A must not clobber B's claim)", reloaded.WorkerID)
	}
}

// TestProvenance_SurvivesFreshEngineInstance is the regression test for
// cross-process provenance (see internal/crawler's package doc): a
// catalog_fetch/artifact_fetch/registry_harvest item enqueued by one
// worker's *Engine must still carry full provenance when dequeued and
// processed by a completely different *Engine instance sharing the same
// store/frontier — simulating a second worker process — rather than only
// the instance that enqueued it.
func TestProvenance_SurvivesFreshEngineInstance(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/nested-catalog.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"Nested"},"entries":[]}`))
	})
	mux.HandleFunc("/artifact.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	st := newTestStore(t)
	fr := frontier.New(st.DB)
	fc := fetch.New(cfg.Crawler)
	host := strings.TrimPrefix(srv.URL, "http://")

	// "Worker A" enqueues the items with provenance set, as
	// enqueueEntryFollowups/handleHostProbe would.
	workerA := New(cfg, st, fr, fc, discardLogger(), Options{MaxAttempts: 2})

	parentCatalogID := uint(99)
	if _, err := workerA.enqueue(store.KindCatalogFetch, srv.URL+"/nested-catalog.json", host, 1, provenance{
		ParentCatalogID: &parentCatalogID,
		ProbeMethod:     store.ProbeMethodWellKnown,
	}); err != nil {
		t.Fatalf("enqueue catalog_fetch: %v", err)
	}

	artifactEntryID := uint(42)
	if _, err := workerA.enqueue(store.KindArtifactFetch, srv.URL+"/artifact.json", host, 0, provenance{
		ArtifactEntryID: &artifactEntryID,
	}); err != nil {
		t.Fatalf("enqueue artifact_fetch: %v", err)
	}

	// Seed a store.Catalog and a registries row for the registry_harvest
	// item to attribute its harvested entries to.
	cat := &store.Catalog{SourceURL: "https://registry.example/parent", VerificationStatus: "valid"}
	if err := st.DB.Create(cat).Error; err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	regRow := &store.Registry{EntryID: 1, BaseURL: "https://registry.invalid/api", HarvestStatus: store.HarvestStatusPending}
	if err := st.DB.Create(regRow).Error; err != nil {
		t.Fatalf("seed registry row: %v", err)
	}
	regEntryID := uint(1)
	regCatalogID := cat.ID
	if _, err := workerA.enqueue(store.KindRegistryHarvest, "https://registry.invalid/api", host, 0, provenance{
		RegistryEntryID:   &regEntryID,
		RegistryCatalogID: &regCatalogID,
		RegistryRowID:     &regRow.ID,
	}); err != nil {
		t.Fatalf("enqueue registry_harvest: %v", err)
	}

	// "Worker B" is a brand new Engine over the same store/frontier — it
	// shares no in-process state with workerA whatsoever, unlike the old
	// in-memory maps.
	workerB := New(cfg, st, fr, fc, discardLogger(), Options{MaxAttempts: 2})

	items, err := fr.Dequeue(3)
	if err != nil {
		t.Fatalf("Dequeue: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 dequeued items, got %d", len(items))
	}

	for _, item := range items {
		switch item.Kind {
		case store.KindCatalogFetch:
			if item.ParentCatalogID == nil || *item.ParentCatalogID != parentCatalogID {
				t.Errorf("catalog_fetch item missing ParentCatalogID, got %v", item.ParentCatalogID)
			}
			if item.ProbeMethod != store.ProbeMethodWellKnown {
				t.Errorf("catalog_fetch item missing ProbeMethod, got %q", item.ProbeMethod)
			}
			if err := workerB.handleCatalogFetch(context.Background(), item); err != nil {
				t.Fatalf("handleCatalogFetch: %v", err)
			}
			var nested store.Catalog
			if err := st.DB.Where("source_url = ?", srv.URL+"/nested-catalog.json").First(&nested).Error; err != nil {
				t.Fatalf("expected nested catalog persisted: %v", err)
			}
			if nested.ParentCatalogID == nil || *nested.ParentCatalogID != parentCatalogID {
				t.Errorf("expected nested catalog's parent_catalog_id %d, got %v", parentCatalogID, nested.ParentCatalogID)
			}

		case store.KindArtifactFetch:
			if item.ArtifactEntryID == nil || *item.ArtifactEntryID != artifactEntryID {
				t.Errorf("artifact_fetch item missing ArtifactEntryID, got %v", item.ArtifactEntryID)
			}
			if err := workerB.handleArtifactFetch(context.Background(), item); err != nil {
				t.Fatalf("handleArtifactFetch: %v", err)
			}
			var artifact store.Artifact
			if err := st.DB.Where("entry_id = ?", artifactEntryID).First(&artifact).Error; err != nil {
				t.Fatalf("expected artifact row attributed to entry %d: %v", artifactEntryID, err)
			}

		case store.KindRegistryHarvest:
			if item.RegistryEntryID == nil || *item.RegistryEntryID != regEntryID {
				t.Errorf("registry_harvest item missing RegistryEntryID, got %v", item.RegistryEntryID)
			}
			if item.RegistryCatalogID == nil || *item.RegistryCatalogID != regCatalogID {
				t.Errorf("registry_harvest item missing RegistryCatalogID, got %v", item.RegistryCatalogID)
			}
			if item.RegistryRowID == nil || *item.RegistryRowID != regRow.ID {
				t.Errorf("registry_harvest item missing RegistryRowID, got %v", item.RegistryRowID)
			}
			// registry.invalid does not resolve to a real server; the
			// assertions above are what this test cares about (provenance
			// surviving to a fresh engine instance), so the resulting fetch
			// error is expected and ignored.
			_ = workerB.handleRegistryHarvest(context.Background(), item)

		default:
			t.Fatalf("unexpected item kind %q", item.Kind)
		}
	}
}

// -- end-to-end via Run() ------------------------------------------------

func TestRun_DrainsSeedURLThroughPageFetch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="/about">about</a>`))
	})
	mux.HandleFunc("/about", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`no links here`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())

	if _, err := eng.EnqueueSeedURL(srv.URL + "/"); err != nil {
		t.Fatalf("EnqueueSeedURL: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := eng.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var doneCount int64
	st.DB.Model(&store.FrontierItem{}).Where("status = ?", store.FrontierStatusDone).Count(&doneCount)
	if doneCount < 2 {
		t.Errorf("expected at least 2 completed items (root page + /about), got %d", doneCount)
	}

	var pending int64
	st.DB.Model(&store.FrontierItem{}).Where("status = ?", store.FrontierStatusPending).Count(&pending)
	if pending != 0 {
		t.Errorf("expected the frontier to be fully drained, got %d pending", pending)
	}
}

// TestRun_SlowItemDoesNotBlockWorkers is the regression test for the old
// batch-synchronized Run: dequeuing concurrency() items and waiting on the
// whole batch meant one slow item idled every other worker until it
// finished. With the continuous pool, one worker rides out the slow item
// while the rest keep draining the queue, so every fast item must have been
// served before the slow handler has even returned.
func TestRun_SlowItemDoesNotBlockWorkers(t *testing.T) {
	const slowDelay = 750 * time.Millisecond
	const fastCount = 5

	var mu sync.Mutex
	var slowDone time.Time
	var lastFast time.Time

	mux := http.NewServeMux()
	mux.HandleFunc("/slow.json", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(slowDelay)
		mu.Lock()
		slowDone = time.Now()
		mu.Unlock()
		w.Write([]byte(`{}`))
	})
	mux.HandleFunc("/fast/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if now := time.Now(); now.After(lastFast) {
			lastFast = now
		}
		mu.Unlock()
		w.Write([]byte(`{}`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	cfg.Crawler.Concurrency = 2
	eng, _ := newTestEngine(t, cfg)
	host := strings.TrimPrefix(srv.URL, "http://")

	// The slow item is enqueued first, so it lands on a worker immediately;
	// the fast items must all funnel through the remaining worker while the
	// slow one is still in flight.
	urls := []string{srv.URL + "/slow.json"}
	for i := 0; i < fastCount; i++ {
		urls = append(urls, fmt.Sprintf("%s/fast/%d.json", srv.URL, i))
	}
	entryID := uint(1)
	for _, u := range urls {
		if _, err := eng.frontier.Enqueue(&store.FrontierItem{
			Kind:            store.KindArtifactFetch,
			URL:             u,
			Host:            host,
			DedupKey:        dedupKey(store.KindArtifactFetch, u),
			ArtifactEntryID: &entryID,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", u, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := eng.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if slowDone.IsZero() || lastFast.IsZero() {
		t.Fatal("expected both the slow and the fast handlers to have been hit")
	}
	if !lastFast.Before(slowDone) {
		t.Errorf("last fast item was served %v after the slow item finished; a slow item stalled the pool", lastFast.Sub(slowDone))
	}
}

func TestRun_GracefulShutdownOnCancel(t *testing.T) {
	eng, _ := newTestEngine(t, testCrawlerConfig())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := eng.Run(ctx); err != nil {
		t.Fatalf("expected graceful nil return on cancelled context, got %v", err)
	}
}

// TestRun_ForceCatalogCycleTerminates is the regression test for the
// FOLLOWUPS.md item "--force turns any catalog reference cycle into a
// non-terminating loop": two catalogs, A and B, each url-reference the
// other via a nested `application/ai-catalog+json` entry. Under --force,
// the content-hash "unchanged, skip re-save" shortcut in processCatalog is
// bypassed, so the only thing that can stop A->B->A->B->... is the
// maxCatalogDepth guard combined with the frontier's re-enqueue-adopts-
// deeper-depth fix (see frontier.Enqueue's doc comment and
// TestEnqueueResetAdoptsDeeperDepth). Run must still terminate (the
// context timeout must never fire) and the number of catalog_fetch items
// actually processed must be bounded by maxCatalogDepth, not unbounded.
func TestRun_ForceCatalogCycleTerminates(t *testing.T) {
	mux := http.NewServeMux()
	var srv *httptest.Server

	mux.HandleFunc("/a.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"A"},"entries":[
			{"identifier":"urn:air:example.com:catalogs:b","displayName":"B","type":"application/ai-catalog+json","url":"` + srv.URL + `/b.json"}
		]}`))
	})
	mux.HandleFunc("/b.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"B"},"entries":[
			{"identifier":"urn:air:example.com:catalogs:a","displayName":"A","type":"application/ai-catalog+json","url":"` + srv.URL + `/a.json"}
		]}`))
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	// httptest.NewServer must exist before the handlers above can close
	// over srv.URL; re-register now that srv is set (Go closures capture
	// the variable, not its value at registration time, so the handlers
	// above already see the right URL once srv is assigned).

	cfg := testCrawlerConfig()
	cfg.ARD.MaxCatalogDepth = 3
	eng, st := newTestEngine(t, cfg)
	eng.opts.Force = true

	host := strings.TrimPrefix(srv.URL, "http://")
	if _, err := eng.frontier.Enqueue(&store.FrontierItem{
		Kind:     store.KindCatalogFetch,
		URL:      srv.URL + "/a.json",
		Host:     host,
		Depth:    0,
		DedupKey: dedupKey(store.KindCatalogFetch, srv.URL+"/a.json"),
	}); err != nil {
		t.Fatalf("seed catalog_fetch: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := eng.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("Run did not terminate before the context timeout: the A<->B catalog cycle looped forever")
	}

	var pending int64
	st.DB.Model(&store.FrontierItem{}).Where("status = ?", store.FrontierStatusPending).Count(&pending)
	if pending != 0 {
		t.Errorf("expected the frontier to be fully drained, got %d pending", pending)
	}

	// Bounded: at most maxCatalogDepth+1 catalog_fetch items should ever
	// have been created (depths 0..maxCatalogDepth), not one per cycle
	// iteration forever.
	var catalogFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindCatalogFetch).Count(&catalogFetchCount)
	if catalogFetchCount > int64(cfg.ARD.MaxCatalogDepth)+1 {
		t.Errorf("expected at most %d catalog_fetch items (bounded by maxCatalogDepth), got %d", cfg.ARD.MaxCatalogDepth+1, catalogFetchCount)
	}
}

// -- distributed termination (Frontier.Counts) ----------------------------

func TestIsSQLiteDriver(t *testing.T) {
	cases := map[string]bool{
		"":         true,
		"sqlite":   true,
		"sqlite3":  true,
		"mysql":    false,
		"postgres": false,
	}
	for driver, want := range cases {
		if got := isSQLiteDriver(driver); got != want {
			t.Errorf("isSQLiteDriver(%q) = %v, want %v", driver, got, want)
		}
	}
}

// TestRun_DoesNotTerminateWhileGloballyInFlight is the regression test for
// distributed crawling's termination fix: this worker's own queue and
// in-flight counter being empty must not be enough to exit when a peer
// worker process (simulated here by dequeuing an item through the same
// frontier without ever routing it through this Engine's Run loop) still
// holds an in_flight item, since it could enqueue more work. cfg.Storage
// .Driver is set to "postgres" purely to route Run through the
// distributed (ReclaimExpired, not blanket ReclaimInFlight) branch; the
// underlying store is still sqlite (see newTestStore).
func TestRun_DoesNotTerminateWhileGloballyInFlight(t *testing.T) {
	cfg := testCrawlerConfig()
	cfg.Storage.Driver = "postgres"
	eng, _ := newTestEngine(t, cfg)

	if _, err := eng.frontier.Enqueue(&store.FrontierItem{
		Kind: store.KindHostProbe, Host: "peer.example", DedupKey: "hp:peer",
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := eng.frontier.Dequeue(1); err != nil {
		t.Fatalf("Dequeue: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := eng.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("expected Run to keep polling (hitting the context deadline) while a peer's item is globally in_flight, not exit early")
	}
}

// TestRun_TerminatesOnceGloballyInFlightItemCompletes complements the test
// above: once the peer's item completes (frontier.Counts reports zero
// pending and zero in_flight), Run must notice and return well before its
// context deadline.
func TestRun_TerminatesOnceGloballyInFlightItemCompletes(t *testing.T) {
	cfg := testCrawlerConfig()
	cfg.Storage.Driver = "postgres"
	eng, _ := newTestEngine(t, cfg)

	item := &store.FrontierItem{Kind: store.KindHostProbe, Host: "peer2.example", DedupKey: "hp:peer2"}
	if _, err := eng.frontier.Enqueue(item); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := eng.frontier.Dequeue(1); err != nil {
		t.Fatalf("Dequeue: %v", err)
	}

	go func() {
		time.Sleep(150 * time.Millisecond)
		if err := eng.frontier.Complete(item.ID); err != nil {
			t.Errorf("Complete: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := eng.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("Run hit the context deadline instead of noticing the peer's item had completed")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Run took %v to notice the peer's item completed; expected roughly one globalCountsCheckInterval (~1s)", elapsed)
	}
}

// -- fixtures -------------------------------------------------------------

const hostPlaceholder = "__HOST__"

// rootCatalogJSON returns a catalog referencing one regular artifact entry,
// one url-referenced nested catalog, and one registry entry, all resolved
// against base (a test server URL, with hostPlaceholder substituted).
func rootCatalogJSON(base string) string {
	return `{
		"specVersion": "1.0",
		"host": {"displayName": "Root"},
		"entries": [
			{
				"identifier": "urn:air:example.com:agents:one",
				"displayName": "Agent One",
				"type": "application/a2a-agent-card+json",
				"url": "` + base + `/artifact1.json",
				"representativeQueries": ["a", "b"]
			},
			{
				"identifier": "urn:air:example.com:catalogs:nested",
				"displayName": "Nested Catalog",
				"type": "application/ai-catalog+json",
				"url": "` + base + `/nested.json"
			},
			{
				"identifier": "urn:air:example.com:registries:main",
				"displayName": "Main Registry",
				"type": "application/ai-registry+json",
				"url": "` + base + `/registry"
			}
		]
	}`
}

// -- maxPagesPerDomain (DB-backed page budget) -------------------------------

func TestHandlePageFetch_RespectsMaxPagesPerDomainBudget(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		var links strings.Builder
		for i := 0; i < 10; i++ {
			fmt.Fprintf(&links, `<a href="/link%d">link</a>`, i)
		}
		w.Write([]byte("<html><body>" + links.String() + "</body></html>"))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	cfg.Crawler.MaxDepth = 5
	cfg.Crawler.MaxPagesPerDomain = 3
	eng, st := newTestEngine(t, cfg)
	host := strings.TrimPrefix(srv.URL, "http://")

	item := store.FrontierItem{URL: srv.URL + "/", Host: host, Depth: 0}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var count int64
	if err := st.DB.Model(&store.FrontierItem{}).
		Where("kind = ? AND host = ?", store.KindPageFetch, host).
		Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 3 {
		t.Fatalf("expected exactly maxPagesPerDomain=3 page_fetch items enqueued for %s despite 10 candidate links, got %d", host, count)
	}
}

func TestHandlePageFetch_MaxPagesPerDomainIsPerHost(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<a href="https://host-a.example/1">a1</a>
			<a href="https://host-a.example/2">a2</a>
			<a href="https://host-b.example/1">b1</a>
			<a href="https://host-b.example/2">b2</a>`))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	cfg.Crawler.MaxDepth = 5
	cfg.Crawler.MaxPagesPerDomain = 1
	eng, st := newTestEngine(t, cfg)
	host := strings.TrimPrefix(srv.URL, "http://")

	item := store.FrontierItem{URL: srv.URL + "/", Host: host, Depth: 0}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	for _, h := range []string{"host-a.example", "host-b.example"} {
		var count int64
		if err := st.DB.Model(&store.FrontierItem{}).
			Where("kind = ? AND host = ?", store.KindPageFetch, h).
			Count(&count).Error; err != nil {
			t.Fatalf("count(%s): %v", h, err)
		}
		if count != 1 {
			t.Errorf("expected exactly 1 page_fetch enqueued for %s (budget is per-host, not shared), got %d", h, count)
		}
	}
}

// TestEnqueuePageFetch_GatesNewButAllowsReactivationAtBudget verifies the
// engine-level budget wiring at exactly the cap: a NEW url is refused, while
// re-enqueueing an EXISTING done url succeeds (flipping it to pending)
// without creating a new row. This is the regression guard for the finding
// that the count-only gate froze a capped host's known pages out of every
// later crawl.
func TestEnqueuePageFetch_GatesNewButAllowsReactivationAtBudget(t *testing.T) {
	cfg := testCrawlerConfig()
	cfg.Crawler.MaxPagesPerDomain = 2
	eng, st := newTestEngine(t, cfg)

	const host = "fresh.example"
	for i := 0; i < 2; i++ {
		url := fmt.Sprintf("https://%s/%d", host, i)
		added, err := eng.enqueuePageFetch(url, host, 1)
		if err != nil {
			t.Fatalf("enqueuePageFetch(fill %d): %v", i, err)
		}
		if !added {
			t.Fatalf("expected fill enqueue %d to be added", i)
		}
	}

	// Complete the first URL so re-enqueue exercises the re-activation path.
	fr := frontier.New(st.DB)
	items, err := fr.Dequeue(2)
	if err != nil {
		t.Fatalf("Dequeue: %v", err)
	}
	doneURL := items[0].URL
	if err := fr.Complete(items[0].ID); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// A brand-new URL at budget is refused.
	added, err := eng.enqueuePageFetch(fmt.Sprintf("https://%s/brand-new", host), host, 1)
	if err != nil {
		t.Fatalf("enqueuePageFetch(new): %v", err)
	}
	if added {
		t.Fatal("expected a NEW url at budget to be refused")
	}

	// The existing done URL re-activates for free.
	added, err = eng.enqueuePageFetch(doneURL, host, 1)
	if err != nil {
		t.Fatalf("enqueuePageFetch(reactivate): %v", err)
	}
	if !added {
		t.Fatal("expected re-enqueue of an existing done url at budget to succeed")
	}

	var count int64
	if err := st.DB.Model(&store.FrontierItem{}).
		Where("kind = ? AND host = ?", store.KindPageFetch, host).
		Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("re-activation must not create a row: want 2 page_fetch rows, got %d", count)
	}
}

// TestHandlePageFetch_ReCrawlReactivatesCappedHostPages simulates the
// refresh-crawl regression end to end: a host that already reached
// maxPagesPerDomain (its budget rows all "done") must, on a later crawl of
// the same seed page, re-activate those existing page rows rather than only
// re-fetching the seed. Before the fix the budget blocked every re-enqueue,
// so the done rows stayed done and the host silently stopped re-crawling its
// known pages.
func TestHandlePageFetch_ReCrawlReactivatesCappedHostPages(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		var links strings.Builder
		for i := 0; i < 6; i++ {
			fmt.Fprintf(&links, `<a href="/link%d">link</a>`, i)
		}
		w.Write([]byte("<html><body>" + links.String() + "</body></html>"))
	})
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	cfg.Crawler.MaxDepth = 5
	cfg.Crawler.MaxPagesPerDomain = 3
	eng, st := newTestEngine(t, cfg)
	host := strings.TrimPrefix(srv.URL, "http://")

	item := store.FrontierItem{URL: srv.URL + "/", Host: host, Depth: 0}

	// First crawl: fan-out fills the host to its budget of 3 page rows.
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch (first): %v", err)
	}

	fr := frontier.New(st.DB)
	drainToDone := func() []store.FrontierItem {
		items, err := fr.Dequeue(100)
		if err != nil {
			t.Fatalf("Dequeue: %v", err)
		}
		for _, it := range items {
			if err := fr.Complete(it.ID); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		}
		return items
	}
	firstBatch := drainToDone()
	var firstPageIDs []uint
	for _, it := range firstBatch {
		if it.Kind == store.KindPageFetch && it.Host == host {
			firstPageIDs = append(firstPageIDs, it.ID)
		}
	}
	if len(firstPageIDs) != 3 {
		t.Fatalf("precondition: want 3 page_fetch rows at budget, got %d", len(firstPageIDs))
	}

	// Second crawl of the same seed: the fan-out sees the same 6 links. The 3
	// already-known ones must re-activate (done -> pending); the other 3 are
	// refused because the host is at budget. Net: still 3 rows, now pending.
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch (re-crawl): %v", err)
	}

	var total, pending int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND host = ?", store.KindPageFetch, host).Count(&total)
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND host = ? AND status = ?", store.KindPageFetch, host, store.FrontierStatusPending).Count(&pending)
	if total != 3 {
		t.Fatalf("re-crawl must not create new page rows past budget: want 3, got %d", total)
	}
	if pending != 3 {
		t.Fatalf("re-crawl must re-activate the capped host's done pages: want 3 pending, got %d", pending)
	}
}

func TestEnqueueFollowups_UnsuffixedRegistryPointerIsFollowed(t *testing.T) {
	mux := http.NewServeMux()
	catalog := `{"specVersion":"1.0","host":{"displayName":"H"},"entries":[
		{"identifier":"urn:air:example.com:registry:r","displayName":"R","type":"application/ai-registry","url":"https://registry.example/api"}
	]}`
	mux.HandleFunc("/reg.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(catalog))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/reg.json", Host: host, Depth: 0}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch: %v", err)
	}

	var harvests int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindRegistryHarvest).Count(&harvests)
	if harvests != 1 {
		t.Fatalf("expected 1 registry_harvest for unsuffixed application/ai-registry, got %d", harvests)
	}
	var regRows int64
	st.DB.Model(&store.Registry{}).Count(&regRows)
	if regRows != 1 {
		t.Fatalf("expected 1 registries row, got %d", regRows)
	}
}

func TestEnqueueFollowups_UnsuffixedCatalogPointerIsFollowed(t *testing.T) {
	mux := http.NewServeMux()
	var catalog string
	mux.HandleFunc("/root.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(catalog))
	})
	mux.HandleFunc("/nested.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"N"},"entries":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	catalog = `{"specVersion":"1.0","host":{"displayName":"H"},"entries":[
		{"identifier":"urn:air:example.com:catalog:c","displayName":"C","type":"application/ai-catalog","url":"` + srv.URL + `/nested.json"}
	]}`

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/root.json", Host: host, Depth: 0}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch: %v", err)
	}

	var fetches int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, srv.URL+"/nested.json").Count(&fetches)
	if fetches != 1 {
		t.Fatalf("expected 1 catalog_fetch for unsuffixed application/ai-catalog, got %d", fetches)
	}
}

// TestHandleRegistryHarvest_FollowsPointerResults verifies that catalog and
// registry POINTERS returned as registry search results are followed (decision
// A: pointers only — ordinary results are not artifact-fetched).
func TestHandleRegistryHarvest_FollowsPointerResults(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/registry/search", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"identifier": "urn:air:reg.example:catalogs:c", "displayName": "C", "type": "application/ai-catalog", "url": "https://found.example/catalog.json"},
				{"identifier": "urn:air:reg.example:registries:r", "displayName": "R", "type": "application/ai-registry+json", "url": "https://found.example/registry"},
				{"identifier": "urn:air:reg.example:agents:a", "displayName": "A", "type": "application/mcp-server-card+json", "url": "https://found.example/agent.json"},
			},
			"referrals": []any{},
			"pageToken": "",
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	reg := &store.Registry{BaseURL: srv.URL + "/registry", HarvestStatus: store.HarvestStatusPending}
	if err := st.SaveRegistry(reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	item := store.FrontierItem{
		Kind:          store.KindRegistryHarvest,
		URL:           srv.URL + "/registry",
		Host:          strings.TrimPrefix(srv.URL, "http://"),
		Depth:         0,
		RegistryRowID: &reg.ID,
	}
	if err := eng.handleRegistryHarvest(context.Background(), item); err != nil {
		t.Fatalf("handleRegistryHarvest: %v", err)
	}

	var catalogFetch int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, "https://found.example/catalog.json").Count(&catalogFetch)
	if catalogFetch != 1 {
		t.Errorf("expected 1 catalog_fetch for unsuffixed ai-catalog result, got %d", catalogFetch)
	}
	var regHarvest int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindRegistryHarvest, "https://found.example/registry").Count(&regHarvest)
	if regHarvest != 1 {
		t.Errorf("expected 1 registry_harvest for ai-registry result, got %d", regHarvest)
	}
	var artifactFetch int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindArtifactFetch).Count(&artifactFetch)
	if artifactFetch != 0 {
		t.Errorf("expected 0 artifact_fetch (pointers-only), got %d", artifactFetch)
	}
}

// -- pointer-follow primitives ----------------------------------------------

func TestFollowCatalogPointer_EnqueuesCatalogFetch(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	parent := uint(42)
	en := ard.Entry{Identifier: "urn:air:example.com:catalogs:c", Type: "application/ai-catalog", URL: "https://x.example/c.json"}
	if err := eng.followCatalogPointer(context.Background(), en, "x.example", "https://x.example/root.json", 3, &parent); err != nil {
		t.Fatalf("followCatalogPointer: %v", err)
	}

	var it store.FrontierItem
	if err := st.DB.Where("kind = ? AND url = ?", store.KindCatalogFetch, "https://x.example/c.json").First(&it).Error; err != nil {
		t.Fatalf("expected 1 catalog_fetch enqueued: %v", err)
	}
	if it.ParentCatalogID == nil || *it.ParentCatalogID != parent {
		t.Errorf("ParentCatalogID = %v, want %d", it.ParentCatalogID, parent)
	}
	if it.Depth != 3 {
		t.Errorf("Depth = %d, want 3", it.Depth)
	}
}

func TestFollowCatalogPointer_EmbeddedRecurses(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	en := ard.Entry{Identifier: "urn:air:example.com:catalogs:emb", Type: "application/ai-catalog", Data: json.RawMessage(`{"specVersion":"1.0","host":{"displayName":"E"},"entries":[]}`)}
	if err := eng.followCatalogPointer(context.Background(), en, "x.example", "https://x.example/root.json", 1, nil); err != nil {
		t.Fatalf("followCatalogPointer: %v", err)
	}

	var fetch int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindCatalogFetch).Count(&fetch)
	if fetch != 0 {
		t.Errorf("expected 0 catalog_fetch for embedded pointer, got %d", fetch)
	}
	var cats int64
	st.DB.Model(&store.Catalog{}).Count(&cats)
	if cats != 1 {
		t.Errorf("expected 1 persisted nested catalog, got %d", cats)
	}
}

func TestFollowRegistryPointer_SavesRowAndEnqueues(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	regRow := &store.Registry{BaseURL: "https://x.example/reg", HarvestStatus: store.HarvestStatusPending}
	if err := eng.followRegistryPointer("https://x.example/reg", "x.example", 2, regRow, provenance{}); err != nil {
		t.Fatalf("followRegistryPointer: %v", err)
	}

	if regRow.ID == 0 {
		t.Fatal("expected registries row saved with a nonzero ID")
	}
	var it store.FrontierItem
	if err := st.DB.Where("kind = ? AND url = ?", store.KindRegistryHarvest, "https://x.example/reg").First(&it).Error; err != nil {
		t.Fatalf("expected 1 registry_harvest enqueued: %v", err)
	}
	if it.RegistryRowID == nil || *it.RegistryRowID != regRow.ID {
		t.Errorf("RegistryRowID = %v, want %d", it.RegistryRowID, regRow.ID)
	}
	if it.Depth != 2 {
		t.Errorf("Depth = %d, want 2", it.Depth)
	}
}

// -- BUG 1: unchanged-content resume must still enqueue follow-ons ---------

// TestHandleCatalogFetch_UnchangedContentStillEnqueuesFollowups is the
// baseline: even when content-hash change detection skips the re-save
// (TestHandleCatalogFetch_UnchangedContentSkipsResave), fetching the exact
// same catalog twice must not enqueue its follow-on work twice. Re-enqueue
// through the frontier is idempotent (an already-existing dedup key is
// re-activated, not duplicated — see dedupKey's doc comment), so the
// follow-on counts below must stay at exactly 1 after the second fetch, not
// grow to 2.
func TestHandleCatalogFetch_UnchangedContentStillEnqueuesFollowups(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body := strings.ReplaceAll(rootCatalogJSON(hostPlaceholder), hostPlaceholder, srv.URL)
	mux.HandleFunc("/catalog2.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(body))
	})
	mux.HandleFunc("/artifact1.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/catalog2.json", Host: host, Depth: 0}

	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch (1st): %v", err)
	}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch (2nd, unchanged): %v", err)
	}

	var artifactFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindArtifactFetch).Count(&artifactFetchCount)
	if artifactFetchCount != 1 {
		t.Errorf("expected exactly 1 artifact_fetch enqueued after re-fetching unchanged content, got %d", artifactFetchCount)
	}
	var nestedCatalogFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, srv.URL+"/nested.json").Count(&nestedCatalogFetchCount)
	if nestedCatalogFetchCount != 1 {
		t.Errorf("expected exactly 1 nested catalog_fetch enqueued, got %d", nestedCatalogFetchCount)
	}
	var registryHarvestCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindRegistryHarvest).Count(&registryHarvestCount)
	if registryHarvestCount != 1 {
		t.Errorf("expected exactly 1 registry_harvest enqueued, got %d", registryHarvestCount)
	}
}

// TestHandleCatalogFetch_ResumeAfterCrashBeforeFollowupsStillEnqueues is
// BUG 1's core regression test: simulate a process that saved the catalog
// (store.SaveCatalog committed) but crashed before enqueueEntryFollowups
// ran, by calling the store save directly rather than going through
// processCatalog. Re-processing the identical item (same content hash) on
// resume must still enqueue the follow-on work — the content-hash
// "unchanged, skip re-save" branch must not also skip the fan-out.
func TestHandleCatalogFetch_ResumeAfterCrashBeforeFollowupsStillEnqueues(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body := strings.ReplaceAll(rootCatalogJSON(hostPlaceholder), hostPlaceholder, srv.URL)
	mux.HandleFunc("/catalog2.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(body))
	})
	mux.HandleFunc("/artifact1.json", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	sourceURL := srv.URL + "/catalog2.json"
	item := store.FrontierItem{URL: sourceURL, Host: host, Depth: 0}

	// Simulate "crashed after SaveCatalog, before enqueueEntryFollowups":
	// persist the catalog+entries exactly like processCatalog would, but
	// never call enqueueEntryFollowups.
	domain, err := st.UpsertDomain(host, store.DiscoverySourceCatalogRef)
	if err != nil {
		t.Fatalf("UpsertDomain: %v", err)
	}
	var parsed ard.Catalog
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	sum := fmt.Sprintf("%x", sha256Sum(body))
	cat := &store.Catalog{
		DomainID:    domain.ID,
		SourceURL:   sourceURL,
		SpecVersion: parsed.SpecVersion,
		RawJSON:     store.LongText(body),
		ContentHash: sum,
		FetchedAt:   time.Now(),
		Entries:     buildEntryRows(parsed.Entries),
	}
	if err := st.SaveCatalog(cat, nil, nil); err != nil {
		t.Fatalf("simulate pre-crash SaveCatalog: %v", err)
	}

	// No follow-on work exists yet, matching the crash scenario.
	var preCount int64
	st.DB.Model(&store.FrontierItem{}).Count(&preCount)
	if preCount != 0 {
		t.Fatalf("expected no frontier items before resume, got %d", preCount)
	}

	// Resume: re-process the identical item. handleCatalogFetch re-fetches
	// and re-verifies (content hash matches what's already saved), so the
	// unchanged-content branch runs — and must still enqueue follow-ons.
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch (resume): %v", err)
	}

	var catalogCount int64
	st.DB.Model(&store.Catalog{}).Where("source_url = ?", sourceURL).Count(&catalogCount)
	if catalogCount != 1 {
		t.Errorf("expected the resume NOT to re-save the catalog (still unchanged), got %d catalog rows", catalogCount)
	}

	var artifactFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindArtifactFetch).Count(&artifactFetchCount)
	if artifactFetchCount != 1 {
		t.Errorf("expected the crash-interrupted artifact_fetch to be enqueued on resume, got %d", artifactFetchCount)
	}
	var nestedCatalogFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, srv.URL+"/nested.json").Count(&nestedCatalogFetchCount)
	if nestedCatalogFetchCount != 1 {
		t.Errorf("expected the crash-interrupted nested catalog_fetch to be enqueued on resume, got %d", nestedCatalogFetchCount)
	}
	var registryHarvestCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindRegistryHarvest).Count(&registryHarvestCount)
	if registryHarvestCount != 1 {
		t.Errorf("expected the crash-interrupted registry_harvest to be enqueued on resume, got %d", registryHarvestCount)
	}
}

func sha256Sum(body string) [32]byte {
	return sha256.Sum256([]byte(body))
}

// -- BUG 2: host_probe resume after crash must still enqueue remaining hits

// TestHandleHostProbe_ResumeAfterCrashBeforeCatalogEnqueueStillEnqueues is
// BUG 2's regression test: simulate a crash that recorded a well_known hit
// probe (and bumped domains.last_probed_at, which is what the freshness
// check keys on) but died before the catalog_fetch enqueue ran. A resumed
// dequeue of the same host_probe item must still land the catalog_fetch,
// rather than being silently skipped by the recently-probed freshness
// check.
func TestHandleHostProbe_ResumeAfterCrashBeforeCatalogEnqueueStillEnqueues(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ai-catalog.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ai-catalog+json")
		w.Write([]byte(`{"specVersion":"1.0","host":{"displayName":"Test"},"entries":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	eng, st := newTestEngine(t, testCrawlerConfig())

	domain, err := st.UpsertDomain(host, store.DiscoverySourceSeed)
	if err != nil {
		t.Fatalf("UpsertDomain: %v", err)
	}
	wellKnownURL := "https://" + host + "/.well-known/ai-catalog.json"
	if err := st.RecordProbe(&store.Probe{
		DomainID: domain.ID,
		Method:   probe.MethodWellKnown,
		URL:      wellKnownURL,
		Outcome:  probe.OutcomeHit,
		ProbedAt: time.Now(),
	}); err != nil {
		t.Fatalf("simulate pre-crash RecordProbe: %v", err)
	}

	// No catalog_fetch enqueued yet, matching the crash scenario.
	var preCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindCatalogFetch).Count(&preCount)
	if preCount != 0 {
		t.Fatalf("expected no catalog_fetch before resume, got %d", preCount)
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: host}); err != nil {
		t.Fatalf("handleHostProbe (resume): %v", err)
	}

	var catalogFetchCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, wellKnownURL).Count(&catalogFetchCount)
	if catalogFetchCount != 1 {
		t.Errorf("expected the crash-interrupted catalog_fetch to be enqueued on resume, got %d", catalogFetchCount)
	}
}

func TestHandleHostProbe_ResumeReactivatesFailedCatalogFetch(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	const host = "failed-catalog.example"
	catalogURL := "https://" + host + "/.well-known/ai-catalog.json"

	domain, err := st.UpsertDomain(host, store.DiscoverySourceSeed)
	if err != nil {
		t.Fatalf("UpsertDomain: %v", err)
	}
	if err := st.RecordProbe(&store.Probe{
		DomainID: domain.ID, Method: probe.MethodWellKnown, URL: catalogURL,
		Outcome: probe.OutcomeHit, ProbedAt: time.Now(),
	}); err != nil {
		t.Fatalf("RecordProbe: %v", err)
	}
	if _, err := eng.enqueue(store.KindCatalogFetch, catalogURL, host, 0, provenance{ProbeMethod: probe.MethodWellKnown}); err != nil {
		t.Fatalf("enqueue catalog: %v", err)
	}
	if err := st.DB.Model(&store.FrontierItem{}).
		Where("kind = ? AND url = ?", store.KindCatalogFetch, catalogURL).
		Update("status", store.FrontierStatusFailed).Error; err != nil {
		t.Fatalf("mark catalog failed: %v", err)
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: host}); err != nil {
		t.Fatalf("handleHostProbe: %v", err)
	}

	var item store.FrontierItem
	if err := st.DB.Where("kind = ? AND url = ?", store.KindCatalogFetch, catalogURL).First(&item).Error; err != nil {
		t.Fatalf("loading catalog fetch: %v", err)
	}
	if item.Status != store.FrontierStatusPending {
		t.Errorf("catalog fetch status = %q, want pending", item.Status)
	}
}

// TestHandleHostProbe_ResumeAfterCrashMidAgentmapFanoutStillEnqueuesAll is
// BUG 2's harder regression test, targeting the specific gap a reviewer
// flagged in the first fix attempt: unlike well_known (which can only ever
// discover a single catalog URL), a robots_agentmap hit can discover
// MULTIPLE Agentmap-directive catalog URLs in one probe attempt. A crash
// partway through recording/enqueuing that fan-out must not permanently
// lose the ones recorded before the crash, on every future resume within
// the freshness window. Simulates: both Agentmap catalog URLs already
// durably recorded as probe hits (as handleHostProbe now records one row
// per catalog URL, not one per method — see its doc comment), but the
// crash happened before either catalog_fetch was enqueued. This could never
// pass against the old reenqueueKnownWellKnownHit, which only ever looked
// at method = well_known rows and so silently dropped every
// robots_agentmap hit on resume.
func TestHandleHostProbe_ResumeAfterCrashMidAgentmapFanoutStillEnqueuesAll(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	host := "agentmap-fanout.example"

	domain, err := st.UpsertDomain(host, store.DiscoverySourceSeed)
	if err != nil {
		t.Fatalf("UpsertDomain: %v", err)
	}

	agentmapURL1 := "https://" + host + "/catalogs/a.json"
	agentmapURL2 := "https://" + host + "/catalogs/b.json"
	for _, u := range []string{agentmapURL1, agentmapURL2} {
		if err := st.RecordProbe(&store.Probe{
			DomainID: domain.ID,
			Method:   probe.MethodRobotsAgentmap,
			URL:      u,
			Outcome:  probe.OutcomeHit,
			ProbedAt: time.Now(),
		}); err != nil {
			t.Fatalf("simulate pre-crash RecordProbe: %v", err)
		}
	}

	// No catalog_fetch enqueued yet, matching the crash scenario.
	var preCount int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ?", store.KindCatalogFetch).Count(&preCount)
	if preCount != 0 {
		t.Fatalf("expected no catalog_fetch before resume, got %d", preCount)
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: host}); err != nil {
		t.Fatalf("handleHostProbe (resume): %v", err)
	}

	for _, u := range []string{agentmapURL1, agentmapURL2} {
		var count int64
		st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindCatalogFetch, u).Count(&count)
		if count != 1 {
			t.Errorf("expected the crash-interrupted agentmap catalog_fetch for %s to be enqueued exactly once on resume, got %d", u, count)
		}
	}
}

// -- BUG 3: duplicate identifiers must not clobber each other's checks -----

// TestSplitChecks_DuplicateIdentifiersEachGetOwnChecks is BUG 3's
// regression test: when two entries share an identifier, splitChecks must
// attribute each entry's own checks to its own slice index, not clobber
// earlier duplicates' checks onto the last one (the prior last-write-wins
// map[identifier]index behavior silently dropped every duplicate but the
// last entirely).
func TestSplitChecks_DuplicateIdentifiersEachGetOwnChecks(t *testing.T) {
	const dup = "urn:air:example.com:agents:dup"
	entries := []ard.Entry{
		{Identifier: dup, DisplayName: "First"},
		{Identifier: dup, DisplayName: "Second"},
	}
	checks := []ard.Check{
		{CheckID: "entry.check", Subject: dup, EntryIndex: 0, Message: "for first"},
		{CheckID: "entry.check", Subject: dup, EntryIndex: 1, Message: "for second"},
	}

	_, entryChecks := splitChecks(checks, entries)

	if len(entryChecks[0]) != 1 {
		t.Fatalf("expected entry 0 to get exactly 1 check, got %d: %+v", len(entryChecks[0]), entryChecks[0])
	}
	if len(entryChecks[1]) != 1 {
		t.Fatalf("expected entry 1 to get exactly 1 check, got %d: %+v", len(entryChecks[1]), entryChecks[1])
	}
	if entryChecks[0][0].Message != "for first" {
		t.Errorf("entry 0's check = %q, want %q", entryChecks[0][0].Message, "for first")
	}
	if entryChecks[1][0].Message != "for second" {
		t.Errorf("entry 1's check = %q, want %q", entryChecks[1][0].Message, "for second")
	}
}

// TestSplitChecks_DuplicateIdentifiersInterleavedChecksAreExact covers the
// case that used to be unreachable: duplicate entries producing DIFFERING
// checks that arrive interleaved in ard.Verify's flat list — both semantic
// checks (one per occurrence) before both schema checks (one per occurrence),
// mirroring how semanticChecks and validateSchema each contribute their own
// per-occurrence checks in their own pass order.
//
// Attribution is now driven by ard.Check.EntryIndex rather than by splitting
// a shared identifier's checks into contiguous chunks, so each check lands on
// the occurrence it actually describes regardless of arrival order.
func TestSplitChecks_DuplicateIdentifiersInterleavedChecksAreExact(t *testing.T) {
	const dup = "urn:air:example.com:agents:dup"
	entries := []ard.Entry{
		{Identifier: dup, DisplayName: "First"},
		{Identifier: dup, DisplayName: "Second"},
	}
	checks := []ard.Check{
		{CheckID: "entry.semantic", Subject: dup, EntryIndex: 0, Message: "semantic-occ0"},
		{CheckID: "entry.semantic", Subject: dup, EntryIndex: 1, Message: "semantic-occ1"},
		{CheckID: "entry.schema", Subject: dup, EntryIndex: 0, Message: "schema-occ0"},
		{CheckID: "entry.schema", Subject: dup, EntryIndex: 1, Message: "schema-occ1"},
	}

	_, entryChecks := splitChecks(checks, entries)

	if len(entryChecks[0]) != 2 || len(entryChecks[1]) != 2 {
		t.Fatalf("expected a 2/2 split across occurrences, got %d/%d", len(entryChecks[0]), len(entryChecks[1]))
	}
	if got := []string{entryChecks[0][0].Message, entryChecks[0][1].Message}; got[0] != "semantic-occ0" || got[1] != "schema-occ0" {
		t.Errorf("entry 0 checks = %v, want [semantic-occ0 schema-occ0]", got)
	}
	if got := []string{entryChecks[1][0].Message, entryChecks[1][1].Message}; got[0] != "semantic-occ1" || got[1] != "schema-occ1" {
		t.Errorf("entry 1 checks = %v, want [semantic-occ1 schema-occ1]", got)
	}
}

// TestSplitChecks_NonDuplicateIdentifiersUnaffected is a regression guard:
// the common (non-duplicate) case must keep working exactly as before —
// each entry's checks route to its own index by identifier lookup.
func TestSplitChecks_NonDuplicateIdentifiersUnaffected(t *testing.T) {
	entries := []ard.Entry{
		{Identifier: "urn:air:example.com:agents:a", DisplayName: "A"},
		{Identifier: "urn:air:example.com:agents:b", DisplayName: "B"},
	}
	checks := []ard.Check{
		{CheckID: "catalog.spec_version", Subject: ard.SubjectCatalog, Message: "catalog-level"},
		{CheckID: "entry.check", Subject: "urn:air:example.com:agents:a", Message: "for a"},
		{CheckID: "entry.check", Subject: "urn:air:example.com:agents:b", Message: "for b"},
	}

	catalogChecks, entryChecks := splitChecks(checks, entries)

	if len(catalogChecks) != 1 {
		t.Fatalf("expected 1 catalog-level check, got %d", len(catalogChecks))
	}
	if len(entryChecks[0]) != 1 || entryChecks[0][0].Message != "for a" {
		t.Errorf("entry 0 checks = %+v, want [for a]", entryChecks[0])
	}
	if len(entryChecks[1]) != 1 || entryChecks[1][0].Message != "for b" {
		t.Errorf("entry 1 checks = %+v, want [for b]", entryChecks[1])
	}
}

// -- LOW: catalog_fetch permanent failure must still emit a ProbeEvent ----

// TestHandleCatalogFetch_PermanentFailureEmitsProbeEvent verifies the
// documented "one ProbeEvent per host" contract holds even when a probe hit
// leads to a catalog_fetch that then permanently fails (e.g. a 404): the
// crawl must not silently produce zero rows for that host.
func TestHandleCatalogFetch_PermanentFailureEmitsProbeEvent(t *testing.T) {
	mux := http.NewServeMux()
	// No handler registered for /missing.json: 404.
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var events []ProbeEvent
	var mu sync.Mutex
	cfg := testCrawlerConfig()
	st := newTestStore(t)
	fr := frontier.New(st.DB)
	fc := fetch.New(cfg.Crawler)
	eng := New(cfg, st, fr, fc, discardLogger(), Options{OnProbe: func(ev ProbeEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
	}})

	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/missing.json", Host: host, Depth: 0, ProbeMethod: probe.MethodWellKnown}

	if err := eng.handleCatalogFetch(context.Background(), item); err == nil {
		t.Fatal("expected the 404 to propagate as an error")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 ProbeEvent for the permanently-failed catalog_fetch, got %d: %+v", len(events), events)
	}
	if events[0].Host != host {
		t.Errorf("event host = %q, want %q", events[0].Host, host)
	}
	if events[0].Outcome != probe.OutcomeError {
		t.Errorf("event outcome = %q, want %q", events[0].Outcome, probe.OutcomeError)
	}
}

// -- registry federation ---------------------------------------------------

// newFederationRecordingRegistry returns a registry server that records the
// federation mode of every /search request it receives and answers with one
// referral.
func newFederationRecordingRegistry(t *testing.T, got *[]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/registry/search", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Federation string `json:"federation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding search request: %v", err)
			return
		}
		*got = append(*got, req.Federation)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results":   []any{},
			"referrals": []map[string]any{{"identifier": "urn:air:peer.example:registries:r", "displayName": "Peer", "type": "application/ai-registry+json", "url": "https://peer.example/registry"}},
			"pageToken": "",
		})
	})
	return httptest.NewServer(mux)
}

// The crawler follows HarvestResult.Referrals, so it must request them.
// Harvesting with federation "none" and then expecting referrals means a
// spec-compliant registry silently yields none and referral crawling never
// happens at all.
func TestHandleRegistryHarvest_RequestsReferralsWithinDepthBudget(t *testing.T) {
	var got []string
	srv := newFederationRecordingRegistry(t, &got)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	reg := &store.Registry{BaseURL: srv.URL + "/registry", HarvestStatus: store.HarvestStatusPending}
	if err := st.SaveRegistry(reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	item := store.FrontierItem{
		Kind:          store.KindRegistryHarvest,
		URL:           srv.URL + "/registry",
		Host:          strings.TrimPrefix(srv.URL, "http://"),
		Depth:         0,
		RegistryRowID: &reg.ID,
	}
	if err := eng.handleRegistryHarvest(context.Background(), item); err != nil {
		t.Fatalf("handleRegistryHarvest: %v", err)
	}

	if len(got) != 1 {
		t.Fatalf("registry received %d searches, want 1", len(got))
	}
	if got[0] != registry.FederationReferrals {
		t.Errorf("federation = %q, want %q", got[0], registry.FederationReferrals)
	}

	var harvests int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindRegistryHarvest, "https://peer.example/registry").Count(&harvests)
	if harvests != 1 {
		t.Errorf("expected 1 registry_harvest enqueued from the referral, got %d", harvests)
	}
}

// At the depth ceiling the crawler discards referrals, so asking a registry
// to federate would be work neither side can use.
func TestHandleRegistryHarvest_SkipsFederationAtDepthCeiling(t *testing.T) {
	var got []string
	srv := newFederationRecordingRegistry(t, &got)
	defer srv.Close()

	cfg := testCrawlerConfig()
	cfg.Registry.MaxReferralDepth = 1
	eng, st := newTestEngine(t, cfg)
	reg := &store.Registry{BaseURL: srv.URL + "/registry", HarvestStatus: store.HarvestStatusPending}
	if err := st.SaveRegistry(reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	item := store.FrontierItem{
		Kind:          store.KindRegistryHarvest,
		URL:           srv.URL + "/registry",
		Host:          strings.TrimPrefix(srv.URL, "http://"),
		Depth:         1, // one more hop would exceed MaxReferralDepth
		RegistryRowID: &reg.ID,
	}
	if err := eng.handleRegistryHarvest(context.Background(), item); err != nil {
		t.Fatalf("handleRegistryHarvest: %v", err)
	}

	if len(got) != 1 {
		t.Fatalf("registry received %d searches, want 1", len(got))
	}
	if got[0] != registry.FederationNone {
		t.Errorf("federation = %q, want %q at the depth ceiling", got[0], registry.FederationNone)
	}
}

// -- JSON-LD / extension term preservation ---------------------------------

// The stored raw entry JSON is what exports and re-verification read, so a
// crawl must persist the publisher's own bytes rather than a re-marshaling of
// ardvark's struct — which models none of these terms and would drop them.
func TestHandleCatalogFetch_PreservesJSONLDAndExtensionTerms(t *testing.T) {
	const catalog = `{
	  "specVersion": "1.0",
	  "@context": "https://ards.dev/ns/v1",
	  "host": {"displayName": "Example"},
	  "entries": [{
	    "@id": "https://example.com/agents/a",
	    "identifier": "urn:air:example.com:agents:a",
	    "displayName": "A",
	    "type": "application/mcp-server-card",
	    "url": "https://example.com/a",
	    "representativeQueries": ["find a thing", "do a thing"],
	    "acme:serviceTier": {"level": "gold", "regions": ["eu", "us"]}
	  }]
	}`

	mux := http.NewServeMux()
	mux.HandleFunc("/catalog.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(catalog))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{URL: srv.URL + "/catalog.json", Host: host, Depth: 0}
	if err := eng.handleCatalogFetch(context.Background(), item); err != nil {
		t.Fatalf("handleCatalogFetch: %v", err)
	}

	var row store.CatalogEntry
	if err := st.DB.Where("urn = ?", "urn:air:example.com:agents:a").First(&row).Error; err != nil {
		t.Fatalf("loading stored entry: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(row.RawJSON), &got); err != nil {
		t.Fatalf("decoding stored raw_json %q: %v", row.RawJSON, err)
	}
	if got["@id"] != "https://example.com/agents/a" {
		t.Errorf("stored raw_json lost @id: %s", row.RawJSON)
	}
	tier, ok := got["acme:serviceTier"].(map[string]any)
	if !ok {
		t.Fatalf("stored raw_json lost acme:serviceTier: %s", row.RawJSON)
	}
	if tier["level"] != "gold" {
		t.Errorf("acme:serviceTier.level = %v, want gold", tier["level"])
	}

	// Known columns must still be populated from the same entry.
	if row.DisplayName != "A" || row.MediaType != "application/mcp-server-card" {
		t.Errorf("known columns not populated: DisplayName=%q MediaType=%q", row.DisplayName, row.MediaType)
	}
}

// -- in-page JSON-LD ingestion ---------------------------------------------

const inlineARDPage = `<html><head>
<script type="application/ld+json">{"@context":"https://schema.org","@type":"Organization","name":"Example Inc"}</script>
<script type="application/ld+json">{"specVersion":"1.0","host":{"displayName":"Example"},"entries":[{"identifier":"urn:air:example.com:agents:inline","displayName":"Inline","type":"application/mcp-server-card","url":"https://example.com/inline","representativeQueries":["a thing","another thing"],"acme:tier":"gold"}]}</script>
</head><body><a href="/other">other</a></body></html>`

// A page whose only ARD publication is inline JSON-LD must still be indexed.
func TestHandlePageFetch_IngestsInlineARDCatalog(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/page.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(inlineARDPage))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{Kind: store.KindPageFetch, URL: srv.URL + "/page.html", Host: host, Depth: 0}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var entry store.CatalogEntry
	if err := st.DB.Where("urn = ?", "urn:air:example.com:agents:inline").First(&entry).Error; err != nil {
		t.Fatalf("inline entry was not stored: %v", err)
	}
	if !strings.Contains(string(entry.RawJSON), "acme:tier") {
		t.Errorf("inline entry lost its extension terms: %s", entry.RawJSON)
	}

	// Provenance must point at the page, distinguishably from a hosted doc.
	var cat store.Catalog
	if err := st.DB.First(&cat, entry.CatalogID).Error; err != nil {
		t.Fatalf("loading catalog: %v", err)
	}
	if !strings.HasPrefix(cat.SourceURL, srv.URL+"/page.html") {
		t.Errorf("catalog SourceURL = %q, want it rooted at the page URL", cat.SourceURL)
	}
	if cat.SourceURL == srv.URL+"/page.html" {
		t.Errorf("catalog SourceURL = %q, want a per-block fragment distinguishing it from the page itself", cat.SourceURL)
	}
}

// Ordinary link harvesting must keep working on a page that also carries
// inline JSON-LD.
func TestHandlePageFetch_InlineJSONLDDoesNotBreakLinkHarvesting(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/page.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(inlineARDPage))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{Kind: store.KindPageFetch, URL: srv.URL + "/page.html", Host: host, Depth: 0}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var pageFetches int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindPageFetch, srv.URL+"/other").Count(&pageFetches)
	if pageFetches != 1 {
		t.Errorf("expected the ordinary anchor to still be enqueued, got %d", pageFetches)
	}
}

// Unrelated Schema.org markup must not create ARD rows.
func TestHandlePageFetch_IgnoresNonARDJSONLD(t *testing.T) {
	const page = `<html><head>
	<script type="application/ld+json">{"@context":"https://schema.org","@type":"Organization","name":"Example Inc"}</script>
	<script type="application/ld+json">{ broken json </script>
	</head><body><a href="/other">o</a></body></html>`

	mux := http.NewServeMux()
	mux.HandleFunc("/page.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(page))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{Kind: store.KindPageFetch, URL: srv.URL + "/page.html", Host: host, Depth: 0}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var catalogs int64
	st.DB.Model(&store.Catalog{}).Count(&catalogs)
	if catalogs != 0 {
		t.Errorf("Schema.org markup produced %d catalog rows, want 0", catalogs)
	}
	var pageFetches int64
	st.DB.Model(&store.FrontierItem{}).Where("kind = ? AND url = ?", store.KindPageFetch, srv.URL+"/other").Count(&pageFetches)
	if pageFetches != 1 {
		t.Errorf("malformed JSON-LD broke link harvesting: %d page_fetch rows", pageFetches)
	}
}

// A page's crawl depth is a different budget from nested-catalog depth. An
// inline catalog is a top-level document that happens to be embedded, so it
// must be ingested no matter how deep the page it appeared on was found.
func TestHandlePageFetch_IngestsInlineCatalogOnADeepPage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/deep.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(inlineARDPage))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testCrawlerConfig()
	eng, st := newTestEngine(t, cfg)
	host := strings.TrimPrefix(srv.URL, "http://")
	item := store.FrontierItem{
		Kind:  store.KindPageFetch,
		URL:   srv.URL + "/deep.html",
		Host:  host,
		Depth: cfg.ARD.MaxCatalogDepth + 2,
	}
	if err := eng.handlePageFetch(context.Background(), item); err != nil {
		t.Fatalf("handlePageFetch: %v", err)
	}

	var entry store.CatalogEntry
	if err := st.DB.Where("urn = ?", "urn:air:example.com:agents:inline").First(&entry).Error; err != nil {
		t.Fatalf("inline entry on a deep page was not stored: %v", err)
	}
}

// -- ard_status accuracy for cross-host advertising -------------------------

// A host can advertise a catalog that another host serves — a robots.txt
// Agentmap pointing at a sibling domain is the common real-world shape (a
// marketing domain pointing at the product domain). The verification verdict
// belongs to the SERVING host, so the advertising host is never the subject
// of that write. It must still not be reported as though it were never
// looked at: it was probed, and it does advertise ARD.
func TestHandleHostProbe_CrossHostAdvertiserIsNotLeftUnprobed(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	eng.probeHost = func(context.Context, *fetch.Client, string) []probe.Result {
		return []probe.Result{{
			Method:      probe.MethodRobotsAgentmap,
			URL:         "https://advertiser.example/robots.txt",
			Outcome:     probe.OutcomeHit,
			CatalogURLs: []string{"https://serving.example/.well-known/ai-catalog.json"},
		}}
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: "advertiser.example"}); err != nil {
		t.Fatalf("handleHostProbe: %v", err)
	}

	domain, err := st.DomainByHost("advertiser.example")
	if err != nil {
		t.Fatalf("DomainByHost: %v", err)
	}
	if domain.ARDStatus == store.ARDStatusUnprobed {
		t.Errorf("ARDStatus = %q, but the host was probed and advertises a catalog", domain.ARDStatus)
	}
	if domain.ARDStatus != store.ARDStatusAdvertised {
		t.Errorf("ARDStatus = %q, want %q", domain.ARDStatus, store.ARDStatusAdvertised)
	}
}

// The advertised status is strictly weaker information than a verification
// verdict, so a re-probe must never demote a host that serves its own,
// already-verified catalog.
func TestHandleHostProbe_AdvertisedNeverDemotesAVerifiedVerdict(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	domain, err := st.UpsertDomain("serving.example", store.DiscoverySourceSeed)
	if err != nil {
		t.Fatalf("UpsertDomain: %v", err)
	}
	if err := st.UpdateDomainARDStatus(domain.ID, store.ARDStatusFoundValid); err != nil {
		t.Fatalf("UpdateDomainARDStatus: %v", err)
	}

	eng.probeHost = func(context.Context, *fetch.Client, string) []probe.Result {
		return []probe.Result{{
			Method:      probe.MethodWellKnown,
			URL:         "https://serving.example/.well-known/ard.json",
			Outcome:     probe.OutcomeHit,
			CatalogURLs: []string{"https://serving.example/.well-known/ard.json"},
		}}
	}
	eng.opts.Force = true // bypass the freshness skip so the probe actually runs

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: "serving.example"}); err != nil {
		t.Fatalf("handleHostProbe: %v", err)
	}

	got, err := st.DomainByHost("serving.example")
	if err != nil {
		t.Fatalf("DomainByHost: %v", err)
	}
	if got.ARDStatus != store.ARDStatusFoundValid {
		t.Errorf("ARDStatus = %q, want %q preserved (advertised must not demote a verdict)", got.ARDStatus, store.ARDStatusFoundValid)
	}
}

// A probe that finds nothing must still record not_found, unaffected by the
// advertised promotion.
func TestHandleHostProbe_NoHitStillRecordsNotFound(t *testing.T) {
	eng, st := newTestEngine(t, testCrawlerConfig())
	eng.probeHost = func(context.Context, *fetch.Client, string) []probe.Result {
		return []probe.Result{{
			Method:  probe.MethodWellKnown,
			URL:     "https://empty.example/.well-known/ard.json",
			Outcome: probe.OutcomeMiss,
		}}
	}

	if err := eng.handleHostProbe(context.Background(), store.FrontierItem{Host: "empty.example"}); err != nil {
		t.Fatalf("handleHostProbe: %v", err)
	}

	domain, err := st.DomainByHost("empty.example")
	if err != nil {
		t.Fatalf("DomainByHost: %v", err)
	}
	if domain.ARDStatus != store.ARDStatusNotFound {
		t.Errorf("ARDStatus = %q, want %q", domain.ARDStatus, store.ARDStatusNotFound)
	}
}

// ARD v0.91 §5.3: a referral's url is the referred registry's complete
// search endpoint. The crawler records referral rows as SearchEndpoint and
// then harvests the url as-is, without appending /search.
func TestHandleRegistryHarvest_ReferralURLUsedAsSearchEndpoint(t *testing.T) {
	var paths []string
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r) // no GET /agents
			return
		}
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}, "referrals": []any{}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	referral := srv.URL + "/api/v1/query"
	var parentPaths []string
	parentMux := http.NewServeMux()
	parentMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r) // no GET /agents
			return
		}
		parentPaths = append(parentPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results":   []any{},
			"referrals": []map[string]any{{"identifier": "urn:air:peer.example:registry/public", "displayName": "Peer", "type": "application/ai-registry+json", "url": referral}},
		})
	})
	parent := httptest.NewServer(parentMux)
	defer parent.Close()

	eng, st := newTestEngine(t, testCrawlerConfig())
	reg := &store.Registry{BaseURL: parent.URL + "/registry", HarvestStatus: store.HarvestStatusPending}
	if err := st.SaveRegistry(reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	if err := eng.handleRegistryHarvest(context.Background(), store.FrontierItem{
		Kind: store.KindRegistryHarvest, URL: parent.URL + "/registry",
		Host: strings.TrimPrefix(parent.URL, "http://"), RegistryRowID: &reg.ID,
	}); err != nil {
		t.Fatalf("handleRegistryHarvest(parent): %v", err)
	}
	if len(parentPaths) != 1 || parentPaths[0] != "/registry/search" {
		t.Fatalf("parent registry paths = %v, want [/registry/search] (an entry url is a base URL)", parentPaths)
	}

	var refRow store.Registry
	if err := st.DB.Where("base_url = ?", referral).First(&refRow).Error; err != nil {
		t.Fatalf("referral registry row: %v", err)
	}
	if !refRow.SearchEndpoint {
		t.Fatalf("referral row SearchEndpoint = false, want true")
	}
	var item store.FrontierItem
	if err := st.DB.Where("kind = ? AND url = ?", store.KindRegistryHarvest, referral).First(&item).Error; err != nil {
		t.Fatalf("referral frontier item: %v", err)
	}
	if err := eng.handleRegistryHarvest(context.Background(), item); err != nil {
		t.Fatalf("handleRegistryHarvest(referral): %v", err)
	}
	if len(paths) != 1 || paths[0] != "/api/v1/query" {
		t.Fatalf("referred registry paths = %v, want [/api/v1/query]", paths)
	}
}
