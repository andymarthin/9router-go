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
