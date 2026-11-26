package memory

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultTouchTimeout     = 3 * time.Second
	defaultTelemetryTimeout = 3 * time.Second
	maxQueryUserTurns       = 2
	maxQueryChars           = 1200
)

// Engine orchestrates project detection, hybrid memory retrieval, prefix-safe
// pruning and injection, hot-reloaded runtime configuration, telemetry recording,
// and background episodic memory extraction.
type Engine struct {
	store      MemoryStore
	tracker    *SessionTracker
	cfgWriteMu sync.Mutex
	cfgMu      sync.RWMutex
	cfg        RuntimeConfig
	wg         sync.WaitGroup
}

// NewEngine constructs an Engine over store and hydrates its live RuntimeConfig
// from store.GetConfig (env defaults overlaid with persisted memory_config rows).
func NewEngine(store MemoryStore) (*Engine, error) {
	if store == nil {
		return nil, errors.New("memory engine: nil MemoryStore")
	}
	cfg, err := store.GetConfig(context.Background())
	if err != nil {
		return nil, err
	}
	return &Engine{
		store:   store,
		tracker: NewSessionTracker(),
		cfg:     cfg,
	}, nil
}

// Store returns the backing MemoryStore.
func (e *Engine) Store() MemoryStore {
	if e == nil {
		return nil
	}
	return e.store
}

// Tracker returns the in-memory session file-read tracker.
func (e *Engine) Tracker() *SessionTracker {
	if e == nil {
		return nil
	}
	return e.tracker
}

// WaitBackground blocks until all asynchronous background operations (LastUsedAt
// touches, telemetry writes, and episodic extraction) have finished. Intended for
// deterministic tests and graceful shutdown.
func (e *Engine) WaitBackground() {
	if e == nil {
		return
	}
	e.wg.Wait()
}

// GetConfig returns a snapshot of the live hot-reloaded RuntimeConfig.
func (e *Engine) GetConfig() RuntimeConfig {
	if e == nil {
		return DefaultRuntimeConfig()
	}
	e.cfgMu.RLock()
	cfg := e.cfg
	e.cfgMu.RUnlock()
	return cfg
}

// UpdateConfig validates and applies patch, persists it via store.SaveConfig,
// and hot-reloads the live in-memory RuntimeConfig immediately without restart.
func (e *Engine) UpdateConfig(ctx context.Context, patch PatchConfigRequest) (RuntimeConfig, error) {
	if e == nil || e.store == nil {
		return RuntimeConfig{}, errors.New("memory engine: not initialized")
	}
	e.cfgWriteMu.Lock()
	defer e.cfgWriteMu.Unlock()

	cur := e.GetConfig()
	next, err := cur.ApplyPatch(patch)
	if err != nil {
		return RuntimeConfig{}, err
	}
	saved, err := e.store.SaveConfig(ctx, next)
	if err != nil {
		return RuntimeConfig{}, err
	}
	e.cfgMu.Lock()
	e.cfg = saved
	e.cfgMu.Unlock()
	return saved, nil
}

// ProcessRequest runs the full memory retrieval, pruning, and injection pipeline
// on normalized messages. In shadow mode, full telemetry metrics are computed
// while returning the unmodified original messages.
func (e *Engine) ProcessRequest(ctx context.Context, meta RequestMeta, msgs []NormalizedMessage) (*ProcessResult, error) {
	start := time.Now()
	cfg := e.GetConfig()

	effectiveShadow := cfg.ShadowMode
	if meta.ShadowOverride != nil {
		effectiveShadow = *meta.ShadowOverride
	}

	if meta.Bypass || !cfg.Enabled {
		rawTokens := EstimateMessagesTokens(msgs)
		return &ProcessResult{
			Messages:             msgs,
			Modified:             false,
			ShadowMode:           effectiveShadow,
			Bypassed:             true,
			RawInputTokens:       rawTokens,
			ForwardedInputTokens: rawTokens,
			ProxyLatencyMs:       time.Since(start).Milliseconds(),
		}, nil
	}

	projectID := resolveProjectIDFromMeta(meta, msgs)
	query := buildRetrievalQuery(msgs)

	var mems *RetrievedMemories
	if cfg.MaxInjectedTokens > 0 {
		var err error
		mems, err = e.store.Retrieve(ctx, RetrieveOptions{
			ProjectID:     projectID,
			Query:         query,
			MaxTokens:     cfg.MaxInjectedTokens,
			IncludeGlobal: true,
		})
		if err != nil {
			return nil, err
		}
	}

	pruneOpts := PruneOptions{
		CompactionThreshold: cfg.CompactionThreshold,
		KeepRecentTurns:     cfg.KeepRecentTurns,
		MaxToolOutputChars:  DefaultStaleToolOutputChars,
	}
	pruneRes := PruneMessages(meta.SessionID, msgs, pruneOpts, e.tracker)

	processedMsgs := pruneRes.Messages
	var injectedIDs []string
	var injectedTokens int
	if cfg.MaxInjectedTokens > 0 && mems != nil {
		keepRecentStart := FindKeepRecentStart(pruneRes.Messages, cfg.KeepRecentTurns)
		processedMsgs, injectedIDs, injectedTokens = InjectMemories(
			pruneRes.Messages,
			mems,
			keepRecentStart,
			cfg.MaxInjectedTokens,
		)
	}

	modified := pruneRes.Modified || len(injectedIDs) > 0
	forwardedTokens := pruneRes.RawInputTokens
	if modified {
		forwardedTokens = EstimateMessagesTokens(processedMsgs)
	}
	latencyMs := time.Since(start).Milliseconds()

	if effectiveShadow {
		return &ProcessResult{
			Messages:              msgs,
			Modified:              false,
			ProjectID:             projectID,
			ShadowMode:            true,
			Bypassed:              false,
			RawInputTokens:        pruneRes.RawInputTokens,
			ForwardedInputTokens:  forwardedTokens,
			InjectedMemoryTokens:  injectedTokens,
			RedundantRefetchCount: pruneRes.RedundantRefetchCount,
			PrunedToolOutputs:     pruneRes.PrunedToolOutputs,
			CompactedTurns:        pruneRes.CompactedTurns,
			ProxyLatencyMs:        latencyMs,
			InjectedMemoryIDs:     injectedIDs,
		}, nil
	}

	if len(injectedIDs) > 0 {
		e.touchLastUsedAsync(injectedIDs)
	}

	return &ProcessResult{
		Messages:              processedMsgs,
		Modified:              modified,
		ProjectID:             projectID,
		ShadowMode:            false,
		Bypassed:              false,
		RawInputTokens:        pruneRes.RawInputTokens,
		ForwardedInputTokens:  forwardedTokens,
		InjectedMemoryTokens:  injectedTokens,
		RedundantRefetchCount: pruneRes.RedundantRefetchCount,
		PrunedToolOutputs:     pruneRes.PrunedToolOutputs,
		CompactedTurns:        pruneRes.CompactedTurns,
		ProxyLatencyMs:        latencyMs,
		InjectedMemoryIDs:     injectedIDs,
	}, nil
}

// ProcessBody decodes an OpenAI or Anthropic JSON request body, executes
// ProcessRequest, and re-encodes only when active mode produced modifications.
// When bypassed, disabled, or in shadow mode, the original body bytes are
// returned untouched.
func (e *Engine) ProcessBody(
	ctx context.Context,
	meta RequestMeta,
	body []byte,
	format WireFormat,
) ([]byte, *ProcessResult, []NormalizedMessage, error) {
	if e == nil {
		return body, nil, nil, nil
	}
	cfg := e.GetConfig()
	if meta.Bypass || !cfg.Enabled {
		return body, &ProcessResult{
			Bypassed:   true,
			ShadowMode: cfg.ShadowMode,
		}, nil, nil
	}

	decoded, err := DecodeBody(body, format)
	if err != nil {
		return body, nil, nil, err
	}
	meta.WireFormat = decoded.Format

	res, err := e.ProcessRequest(ctx, meta, decoded.Messages)
	if err != nil {
		return body, nil, decoded.Messages, err
	}
	if !res.Modified || res.ShadowMode || res.Bypassed {
		return body, res, decoded.Messages, nil
	}

	outBody, err := EncodeBody(decoded, res.Messages)
	if err != nil {
		return body, res, decoded.Messages, err
	}
	return outBody, res, decoded.Messages, nil
}

// RecordTelemetry persists a single telemetry event synchronously via store.
func (e *Engine) RecordTelemetry(ctx context.Context, ev TelemetryEvent) error {
	if e == nil || e.store == nil {
		return nil
	}
	return e.store.RecordTelemetry(ctx, ev)
}

// RecordTelemetryAsync persists a telemetry event on a detached background
// goroutine tracked by e.wg so completed responses never stall on SQLite I/O.
func (e *Engine) RecordTelemetryAsync(ev TelemetryEvent) {
	if e == nil || e.store == nil {
		return
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() { _ = recover() }()
		writeCtx, cancel := context.WithTimeout(context.Background(), defaultTelemetryTimeout)
		defer cancel()
		_ = e.store.RecordTelemetry(writeCtx, ev)
	}()
}

// ExtractAsync extracts durable episodic memory candidates from a completed turn
// on a detached background goroutine tracked by e.wg. Bypassed or disabled
// requests are skipped cleanly.
func (e *Engine) ExtractAsync(
	ctx context.Context,
	meta RequestMeta,
	projectID string,
	msgs []NormalizedMessage,
	assistantResponse string,
) {
	if e == nil || e.store == nil {
		return
	}
	if meta.Bypass || !e.GetConfig().Enabled {
		return
	}
	ExtractAsync(ctx, e.store, projectID, msgs, assistantResponse, &e.wg)
}

func (e *Engine) touchLastUsedAsync(ids []string) {
	if len(ids) == 0 {
		return
	}
	idsCopy := make([]string, len(ids))
	copy(idsCopy, ids)

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() { _ = recover() }()
		writeCtx, cancel := context.WithTimeout(context.Background(), defaultTouchTimeout)
		defer cancel()
		_ = e.store.TouchLastUsed(writeCtx, idsCopy)
	}()
}

func resolveProjectIDFromMeta(meta RequestMeta, msgs []NormalizedMessage) string {
	var headers http.Header
	if meta.ProjectOverride != "" {
		headers = make(http.Header, 1)
		headers.Set(HeaderProjectID, meta.ProjectOverride)
	} else if meta.Headers != nil {
		headers = meta.Headers
	}

	var systemPrompt string
	var firstUserMsg string
	for i := range msgs {
		m := &msgs[i]
		if systemPrompt == "" && isSystemLikeRole(m.Role) {
			systemPrompt = messagePlainText(*m)
		}
		if firstUserMsg == "" && isCleanUserMessage(*m) {
			firstUserMsg = messagePlainText(*m)
		}
		if systemPrompt != "" && firstUserMsg != "" {
			break
		}
	}
	if systemPrompt == "" && meta.CWD != "" {
		systemPrompt = "cwd: " + meta.CWD
	}

	return ResolveProjectID(headers, systemPrompt, firstUserMsg)
}

func buildRetrievalQuery(msgs []NormalizedMessage) string {
	turns := make([]string, 0, maxQueryUserTurns)
	for i := len(msgs) - 1; i >= 0 && len(turns) < maxQueryUserTurns; i-- {
		if !isCleanUserMessage(msgs[i]) {
			continue
		}
		text := extractUserTextExcludingToolResults(msgs[i])
		text = strings.TrimSpace(reInjectedMemoryBlock.ReplaceAllString(text, " "))
		if text == "" {
			continue
		}
		turns = append(turns, text)
	}
	if len(turns) == 0 {
		return ""
	}
	// Restore chronological order (older turn first, latest turn last).
	for i, j := 0, len(turns)-1; i < j; i, j = i+1, j-1 {
		turns[i], turns[j] = turns[j], turns[i]
	}
	combined := strings.Join(turns, "\n")
	if len(combined) > maxQueryChars {
		combined = combined[len(combined)-maxQueryChars:]
	}
	return combined
}

func messagePlainText(m NormalizedMessage) string {
	if m.HasParts && len(m.Parts) > 0 {
		if txt := flattenPartsText(m.Parts); txt != "" {
			return txt
		}
	}
	return m.Content
}
