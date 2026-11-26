package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// MemoryScope classifies how a memory record is stored and retrieved.
type MemoryScope string

const (
	ScopePinned   MemoryScope = "pinned"
	ScopeEpisodic MemoryScope = "episodic"
	ScopeGlobal   MemoryScope = "global"
)

// IsValid reports whether s is a supported MemoryScope.
func (s MemoryScope) IsValid() bool {
	switch s {
	case ScopePinned, ScopeEpisodic, ScopeGlobal:
		return true
	default:
		return false
	}
}

// ParseScope normalizes and validates a scope string.
func ParseScope(raw string) (MemoryScope, bool) {
	s := MemoryScope(strings.ToLower(strings.TrimSpace(raw)))
	return s, s.IsValid()
}

// WireFormat identifies the upstream/client chat payload dialect.
type WireFormat string

const (
	WireFormatOpenAI    WireFormat = "openai"
	WireFormatAnthropic WireFormat = "anthropic"
)

// MessageRole identifies the normalized role of a conversation turn.
type MessageRole string

const (
	RoleSystem    MessageRole = "system"
	RoleDeveloper MessageRole = "developer"
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleTool      MessageRole = "tool"
)

// Default runtime configuration constants and environment variable names.
const (
	DefaultEnabled             = true
	DefaultShadowMode          = true
	DefaultCompactionThreshold = 32000
	DefaultKeepRecentTurns     = 6
	DefaultMaxInjectedTokens   = 1000
	DefaultMaxToolOutputChars  = 2400

	EnvMemoryEnabled             = "MEMORY_ENABLED"
	EnvMemoryShadowMode          = "MEMORY_SHADOW_MODE"
	EnvMemoryCompactionThreshold = "MEMORY_COMPACTION_THRESHOLD"
	EnvMemoryKeepRecentTurns     = "MEMORY_KEEP_RECENT_TURNS"
	EnvMemoryMaxInjectedTokens   = "MEMORY_MAX_INJECTED_TOKENS"

	HeaderProjectID        = "X-9Router-Project"
	HeaderProjectIDAlt     = "X-Project-ID"
	HeaderMemoryBypass     = "X-9Router-Memory"
	HeaderTokenSaverBypass = "X-9Router-Token-Saver"
	HeaderMemoryShadow     = "X-9Router-Memory-Shadow"
	HeaderSessionID        = "X-Session-ID"

	DefaultProjectID = "global"
)

// Sentinel errors shared between the store, pruner, middleware, and HTTP API.
var (
	ErrMemoryNotFound = errors.New("memory not found")
	ErrInvalidScope   = errors.New("invalid memory scope")
	ErrInvalidConfig  = errors.New("invalid memory config")
	ErrEmptyContent   = errors.New("memory content is required")
)

// RequestMeta carries per-request metadata extracted at the HTTP entrypoint
// and propagated through context to the memory middleware.
type RequestMeta struct {
	Headers         http.Header `json:"-"`
	ProjectOverride string      `json:"project_override,omitempty"`
	SessionID       string      `json:"session_id,omitempty"`
	Provider        string      `json:"provider,omitempty"`
	Model           string      `json:"model,omitempty"`
	Endpoint        string      `json:"endpoint,omitempty"`
	WireFormat      WireFormat  `json:"wire_format,omitempty"`
	Bypass          bool        `json:"bypass,omitempty"`
	ShadowOverride  *bool       `json:"shadow_override,omitempty"`
	CWD             string      `json:"cwd,omitempty"`
}

type requestMetaContextKey struct{}

// WithRequestMeta attaches RequestMeta to ctx.
func WithRequestMeta(ctx context.Context, meta RequestMeta) context.Context {
	return context.WithValue(ctx, requestMetaContextKey{}, meta)
}

// RequestMetaFromContext returns RequestMeta attached to ctx, if any.
func RequestMetaFromContext(ctx context.Context) (RequestMeta, bool) {
	if ctx == nil {
		return RequestMeta{}, false
	}
	meta, ok := ctx.Value(requestMetaContextKey{}).(RequestMeta)
	return meta, ok
}

// IsBypassHeaderValue reports whether a header value disables memory processing
// for the current request (matching X-9Router-Token-Saver conventions).
func IsBypassHeaderValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "off", "bypass", "disable", "disabled", "no":
		return true
	default:
		return false
	}
}

// ExtractRequestMeta constructs RequestMeta from an inbound HTTP request.
func ExtractRequestMeta(r *http.Request, sessionID string) RequestMeta {
	if r == nil {
		return RequestMeta{SessionID: sessionID}
	}
	project := strings.TrimSpace(r.Header.Get(HeaderProjectID))
	if project == "" {
		project = strings.TrimSpace(r.Header.Get(HeaderProjectIDAlt))
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get(HeaderSessionID))
	}
	var shadowOverride *bool
	if rawShadow := strings.TrimSpace(r.Header.Get(HeaderMemoryShadow)); rawShadow != "" {
		if parsed, err := strconv.ParseBool(rawShadow); err == nil {
			shadowOverride = &parsed
		}
	}
	return RequestMeta{
		Headers:         r.Header.Clone(),
		ProjectOverride: project,
		SessionID:       sessionID,
		Bypass:          IsBypassHeaderValue(r.Header.Get(HeaderMemoryBypass)) || IsBypassHeaderValue(r.Header.Get(HeaderTokenSaverBypass)),
		ShadowOverride:  shadowOverride,
	}
}

// ContentPart represents a single structured content block inside a message
// (OpenAI content array parts or Anthropic content blocks).
type ContentPart struct {
	Type      string                     `json:"type"`
	Text      string                     `json:"text,omitempty"`
	ToolUseID string                     `json:"tool_use_id,omitempty"` // Anthropic tool_result correlation ID
	ID        string                     `json:"id,omitempty"`          // Anthropic tool_use ID
	Name      string                     `json:"name,omitempty"`        // Anthropic tool_use name
	Input     json.RawMessage            `json:"input,omitempty"`       // Anthropic tool_use input JSON
	Content   json.RawMessage            `json:"content,omitempty"`     // Anthropic tool_result content (string or blocks)
	IsError   bool                       `json:"is_error,omitempty"`    // Anthropic tool_result error flag
	Extra     map[string]json.RawMessage `json:"-"`                     // Preserved unmodeled keys (cache_control, image_url, source, signature, etc.)
	Raw       json.RawMessage            `json:"-"`                     // Original wire JSON for lossless passthrough when !Modified
	Modified  bool                       `json:"-"`                     // True when pruner/injector mutated this block
}

// ToolCallRef captures normalized metadata for an assistant tool invocation so
// the pruner can detect redundant re-fetches and preserve tool-call/result pairing.
type ToolCallRef struct {
	ID         string          `json:"id"`
	Type       string          `json:"type,omitempty"`      // "function" (OpenAI) or "tool_use" (Anthropic)
	Name       string          `json:"name"`
	Arguments  string          `json:"arguments,omitempty"` // Raw JSON arguments/input string
	TargetPath string          `json:"target_path,omitempty"`
	Command    string          `json:"command,omitempty"`
	Raw        json.RawMessage `json:"-"`
}

// NormalizedMessage is the format-agnostic conversation turn shared across
// project detection, memory extraction, and context pruning. Raw and Extra
// fields allow lossless round-tripping for both OpenAI Chat Completions and
// Anthropic Messages without dropping unknown fields or breaking tool pairing.
type NormalizedMessage struct {
	Role        MessageRole                `json:"role"`
	Content     string                     `json:"content,omitempty"`      // Plain text content (or flattened text view)
	Parts       []ContentPart              `json:"parts,omitempty"`        // Structured content blocks when wire content is an array
	ToolCalls   []ToolCallRef              `json:"tool_calls,omitempty"`   // Assistant tool calls (OpenAI tool_calls or Anthropic tool_use)
	ToolCallID  string                     `json:"tool_call_id,omitempty"` // OpenAI tool message correlation ID (or single Anthropic tool_result ID)
	ToolName    string                     `json:"tool_name,omitempty"`    // Tool name resolved for a tool result
	Name        string                     `json:"name,omitempty"`         // Optional OpenAI message "name"
	IsSystemTop bool                       `json:"-"`                      // True when lifted from Anthropic top-level "system"
	HasParts    bool                       `json:"-"`                      // True when wire content was a JSON array
	Modified    bool                       `json:"-"`                      // True when pruner/injector modified this message
	Extra       map[string]json.RawMessage `json:"-"`                      // Preserved wire fields (reasoning_content, cache_control, refusal, etc.)
	Raw         json.RawMessage            `json:"-"`                      // Original wire JSON for lossless passthrough when !Modified
}

// MemoryRecord is a persisted project-scoped or global memory entry.
type MemoryRecord struct {
	ID          string      `json:"id"`
	ProjectID   string      `json:"project_id"`
	Scope       MemoryScope `json:"scope"`
	Content     string      `json:"content"`
	ContentHash string      `json:"content_hash"`
	Tags        []string    `json:"tags"`
	TokenCount  int         `json:"token_count"`
	Pinned      bool        `json:"pinned"`
	CreatedAt   time.Time   `json:"created_at"`
	LastUsedAt  time.Time   `json:"last_used_at"`
}

// ProcessResult describes the outcome of running the memory & pruning middleware
// on a single inbound chat request.
type ProcessResult struct {
	Messages              []NormalizedMessage `json:"-"`
	Modified              bool                `json:"modified"`
	ProjectID             string              `json:"project_id"`
	ShadowMode            bool                `json:"shadow_mode"`
	Bypassed              bool                `json:"bypassed"`
	RawInputTokens        int                 `json:"raw_input_tokens"`
	ForwardedInputTokens  int                 `json:"forwarded_input_tokens"`
	InjectedMemoryTokens  int                 `json:"injected_memory_tokens"`
	RedundantRefetchCount int                 `json:"redundant_refetch_count"`
	PrunedToolOutputs     int                 `json:"pruned_tool_outputs"`
	CompactedTurns        int                 `json:"compacted_turns"`
	ProxyLatencyMs        int64               `json:"proxy_latency_ms"`
	InjectedMemoryIDs     []string            `json:"injected_memory_ids,omitempty"`
}

// TelemetryEvent records per-request token, cache, pruning, and latency metrics.
type TelemetryEvent struct {
	ID                    string    `json:"id"`
	SessionID             string    `json:"session_id"`
	ProjectID             string    `json:"project_id"`
	RawInputTokens        int       `json:"raw_input_tokens"`
	ForwardedInputTokens  int       `json:"forwarded_input_tokens"`
	CachedTokens          int       `json:"cached_tokens"`
	InjectedMemoryTokens  int       `json:"injected_memory_tokens"`
	RedundantRefetchCount int       `json:"redundant_refetch_count"`
	ProxyLatencyMs        int64     `json:"proxy_latency_ms"`
	ShadowMode            bool      `json:"shadow_mode"`
	CreatedAt             time.Time `json:"created_at"`
}

// RuntimeConfig holds live-tunable middleware settings backed by env defaults
// and persisted overrides in SQLite.
type RuntimeConfig struct {
	Enabled             bool `json:"enabled"`
	ShadowMode          bool `json:"shadow_mode"`
	CompactionThreshold int  `json:"compaction_threshold"`
	KeepRecentTurns     int  `json:"keep_recent_turns"`
	MaxInjectedTokens   int  `json:"max_injected_tokens"`
}

// DefaultRuntimeConfig returns the baseline configuration matching default env values.
func DefaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		Enabled:             DefaultEnabled,
		ShadowMode:          DefaultShadowMode,
		CompactionThreshold: DefaultCompactionThreshold,
		KeepRecentTurns:     DefaultKeepRecentTurns,
		MaxInjectedTokens:   DefaultMaxInjectedTokens,
	}
}

// RuntimeConfigFromEnv loads RuntimeConfig starting from DefaultRuntimeConfig
// and overlaying MEMORY_* environment variables when present and valid.
func RuntimeConfigFromEnv() RuntimeConfig {
	cfg := DefaultRuntimeConfig()
	if v, ok := parseEnvBool(EnvMemoryEnabled); ok {
		cfg.Enabled = v
	}
	if v, ok := parseEnvBool(EnvMemoryShadowMode); ok {
		cfg.ShadowMode = v
	}
	if v, ok := parseEnvPositiveInt(EnvMemoryCompactionThreshold); ok {
		cfg.CompactionThreshold = v
	}
	if v, ok := parseEnvPositiveInt(EnvMemoryKeepRecentTurns); ok {
		cfg.KeepRecentTurns = v
	}
	if v, ok := parseEnvPositiveInt(EnvMemoryMaxInjectedTokens); ok {
		cfg.MaxInjectedTokens = v
	}
	return cfg
}

// Validate checks that all RuntimeConfig thresholds are within sane bounds.
func (c RuntimeConfig) Validate() error {
	if c.CompactionThreshold < 1000 {
		return fmt.Errorf("%w: compaction_threshold must be >= 1000", ErrInvalidConfig)
	}
	if c.KeepRecentTurns < 1 {
		return fmt.Errorf("%w: keep_recent_turns must be >= 1", ErrInvalidConfig)
	}
	if c.MaxInjectedTokens < 0 {
		return fmt.Errorf("%w: max_injected_tokens must be >= 0", ErrInvalidConfig)
	}
	return nil
}

// ApplyPatch returns a copy of c updated with non-nil fields from p, after validation.
func (c RuntimeConfig) ApplyPatch(p PatchConfigRequest) (RuntimeConfig, error) {
	next := c
	if p.Enabled != nil {
		next.Enabled = *p.Enabled
	}
	if p.ShadowMode != nil {
		next.ShadowMode = *p.ShadowMode
	}
	if p.CompactionThreshold != nil {
		next.CompactionThreshold = *p.CompactionThreshold
	}
	if p.KeepRecentTurns != nil {
		next.KeepRecentTurns = *p.KeepRecentTurns
	}
	if p.MaxInjectedTokens != nil {
		next.MaxInjectedTokens = *p.MaxInjectedTokens
	}
	if err := next.Validate(); err != nil {
		return RuntimeConfig{}, err
	}
	return next, nil
}

// ProjectStats aggregates memory counts and telemetry metrics for one project.
type ProjectStats struct {
	ProjectID          string  `json:"project_id"`
	MemoryCount        int     `json:"memory_count"`
	PinnedCount        int     `json:"pinned_count"`
	EpisodicCount      int     `json:"episodic_count"`
	TotalRequests      int64   `json:"total_requests"`
	RawTokens          int64   `json:"raw_tokens"`
	ForwardedTokens    int64   `json:"forwarded_tokens"`
	TokensSaved        int64   `json:"tokens_saved"`
	TokensSavedPct     float64 `json:"tokens_saved_pct"`
	CachedTokens       int64   `json:"cached_tokens"`
	PrefixCacheHitRate float64 `json:"prefix_cache_hit_rate"`
	RedundantRefetches int64   `json:"redundant_refetches"`
	AvgLatencyMs       float64 `json:"avg_latency_ms"`
}

// StatsSummary is returned by GET /api/memory/stats.
type StatsSummary struct {
	TotalRequests      int64          `json:"total_requests"`
	RawTokens          int64          `json:"raw_tokens"`
	ForwardedTokens    int64          `json:"forwarded_tokens"`
	TokensSaved        int64          `json:"tokens_saved"`
	TokensSavedPct     float64        `json:"tokens_saved_pct"`
	CachedTokens       int64          `json:"cached_tokens"`
	PrefixCacheHitRate float64        `json:"prefix_cache_hit_rate"`
	RedundantRefetches int64          `json:"redundant_refetches"`
	AvgLatencyMs       float64        `json:"avg_latency_ms"`
	Projects           []ProjectStats `json:"projects"`
}

// RetrieveOptions controls budget-capped memory retrieval for a chat turn.
type RetrieveOptions struct {
	ProjectID     string
	Query         string
	MaxTokens     int
	MaxPinned     int
	MaxEpisodic   int
	IncludeGlobal bool
}

// RetrievedMemories splits retrieved records by scope alongside their combined token budget.
type RetrievedMemories struct {
	Pinned      []MemoryRecord `json:"pinned"`
	Episodic    []MemoryRecord `json:"episodic"`
	Global      []MemoryRecord `json:"global,omitempty"`
	TotalTokens int            `json:"total_tokens"`
}

// ListFilter narrows List and Search queries in MemoryStore.
type ListFilter struct {
	ProjectID string
	Scope     MemoryScope
	Query     string
	Limit     int
	Offset    int
}

// UpsertMemoryInput carries fields for inserting or deduplicating a memory record.
type UpsertMemoryInput struct {
	ProjectID string      `json:"project_id"`
	Scope     MemoryScope `json:"scope"`
	Content   string      `json:"content"`
	Tags      []string    `json:"tags,omitempty"`
}

// UpdateMemoryInput carries mutable fields for updating an existing memory record.
type UpdateMemoryInput struct {
	Content *string      `json:"content,omitempty"`
	Tags    *[]string    `json:"tags,omitempty"`
	Pinned  *bool        `json:"pinned,omitempty"`
	Scope   *MemoryScope `json:"scope,omitempty"`
}

// PruneOptions tunes deterministic pruning and compaction in the pruner package layer.
type PruneOptions struct {
	CompactionThreshold int
	KeepRecentTurns     int
	MaxToolOutputChars  int
}

// PruneResult captures the pruned conversation slice and diagnostic counters.
type PruneResult struct {
	Messages              []NormalizedMessage
	Modified              bool
	RawInputTokens        int
	ForwardedInputTokens  int
	PrunedToolOutputs     int
	CompactedTurns        int
	RedundantRefetchCount int
	SummaryGenerated      bool
}

// ExtractedCandidate represents a candidate episodic memory extracted from a completed turn.
type ExtractedCandidate struct {
	Content string
	Tags    []string
	Scope   MemoryScope
}

// MemoryStore defines the persistence contract implemented by Store over SQLite.
type MemoryStore interface {
	EnsureSchema(ctx context.Context) error
	Upsert(ctx context.Context, in UpsertMemoryInput) (*MemoryRecord, error)
	GetByID(ctx context.Context, id string) (*MemoryRecord, error)
	List(ctx context.Context, filter ListFilter) ([]MemoryRecord, error)
	Search(ctx context.Context, filter ListFilter) ([]MemoryRecord, error)
	Retrieve(ctx context.Context, opts RetrieveOptions) (*RetrievedMemories, error)
	Update(ctx context.Context, id string, patch UpdateMemoryInput) (*MemoryRecord, error)
	Delete(ctx context.Context, id string) error
	TouchLastUsed(ctx context.Context, ids []string) error
	ListProjects(ctx context.Context) ([]string, error)
	RecordTelemetry(ctx context.Context, ev TelemetryEvent) error
	GetStats(ctx context.Context, projectID string) (*StatsSummary, error)
	GetConfig(ctx context.Context) (RuntimeConfig, error)
	SaveConfig(ctx context.Context, cfg RuntimeConfig) (RuntimeConfig, error)
}

// --- REST API DTOs for /api/memory/* ---

// MemoryListResponse is returned by GET /api/memory.
type MemoryListResponse struct {
	Memories []MemoryRecord `json:"memories"`
	Projects []string       `json:"projects"`
	Total    int            `json:"total"`
}

// MemorySearchResponse is returned by GET /api/memory/search.
type MemorySearchResponse struct {
	Query    string         `json:"query"`
	Memories []MemoryRecord `json:"memories"`
	Total    int            `json:"total"`
}

// PinMemoryRequest is accepted by POST /api/memory/pin.
// Provide either ID (to pin an existing memory) or Content (to create a new pinned/global memory).
type PinMemoryRequest struct {
	ID        string      `json:"id,omitempty"`
	ProjectID string      `json:"project_id,omitempty"`
	Scope     MemoryScope `json:"scope,omitempty"`
	Content   string      `json:"content,omitempty"`
	Tags      []string    `json:"tags,omitempty"`
}

// PatchMemoryRequest is accepted by PATCH /api/memory/{id}.
type PatchMemoryRequest struct {
	Pinned  *bool        `json:"pinned,omitempty"`
	Scope   *MemoryScope `json:"scope,omitempty"`
	Content *string      `json:"content,omitempty"`
	Tags    *[]string    `json:"tags,omitempty"`
}

// MemoryItemResponse is returned by POST /api/memory/pin and PATCH /api/memory/{id}.
type MemoryItemResponse struct {
	Memory MemoryRecord `json:"memory"`
}

// MemoryDeleteResponse is returned by DELETE /api/memory/{id}.
type MemoryDeleteResponse struct {
	Deleted bool   `json:"deleted"`
	ID      string `json:"id"`
}

// PatchConfigRequest is accepted by PATCH /api/memory/config.
type PatchConfigRequest struct {
	Enabled             *bool `json:"enabled,omitempty"`
	ShadowMode          *bool `json:"shadow_mode,omitempty"`
	CompactionThreshold *int  `json:"compaction_threshold,omitempty"`
	KeepRecentTurns     *int  `json:"keep_recent_turns,omitempty"`
	MaxInjectedTokens   *int  `json:"max_injected_tokens,omitempty"`
}

// EstimateTokens provides a fast, deterministic token estimate (~4 bytes/token)
// aligned with 9router-go's existing prompt estimation heuristic.
func EstimateTokens(text string) int {
	n := len(text)
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

// EstimateMessagesTokens estimates the total input token count across a slice
// of normalized messages, including text content, structured parts, and tool calls.
func EstimateMessagesTokens(msgs []NormalizedMessage) int {
	total := 0
	for i := range msgs {
		m := &msgs[i]
		total += 4 // per-message framing overhead
		if m.HasParts && len(m.Parts) > 0 {
			for j := range m.Parts {
				p := &m.Parts[j]
				if p.Text != "" {
					total += EstimateTokens(p.Text)
				}
				if len(p.Content) > 0 {
					total += EstimateTokens(string(p.Content))
				}
				if len(p.Input) > 0 {
					total += EstimateTokens(string(p.Input))
				}
			}
		} else if m.Content != "" {
			total += EstimateTokens(m.Content)
		}
		for j := range m.ToolCalls {
			tc := &m.ToolCalls[j]
			total += EstimateTokens(tc.Name) + EstimateTokens(tc.Arguments)
		}
	}
	return total
}

func parseEnvBool(key string) (bool, bool) {
	raw, ok := os.LookupEnv(key)
	if !ok {
		return false, false
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, false
	}
	return v, true
}

func parseEnvPositiveInt(key string) (int, bool) {
	raw, ok := os.LookupEnv(key)
	if !ok {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}
