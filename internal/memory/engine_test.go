package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestEngine_ShadowVsActiveModeAndHotReload(t *testing.T) {
	ctx := context.Background()
	_, store := openTestSQLite(t)

	// Start in shadow mode with low compaction threshold so pruning triggers cleanly.
	_, err := store.SaveConfig(ctx, RuntimeConfig{
		Enabled:             true,
		ShadowMode:          true,
		CompactionThreshold: 1000,
		KeepRecentTurns:     1,
		MaxInjectedTokens:   500,
	})
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	_, err = store.Upsert(ctx, UpsertMemoryInput{
		ProjectID: "proj-engine",
		Scope:     ScopePinned,
		Content:   "Always keep prompt prefix cache stable.",
	})
	if err != nil {
		t.Fatalf("Upsert pinned: %v", err)
	}

	engine, err := NewEngine(store)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	bigOut := strings.Repeat("log output line for compaction test\n", 150) // ~5400 bytes -> >1000 tokens
	bodyObj := map[string]any{
		"model": "gpt-4o",
		"messages": []any{
			map[string]any{"role": "system", "content": "Base system prompt."},
			map[string]any{"role": "user", "content": "Inspect server logs"},
			map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{
						"id":   "call_log",
						"type": "function",
						"function": map[string]any{
							"name":      "read_file",
							"arguments": `{"path":"logs/server.log"}`,
						},
					},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_log", "content": bigOut},
			map[string]any{"role": "assistant", "content": "Reviewed."},
			map[string]any{"role": "user", "content": "Summarize findings"},
		},
	}
	rawBody, err := json.Marshal(bodyObj)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	meta := RequestMeta{
		ProjectOverride: "proj-engine",
		SessionID:       "sess-engine-1",
	}

	// 1. Shadow mode: computes savings & injected IDs, but returns unmodified original body.
	shadowBody, shadowRes, _, err := engine.ProcessBody(ctx, meta, rawBody, WireFormatOpenAI)
	if err != nil {
		t.Fatalf("ProcessBody shadow: %v", err)
	}
	if !shadowRes.ShadowMode || shadowRes.Modified || shadowRes.Bypassed {
		t.Fatalf("unexpected shadow flags: shadow=%v modified=%v bypassed=%v", shadowRes.ShadowMode, shadowRes.Modified, shadowRes.Bypassed)
	}
	if !bytes.Equal(shadowBody, rawBody) {
		t.Fatal("shadow mode must return byte-identical original payload")
	}
	if shadowRes.PrunedToolOutputs != 1 {
		t.Fatalf("shadow mode should compute simulated PrunedToolOutputs=1, got %d", shadowRes.PrunedToolOutputs)
	}
	if shadowRes.ForwardedInputTokens >= shadowRes.RawInputTokens {
		t.Fatalf("shadow mode should compute simulated savings: raw=%d forwarded=%d", shadowRes.RawInputTokens, shadowRes.ForwardedInputTokens)
	}
	if len(shadowRes.InjectedMemoryIDs) != 1 {
		t.Fatalf("shadow mode should compute simulated InjectedMemoryIDs, got %v", shadowRes.InjectedMemoryIDs)
	}

	// 2. Live hot-reload: flip shadow_mode=false without restarting Engine.
	shadowFalse := false
	if _, err := engine.UpdateConfig(ctx, PatchConfigRequest{ShadowMode: &shadowFalse}); err != nil {
		t.Fatalf("UpdateConfig shadow=false: %v", err)
	}

	activeBody, activeRes, _, err := engine.ProcessBody(ctx, meta, rawBody, WireFormatOpenAI)
	if err != nil {
		t.Fatalf("ProcessBody active: %v", err)
	}
	engine.WaitBackground()
	if activeRes.ShadowMode || !activeRes.Modified || activeRes.Bypassed {
		t.Fatalf("unexpected active flags: shadow=%v modified=%v bypassed=%v", activeRes.ShadowMode, activeRes.Modified, activeRes.Bypassed)
	}
	if bytes.Equal(activeBody, rawBody) {
		t.Fatal("active mode must mutate payload")
	}
	if !bytes.Contains(activeBody, []byte("[pruned tool output:")) || !bytes.Contains(activeBody, []byte("Always keep prompt prefix cache stable.")) {
		t.Fatalf("active body missing pruned output or pinned memory: %s", string(activeBody))
	}

	// 3. Live hot-reload: flip enabled=false -> subsequent request bypassed immediately.
	enabledFalse := false
	if _, err := engine.UpdateConfig(ctx, PatchConfigRequest{Enabled: &enabledFalse}); err != nil {
		t.Fatalf("UpdateConfig enabled=false: %v", err)
	}
	disabledBody, disabledRes, _, err := engine.ProcessBody(ctx, meta, rawBody, WireFormatOpenAI)
	if err != nil {
		t.Fatalf("ProcessBody disabled: %v", err)
	}
	if !disabledRes.Bypassed || disabledRes.Modified {
		t.Fatalf("expected Bypassed=true Modified=false when disabled, got %+v", disabledRes)
	}
	if !bytes.Equal(disabledBody, rawBody) {
		t.Fatal("disabled engine must return original body untouched")
	}
}

func TestEngine_BypassHeaders(t *testing.T) {
	ctx := context.Background()
	_, store := openTestSQLite(t)
	_, _ = store.SaveConfig(ctx, RuntimeConfig{
		Enabled:             true,
		ShadowMode:          false,
		CompactionThreshold: 1000,
		KeepRecentTurns:     2,
		MaxInjectedTokens:   500,
	})
	engine, err := NewEngine(store)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	cases := []struct {
		name   string
		header string
		value  string
	}{
		{name: "X-9Router-Memory off", header: HeaderMemoryBypass, value: "off"},
		{name: "X-9Router-Memory false", header: HeaderMemoryBypass, value: "false"},
		{name: "X-9Router-Token-Saver off", header: HeaderTokenSaverBypass, value: "off"},
		{name: "X-9Router-Token-Saver 0", header: HeaderTokenSaverBypass, value: "0"},
	}

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"Always use strict mode in this repo."}]}`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set(tc.header, tc.value)
			req.Header.Set(HeaderProjectID, "proj-bypass")
			meta := ExtractRequestMeta(req, "sess-bypass")
			if !meta.Bypass {
				t.Fatalf("ExtractRequestMeta did not set Bypass=true for %s: %s", tc.header, tc.value)
			}

			outBody, res, _, err := engine.ProcessBody(ctx, meta, body, WireFormatOpenAI)
			if err != nil {
				t.Fatalf("ProcessBody: %v", err)
			}
			if !res.Bypassed || res.Modified {
				t.Fatalf("expected Bypassed=true Modified=false, got %+v", res)
			}
			if !bytes.Equal(outBody, body) {
				t.Fatal("bypassed request must return exact original body")
			}

			// ExtractAsync must also be skipped when bypassed.
			engine.ExtractAsync(ctx, meta, "proj-bypass", []NormalizedMessage{{Role: RoleUser, Content: "Always use strict mode in this repo."}}, "ok")
			engine.WaitBackground()
			recs, _ := store.List(ctx, ListFilter{ProjectID: "proj-bypass"})
			if len(recs) != 0 {
				t.Fatalf("bypassed request should not extract memories, got %d", len(recs))
			}
		})
	}
}

func TestCodec_LosslessRoundTripOpenAIAndAnthropic(t *testing.T) {
	t.Run("OpenAI preserves reasoning_content, cache_control, and tool_calls", func(t *testing.T) {
		raw := []byte(`{
			"model": "o3-mini",
			"temperature": 0.2,
			"messages": [
				{
					"role": "system",
					"content": [{"type": "text", "text": "System instructions", "cache_control": {"type": "ephemeral"}}]
				},
				{
					"role": "assistant",
					"content": "Calling tool",
					"reasoning_content": "Internal chain of thought preserved",
					"tool_calls": [
						{"id": "call_1", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"a.go\"}"}}
					]
				},
				{
					"role": "tool",
					"tool_call_id": "call_1",
					"name": "read_file",
					"content": "file body"
				}
			]
		}`)

		decoded, err := DecodeBody(raw, WireFormatOpenAI)
		if err != nil {
			t.Fatalf("DecodeBody OpenAI: %v", err)
		}
		if len(decoded.Messages) != 3 {
			t.Fatalf("expected 3 messages, got %d", len(decoded.Messages))
		}
		// Simulate modification on assistant message to verify Extra + ToolCalls still survive re-encoding!
		decoded.Messages[1].Modified = true

		encoded, err := EncodeBody(decoded, decoded.Messages)
		if err != nil {
			t.Fatalf("EncodeBody OpenAI: %v", err)
		}

		var out map[string]any
		if err := json.Unmarshal(encoded, &out); err != nil {
			t.Fatalf("unmarshal encoded OpenAI: %v", err)
		}
		if out["model"] != "o3-mini" {
			t.Fatalf("top-level model lost: %v", out["model"])
		}
		msgs := out["messages"].([]any)
		sysParts := msgs[0].(map[string]any)["content"].([]any)
		if sysParts[0].(map[string]any)["cache_control"] == nil {
			t.Fatalf("system cache_control lost: %s", string(encoded))
		}
		asst := msgs[1].(map[string]any)
		if asst["reasoning_content"] != "Internal chain of thought preserved" {
			t.Fatalf("reasoning_content lost: %v", asst["reasoning_content"])
		}
		tcs := asst["tool_calls"].([]any)
		if len(tcs) != 1 || tcs[0].(map[string]any)["id"] != "call_1" {
			t.Fatalf("tool_calls lost: %v", tcs)
		}
		toolMsg := msgs[2].(map[string]any)
		if toolMsg["tool_call_id"] != "call_1" || toolMsg["name"] != "read_file" {
			t.Fatalf("tool message metadata lost: %v", toolMsg)
		}
	})

	t.Run("Anthropic preserves system cache_control, tool_use, and tool_result", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-4-20250514",
			"max_tokens": 4096,
			"system": [
				{"type": "text", "text": "You are Claude.", "cache_control": {"type": "ephemeral"}}
			],
			"messages": [
				{
					"role": "assistant",
					"content": [
						{"type": "thinking", "thinking": "Checking file", "signature": "sig_abc"},
						{"type": "tool_use", "id": "toolu_01", "name": "read_file", "input": {"path": "main.go"}}
					]
				},
				{
					"role": "user",
					"content": [
						{"type": "tool_result", "tool_use_id": "toolu_01", "content": "package main", "is_error": false, "cache_control": {"type": "ephemeral"}}
					]
				}
			]
		}`)

		decoded, err := DecodeBody(raw, WireFormatAnthropic)
		if err != nil {
			t.Fatalf("DecodeBody Anthropic: %v", err)
		}
		if !decoded.HasTopSystem || !decoded.SystemIsList || len(decoded.Messages) != 3 {
			t.Fatalf("unexpected Anthropic decode state: hasSys=%v list=%v len=%d", decoded.HasTopSystem, decoded.SystemIsList, len(decoded.Messages))
		}
		if len(decoded.Messages[1].ToolCalls) != 1 || decoded.Messages[1].ToolCalls[0].ID != "toolu_01" {
			t.Fatalf("Anthropic tool_use not extracted into ToolCalls: %+v", decoded.Messages[1].ToolCalls)
		}

		// Append a pinned memory block to system and modify tool_result content to exercise re-encoding.
		appendTextToMessage(&decoded.Messages[0], "\n\n<project-memory scope=\"pinned\">\n- Rule 1\n</project-memory>")
		decoded.Messages[0].Modified = true
		decoded.Messages[2].Parts[0].Content = json.RawMessage(`"[pruned tool output: read_file target=main.go status=ok original_bytes=12]"`)
		decoded.Messages[2].Parts[0].Modified = true
		decoded.Messages[2].Modified = true

		encoded, err := EncodeBody(decoded, decoded.Messages)
		if err != nil {
			t.Fatalf("EncodeBody Anthropic: %v", err)
		}

		var out map[string]any
		if err := json.Unmarshal(encoded, &out); err != nil {
			t.Fatalf("unmarshal encoded Anthropic: %v", err)
		}
		sysBlocks := out["system"].([]any)
		if len(sysBlocks) != 2 {
			t.Fatalf("expected 2 system blocks, got %d", len(sysBlocks))
		}
		if sysBlocks[0].(map[string]any)["cache_control"] == nil {
			t.Fatalf("original system block cache_control lost: %s", string(encoded))
		}
		outMsgs := out["messages"].([]any)
		asstBlocks := outMsgs[0].(map[string]any)["content"].([]any)
		if asstBlocks[0].(map[string]any)["signature"] != "sig_abc" || asstBlocks[1].(map[string]any)["type"] != "tool_use" {
			t.Fatalf("assistant blocks altered: %v", asstBlocks)
		}
		resBlocks := outMsgs[1].(map[string]any)["content"].([]any)
		rb := resBlocks[0].(map[string]any)
		if rb["tool_use_id"] != "toolu_01" || rb["cache_control"] == nil {
			t.Fatalf("tool_result metadata/cache_control lost: %v", rb)
		}
	})
}

func TestExtractAssistantResponseText_JSONAndSSE(t *testing.T) {
	t.Run("OpenAI non-stream JSON", func(t *testing.T) {
		payload := []byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"Fixed by adding WAL mode."}}]}`)
		if got := ExtractAssistantResponseText(payload); got != "Fixed by adding WAL mode." {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("Anthropic non-stream JSON", func(t *testing.T) {
		payload := []byte(`{"id":"msg_1","type":"message","content":[{"type":"thinking","thinking":"..."},{"type":"text","text":"Part one."},{"type":"text","text":"Part two."}]}`)
		if got := ExtractAssistantResponseText(payload); got != "Part one.\nPart two." {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("OpenAI SSE stream", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"choices":[{"delta":{"role":"assistant"}}]}`,
			`data: {"choices":[{"delta":{"content":"Hello "}}]}`,
			`data: {"choices":[{"delta":{"content":"from SSE!"}}]}`,
			`data: [DONE]`,
		}, "\n\n")
		if got := ExtractAssistantResponseText([]byte(sse)); got != "Hello from SSE!" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("Anthropic SSE stream", func(t *testing.T) {
		sse := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_1"}}`,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Anthropic "}}`,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"stream text."}}`,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
		}, "\n")
		if got := ExtractAssistantResponseText([]byte(sse)); got != "Anthropic stream text." {
			t.Fatalf("got %q", got)
		}
	})
}
