package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
)

func newTestRouter(t *testing.T) (chi.Router, *Engine, *Store) {
	t.Helper()
	_, store := openTestSQLite(t)
	engine, err := NewEngine(store)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	r := chi.NewRouter()
	RegisterRoutes(r, engine)
	return r, engine, store
}

func doJSONReq(t *testing.T, r http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case string:
			buf.WriteString(v)
		default:
			if err := json.NewEncoder(&buf).Encode(v); err != nil {
				t.Fatalf("encode req body: %v", err)
			}
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestHandlers_AllEightEndpointsValidationAndHotReload(t *testing.T) {
	r, engine, store := newTestRouter(t)

	// 1. POST /api/memory/pin — create new pinned memory (201) + validation (400).
	rec := doJSONReq(t, r, http.MethodPost, "/api/memory/pin", map[string]any{
		"project_id": "proj-api",
		"content":    "Always run go test -race before merge in internal/memory/store.go",
		"tags":       []string{"testing", "sqlite"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/memory/pin status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created MemoryItemResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode pin response: %v", err)
	}
	if created.Memory.ID == "" || !created.Memory.Pinned || created.Memory.Scope != ScopePinned {
		t.Fatalf("unexpected created memory: %+v", created.Memory)
	}

	// Create an episodic memory directly in store, then pin it by ID via POST /api/memory/pin.
	ep, err := store.Upsert(context.Background(), UpsertMemoryInput{
		ProjectID: "proj-api",
		Scope:     ScopeEpisodic,
		Content:   "Fixed SQLITE_BUSY: database locked via busy_timeout=5000",
		Tags:      []string{"error-fix"},
	})
	if err != nil {
		t.Fatalf("seed episodic: %v", err)
	}
	rec = doJSONReq(t, r, http.MethodPost, "/api/memory/pin", map[string]any{"id": ep.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/memory/pin by ID status=%d body=%s", rec.Code, rec.Body.String())
	}
	var promoted MemoryItemResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &promoted)
	if !promoted.Memory.Pinned || promoted.Memory.Scope != ScopePinned {
		t.Fatalf("expected promoted pinned memory, got %+v", promoted.Memory)
	}

	// Pin validation errors & 404.
	if code := doJSONReq(t, r, http.MethodPost, "/api/memory/pin", "{bad json").Code; code != http.StatusBadRequest {
		t.Fatalf("bad JSON pin status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPost, "/api/memory/pin", map[string]any{"content": "   "}).Code; code != http.StatusBadRequest {
		t.Fatalf("empty content pin status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPost, "/api/memory/pin", map[string]any{"content": "x", "scope": "bogus"}).Code; code != http.StatusBadRequest {
		t.Fatalf("invalid scope pin status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPost, "/api/memory/pin", map[string]any{"id": "999999"}).Code; code != http.StatusNotFound {
		t.Fatalf("missing ID pin status=%d, want 404", code)
	}

	// 2. GET /api/memory — list & filter + validation.
	rec = doJSONReq(t, r, http.MethodGet, "/api/memory?project_id=proj-api&scope=pinned", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp MemoryListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listResp.Total != 2 || len(listResp.Memories) != 2 || len(listResp.Projects) != 1 || listResp.Projects[0] != "proj-api" {
		t.Fatalf("unexpected list response: %+v", listResp)
	}
	if code := doJSONReq(t, r, http.MethodGet, "/api/memory?scope=invalid", nil).Code; code != http.StatusBadRequest {
		t.Fatalf("invalid scope list status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodGet, "/api/memory?limit=-5", nil).Code; code != http.StatusBadRequest {
		t.Fatalf("negative limit status=%d, want 400", code)
	}

	// 3. GET /api/memory/search — punctuation-safe FTS5 search.
	searchURL := "/api/memory/search?project_id=proj-api&q=" + url.QueryEscape(`internal/memory/store.go "go test -race" :`)
	rec = doJSONReq(t, r, http.MethodGet, searchURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory/search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var searchResp MemorySearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if searchResp.Total != 1 || searchResp.Memories[0].ID != created.Memory.ID {
		t.Fatalf("unexpected search response: %+v", searchResp)
	}

	// 4. PATCH /api/memory/{id} — edit content, tags, unpin + 400/404.
	rec = doJSONReq(t, r, http.MethodPatch, "/api/memory/"+ep.ID, map[string]any{
		"pinned":  false,
		"content": "Updated SQLITE_BUSY fix note",
		"tags":    []string{"sqlite", "resolved"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/memory/{id} status=%d body=%s", rec.Code, rec.Body.String())
	}
	var patched MemoryItemResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &patched)
	if patched.Memory.Pinned || patched.Memory.Scope != ScopeEpisodic || patched.Memory.Content != "Updated SQLITE_BUSY fix note" {
		t.Fatalf("unexpected patched memory: %+v", patched.Memory)
	}
	if code := doJSONReq(t, r, http.MethodPatch, "/api/memory/"+ep.ID, map[string]any{"content": "   "}).Code; code != http.StatusBadRequest {
		t.Fatalf("empty content patch status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPatch, "/api/memory/"+ep.ID, map[string]any{"scope": "nope"}).Code; code != http.StatusBadRequest {
		t.Fatalf("invalid scope patch status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPatch, "/api/memory/999999", map[string]any{"pinned": true}).Code; code != http.StatusNotFound {
		t.Fatalf("missing ID patch status=%d, want 404", code)
	}

	// 5. GET /api/memory/stats.
	if err := engine.RecordTelemetry(context.Background(), TelemetryEvent{
		SessionID:            "s-api",
		ProjectID:            "proj-api",
		RawInputTokens:       12000,
		ForwardedInputTokens: 8000,
		CachedTokens:         4000,
		ProxyLatencyMs:       5,
	}); err != nil {
		t.Fatalf("RecordTelemetry: %v", err)
	}
	rec = doJSONReq(t, r, http.MethodGet, "/api/memory/stats", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory/stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	var stats StatsSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if stats.TotalRequests != 1 || stats.TokensSaved != 4000 || len(stats.Projects) != 1 || stats.Projects[0].MemoryCount != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// 6 & 7. GET & PATCH /api/memory/config + live hot-reload verification.
	rec = doJSONReq(t, r, http.MethodGet, "/api/memory/config", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory/config status=%d", rec.Code)
	}
	var cfgBefore RuntimeConfig
	_ = json.Unmarshal(rec.Body.Bytes(), &cfgBefore)
	if !cfgBefore.Enabled || !cfgBefore.ShadowMode {
		t.Fatalf("expected default enabled=true shadow_mode=true, got %+v", cfgBefore)
	}

	rec = doJSONReq(t, r, http.MethodPatch, "/api/memory/config", map[string]any{
		"shadow_mode":          false,
		"compaction_threshold": 16000,
		"keep_recent_turns":    4,
		"max_injected_tokens":  600,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/memory/config status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Verify Engine live config updated immediately without restart.
	liveCfg := engine.GetConfig()
	if liveCfg.ShadowMode != false || liveCfg.CompactionThreshold != 16000 || liveCfg.KeepRecentTurns != 4 || liveCfg.MaxInjectedTokens != 600 {
		t.Fatalf("engine live config not hot-reloaded: %+v", liveCfg)
	}
	// Verify subsequent ProcessRequest immediately reflects active mode (shadow_mode=false).
	procRes, err := engine.ProcessRequest(context.Background(), RequestMeta{ProjectOverride: "proj-api"}, []NormalizedMessage{
		{Role: RoleUser, Content: "Hello"},
	})
	if err != nil {
		t.Fatalf("ProcessRequest after hot-reload: %v", err)
	}
	if procRes.ShadowMode {
		t.Fatal("expected ProcessRequest to immediately run in active mode after PATCH /api/memory/config")
	}

	// Config validation 400 checks.
	if code := doJSONReq(t, r, http.MethodPatch, "/api/memory/config", map[string]any{"compaction_threshold": 500}).Code; code != http.StatusBadRequest {
		t.Fatalf("low compaction_threshold status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPatch, "/api/memory/config", map[string]any{"keep_recent_turns": 0}).Code; code != http.StatusBadRequest {
		t.Fatalf("zero keep_recent_turns status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPatch, "/api/memory/config", map[string]any{"max_injected_tokens": -1}).Code; code != http.StatusBadRequest {
		t.Fatalf("negative max_injected_tokens status=%d, want 400", code)
	}
	if code := doJSONReq(t, r, http.MethodPatch, "/api/memory/config", "not-json").Code; code != http.StatusBadRequest {
		t.Fatalf("bad JSON config status=%d, want 400", code)
	}

	// 8. DELETE /api/memory/{id} (200 then 404).
	rec = doJSONReq(t, r, http.MethodDelete, "/api/memory/"+ep.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/memory/{id} status=%d body=%s", rec.Code, rec.Body.String())
	}
	var delResp MemoryDeleteResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &delResp)
	if !delResp.Deleted || delResp.ID != ep.ID {
		t.Fatalf("unexpected delete response: %+v", delResp)
	}
	if code := doJSONReq(t, r, http.MethodDelete, "/api/memory/"+ep.ID, nil).Code; code != http.StatusNotFound {
		t.Fatalf("second DELETE status=%d, want 404", code)
	}
}

func TestHandlers_UninitializedEngineReturns503(t *testing.T) {
	r := chi.NewRouter()
	RegisterRoutes(r, nil)

	for _, ep := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/memory"},
		{http.MethodGet, "/api/memory/search?q=test"},
		{http.MethodGet, "/api/memory/stats"},
		{http.MethodGet, "/api/memory/config"},
	} {
		rec := doJSONReq(t, r, ep.method, ep.path, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s with nil engine status=%d, want 503", ep.method, ep.path, rec.Code)
		}
	}
}
