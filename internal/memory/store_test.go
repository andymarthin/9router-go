package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

func openTestSQLite(t *testing.T) (*sql.DB, *Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "memory_test.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return db, store
}

func TestStore_EnsureSchemaIdempotentAndAdditive(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "additive.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	// Pre-populate an unrelated upstream table to prove schema init is strictly additive.
	if _, err := db.Exec(`CREATE TABLE upstream_settings (k TEXT PRIMARY KEY, v TEXT); INSERT INTO upstream_settings VALUES ('foo', 'bar');`); err != nil {
		t.Fatalf("seed upstream table: %v", err)
	}

	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	// Idempotent second call.
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema second call: %v", err)
	}

	// Verify PRAGMAs.
	var journalMode string
	if err := db.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	var busyTimeout int
	if err := db.QueryRow(`PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busyTimeout)
	}

	// Verify all required schema objects exist.
	objects := map[string]string{
		"memories":                  "table",
		"memories_fts":              "table",
		"memory_telemetry":          "table",
		"memory_config":             "table",
		"idx_memories_project_hash": "index",
		"memories_ai":               "trigger",
		"memories_ad":               "trigger",
		"memories_au":               "trigger",
	}
	for name, typ := range objects {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ? AND type = ?`, name, typ).Scan(&count); err != nil {
			t.Fatalf("sqlite_master lookup %s: %v", name, err)
		}
		if count != 1 {
			t.Fatalf("expected %s %q to exist in sqlite_master, count=%d", typ, name, count)
		}
	}

	// Verify pre-existing upstream table data is untouched.
	var val string
	if err := db.QueryRow(`SELECT v FROM upstream_settings WHERE k = 'foo'`).Scan(&val); err != nil || val != "bar" {
		t.Fatalf("upstream_settings corrupted: val=%q err=%v", val, err)
	}
}

func TestStore_UpsertDeduplicationAndUpdateDelete(t *testing.T) {
	ctx := context.Background()
	db, store := openTestSQLite(t)

	rec1, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-alpha",
		Scope:     ScopeEpisodic,
		Content:   "Always use Bun instead of npm in web/",
		Tags:      []string{"constraint"},
	})
	if err != nil {
		t.Fatalf("Upsert #1: %v", err)
	}

	// Backdate last_used_at so we can verify ON CONFLICT refreshes it.
	if _, err := db.Exec(`UPDATE memories SET last_used_at = datetime('now', '-10 days') WHERE id = ?`, rec1.ID); err != nil {
		t.Fatalf("backdate last_used_at: %v", err)
	}
	backdated, err := store.GetByID(ctx, rec1.ID)
	if err != nil {
		t.Fatalf("GetByID backdated: %v", err)
	}

	// Upsert equivalent content (different whitespace/casing) with pinned promotion & new tag.
	rec2, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-alpha",
		Scope:     ScopePinned,
		Content:   "  always   use   bun instead of npm in web/ ",
		Tags:      []string{"constraint", "tooling"},
	})
	if err != nil {
		t.Fatalf("Upsert #2: %v", err)
	}
	if rec2.ID != rec1.ID {
		t.Fatalf("expected dedup to preserve ID %s, got %s", rec1.ID, rec2.ID)
	}
	if !rec2.LastUsedAt.After(backdated.LastUsedAt) {
		t.Fatalf("expected last_used_at to refresh: before=%v after=%v", backdated.LastUsedAt, rec2.LastUsedAt)
	}
	if rec2.Scope != ScopePinned || !rec2.Pinned {
		t.Fatalf("expected scope promotion to pinned, got scope=%s pinned=%v", rec2.Scope, rec2.Pinned)
	}

	// Different project with identical content must create a distinct record.
	recOther, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-beta",
		Scope:     ScopeEpisodic,
		Content:   "Always use Bun instead of npm in web/",
	})
	if err != nil {
		t.Fatalf("Upsert other project: %v", err)
	}
	if recOther.ID == rec1.ID {
		t.Fatalf("different project must not collide on ID %s", rec1.ID)
	}

	// Update content + unpin and verify FTS5 update trigger reflects new content.
	newContent := "Strictly run vitest with bunx inside web/"
	unpin := false
	updated, err := store.Update(ctx, rec1.ID, UpdateMemoryInput{
		Content: &newContent,
		Pinned:  &unpin,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Scope != ScopeEpisodic || updated.Pinned {
		t.Fatalf("expected unpinned episodic scope, got %s / %v", updated.Scope, updated.Pinned)
	}
	found, err := store.Search(ctx, ListFilter{ProjectID: "proj-alpha", Query: "vitest bunx"})
	if err != nil {
		t.Fatalf("Search after update: %v", err)
	}
	if len(found) != 1 || found[0].ID != rec1.ID {
		t.Fatalf("expected updated FTS5 hit for %s, got %+v", rec1.ID, found)
	}

	// Delete and verify FTS5 delete trigger + ErrMemoryNotFound.
	if err := store.Delete(ctx, rec1.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.Delete(ctx, rec1.ID); !errors.Is(err, ErrMemoryNotFound) {
		t.Fatalf("second Delete err = %v, want ErrMemoryNotFound", err)
	}
	afterDel, err := store.Search(ctx, ListFilter{ProjectID: "proj-alpha", Query: "vitest"})
	if err != nil {
		t.Fatalf("Search after delete: %v", err)
	}
	if len(afterDel) != 0 {
		t.Fatalf("expected 0 results after delete, got %d", len(afterDel))
	}
}

func TestStore_HybridRetrievalRankingDecayBoostBudgetAndIsolation(t *testing.T) {
	ctx := context.Background()
	db, store := openTestSQLite(t)

	// 1. Recency decay: two identically relevant episodic memories, one 90 days old, one fresh.
	oldRec, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-rank",
		Scope:     ScopeEpisodic,
		Content:   "Redis cluster connection pooling timeout troubleshooting note alpha",
		Tags:      []string{"redis"},
	})
	if err != nil {
		t.Fatalf("upsert oldRec: %v", err)
	}
	if _, err := db.Exec(`UPDATE memories SET last_used_at = datetime('now', '-90 days') WHERE id = ?`, oldRec.ID); err != nil {
		t.Fatalf("backdate oldRec: %v", err)
	}

	newRec, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-rank",
		Scope:     ScopeEpisodic,
		Content:   "Redis cluster connection pooling timeout troubleshooting note beta",
		Tags:      []string{"redis"},
	})
	if err != nil {
		t.Fatalf("upsert newRec: %v", err)
	}

	// Unrelated episodic memory that must be filtered out.
	_, err = store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-rank",
		Scope:     ScopeEpisodic,
		Content:   "Sourdough fermentation schedule requires 14 hours cold proofing at 4C",
		Tags:      []string{"baking"},
	})
	if err != nil {
		t.Fatalf("upsert unrelated: %v", err)
	}

	res, err := store.Retrieve(ctx, RetrieveOptions{
		ProjectID: "proj-rank",
		Query:     "Fix Redis cluster connection pooling timeout",
		MaxTokens: 1000,
	})
	if err != nil {
		t.Fatalf("Retrieve recency: %v", err)
	}
	if len(res.Episodic) != 2 {
		t.Fatalf("expected 2 relevant episodic memories (unrelated excluded), got %d: %+v", len(res.Episodic), res.Episodic)
	}
	if res.Episodic[0].ID != newRec.ID || res.Episodic[1].ID != oldRec.ID {
		t.Fatalf("expected newer memory (%s) to outrank 90d-old memory (%s), got [%s, %s]",
			newRec.ID, oldRec.ID, res.Episodic[0].ID, res.Episodic[1].ID)
	}

	// 2. Filename & code identifier boost.
	genericRec, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-boost",
		Scope:     ScopeEpisodic,
		Content:   "Project detection handles git worktree resolution cleanly for repositories",
	})
	if err != nil {
		t.Fatalf("upsert genericRec: %v", err)
	}
	boostedRec, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-boost",
		Scope:     ScopeEpisodic,
		Content:   "ResolveProjectID in internal/memory/project.go handles git worktree resolution",
	})
	if err != nil {
		t.Fatalf("upsert boostedRec: %v", err)
	}

	boostRes, err := store.Retrieve(ctx, RetrieveOptions{
		ProjectID: "proj-boost",
		Query:     "Check ResolveProjectID inside internal/memory/project.go for git worktree resolution",
		MaxTokens: 1000,
	})
	if err != nil {
		t.Fatalf("Retrieve boost: %v", err)
	}
	if len(boostRes.Episodic) < 2 {
		t.Fatalf("expected >=2 episodic matches, got %d", len(boostRes.Episodic))
	}
	if boostRes.Episodic[0].ID != boostedRec.ID {
		t.Fatalf("expected filename/ident boosted memory (%s) to outrank generic (%s), got %s first",
			boostedRec.ID, genericRec.ID, boostRes.Episodic[0].ID)
	}

	// 3. Budget cap (max_injected_tokens).
	for i := 0; i < 6; i++ {
		_, err := store.Upsert(ctx, UpsertMemoryInput{
			ProjectID: "proj-budget",
			Scope:     ScopePinned,
			Content:   fmt.Sprintf("Pinned architectural rule #%d: %s", i, strings.Repeat("constraint ", 30)),
		})
		if err != nil {
			t.Fatalf("upsert budget %d: %v", i, err)
		}
	}
	budgetRes, err := store.Retrieve(ctx, RetrieveOptions{
		ProjectID: "proj-budget",
		Query:     "constraint",
		MaxTokens: 200,
	})
	if err != nil {
		t.Fatalf("Retrieve budget: %v", err)
	}
	if budgetRes.TotalTokens > 200 {
		t.Fatalf("TotalTokens=%d exceeded MaxTokens=200", budgetRes.TotalTokens)
	}
	if len(budgetRes.Pinned) == 0 || len(budgetRes.Pinned) >= 6 {
		t.Fatalf("expected partial budget-capped pinned set, got %d", len(budgetRes.Pinned))
	}

	// 4. Session-* global-only scope isolation.
	_, err = store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: DefaultProjectID,
		Scope:     ScopeGlobal,
		Content:   "Global style rule: always write concise commit messages",
	})
	if err != nil {
		t.Fatalf("upsert global: %v", err)
	}
	_, err = store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-secret",
		Scope:     ScopePinned,
		Content:   "Secret project-only pinned credential architecture note",
	})
	if err != nil {
		t.Fatalf("upsert proj-secret pinned: %v", err)
	}
	_, err = store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-secret",
		Scope:     ScopeEpisodic,
		Content:   "Secret project-only episodic note about commit messages",
	})
	if err != nil {
		t.Fatalf("upsert proj-secret episodic: %v", err)
	}

	sessRes, err := store.Retrieve(ctx, RetrieveOptions{
		ProjectID:     "session-deadbeef1234",
		Query:         "commit messages secret architecture",
		MaxTokens:     1000,
		IncludeGlobal: true,
	})
	if err != nil {
		t.Fatalf("Retrieve session: %v", err)
	}
	if len(sessRes.Global) != 1 {
		t.Fatalf("expected 1 global memory for session-*, got %d", len(sessRes.Global))
	}
	if len(sessRes.Pinned) != 0 || len(sessRes.Episodic) != 0 {
		t.Fatalf("session-* must not receive project pinned/episodic memories: pinned=%d episodic=%d",
			len(sessRes.Pinned), len(sessRes.Episodic))
	}
}

func TestStore_PunctuationSafeFTS5Search(t *testing.T) {
	ctx := context.Background()
	_, store := openTestSQLite(t)

	_, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-fts",
		Scope:     ScopeEpisodic,
		Content:   `Fixed internal/memory/store.go error SQLITE_BUSY: "database is locked" on feat/memory-context-pruning`,
		Tags:      []string{"error-fix", "sqlite"},
	})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	trickyQueries := []struct {
		query     string
		wantMatch bool
	}{
		{query: `internal/memory/store.go`, wantMatch: true},
		{query: `feat/memory-context-pruning`, wantMatch: true},
		{query: `SQLITE_BUSY: "database is locked"`, wantMatch: true},
		{query: `"unterminated quote (store.go) -dash :colon *wildcard`, wantMatch: true},
		{query: `NOT OR AND NEAR/5 store.go`, wantMatch: true},
		{query: `"unterminated quote (and) -dash :colon *wildcard`, wantMatch: false},
		{query: `/// --- ::: """`, wantMatch: false},
	}
	for _, tc := range trickyQueries {
		recs, err := store.Search(ctx, ListFilter{ProjectID: "proj-fts", Query: tc.query})
		if err != nil {
			t.Fatalf("Search(%q) returned FTS5 error: %v", tc.query, err)
		}
		if tc.wantMatch && len(recs) == 0 {
			t.Fatalf("Search(%q) expected >=1 match, got 0", tc.query)
		}
	}
}

func TestStore_StatsAndConfigWithEnvDefaults(t *testing.T) {
	ctx := context.Background()
	_, store := openTestSQLite(t)

	// Test MEMORY_* env defaults before any DB override is saved.
	t.Setenv(EnvMemoryEnabled, "false")
	t.Setenv(EnvMemoryShadowMode, "false")
	t.Setenv(EnvMemoryCompactionThreshold, "48000")
	t.Setenv(EnvMemoryKeepRecentTurns, "10")
	t.Setenv(EnvMemoryMaxInjectedTokens, "1500")

	cfg, err := store.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig env: %v", err)
	}
	if cfg.Enabled != false || cfg.ShadowMode != false || cfg.CompactionThreshold != 48000 ||
		cfg.KeepRecentTurns != 10 || cfg.MaxInjectedTokens != 1500 {
		t.Fatalf("env defaults mismatch: %+v", cfg)
	}

	// Persisted config overrides env defaults.
	saved, err := store.SaveConfig(ctx, RuntimeConfig{
		Enabled:             true,
		ShadowMode:          true,
		CompactionThreshold: 20000,
		KeepRecentTurns:     4,
		MaxInjectedTokens:   800,
	})
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	reloaded, err := store.GetConfig(ctx)
	if err != nil {
		t.Fatalf("GetConfig reloaded: %v", err)
	}
	if reloaded != saved {
		t.Fatalf("reloaded=%+v != saved=%+v", reloaded, saved)
	}

	// Invalid config rejected.
	if _, err := store.SaveConfig(ctx, RuntimeConfig{CompactionThreshold: 500, KeepRecentTurns: 4, MaxInjectedTokens: 100}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}

	// Seed memories & telemetry across two projects for GetStats.
	_, _ = store.Upsert(ctx, UpsertMemoryInput{ProjectID: "proj-a", Scope: ScopePinned, Content: "Rule A1"})
	_, _ = store.Upsert(ctx, UpsertMemoryInput{ProjectID: "proj-a", Scope: ScopeEpisodic, Content: "Note A2"})
	_, _ = store.Upsert(ctx, UpsertMemoryInput{ProjectID: "proj-b", Scope: ScopePinned, Content: "Rule B1"})

	events := []TelemetryEvent{
		{SessionID: "s1", ProjectID: "proj-a", RawInputTokens: 10000, ForwardedInputTokens: 6000, CachedTokens: 3000, InjectedMemoryTokens: 200, RedundantRefetchCount: 1, ProxyLatencyMs: 4, ShadowMode: false},
		{SessionID: "s2", ProjectID: "proj-a", RawInputTokens: 20000, ForwardedInputTokens: 14000, CachedTokens: 7000, InjectedMemoryTokens: 150, RedundantRefetchCount: 0, ProxyLatencyMs: 6, ShadowMode: false},
		{SessionID: "s3", ProjectID: "proj-b", RawInputTokens: 5000, ForwardedInputTokens: 5000, CachedTokens: 2500, InjectedMemoryTokens: 100, RedundantRefetchCount: 2, ProxyLatencyMs: 2, ShadowMode: true},
	}
	for _, ev := range events {
		if err := store.RecordTelemetry(ctx, ev); err != nil {
			t.Fatalf("RecordTelemetry: %v", err)
		}
	}

	stats, err := store.GetStats(ctx, "")
	if err != nil {
		t.Fatalf("GetStats all: %v", err)
	}
	if stats.TotalRequests != 3 || stats.RawTokens != 35000 || stats.ForwardedTokens != 25000 ||
		stats.TokensSaved != 10000 || stats.CachedTokens != 12500 || stats.RedundantRefetches != 3 {
		t.Fatalf("unexpected overall stats: %+v", stats)
	}
	if stats.AvgLatencyMs != 4.0 {
		t.Fatalf("AvgLatencyMs = %v, want 4.0", stats.AvgLatencyMs)
	}
	if len(stats.Projects) != 2 {
		t.Fatalf("expected 2 project breakdowns, got %d", len(stats.Projects))
	}
	if stats.Projects[0].ProjectID != "proj-a" || stats.Projects[0].MemoryCount != 2 || stats.Projects[0].PinnedCount != 1 || stats.Projects[0].EpisodicCount != 1 {
		t.Fatalf("unexpected proj-a breakdown: %+v", stats.Projects[0])
	}

	filtered, err := store.GetStats(ctx, "proj-b")
	if err != nil {
		t.Fatalf("GetStats filtered: %v", err)
	}
	if filtered.TotalRequests != 1 || len(filtered.Projects) != 1 || filtered.Projects[0].ProjectID != "proj-b" {
		t.Fatalf("unexpected filtered stats: %+v", filtered)
	}
}

func TestStore_ConcurrencyNoBusyNoRaces(t *testing.T) {
	ctx := context.Background()
	_, store := openTestSQLite(t)

	const workers = 12
	const iters = 15

	var (
		wg       sync.WaitGroup
		asyncWG  sync.WaitGroup
		errMu    sync.Mutex
		errs     []error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		errs = append(errs, err)
		errMu.Unlock()
	}

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			projectID := fmt.Sprintf("proj-race-%d", w%3)
			for i := 0; i < iters; i++ {
				if _, err := store.Upsert(ctx, UpsertMemoryInput{
					ProjectID: projectID,
					Scope:     ScopeEpisodic,
					Content:   fmt.Sprintf("Concurrent worker %d iter %d fixed internal/memory/store.go", w, i),
					Tags:      []string{"race", "store"},
				}); err != nil {
					recordErr(fmt.Errorf("upsert w=%d i=%d: %w", w, i, err))
				}

				if err := store.RecordTelemetry(ctx, TelemetryEvent{
					SessionID:            fmt.Sprintf("sess-%d", w),
					ProjectID:            projectID,
					RawInputTokens:       4000 + i*10,
					ForwardedInputTokens: 3000 + i*10,
					CachedTokens:         1500,
					ProxyLatencyMs:       2,
					ShadowMode:           i%2 == 0,
				}); err != nil {
					recordErr(fmt.Errorf("telemetry w=%d i=%d: %w", w, i, err))
				}

				if _, err := store.Retrieve(ctx, RetrieveOptions{
					ProjectID:     projectID,
					Query:         "internal/memory/store.go concurrent worker",
					MaxTokens:     500,
					IncludeGlobal: true,
				}); err != nil {
					recordErr(fmt.Errorf("retrieve w=%d i=%d: %w", w, i, err))
				}

				if i%5 == 0 {
					if _, err := store.SaveConfig(ctx, RuntimeConfig{
						Enabled:             true,
						ShadowMode:          w%2 == 0,
						CompactionThreshold: 32000 + w*100,
						KeepRecentTurns:     6,
						MaxInjectedTokens:   1000,
					}); err != nil {
						recordErr(fmt.Errorf("saveConfig w=%d i=%d: %w", w, i, err))
					}
				}

				ExtractAsync(ctx, store, projectID, []NormalizedMessage{
					{Role: RoleUser, Content: fmt.Sprintf("Always use WAL mode for worker %d database writes.", w)},
				}, "Done.", &asyncWG)
			}
		}()
	}

	wg.Wait()
	asyncWG.Wait()

	if len(errs) > 0 {
		t.Fatalf("encountered %d concurrent errors (first: %v)", len(errs), errs[0])
	}

	stats, err := store.GetStats(ctx, "")
	if err != nil {
		t.Fatalf("GetStats after race: %v", err)
	}
	if stats.TotalRequests != workers*iters {
		t.Fatalf("TotalRequests = %d, want %d", stats.TotalRequests, workers*iters)
	}
}
