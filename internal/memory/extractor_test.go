package memory

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func TestExtractCandidates_ConstraintsErrorFixAndFiles(t *testing.T) {
	msgs := []NormalizedMessage{
		{Role: RoleSystem, Content: "You must always use strict typing in system prompt (ignored)."},
		{
			Role: RoleUser,
			Content: strings.Join([]string{
				"Always use Bun for frontend builds in web/.",
				"Never use npm install in this repository.",
				"Don't use CGO drivers for SQLite persistence.",
				"Must use go test -race before committing changes.",
				"Should we always use mocks for SQLite?", // question -> skipped
				"```go\n// always use inside code fence -> skipped\n```",
				"<project-memory scope=\"pinned\">\n- Always use injected block -> skipped\n</project-memory>",
				"Please check internal/memory/store.go with MEMORY_SHADOW_MODE enabled.",
			}, "\n"),
		},
		{
			Role: RoleAssistant,
			ToolCalls: []ToolCallRef{
				{ID: "c1", Name: "read_file", Arguments: `{"path":"internal/memory/store.go"}`},
			},
		},
		{
			Role:       RoleTool,
			ToolCallID: "c1",
			Content:    "goroutine 1 [running]:\nSQLITE_BUSY: database is locked when writing memory_telemetry",
		},
	}

	assistantResp := "The issue was fixed by adding writeMu and PRAGMA busy_timeout=5000 in internal/memory/store.go for MEMORY_SHADOW_MODE."

	candidates := ExtractCandidates(msgs, assistantResp)
	if len(candidates) == 0 {
		t.Fatal("expected extracted candidates, got 0")
	}

	var constraints, errorFixes, fileCtx []string
	for _, c := range candidates {
		if c.Scope != ScopeEpisodic {
			t.Fatalf("expected ScopeEpisodic, got %s", c.Scope)
		}
		for _, tag := range c.Tags {
			switch tag {
			case "constraint":
				constraints = append(constraints, c.Content)
			case "error-fix":
				errorFixes = append(errorFixes, c.Content)
			case "file-context":
				fileCtx = append(fileCtx, c.Content)
			}
		}
	}

	joinedConstraints := strings.Join(constraints, "\n")
	for _, want := range []string{"Always use Bun", "Never use npm", "Don't use CGO", "Must use go test -race"} {
		if !strings.Contains(joinedConstraints, want) {
			t.Fatalf("missing constraint %q in %q", want, joinedConstraints)
		}
	}
	for _, noise := range []string{"Should we always use mocks", "code fence", "injected block", "strict typing in system prompt"} {
		if strings.Contains(joinedConstraints, noise) {
			t.Fatalf("unexpected noise %q extracted in constraints: %q", noise, joinedConstraints)
		}
	}

	if len(errorFixes) != 1 {
		t.Fatalf("expected 1 error-fix candidate, got %d: %v", len(errorFixes), errorFixes)
	}
	if !strings.Contains(errorFixes[0], "SQLITE_BUSY") || !strings.Contains(errorFixes[0], "fixed by adding writeMu") {
		t.Fatalf("unexpected error-fix content: %q", errorFixes[0])
	}

	if len(fileCtx) == 0 {
		t.Fatal("expected file-context candidate for frequently referenced internal/memory/store.go")
	}
	if !strings.Contains(fileCtx[0], "internal/memory/store.go") || !strings.Contains(fileCtx[0], "MEMORY_SHADOW_MODE") {
		t.Fatalf("unexpected file-context content: %q", fileCtx[0])
	}
}

func TestExtractCandidates_SkipsNoiseAndTransientPaths(t *testing.T) {
	msgs := []NormalizedMessage{
		{
			Role: RoleUser,
			Content: strings.Join([]string{
				"ok",
				"thanks!",
				"Check /tmp/scratch.go and /tmp/scratch.go again.",
				"goroutine 42 [running]: never use this stack trace line",
			}, "\n"),
		},
	}

	candidates := ExtractCandidates(msgs, "Looks good, nothing failed.")
	if len(candidates) != 0 {
		t.Fatalf("expected 0 candidates for noisy turn, got %+v", candidates)
	}
}

func TestExtractAsync_DeduplicatesOnConflictAndSkipsSessions(t *testing.T) {
	ctx := context.Background()
	_, store := openTestSQLite(t)

	msgs := []NormalizedMessage{
		{Role: RoleUser, Content: "Always use pure Go SQLite without CGO in this codebase."},
	}

	// Session-* projects must be skipped cleanly.
	var wg sync.WaitGroup
	ExtractAsync(ctx, store, "session-abcdef123456", msgs, "Understood.", &wg)
	wg.Wait()

	all, err := store.List(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("expected 0 memories persisted for session-*, got %d", len(all))
	}

	// Run ExtractAsync twice for the same real project -> ON CONFLICT must deduplicate to 1 row.
	ExtractAsync(ctx, store, "proj-dedup", msgs, "Understood.", &wg)
	wg.Wait()
	ExtractAsync(ctx, store, "proj-dedup", msgs, "Understood.", &wg)
	wg.Wait()

	recs, err := store.List(ctx, ListFilter{ProjectID: "proj-dedup"})
	if err != nil {
		t.Fatalf("List proj-dedup: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected 1 deduplicated memory row, got %d: %+v", len(recs), recs)
	}
}

func hasCandidateTag(c ExtractedCandidate, want string) bool {
	for _, tag := range c.Tags {
		if tag == want {
			return true
		}
	}
	return false
}

func TestExtractCandidates_TerseAndCavemanErrorFix(t *testing.T) {
	t.Run("sqlite busy terse pragma reply", func(t *testing.T) {
		msgs := []NormalizedMessage{
			{
				Role:    RoleUser,
				Content: "SQLITE_BUSY: database is locked during concurrent background memory writes.",
			},
		}
		assistantText := "- PRAGMA busy_timeout=5000: forces cross-connection/cross-process writers to wait up to 5s instead of failing immediately with SQLITE_BUSY."

		got := ExtractCandidates(msgs, assistantText)
		found := false
		for _, c := range got {
			if hasCandidateTag(c, "error-fix") && strings.Contains(c.Content, "SQLITE_BUSY") && strings.Contains(c.Content, "instead of failing") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected error-fix candidate for terse SQLITE_BUSY reply, got: %+v", got)
		}
	})

	t.Run("colon label and prevent clauses", func(t *testing.T) {
		cases := []struct {
			name          string
			userText      string
			assistantText string
		}{
			{
				name:          "solution colon",
				userText:      "Error: connection refused when dialing local Redis.",
				assistantText: "Solution: start redis-server on port 6379 before running integration tests.",
			},
			{
				name:          "caused by",
				userText:      "panic: runtime error: invalid memory address or nil pointer dereference",
				assistantText: "Caused by uninitialized store client during early bootstrap initialization.",
			},
			{
				name:          "to prevent SQLITE_BUSY",
				userText:      "SQLITE_BUSY: database is locked when tests run in parallel.",
				assistantText: "To prevent SQLITE_BUSY, keep a single writer mutex around database mutations.",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := ExtractCandidates([]NormalizedMessage{{Role: RoleUser, Content: tc.userText}}, tc.assistantText)
				found := false
				for _, c := range got {
					if hasCandidateTag(c, "error-fix") {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("expected error-fix candidate, got: %+v", got)
				}
			})
		}
	})

	t.Run("negative non-fix explanation", func(t *testing.T) {
		msgs := []NormalizedMessage{
			{
				Role:    RoleUser,
				Content: "SQLITE_BUSY: database is locked",
			},
		}
		assistantText := "That status code appears whenever two SQLite transactions contend for the write lock at the same time."

		got := ExtractCandidates(msgs, assistantText)
		for _, c := range got {
			if hasCandidateTag(c, "error-fix") {
				t.Fatalf("expected no error-fix candidate for descriptive non-fix reply, got: %+v", c)
			}
		}
	})
}

func TestStoreUpsert_MergesEpisodicFileContextAndPreservesPinned(t *testing.T) {
	ctx := context.Background()
	_, store := openTestSQLite(t)

	const projectID = "proj-file-context-merge"
	const filePath = "internal/memory/engine.go"

	first, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: projectID,
		Scope:     ScopeEpisodic,
		Content:   "Frequently referenced project file: internal/memory/engine.go (config keys: MEMORY_COMPACTION_THRESHOLD, MEMORY_SHADOW_MODE)",
		Tags:      []string{"file-context"},
	})
	if err != nil {
		t.Fatalf("first Upsert: %v", err)
	}

	second, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: projectID,
		Scope:     ScopeEpisodic,
		Content:   "Frequently referenced project file: internal/memory/engine.go (config keys: MEMORY_COMPACTION_THRESHOLD, MEMORY_ENABLED, MEMORY_SHADOW_MODE, MEMORY_MAX_TOKENS)",
		Tags:      []string{"file-context"},
	})
	if err != nil {
		t.Fatalf("second Upsert: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("expected merged row id %s, got %s", first.ID, second.ID)
	}

	recs, err := store.List(ctx, ListFilter{ProjectID: projectID, Scope: ScopeEpisodic})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected 1 merged episodic row, got %d: %+v", len(recs), recs)
	}

	for _, key := range []string{"MEMORY_COMPACTION_THRESHOLD", "MEMORY_ENABLED", "MEMORY_MAX_TOKENS", "MEMORY_SHADOW_MODE"} {
		if !strings.Contains(recs[0].Content, key) {
			t.Fatalf("expected merged content %q to contain %q", recs[0].Content, key)
		}
	}

	hits, err := store.Search(ctx, ListFilter{ProjectID: projectID, Query: "MEMORY_ENABLED"})
	if err != nil {
		t.Fatalf("Search MEMORY_ENABLED: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != first.ID {
		t.Fatalf("expected FTS5 search hit for merged key on id %s, got %+v", first.ID, hits)
	}

	// Verify pinned file-context row is never overwritten by an episodic upsert.
	pinnedContent := formatFileContextContent("internal/memory/store.go", []string{"MEMORY_PINNED_ONLY"})
	pinned, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: projectID,
		Scope:     ScopePinned,
		Content:   pinnedContent,
		Tags:      []string{"pinned"},
	})
	if err != nil {
		t.Fatalf("pinned Upsert: %v", err)
	}

	episodicSibling, err := store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: projectID,
		Scope:     ScopeEpisodic,
		Content:   formatFileContextContent("internal/memory/store.go", []string{"MEMORY_EPISODIC_NEW"}),
		Tags:      []string{"file-context"},
	})
	if err != nil {
		t.Fatalf("episodic sibling Upsert: %v", err)
	}
	if episodicSibling.ID == pinned.ID {
		t.Fatalf("expected episodic upsert not to overwrite pinned row %s", pinned.ID)
	}

	gotPinned, err := store.GetByID(ctx, pinned.ID)
	if err != nil {
		t.Fatalf("GetByID pinned: %v", err)
	}
	if gotPinned.Scope != ScopePinned || gotPinned.Content != pinnedContent {
		t.Fatalf("pinned row mutated: %+v", gotPinned)
	}
	_ = filePath
}
