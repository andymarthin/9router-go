package memory

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPruneMessages_PrefixStabilityBelowThreshold(t *testing.T) {
	largeToolOut := strings.Repeat("x", 1200)
	orig := []NormalizedMessage{
		{Role: RoleSystem, Content: "You are a coding assistant.", Raw: json.RawMessage(`{"role":"system","content":"You are a coding assistant."}`)},
		{Role: RoleUser, Content: "Read main.go"},
		{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "call_1", Name: "read_file", Arguments: `{"path":"cmd/main.go"}`}}},
		{Role: RoleTool, ToolCallID: "call_1", Content: largeToolOut},
		{Role: RoleUser, Content: "Thanks"},
		{Role: RoleAssistant, Content: "Welcome"},
	}

	res := PruneMessages("sess-below", orig, PruneOptions{
		CompactionThreshold: 32000,
		KeepRecentTurns:     1,
		MaxToolOutputChars:  500,
	}, NewSessionTracker())

	if res.Modified {
		t.Fatal("expected Modified == false below compaction_threshold")
	}
	if res.PrunedToolOutputs != 0 {
		t.Fatalf("PrunedToolOutputs = %d, want 0", res.PrunedToolOutputs)
	}
	if res.ForwardedInputTokens != res.RawInputTokens {
		t.Fatalf("ForwardedInputTokens=%d != RawInputTokens=%d", res.ForwardedInputTokens, res.RawInputTokens)
	}
	if res.Messages[3].Content != largeToolOut {
		t.Fatal("tool output should remain byte-identical below compaction_threshold")
	}
}

func TestFindKeepRecentStart_SnapsBackwardToCleanUserAndPreservesToolPairing(t *testing.T) {
	t.Run("OpenAI tool messages never orphaned", func(t *testing.T) {
		msgs := []NormalizedMessage{
			{Role: RoleSystem, Content: "sys"},                                                                          // 0
			{Role: RoleUser, Content: "Turn 1"},                                                                         // 1
			{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "c1", Name: "read_file", Arguments: `{"path":"a.go"}`}}}, // 2
			{Role: RoleTool, ToolCallID: "c1", Content: "a content"},                                                    // 3
			{Role: RoleAssistant, Content: "Done turn 1"},                                                               // 4
			{Role: RoleUser, Content: "Turn 2"},                                                                         // 5
			{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "c2", Name: "read_file", Arguments: `{"path":"b.go"}`}}}, // 6
			{Role: RoleTool, ToolCallID: "c2", Content: "b content"},                                                    // 7
			{Role: RoleAssistant, Content: "Done turn 2"},                                                               // 8
		}
		if got := FindKeepRecentStart(msgs, 1); got != 5 {
			t.Fatalf("FindKeepRecentStart(keep=1) = %d, want 5", got)
		}
		if got := FindKeepRecentStart(msgs, 2); got != 1 {
			t.Fatalf("FindKeepRecentStart(keep=2) = %d, want 1", got)
		}
	})

	t.Run("Anthropic tool_result-only user messages are skipped and tool_use is never orphaned", func(t *testing.T) {
		msgs := []NormalizedMessage{
			{Role: RoleSystem, Content: "sys", IsSystemTop: true}, // 0
			{Role: RoleUser, Content: "Turn 1"},                   // 1
			{
				Role:     RoleAssistant,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_use", ID: "tu_1", Name: "read_file", Input: json.RawMessage(`{"path":"old.go"}`)},
				},
			}, // 2
			{
				Role:     RoleUser,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_result", ToolUseID: "tu_1", Content: json.RawMessage(`"old file data"`)},
				},
			}, // 3 (tool_result-only user wrapper — NOT a clean user message!)
			{Role: RoleAssistant, Content: "Finished turn 1"}, // 4
			{Role: RoleUser, Content: "Turn 2"},               // 5
			{
				Role:     RoleAssistant,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_use", ID: "tu_2", Name: "read_file", Input: json.RawMessage(`{"path":"new.go"}`)},
				},
			}, // 6
			{
				Role:     RoleUser,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_result", ToolUseID: "tu_2", Content: json.RawMessage(`"new file data"`)},
				},
			}, // 7
			{Role: RoleAssistant, Content: "Finished turn 2"}, // 8
		}

		// Keeping 1 clean user turn must land on index 5 (not index 7 which is a tool_result wrapper).
		if got := FindKeepRecentStart(msgs, 1); got != 5 {
			t.Fatalf("FindKeepRecentStart(keep=1) = %d, want 5", got)
		}

		// Cross-turn orphan protection: if index 7 also references tu_1 from index 2,
		// split must snap all the way back to clean user index 1!
		msgs[7].Parts = append(msgs[7].Parts, ContentPart{
			Type:      "tool_result",
			ToolUseID: "tu_1",
			Content:   json.RawMessage(`"late result"`),
		})
		if got := FindKeepRecentStart(msgs, 1); got != 1 {
			t.Fatalf("cross-boundary tool_result must snap back to 1, got %d", got)
		}
	})
}

func TestPruneMessages_InPlaceCollapseOpenAIAndAnthropic(t *testing.T) {
	t.Run("OpenAI stale oversized tool outputs collapsed in-place preserving pairing and metadata", func(t *testing.T) {
		bigOK := strings.Repeat("line of code\n", 100) // 1300 bytes
		bigErr := "Error: failed to compile main.go\n" + strings.Repeat("detail\n", 100)
		smallOK := "short output"
		recentBig := strings.Repeat("recent line\n", 100)

		msgs := []NormalizedMessage{
			{Role: RoleSystem, Content: "System prompt"},
			{Role: RoleUser, Content: "Inspect repo"},
			{
				Role: RoleAssistant,
				ToolCalls: []ToolCallRef{
					{ID: "call_ok", Name: "read_file", Arguments: `{"file_path":"internal/memory/store.go"}`},
					{ID: "call_err", Name: "run_command", Arguments: `{"command":"go test ./..."}`},
					{ID: "call_small", Name: "read_file", Arguments: `{"file_path":"README.md"}`},
				},
			},
			{Role: RoleTool, ToolCallID: "call_ok", Content: bigOK},
			{Role: RoleTool, ToolCallID: "call_err", Content: bigErr},
			{Role: RoleTool, ToolCallID: "call_small", Content: smallOK},
			{Role: RoleAssistant, Content: "Analyzed."},
			// Kept recent turn:
			{Role: RoleUser, Content: "Now inspect pruner.go"},
			{
				Role: RoleAssistant,
				ToolCalls: []ToolCallRef{
					{ID: "call_recent", Name: "read_file", Arguments: `{"file_path":"internal/memory/pruner.go"}`},
				},
			},
			{Role: RoleTool, ToolCallID: "call_recent", Content: recentBig},
			{Role: RoleAssistant, Content: "Ready."},
		}

		origLen := len(msgs)
		res := PruneMessages("sess-oai", msgs, PruneOptions{
			CompactionThreshold: 100, // low threshold to trigger pruning
			KeepRecentTurns:     1,
			MaxToolOutputChars:  500,
		}, NewSessionTracker())

		if !res.Modified {
			t.Fatal("expected Modified == true")
		}
		if len(res.Messages) != origLen {
			t.Fatalf("must never delete paired tool messages: len=%d want %d", len(res.Messages), origLen)
		}
		if res.PrunedToolOutputs != 2 {
			t.Fatalf("PrunedToolOutputs = %d, want 2", res.PrunedToolOutputs)
		}
		if res.ForwardedInputTokens >= res.RawInputTokens {
			t.Fatalf("expected token savings: raw=%d forwarded=%d", res.RawInputTokens, res.ForwardedInputTokens)
		}

		// Caller input slice must not be mutated.
		if msgs[3].Content != bigOK {
			t.Fatal("caller input slice was mutated in place")
		}

		// Verify collapsed OK tool message preserves role, tool_call_id, metadata.
		mOK := res.Messages[3]
		if mOK.Role != RoleTool || mOK.ToolCallID != "call_ok" || !mOK.Modified {
			t.Fatalf("collapsed OK tool message lost identity: %+v", mOK)
		}
		for _, wantSub := range []string{"[pruned tool output:", "read_file", "internal/memory/store.go", "status=ok", "original_bytes=1300"} {
			if !strings.Contains(mOK.Content, wantSub) {
				t.Fatalf("collapsed OK summary %q missing %q", mOK.Content, wantSub)
			}
		}

		// Verify collapsed error tool message records command and status=error.
		mErr := res.Messages[4]
		if mErr.Role != RoleTool || mErr.ToolCallID != "call_err" {
			t.Fatalf("collapsed error tool message lost identity: %+v", mErr)
		}
		for _, wantSub := range []string{"run_command", "go test ./...", "status=error"} {
			if !strings.Contains(mErr.Content, wantSub) {
				t.Fatalf("collapsed error summary %q missing %q", mErr.Content, wantSub)
			}
		}

		// Small stale tool output untouched; recent oversized tool output untouched.
		if res.Messages[5].Content != smallOK || res.Messages[5].Modified {
			t.Fatalf("small stale tool output should remain untouched: %+v", res.Messages[5])
		}
		if res.Messages[9].Content != recentBig || res.Messages[9].Modified {
			t.Fatalf("recent window tool output should remain untouched")
		}
	})

	t.Run("Anthropic stale oversized tool_result blocks collapsed in-place preserving tool_use_id", func(t *testing.T) {
		bigText := strings.Repeat("anthropic output line\n", 80)
		bigJSON, _ := json.Marshal(bigText)
		smallJSON, _ := json.Marshal("ok")
		recentJSON, _ := json.Marshal(strings.Repeat("recent block\n", 80))

		msgs := []NormalizedMessage{
			{Role: RoleSystem, Content: "sys", IsSystemTop: true},
			{Role: RoleUser, Content: "Check config"},
			{
				Role:     RoleAssistant,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_use", ID: "tu_big", Name: "read_file", Input: json.RawMessage(`{"path":"go.mod"}`)},
					{Type: "tool_use", ID: "tu_small", Name: "read_file", Input: json.RawMessage(`{"path":"go.sum"}`)},
				},
			},
			{
				Role:     RoleUser,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_result", ToolUseID: "tu_big", Content: bigJSON, IsError: true},
					{Type: "tool_result", ToolUseID: "tu_small", Content: smallJSON},
				},
			},
			{Role: RoleAssistant, Content: "Checked"},
			{Role: RoleUser, Content: "Now check handler"},
			{
				Role:     RoleAssistant,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_use", ID: "tu_recent", Name: "read_file", Input: json.RawMessage(`{"path":"handler.go"}`)},
				},
			},
			{
				Role:     RoleUser,
				HasParts: true,
				Parts: []ContentPart{
					{Type: "tool_result", ToolUseID: "tu_recent", Content: recentJSON},
				},
			},
		}

		res := PruneMessages("sess-anth", msgs, PruneOptions{
			CompactionThreshold: 100,
			KeepRecentTurns:     1,
			MaxToolOutputChars:  500,
		}, NewSessionTracker())

		if !res.Modified || res.PrunedToolOutputs != 1 {
			t.Fatalf("expected Modified=true PrunedToolOutputs=1, got modified=%v pruned=%d", res.Modified, res.PrunedToolOutputs)
		}
		if len(res.Messages) != len(msgs) {
			t.Fatalf("message count changed: %d vs %d", len(res.Messages), len(msgs))
		}
		p0 := res.Messages[3].Parts[0]
		if p0.Type != "tool_result" || p0.ToolUseID != "tu_big" || !p0.Modified || !p0.IsError {
			t.Fatalf("tool_result metadata altered: %+v", p0)
		}
		var collapsed string
		if err := json.Unmarshal(p0.Content, &collapsed); err != nil {
			t.Fatalf("collapsed content should be JSON string: %v", err)
		}
		for _, wantSub := range []string{"[pruned tool output:", "read_file", "go.mod", "status=error"} {
			if !strings.Contains(collapsed, wantSub) {
				t.Fatalf("collapsed Anthropic tool_result %q missing %q", collapsed, wantSub)
			}
		}
		if res.Messages[3].Parts[1].Modified {
			t.Fatal("small Anthropic tool_result should not be modified")
		}
		if res.Messages[7].Parts[0].Modified {
			t.Fatal("recent Anthropic tool_result should not be modified")
		}
	})
}

func TestPruneMessages_RedundantRefetchDetectionAndWriteInvalidation(t *testing.T) {
	bigOut := strings.Repeat("package memory\n// line\n", 60)

	t.Run("same read tool and path after pruning increments RedundantRefetchCount", func(t *testing.T) {
		tracker := NewSessionTracker()
		msgs := []NormalizedMessage{
			{Role: RoleUser, Content: "Turn 1: read engine.go"},
			{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "c1", Name: "read_file", Arguments: `{"path":"internal/memory/engine.go"}`}}},
			{Role: RoleTool, ToolCallID: "c1", Content: bigOut},
			{Role: RoleAssistant, Content: "Read it."},
			{Role: RoleUser, Content: "Turn 2: re-read engine.go"},
			{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "c2", Name: "read_file", Arguments: `{"path":"internal/memory/engine.go"}`}}},
			{Role: RoleTool, ToolCallID: "c2", Content: bigOut},
			{Role: RoleAssistant, Content: "Read it again."},
		}

		res := PruneMessages("sess-refetch", msgs, PruneOptions{
			CompactionThreshold: 100,
			KeepRecentTurns:     1,
			MaxToolOutputChars:  500,
		}, tracker)

		if res.PrunedToolOutputs != 1 {
			t.Fatalf("PrunedToolOutputs = %d, want 1", res.PrunedToolOutputs)
		}
		if res.RedundantRefetchCount != 1 {
			t.Fatalf("RedundantRefetchCount = %d, want 1", res.RedundantRefetchCount)
		}

		// Re-running on the same history with same call IDs must not double-count c2.
		res2 := PruneMessages("sess-refetch", res.Messages, PruneOptions{
			CompactionThreshold: 100,
			KeepRecentTurns:     1,
			MaxToolOutputChars:  500,
		}, tracker)
		if res2.RedundantRefetchCount != 0 {
			t.Fatalf("expected 0 on replay of already-counted call ID, got %d", res2.RedundantRefetchCount)
		}
	})

	t.Run("intervening write/edit clears pruned state so re-read is NOT redundant", func(t *testing.T) {
		tracker := NewSessionTracker()
		msgs := []NormalizedMessage{
			{Role: RoleUser, Content: "Turn 1: read and edit engine.go"},
			{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "c1", Name: "read_file", Arguments: `{"path":"internal/memory/engine.go"}`}}},
			{Role: RoleTool, ToolCallID: "c1", Content: bigOut},
			{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "c_edit", Name: "edit_file", Arguments: `{"path":"internal/memory/engine.go"}`}}},
			{Role: RoleTool, ToolCallID: "c_edit", Content: "updated"},
			{Role: RoleAssistant, Content: "Edited."},
			{Role: RoleUser, Content: "Turn 2: verify engine.go"},
			{Role: RoleAssistant, ToolCalls: []ToolCallRef{{ID: "c2", Name: "read_file", Arguments: `{"path":"internal/memory/engine.go"}`}}},
			{Role: RoleTool, ToolCallID: "c2", Content: bigOut},
			{Role: RoleAssistant, Content: "Verified."},
		}

		res := PruneMessages("sess-write-clear", msgs, PruneOptions{
			CompactionThreshold: 100,
			KeepRecentTurns:     1,
			MaxToolOutputChars:  500,
		}, tracker)

		if res.PrunedToolOutputs != 1 {
			t.Fatalf("PrunedToolOutputs = %d, want 1", res.PrunedToolOutputs)
		}
		if res.RedundantRefetchCount != 0 {
			t.Fatalf("RedundantRefetchCount = %d, want 0 after intervening edit_file", res.RedundantRefetchCount)
		}
	})

	t.Run("SessionTracker enforces bounded capacity", func(t *testing.T) {
		tracker := NewSessionTrackerWithLimits(2, 2)
		tracker.RecordPruned("s1", "read_file", "a.go", "c1")
		tracker.RecordPruned("s2", "read_file", "b.go", "c2")
		tracker.RecordPruned("s3", "read_file", "c.go", "c3")
		if tracker.Len() != 2 {
			t.Fatalf("tracker.Len() = %d, want 2", tracker.Len())
		}
		if tracker.IsPruned("s1", "read_file", "a.go") {
			t.Fatal("expected oldest session s1 to be evicted")
		}
		tracker.RecordWrite("s3", "c.go")
		if tracker.IsPruned("s3", "read_file", "c.go") {
			t.Fatal("RecordWrite should clear pruned state for c.go")
		}
	})
}

func TestInjectMemories_PlacementDedupAndBudget(t *testing.T) {
	msgs := []NormalizedMessage{
		{Role: RoleSystem, Content: "Base system prompt."},
		{Role: RoleUser, Content: "Earlier turn question"},
		{Role: RoleAssistant, Content: "Earlier answer"},
		{Role: RoleUser, Content: "Please fix tests; remember we already use modernc sqlite in this repo."},
	}

	mems := &RetrievedMemories{
		Pinned: []MemoryRecord{
			{ID: "1", Scope: ScopePinned, Content: "Never alter upstream SQLite tables.", TokenCount: 10},
		},
		Global: []MemoryRecord{
			{ID: "2", Scope: ScopeGlobal, Content: "Keep commit messages concise.", TokenCount: 8},
		},
		Episodic: []MemoryRecord{
			{ID: "3", Scope: ScopeEpisodic, Content: "we already use modernc sqlite in this repo", TokenCount: 12}, // duplicate of kept recent turn!
			{ID: "4", Scope: ScopeEpisodic, Content: "Error: SQLITE_BUSY -> Fix: enabled WAL and busy_timeout=5000", TokenCount: 18},
			{ID: "5", Scope: ScopeEpisodic, Content: strings.Repeat("oversized memory ", 40), TokenCount: 500}, // exceeds budget
		},
	}

	out, injectedIDs, usedTokens := InjectMemories(msgs, mems, 3, 50)

	// Input slice untouched.
	if msgs[0].Content != "Base system prompt." || msgs[3].Modified {
		t.Fatal("InjectMemories mutated input slice")
	}

	// Pinned + Global placed in static system prefix.
	if !strings.Contains(out[0].Content, `<project-memory scope="pinned">`) ||
		!strings.Contains(out[0].Content, "Never alter upstream SQLite tables.") ||
		!strings.Contains(out[0].Content, "Keep commit messages concise.") {
		t.Fatalf("system prefix missing pinned/global memories: %q", out[0].Content)
	}
	if !out[0].Modified {
		t.Fatal("expected system message Modified == true")
	}

	// Middle history untouched for prefix cache safety.
	if out[1].Modified || out[2].Modified {
		t.Fatal("middle conversation turns must stay untouched")
	}

	// Episodic placed at tail prepended to latest clean user message; duplicate #3 and over-budget #5 excluded.
	latest := out[3]
	if !strings.HasPrefix(latest.Content, `<project-memory scope="episodic">`) {
		t.Fatalf("expected episodic block prepended to latest user message, got: %q", latest.Content)
	}
	if !strings.Contains(latest.Content, "SQLITE_BUSY") {
		t.Fatalf("expected episodic #4 in latest user message: %q", latest.Content)
	}
	if strings.Contains(latest.Content, "modernc sqlite in this repo\n") {
		t.Fatalf("duplicate episodic #3 should have been deduplicated against recent turn: %q", latest.Content)
	}
	if usedTokens > 50 {
		t.Fatalf("usedTokens=%d exceeded budget=50", usedTokens)
	}

	// Verify injected IDs are exactly [1, 2, 4].
	if len(injectedIDs) != 3 || injectedIDs[0] != "1" || injectedIDs[1] != "2" || injectedIDs[2] != "4" {
		t.Fatalf("injectedIDs = %v, want [1 2 4]", injectedIDs)
	}
}

func TestInjectMemories_CreatesSystemMessageWhenAbsent(t *testing.T) {
	msgs := []NormalizedMessage{
		{Role: RoleUser, Content: "Hello world"},
	}
	mems := &RetrievedMemories{
		Pinned: []MemoryRecord{{ID: "10", Scope: ScopePinned, Content: "Use Go 1.24 stdlib only.", TokenCount: 8}},
	}

	out, ids, _ := InjectMemories(msgs, mems, 0, 200)
	if len(out) != 2 || out[0].Role != RoleSystem || !strings.Contains(out[0].Content, "Use Go 1.24 stdlib only.") {
		t.Fatalf("expected new leading system message, got %+v", out)
	}
	if len(ids) != 1 || ids[0] != "10" {
		t.Fatalf("ids = %v, want [10]", ids)
	}
}
