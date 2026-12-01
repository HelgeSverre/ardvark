package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// legacyCatalogEntry models catalog_entries as versions before 0.8.0 wrote
// it: URN parts parsed as <publisher>:<namespace...>:<name>, and no urn_kind
// column.
type legacyCatalogEntry struct {
	ID           uint   `gorm:"primarykey"`
	CatalogID    uint   `gorm:"index"`
	URN          string `gorm:"index;size:512"`
	URNPublisher string `gorm:"index;size:255"`
	URNNamespace string `gorm:"size:512"`
	URNName      string `gorm:"size:255"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (legacyCatalogEntry) TableName() string { return "catalog_entries" }

// legacyCatalogID is the catalogs row the seeded legacy entries belong to.
const legacyCatalogID = 990001

// seedLegacyEntries writes the fixed cases plus enough filler rows to cross
// a urnReparseBatch boundary.
func seedLegacyEntries(t *testing.T, db *gorm.DB, stamp time.Time) {
	t.Helper()
	if err := db.Migrator().DropTable(&legacyCatalogEntry{}); err != nil {
		t.Fatalf("dropping catalog_entries: %v", err)
	}
	if err := db.AutoMigrate(&legacyCatalogEntry{}); err != nil {
		t.Fatalf("creating legacy catalog_entries: %v", err)
	}
	// Real legacy rows belong to a catalog, and AutoMigrate adds the
	// catalog_entries -> catalogs foreign key on server backends.
	if !db.Migrator().HasTable("catalogs") {
		if err := db.Exec("CREATE TABLE catalogs (id bigint PRIMARY KEY)").Error; err != nil {
			t.Fatalf("creating catalogs: %v", err)
		}
	}
	if err := db.Exec("DELETE FROM catalogs WHERE id = ?", legacyCatalogID).Error; err != nil {
		t.Fatalf("clearing legacy catalog: %v", err)
	}
	if err := db.Exec("INSERT INTO catalogs (id) VALUES (?)", legacyCatalogID).Error; err != nil {
		t.Fatalf("inserting legacy catalog: %v", err)
	}
	rows := []legacyCatalogEntry{
		{URN: "urn:air:acme.com:finance:trader", URNPublisher: "acme.com", URNNamespace: "finance", URNName: "trader"},
		{URN: "urn:air:acme.com:weather", URNPublisher: "acme.com", URNName: "weather"},
		{URN: "urn:air:acme.com:tools:search:web", URNPublisher: "acme.com", URNNamespace: "tools:search", URNName: "web"},
		{URN: "not-a-urn"},
	}
	for i := 0; i < urnReparseBatch+5; i++ {
		rows = append(rows, legacyCatalogEntry{
			URN: fmt.Sprintf("urn:air:host.example:skill:s%d", i), URNPublisher: "host.example",
			URNNamespace: "skill", URNName: fmt.Sprintf("s%d", i),
		})
	}
	for i := range rows {
		rows[i].CatalogID = legacyCatalogID
		rows[i].CreatedAt, rows[i].UpdatedAt = stamp, stamp
	}
	if err := db.CreateInBatches(rows, 500).Error; err != nil {
		t.Fatalf("seeding legacy entries: %v", err)
	}
}

// assertReparsedEntries checks that store.Open recomputed urn_name/urn_kind
// under the ARD v0.91 grammar without touching updated_at.
func assertReparsedEntries(t *testing.T, st *Store, stamp time.Time) {
	t.Helper()
	want := map[string][2]string{
		"urn:air:acme.com:finance:trader":   {"finance", "trader"},
		"urn:air:acme.com:weather":          {"weather", ""},
		"urn:air:acme.com:tools:search:web": {"", ""}, // invalid under v0.91: >3 components
		"not-a-urn":                         {"", ""},
		"urn:air:host.example:skill:s1004":  {"skill", "s1004"},
	}
	for urn, parts := range want {
		var e CatalogEntry
		if err := st.DB.Where("urn = ?", urn).First(&e).Error; err != nil {
			t.Fatalf("loading %q: %v", urn, err)
		}
		if e.URNName != parts[0] || e.URNKind != parts[1] {
			t.Errorf("%q: urn_name=%q urn_kind=%q, want %q %q", urn, e.URNName, e.URNKind, parts[0], parts[1])
		}
		if !e.UpdatedAt.Equal(stamp) {
			t.Errorf("%q: updated_at changed to %v, want %v", urn, e.UpdatedAt, stamp)
		}
	}
	var stale int64
	st.DB.Model(&CatalogEntry{}).Where("urn LIKE ? AND urn_kind = ''", "urn:air:host.example:skill:%").Count(&stale)
	if stale != 0 {
		t.Errorf("%d filler rows were not re-parsed", stale)
	}
}

// TestOpen_ReparsesLegacyURNParts reproduces the 0.7.x -> 0.8.0 upgrade:
// store.Open adds urn_kind and recomputes urn_name/urn_kind for every stored
// entry from its urn column.
func TestOpen_ReparsesLegacyURNParts(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "legacy.db")
	stamp := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	raw, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("opening raw sqlite: %v", err)
	}
	seedLegacyEntries(t, raw, stamp)
	if sqlDB, err := raw.DB(); err == nil {
		_ = sqlDB.Close()
	}

	st, err := Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	assertReparsedEntries(t, st, stamp)

	// A second open must not re-run the recompute: urn_kind now exists.
	if err := st.DB.Model(&CatalogEntry{}).Where("urn = ?", "urn:air:acme.com:weather").
		UpdateColumn("urn_name", "edited").Error; err != nil {
		t.Fatalf("editing row: %v", err)
	}
	st2, err := Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("second store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	var e CatalogEntry
	st2.DB.Where("urn = ?", "urn:air:acme.com:weather").First(&e)
	if e.URNName != "edited" {
		t.Errorf("second Open re-parsed URNs (urn_name=%q); the recompute must run once", e.URNName)
	}
}

// The same upgrade on the server backends, when configured.
func TestOpen_ReparsesLegacyURNParts_Matrix(t *testing.T) {
	for _, b := range matrixBackends(t) {
		t.Run(b.driver, func(t *testing.T) {
			stamp := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
			raw := openRawMatrix(t, b)
			seedLegacyEntries(t, raw, stamp)
			st, err := Open(b.driver, b.dsn)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			assertReparsedEntries(t, st, stamp)
		})
	}
}
