package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Compile-time assertion that Store implements MemoryStore.
var _ MemoryStore = (*Store)(nil)

// configKey enumerates the persisted keys in the memory_config table.
type configKey string

const (
	cfgKeyEnabled             configKey = "enabled"
	cfgKeyShadowMode          configKey = "shadow_mode"
	cfgKeyCompactionThreshold configKey = "compaction_threshold"
	cfgKeyKeepRecentTurns     configKey = "keep_recent_turns"
	cfgKeyMaxInjectedTokens   configKey = "max_injected_tokens"
)

const (
	// minEpisodicRelevance filters out low-signal episodic matches during Retrieve.
	minEpisodicRelevance = 0.18
	// episodicRecencyHalfScaleDays controls exponential recency decay: exp(-ageDays / 30).
	episodicRecencyHalfScaleDays = 30.0
	// maxFTSQueryTerms caps the number of tokens sent to SQLite FTS5 MATCH.
	maxFTSQueryTerms = 24
	// maxEpisodicCandidates caps raw FTS5 candidates scored per Retrieve call.
	maxEpisodicCandidates = 64
)

var (
	filenameRegex = regexp.MustCompile(`(?i)\b(?:[a-z0-9_./-]+\.(?:go|ts|tsx|js|jsx|mjs|cjs|svelte|py|rs|java|rb|php|sql|json|yaml|yml|toml|md|sh|css|html|env|mod|sum|txt)|Makefile|Dockerfile|go\.mod|go\.sum|package\.json|tsconfig\.json)\b`)
	identRegex    = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]{2,}\b`)
)

// retrievalStopwords are pure English filler terms excluded from retrieval scoring
// so unrelated memories do not match on words like "the" or "please".
var retrievalStopwords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "that": {}, "this": {},
	"these": {}, "those": {}, "are": {}, "was": {}, "were": {}, "been": {}, "being": {},
	"have": {}, "has": {}, "had": {}, "does": {}, "did": {}, "can": {}, "could": {},
	"will": {}, "would": {}, "should": {}, "may": {}, "might": {}, "must": {},
	"you": {}, "your": {}, "our": {}, "their": {}, "they": {}, "them": {}, "its": {},
	"into": {}, "over": {}, "after": {}, "before": {}, "about": {}, "please": {},
	"just": {}, "only": {}, "also": {}, "not": {}, "all": {}, "any": {}, "some": {},
	"then": {}, "than": {}, "when": {}, "where": {}, "what": {}, "which": {}, "how": {},
	"why": {}, "who": {}, "but": {}, "out": {}, "use": {}, "using": {},
}

// Store implements MemoryStore over an existing SQLite *sql.DB using additive
// tables, FTS5 full-text search, and a write mutex to prevent SQLITE_BUSY under
// concurrent goroutines.
type Store struct {
	db      *sql.DB
	writeMu sync.Mutex
}

// NewStore creates a Store backed by db and initializes its additive schema
// and SQLite concurrency PRAGMAs.
func NewStore(db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("memory store: nil *sql.DB")
	}
	s := &Store{db: db}
	if err := s.EnsureSchema(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}

// ContentHash computes a deterministic SHA-256 hex digest of whitespace-normalized,
// lowercased, trimmed content for per-project deduplication.
func ContentHash(content string) string {
	normalized := strings.ToLower(strings.Join(strings.Fields(content), " "))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// EnsureSchema activates WAL + busy_timeout PRAGMAs and creates all additive
// memory tables, indexes, FTS5 virtual table, and sync triggers idempotently.
func (s *Store) EnsureSchema(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	pragmas := []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA busy_timeout=5000;`,
	}
	for _, stmt := range pragmas {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("memory store pragma (%s): %w", stmt, err)
		}
	}

	ddl := []string{
		`CREATE TABLE IF NOT EXISTS memories (
			id INTEGER PRIMARY KEY,
			project_id TEXT NOT NULL,
			scope TEXT NOT NULL CHECK(scope IN ('pinned','episodic','global')),
			content TEXT NOT NULL,
			content_hash TEXT NOT NULL,
			tags TEXT,
			token_count INTEGER NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			last_used_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_memories_project_hash
			ON memories(project_id, content_hash);`,
		`CREATE INDEX IF NOT EXISTS idx_memories_project_scope
			ON memories(project_id, scope, last_used_at DESC);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
			content,
			tags,
			content='memories',
			content_rowid='id'
		);`,
		`CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
			INSERT INTO memories_fts(rowid, content, tags)
			VALUES (new.id, new.content, COALESCE(new.tags, ''));
		END;`,
		`CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
			INSERT INTO memories_fts(memories_fts, rowid, content, tags)
			VALUES ('delete', old.id, old.content, COALESCE(old.tags, ''));
		END;`,
		`CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE OF content, tags ON memories BEGIN
			INSERT INTO memories_fts(memories_fts, rowid, content, tags)
			VALUES ('delete', old.id, old.content, COALESCE(old.tags, ''));
			INSERT INTO memories_fts(rowid, content, tags)
			VALUES (new.id, new.content, COALESCE(new.tags, ''));
		END;`,
		`CREATE TABLE IF NOT EXISTS memory_telemetry (
			id INTEGER PRIMARY KEY,
			session_id TEXT,
			project_id TEXT,
			raw_input_tokens INTEGER,
			forwarded_input_tokens INTEGER,
			cached_tokens INTEGER,
			injected_memory_tokens INTEGER,
			redundant_refetch_count INTEGER,
			proxy_latency_ms INTEGER,
			shadow_mode INTEGER,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
		`CREATE INDEX IF NOT EXISTS idx_memory_telemetry_project
			ON memory_telemetry(project_id, created_at DESC);`,
		`CREATE TABLE IF NOT EXISTS memory_config (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);`,
	}

	for _, stmt := range ddl {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("memory store schema init: %w", err)
		}
	}
	return nil
}

// Upsert inserts a new memory record or deduplicates against an existing
// (project_id, content_hash) entry, refreshing last_used_at and promoting
// tags/pinned scope when provided.
func (s *Store) Upsert(ctx context.Context, in UpsertMemoryInput) (*MemoryRecord, error) {
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return nil, ErrEmptyContent
	}

	scope := in.Scope
	if scope == "" {
		scope = ScopeEpisodic
	} else {
		parsed, ok := ParseScope(string(scope))
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidScope, in.Scope)
		}
		scope = parsed
	}

	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		projectID = DefaultProjectID
	}

	hash := ContentHash(content)
	tokens := EstimateTokens(content)
	tagsJSON := marshalTags(in.Tags)

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if scope == ScopeEpisodic {
		if filePath, newKeys, ok := parseFileContextContent(content); ok {
			rec, err := s.upsertFileContextLocked(ctx, projectID, filePath, newKeys, tagsJSON)
			if err != nil {
				return nil, err
			}
			if rec != nil {
				return rec, nil
			}
		}
	}

	const upsertSQL = `
		INSERT INTO memories (project_id, scope, content, content_hash, tags, token_count)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_id, content_hash) DO UPDATE SET
			last_used_at = CURRENT_TIMESTAMP,
			tags = CASE WHEN excluded.tags != '[]' THEN excluded.tags ELSE memories.tags END,
			scope = CASE WHEN excluded.scope = 'pinned' THEN 'pinned' ELSE memories.scope END
	`
	if _, err := s.db.ExecContext(ctx, upsertSQL, projectID, string(scope), content, hash, tagsJSON, tokens); err != nil {
		return nil, fmt.Errorf("memory upsert: %w", err)
	}

	const selectSQL = `
		SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at
		FROM memories
		WHERE project_id = ? AND content_hash = ?
	`
	rec, err := scanMemoryRecord(s.db.QueryRowContext(ctx, selectSQL, projectID, hash))
	if err != nil {
		return nil, fmt.Errorf("memory upsert readback: %w", err)
	}
	return rec, nil
}

type fileContextRow struct {
	id      int64
	content string
}

// upsertFileContextLocked merges episodic file-context entries for the same
// (project_id, filePath) so additional config keys enrich one row instead of
// creating near-duplicate memories.
func (s *Store) upsertFileContextLocked(ctx context.Context, projectID, filePath string, newKeys []string, tagsJSON string) (*MemoryRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("memory file-context tx: %w", err)
	}
	defer tx.Rollback()

	exactBare := formatFileContextContent(filePath, nil)
	keyedLike := escapeSQLLike(fileContextPrefix+filePath+fileContextKeysSep) + "%"

	rows, err := tx.QueryContext(ctx, `
		SELECT id, content
		FROM memories
		WHERE project_id = ? AND scope = 'episodic'
		  AND (content = ? OR content LIKE ? ESCAPE '\')
		ORDER BY id ASC
	`, projectID, exactBare, keyedLike)
	if err != nil {
		return nil, fmt.Errorf("memory file-context lookup: %w", err)
	}

	var existing []fileContextRow
	for rows.Next() {
		var r fileContextRow
		if err := rows.Scan(&r.id, &r.content); err != nil {
			rows.Close()
			return nil, fmt.Errorf("memory file-context scan: %w", err)
		}
		if parsedPath, _, ok := parseFileContextContent(r.content); ok && parsedPath == filePath {
			existing = append(existing, r)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("memory file-context rows: %w", err)
	}
	rows.Close()

	if len(existing) == 0 {
		return nil, nil
	}

	var mergedKeys []string
	for _, r := range existing {
		_, rowKeys, _ := parseFileContextContent(r.content)
		mergedKeys = mergeFileContextKeys(mergedKeys, rowKeys, maxMergedFileContextKeys)
	}
	mergedKeys = mergeFileContextKeys(mergedKeys, newKeys, maxMergedFileContextKeys)

	mergedContent := formatFileContextContent(filePath, mergedKeys)
	mergedHash := ContentHash(mergedContent)
	mergedTokens := EstimateTokens(mergedContent)

	const selectByIDSQL = `
		SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at
		FROM memories
		WHERE id = ?
	`

	var nonEpisodicID int64
	err = tx.QueryRowContext(ctx, `
		SELECT id
		FROM memories
		WHERE project_id = ? AND content_hash = ? AND scope != 'episodic'
		LIMIT 1
	`, projectID, mergedHash).Scan(&nonEpisodicID)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("memory file-context conflict check: %w", err)
	}
	if err == nil {
		for _, r := range existing {
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM memories WHERE id = ?`, r.id); delErr != nil {
				return nil, fmt.Errorf("memory file-context prune duplicate: %w", delErr)
			}
		}
		if _, updErr := tx.ExecContext(ctx, `UPDATE memories SET last_used_at = CURRENT_TIMESTAMP WHERE id = ?`, nonEpisodicID); updErr != nil {
			return nil, fmt.Errorf("memory file-context touch non-episodic: %w", updErr)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("memory file-context commit: %w", err)
		}
		rec, readErr := scanMemoryRecord(s.db.QueryRowContext(ctx, selectByIDSQL, nonEpisodicID))
		if readErr != nil {
			return nil, fmt.Errorf("memory file-context readback: %w", readErr)
		}
		return rec, nil
	}

	keepID := existing[0].id
	for _, dup := range existing[1:] {
		if _, delErr := tx.ExecContext(ctx, `DELETE FROM memories WHERE id = ?`, dup.id); delErr != nil {
			return nil, fmt.Errorf("memory file-context delete duplicate: %w", delErr)
		}
	}
	if _, updErr := tx.ExecContext(ctx, `
		UPDATE memories
		SET content = ?,
			content_hash = ?,
			token_count = ?,
			last_used_at = CURRENT_TIMESTAMP,
			tags = CASE WHEN ? != '[]' THEN ? ELSE tags END
		WHERE id = ?
	`, mergedContent, mergedHash, mergedTokens, tagsJSON, tagsJSON, keepID); updErr != nil {
		return nil, fmt.Errorf("memory file-context update: %w", updErr)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("memory file-context commit: %w", err)
	}

	rec, readErr := scanMemoryRecord(s.db.QueryRowContext(ctx, selectByIDSQL, keepID))
	if readErr != nil {
		return nil, fmt.Errorf("memory file-context readback: %w", readErr)
	}
	return rec, nil
}

func escapeSQLLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// GetByID fetches a single memory record by its decimal ID string.
func (s *Store) GetByID(ctx context.Context, id string) (*MemoryRecord, error) {
	numID, err := parseMemoryID(id)
	if err != nil {
		return nil, err
	}
	const query = `
		SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at
		FROM memories
		WHERE id = ?
	`
	rec, err := scanMemoryRecord(s.db.QueryRowContext(ctx, query, numID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrMemoryNotFound
		}
		return nil, fmt.Errorf("memory get by id: %w", err)
	}
	return rec, nil
}

// List returns memory records matching filter. When filter.Query is non-empty,
// List delegates to FTS5 Search.
func (s *Store) List(ctx context.Context, filter ListFilter) ([]MemoryRecord, error) {
	if strings.TrimSpace(filter.Query) != "" {
		return s.Search(ctx, filter)
	}

	var conds []string
	var args []any

	if pid := strings.TrimSpace(filter.ProjectID); pid != "" {
		conds = append(conds, "project_id = ?")
		args = append(args, pid)
	}
	if filter.Scope != "" {
		parsed, ok := ParseScope(string(filter.Scope))
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidScope, filter.Scope)
		}
		conds = append(conds, "scope = ?")
		args = append(args, string(parsed))
	}

	var qb strings.Builder
	qb.WriteString(`SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at FROM memories`)
	if len(conds) > 0 {
		qb.WriteString(" WHERE ")
		qb.WriteString(strings.Join(conds, " AND "))
	}
	qb.WriteString(` ORDER BY CASE scope WHEN 'pinned' THEN 0 WHEN 'global' THEN 1 ELSE 2 END, last_used_at DESC, id DESC`)
	if filter.Limit > 0 {
		qb.WriteString(" LIMIT ?")
		args = append(args, filter.Limit)
		if filter.Offset > 0 {
			qb.WriteString(" OFFSET ?")
			args = append(args, filter.Offset)
		}
	} else if filter.Offset > 0 {
		qb.WriteString(" LIMIT -1 OFFSET ?")
		args = append(args, filter.Offset)
	}

	rows, err := s.db.QueryContext(ctx, qb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("memory list: %w", err)
	}
	defer rows.Close()

	return scanMemoryRows(rows)
}

// Search performs a safe FTS5 search over memory content and tags, ranking by
// BM25 relevance and recency. If filter.Query has no valid searchable tokens,
// Search returns an empty non-nil slice without error.
func (s *Store) Search(ctx context.Context, filter ListFilter) ([]MemoryRecord, error) {
	ftsQuery := buildFTSQuery(filter.Query, true, false)
	if ftsQuery == "" {
		return []MemoryRecord{}, nil
	}

	conds := []string{"memories_fts MATCH ?"}
	args := []any{ftsQuery}

	if pid := strings.TrimSpace(filter.ProjectID); pid != "" {
		conds = append(conds, "m.project_id = ?")
		args = append(args, pid)
	}
	if filter.Scope != "" {
		parsed, ok := ParseScope(string(filter.Scope))
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidScope, filter.Scope)
		}
		conds = append(conds, "m.scope = ?")
		args = append(args, string(parsed))
	}

	var qb strings.Builder
	qb.WriteString(`
		SELECT m.id, m.project_id, m.scope, m.content, m.content_hash, m.tags, m.token_count, m.created_at, m.last_used_at
		FROM memories_fts
		JOIN memories m ON m.id = memories_fts.rowid
		WHERE `)
	qb.WriteString(strings.Join(conds, " AND "))
	qb.WriteString(` ORDER BY bm25(memories_fts) ASC, m.last_used_at DESC, m.id DESC`)
	if filter.Limit > 0 {
		qb.WriteString(" LIMIT ?")
		args = append(args, filter.Limit)
		if filter.Offset > 0 {
			qb.WriteString(" OFFSET ?")
			args = append(args, filter.Offset)
		}
	} else if filter.Offset > 0 {
		qb.WriteString(" LIMIT -1 OFFSET ?")
		args = append(args, filter.Offset)
	}

	rows, err := s.db.QueryContext(ctx, qb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("memory search: %w", err)
	}
	defer rows.Close()

	return scanMemoryRows(rows)
}

// Retrieve performs budget-capped hybrid retrieval returning Pinned, Global,
// and relevant Episodic memories for a chat turn.
func (s *Store) Retrieve(ctx context.Context, opts RetrieveOptions) (*RetrievedMemories, error) {
	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxInjectedTokens
	}

	result := &RetrievedMemories{
		Pinned:   []MemoryRecord{},
		Episodic: []MemoryRecord{},
	}

	projectID := strings.TrimSpace(opts.ProjectID)
	sessionOnly := projectID == "" || projectID == DefaultProjectID || IsSessionProjectID(projectID)

	// 1. Fetch pinned and global memories in a single query.
	pinnedCandidates, globalCandidates, err := s.fetchPinnedAndGlobal(ctx, projectID, sessionOnly, opts.IncludeGlobal)
	if err != nil {
		return nil, err
	}

	totalTokens := 0
	for _, rec := range pinnedCandidates {
		if opts.MaxPinned > 0 && len(result.Pinned) >= opts.MaxPinned {
			break
		}
		tok := recordTokens(rec)
		if totalTokens+tok > maxTokens {
			continue
		}
		result.Pinned = append(result.Pinned, rec)
		totalTokens += tok
	}

	for _, rec := range globalCandidates {
		tok := recordTokens(rec)
		if totalTokens+tok > maxTokens {
			continue
		}
		result.Global = append(result.Global, rec)
		totalTokens += tok
	}

	// 2. Fetch and hybrid-rank episodic candidates when query is present and budget remains.
	if totalTokens < maxTokens && strings.TrimSpace(opts.Query) != "" && (!sessionOnly || projectID == DefaultProjectID) {
		episodicRanked, err := s.fetchRankedEpisodic(ctx, projectID, sessionOnly, opts.IncludeGlobal, opts.Query)
		if err != nil {
			return nil, err
		}
		for _, rec := range episodicRanked {
			if opts.MaxEpisodic > 0 && len(result.Episodic) >= opts.MaxEpisodic {
				break
			}
			tok := recordTokens(rec)
			if totalTokens+tok > maxTokens {
				continue
			}
			result.Episodic = append(result.Episodic, rec)
			totalTokens += tok
		}
	}

	result.TotalTokens = totalTokens
	return result, nil
}

func (s *Store) fetchPinnedAndGlobal(ctx context.Context, projectID string, sessionOnly bool, includeGlobal bool) (pinned []MemoryRecord, global []MemoryRecord, err error) {
	var query string
	var args []any

	switch {
	case sessionOnly:
		query = `
			SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at
			FROM memories
			WHERE scope = 'global' OR (project_id = ? AND scope = 'pinned')
			ORDER BY CASE scope WHEN 'pinned' THEN 0 ELSE 1 END, last_used_at DESC, id DESC
		`
		args = []any{DefaultProjectID}
	case includeGlobal:
		query = `
			SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at
			FROM memories
			WHERE (project_id = ? AND scope = 'pinned')
			   OR scope = 'global'
			   OR (project_id = ? AND scope = 'pinned')
			ORDER BY
				CASE WHEN project_id = ? AND scope = 'pinned' THEN 0
				     WHEN scope = 'pinned' THEN 1
				     ELSE 2 END,
				last_used_at DESC, id DESC
		`
		args = []any{projectID, DefaultProjectID, projectID}
	default:
		query = `
			SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at
			FROM memories
			WHERE project_id = ? AND scope = 'pinned'
			ORDER BY last_used_at DESC, id DESC
		`
		args = []any{projectID}
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("memory retrieve pinned/global: %w", err)
	}
	defer rows.Close()

	records, err := scanMemoryRows(rows)
	if err != nil {
		return nil, nil, err
	}
	for _, rec := range records {
		switch rec.Scope {
		case ScopePinned:
			pinned = append(pinned, rec)
		case ScopeGlobal:
			global = append(global, rec)
		}
	}
	return pinned, global, nil
}

type scoredMemory struct {
	rec   MemoryRecord
	score float64
}

func (s *Store) fetchRankedEpisodic(ctx context.Context, projectID string, sessionOnly bool, includeGlobal bool, rawQuery string) ([]MemoryRecord, error) {
	ftsQuery := buildFTSQuery(rawQuery, false, true)
	if ftsQuery == "" {
		return nil, nil
	}

	var cond string
	var args []any
	args = append(args, ftsQuery)

	switch {
	case sessionOnly:
		cond = "m.project_id = ? AND m.scope = 'episodic'"
		args = append(args, DefaultProjectID)
	case includeGlobal:
		cond = "m.project_id IN (?, ?) AND m.scope = 'episodic'"
		args = append(args, projectID, DefaultProjectID)
	default:
		cond = "m.project_id = ? AND m.scope = 'episodic'"
		args = append(args, projectID)
	}

	query := fmt.Sprintf(`
		SELECT m.id, m.project_id, m.scope, m.content, m.content_hash, m.tags, m.token_count, m.created_at, m.last_used_at,
		       bm25(memories_fts) AS rank
		FROM memories_fts
		JOIN memories m ON m.id = memories_fts.rowid
		WHERE memories_fts MATCH ? AND %s
		ORDER BY rank ASC, m.last_used_at DESC
		LIMIT ?
	`, cond)
	args = append(args, maxEpisodicCandidates)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("memory retrieve episodic: %w", err)
	}
	defer rows.Close()

	queryTokens := extractSearchTokens(rawQuery, true)
	queryFilenames, queryIdents := extractQuerySignals(rawQuery)
	now := time.Now().UTC()

	var scored []scoredMemory
	for rows.Next() {
		var (
			id         int64
			pid        string
			scopeStr   string
			content    string
			hash       string
			tagsRaw    sql.NullString
			tokenCount int
			createdRaw any
			usedRaw    any
			bm25Val    float64
		)
		if err := rows.Scan(&id, &pid, &scopeStr, &content, &hash, &tagsRaw, &tokenCount, &createdRaw, &usedRaw, &bm25Val); err != nil {
			return nil, fmt.Errorf("memory retrieve scan: %w", err)
		}
		rec := buildMemoryRecord(id, pid, scopeStr, content, hash, tagsRaw, tokenCount, createdRaw, usedRaw)

		relevance, finalScore := scoreEpisodicCandidate(rec, bm25Val, queryTokens, queryFilenames, queryIdents, now)
		if relevance < minEpisodicRelevance {
			continue
		}
		scored = append(scored, scoredMemory{rec: rec, score: finalScore})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory retrieve rows: %w", err)
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].rec.LastUsedAt.After(scored[j].rec.LastUsedAt)
	})

	out := make([]MemoryRecord, 0, len(scored))
	for _, item := range scored {
		out = append(out, item.rec)
	}
	return out, nil
}

func scoreEpisodicCandidate(
	rec MemoryRecord,
	bm25Val float64,
	queryTokens []string,
	queryFilenames []string,
	queryIdents []string,
	now time.Time,
) (relevance float64, finalScore float64) {
	// SQLite FTS5 bm25() returns negative scores (more negative = stronger match).
	posBM25 := -bm25Val
	if posBM25 < 0 {
		posBM25 = 0
	}
	bm25Norm := posBM25 / (posBM25 + 1.0)

	// Compute lexical overlap against memory content + tags so small tables
	// (where FTS5 IDF is near zero) still score true matches accurately while
	// rejecting weak accidental single-word hits on long prompts.
	haystack := strings.ToLower(rec.Content + " " + strings.Join(rec.Tags, " "))
	docTokens := tokenSet(haystack)

	matched := 0
	for _, qt := range queryTokens {
		if _, ok := docTokens[qt]; ok {
			matched++
		}
	}
	denom := len(queryTokens)
	if denom > 6 {
		denom = 6
	}
	overlap := 0.0
	if denom > 0 {
		overlap = float64(matched) / float64(denom)
		if overlap > 1.0 {
			overlap = 1.0
		}
	}

	// Boost memories referencing the same filenames or code identifiers as the query.
	boost := 0.0
	fileHits := 0
	for _, fn := range queryFilenames {
		if strings.Contains(haystack, fn) {
			fileHits++
		} else if base := strings.ToLower(filepath.Base(fn)); base != fn && len(base) >= 4 && strings.Contains(haystack, base) {
			fileHits++
		}
	}
	if fileHits > 0 {
		fileBoost := 0.35 + float64(fileHits-1)*0.10
		if fileBoost > 0.50 {
			fileBoost = 0.50
		}
		boost += fileBoost
	}

	identHits := 0
	for _, ident := range queryIdents {
		if strings.Contains(haystack, strings.ToLower(ident)) {
			identHits++
		}
	}
	if identHits > 0 {
		identBoost := 0.25 + float64(identHits-1)*0.08
		if identBoost > 0.40 {
			identBoost = 0.40
		}
		boost += identBoost
	}

	relevance = 0.5*bm25Norm + 0.5*overlap + boost

	ageDays := now.Sub(rec.LastUsedAt).Hours() / 24.0
	if ageDays < 0 {
		ageDays = 0
	}
	recency := math.Exp(-ageDays / episodicRecencyHalfScaleDays)
	finalScore = relevance * (0.4 + 0.6*recency)
	return relevance, finalScore
}

// Update applies partial updates to an existing memory record.
func (s *Store) Update(ctx context.Context, id string, patch UpdateMemoryInput) (*MemoryRecord, error) {
	numID, err := parseMemoryID(id)
	if err != nil {
		return nil, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	const selectSQL = `
		SELECT id, project_id, scope, content, content_hash, tags, token_count, created_at, last_used_at
		FROM memories
		WHERE id = ?
	`
	existing, err := scanMemoryRecord(s.db.QueryRowContext(ctx, selectSQL, numID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrMemoryNotFound
		}
		return nil, fmt.Errorf("memory update fetch: %w", err)
	}

	nextContent := existing.Content
	nextHash := existing.ContentHash
	nextTokens := existing.TokenCount
	if patch.Content != nil {
		trimmed := strings.TrimSpace(*patch.Content)
		if trimmed == "" {
			return nil, ErrEmptyContent
		}
		nextContent = trimmed
		nextHash = ContentHash(trimmed)
		nextTokens = EstimateTokens(trimmed)
	}

	nextTags := existing.Tags
	if patch.Tags != nil {
		nextTags = normalizeTags(*patch.Tags)
	}
	tagsJSON := marshalTags(nextTags)

	nextScope := existing.Scope
	if patch.Scope != nil {
		parsed, ok := ParseScope(string(*patch.Scope))
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidScope, *patch.Scope)
		}
		nextScope = parsed
	}
	if patch.Pinned != nil {
		if *patch.Pinned {
			nextScope = ScopePinned
		} else if nextScope == ScopePinned {
			nextScope = ScopeEpisodic
		}
	}

	const updateSQL = `
		UPDATE memories
		SET scope = ?, content = ?, content_hash = ?, tags = ?, token_count = ?, last_used_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`
	if _, err := s.db.ExecContext(ctx, updateSQL, string(nextScope), nextContent, nextHash, tagsJSON, nextTokens, numID); err != nil {
		return nil, fmt.Errorf("memory update: %w", err)
	}

	updated, err := scanMemoryRecord(s.db.QueryRowContext(ctx, selectSQL, numID))
	if err != nil {
		return nil, fmt.Errorf("memory update readback: %w", err)
	}
	return updated, nil
}

// Delete removes a memory record by ID.
func (s *Store) Delete(ctx context.Context, id string) error {
	numID, err := parseMemoryID(id)
	if err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.db.ExecContext(ctx, `DELETE FROM memories WHERE id = ?`, numID)
	if err != nil {
		return fmt.Errorf("memory delete: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("memory delete rows affected: %w", err)
	}
	if affected == 0 {
		return ErrMemoryNotFound
	}
	return nil
}

// TouchLastUsed refreshes last_used_at for all valid IDs in a single batched UPDATE.
func (s *Store) TouchLastUsed(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	seen := make(map[int64]struct{}, len(ids))
	args := make([]any, 0, len(ids))
	placeholders := make([]string, 0, len(ids))
	for _, raw := range ids {
		numID, err := parseMemoryID(raw)
		if err != nil {
			continue
		}
		if _, dup := seen[numID]; dup {
			continue
		}
		seen[numID] = struct{}{}
		args = append(args, numID)
		placeholders = append(placeholders, "?")
	}
	if len(args) == 0 {
		return nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	query := fmt.Sprintf(`UPDATE memories SET last_used_at = CURRENT_TIMESTAMP WHERE id IN (%s)`, strings.Join(placeholders, ","))
	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("memory touch last_used_at: %w", err)
	}
	return nil
}

// ListProjects returns all distinct project IDs across stored memories and telemetry.
func (s *Store) ListProjects(ctx context.Context) ([]string, error) {
	const query = `
		SELECT DISTINCT project_id FROM (
			SELECT project_id FROM memories WHERE project_id != ''
			UNION
			SELECT project_id FROM memory_telemetry WHERE project_id IS NOT NULL AND project_id != ''
		)
		ORDER BY project_id ASC
	`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("memory list projects: %w", err)
	}
	defer rows.Close()

	projects := make([]string, 0)
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, fmt.Errorf("memory list projects scan: %w", err)
		}
		if pid != "" {
			projects = append(projects, pid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory list projects rows: %w", err)
	}
	return projects, nil
}

// RecordTelemetry persists a single per-request telemetry event.
func (s *Store) RecordTelemetry(ctx context.Context, ev TelemetryEvent) error {
	shadowInt := 0
	if ev.ShadowMode {
		shadowInt = 1
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	const insertSQL = `
		INSERT INTO memory_telemetry (
			session_id,
			project_id,
			raw_input_tokens,
			forwarded_input_tokens,
			cached_tokens,
			injected_memory_tokens,
			redundant_refetch_count,
			proxy_latency_ms,
			shadow_mode
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`
	_, err := s.db.ExecContext(
		ctx,
		insertSQL,
		ev.SessionID,
		ev.ProjectID,
		ev.RawInputTokens,
		ev.ForwardedInputTokens,
		ev.CachedTokens,
		ev.InjectedMemoryTokens,
		ev.RedundantRefetchCount,
		ev.ProxyLatencyMs,
		shadowInt,
	)
	if err != nil {
		return fmt.Errorf("memory record telemetry: %w", err)
	}
	return nil
}

// GetStats aggregates telemetry metrics and memory counts using two batched
// SQL queries (no N+1 queries). If projectID is non-empty, results are scoped
// to that project.
func (s *Store) GetStats(ctx context.Context, projectID string) (*StatsSummary, error) {
	pidFilter := strings.TrimSpace(projectID)

	byProject := make(map[string]*ProjectStats)
	getOrCreate := func(pid string) *ProjectStats {
		ps, ok := byProject[pid]
		if !ok {
			ps = &ProjectStats{ProjectID: pid}
			byProject[pid] = ps
		}
		return ps
	}

	var (
		totalRequests      int64
		totalRaw           int64
		totalForwarded     int64
		totalCached        int64
		totalRefetches     int64
		totalLatencyMs     int64
	)

	// Query 1: Aggregated telemetry per project.
	var telArgs []any
	telSQL := `
		SELECT
			COALESCE(project_id, '') AS project_id,
			COUNT(*) AS total_requests,
			COALESCE(SUM(raw_input_tokens), 0) AS raw_tokens,
			COALESCE(SUM(forwarded_input_tokens), 0) AS forwarded_tokens,
			COALESCE(SUM(cached_tokens), 0) AS cached_tokens,
			COALESCE(SUM(redundant_refetch_count), 0) AS redundant_refetches,
			COALESCE(SUM(proxy_latency_ms), 0) AS total_latency_ms
		FROM memory_telemetry`
	if pidFilter != "" {
		telSQL += ` WHERE project_id = ?`
		telArgs = append(telArgs, pidFilter)
	}
	telSQL += ` GROUP BY COALESCE(project_id, '')`

	telRows, err := s.db.QueryContext(ctx, telSQL, telArgs...)
	if err != nil {
		return nil, fmt.Errorf("memory stats telemetry query: %w", err)
	}
	defer telRows.Close()

	for telRows.Next() {
		var (
			pid       string
			reqs      int64
			rawTok    int64
			fwdTok    int64
			cachedTok int64
			refetches int64
			latSum    int64
		)
		if err := telRows.Scan(&pid, &reqs, &rawTok, &fwdTok, &cachedTok, &refetches, &latSum); err != nil {
			return nil, fmt.Errorf("memory stats telemetry scan: %w", err)
		}

		totalRequests += reqs
		totalRaw += rawTok
		totalForwarded += fwdTok
		totalCached += cachedTok
		totalRefetches += refetches
		totalLatencyMs += latSum

		if pid == "" {
			continue
		}
		ps := getOrCreate(pid)
		ps.TotalRequests = reqs
		ps.RawTokens = rawTok
		ps.ForwardedTokens = fwdTok
		ps.CachedTokens = cachedTok
		ps.RedundantRefetches = refetches
		ps.TokensSaved, ps.TokensSavedPct = computeTokenSavings(rawTok, fwdTok)
		if fwdTok > 0 {
			ps.PrefixCacheHitRate = float64(cachedTok) / float64(fwdTok)
		}
		if reqs > 0 {
			ps.AvgLatencyMs = float64(latSum) / float64(reqs)
		}
	}
	if err := telRows.Err(); err != nil {
		return nil, fmt.Errorf("memory stats telemetry rows: %w", err)
	}

	// Query 2: Aggregated memory counts per project.
	var memArgs []any
	memSQL := `
		SELECT
			project_id,
			COUNT(*) AS memory_count,
			COALESCE(SUM(CASE WHEN scope = 'pinned' THEN 1 ELSE 0 END), 0) AS pinned_count,
			COALESCE(SUM(CASE WHEN scope = 'episodic' THEN 1 ELSE 0 END), 0) AS episodic_count
		FROM memories`
	if pidFilter != "" {
		memSQL += ` WHERE project_id = ?`
		memArgs = append(memArgs, pidFilter)
	}
	memSQL += ` GROUP BY project_id`

	memRows, err := s.db.QueryContext(ctx, memSQL, memArgs...)
	if err != nil {
		return nil, fmt.Errorf("memory stats memories query: %w", err)
	}
	defer memRows.Close()

	for memRows.Next() {
		var (
			pid           string
			memCount      int
			pinnedCount   int
			episodicCount int
		)
		if err := memRows.Scan(&pid, &memCount, &pinnedCount, &episodicCount); err != nil {
			return nil, fmt.Errorf("memory stats memories scan: %w", err)
		}
		if pid == "" {
			continue
		}
		ps := getOrCreate(pid)
		ps.MemoryCount = memCount
		ps.PinnedCount = pinnedCount
		ps.EpisodicCount = episodicCount
	}
	if err := memRows.Err(); err != nil {
		return nil, fmt.Errorf("memory stats memories rows: %w", err)
	}

	projects := make([]ProjectStats, 0, len(byProject))
	for _, ps := range byProject {
		projects = append(projects, *ps)
	}
	sort.Slice(projects, func(i, j int) bool {
		return projects[i].ProjectID < projects[j].ProjectID
	})

	saved, savedPct := computeTokenSavings(totalRaw, totalForwarded)
	var cacheHitRate float64
	if totalForwarded > 0 {
		cacheHitRate = float64(totalCached) / float64(totalForwarded)
	}
	var avgLatency float64
	if totalRequests > 0 {
		avgLatency = float64(totalLatencyMs) / float64(totalRequests)
	}

	return &StatsSummary{
		TotalRequests:      totalRequests,
		RawTokens:          totalRaw,
		ForwardedTokens:    totalForwarded,
		TokensSaved:        saved,
		TokensSavedPct:     savedPct,
		CachedTokens:       totalCached,
		PrefixCacheHitRate: cacheHitRate,
		RedundantRefetches: totalRefetches,
		AvgLatencyMs:       avgLatency,
		Projects:           projects,
	}, nil
}

// GetConfig loads RuntimeConfig starting from RuntimeConfigFromEnv defaults
// and overlaying any keys persisted in memory_config.
func (s *Store) GetConfig(ctx context.Context) (RuntimeConfig, error) {
	cfg := RuntimeConfigFromEnv()

	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM memory_config`)
	if err != nil {
		return RuntimeConfig{}, fmt.Errorf("memory get config: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return RuntimeConfig{}, fmt.Errorf("memory get config scan: %w", err)
		}
		v = strings.TrimSpace(v)
		switch configKey(k) {
		case cfgKeyEnabled:
			if parsed, err := strconv.ParseBool(v); err == nil {
				cfg.Enabled = parsed
			}
		case cfgKeyShadowMode:
			if parsed, err := strconv.ParseBool(v); err == nil {
				cfg.ShadowMode = parsed
			}
		case cfgKeyCompactionThreshold:
			if parsed, err := strconv.Atoi(v); err == nil && parsed >= 1000 {
				cfg.CompactionThreshold = parsed
			}
		case cfgKeyKeepRecentTurns:
			if parsed, err := strconv.Atoi(v); err == nil && parsed >= 1 {
				cfg.KeepRecentTurns = parsed
			}
		case cfgKeyMaxInjectedTokens:
			if parsed, err := strconv.Atoi(v); err == nil && parsed >= 0 {
				cfg.MaxInjectedTokens = parsed
			}
		}
	}
	if err := rows.Err(); err != nil {
		return RuntimeConfig{}, fmt.Errorf("memory get config rows: %w", err)
	}

	return cfg, nil
}

// SaveConfig validates cfg and persists all runtime configuration keys
// atomically in a single transaction under writeMu.
func (s *Store) SaveConfig(ctx context.Context, cfg RuntimeConfig) (RuntimeConfig, error) {
	if err := cfg.Validate(); err != nil {
		return RuntimeConfig{}, err
	}

	pairs := []struct {
		key configKey
		val string
	}{
		{cfgKeyEnabled, strconv.FormatBool(cfg.Enabled)},
		{cfgKeyShadowMode, strconv.FormatBool(cfg.ShadowMode)},
		{cfgKeyCompactionThreshold, strconv.Itoa(cfg.CompactionThreshold)},
		{cfgKeyKeepRecentTurns, strconv.Itoa(cfg.KeepRecentTurns)},
		{cfgKeyMaxInjectedTokens, strconv.Itoa(cfg.MaxInjectedTokens)},
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RuntimeConfig{}, fmt.Errorf("memory save config begin: %w", err)
	}
	defer tx.Rollback()

	const upsertCfgSQL = `
		INSERT INTO memory_config (key, value, updated_at)
		VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = CURRENT_TIMESTAMP
	`
	for _, p := range pairs {
		if _, err := tx.ExecContext(ctx, upsertCfgSQL, string(p.key), p.val); err != nil {
			return RuntimeConfig{}, fmt.Errorf("memory save config (%s): %w", p.key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return RuntimeConfig{}, fmt.Errorf("memory save config commit: %w", err)
	}
	return cfg, nil
}

// --- Internal helpers ---

func parseMemoryID(id string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil || n <= 0 {
		return 0, ErrMemoryNotFound
	}
	return n, nil
}

func scanMemoryRecord(row *sql.Row) (*MemoryRecord, error) {
	var (
		id         int64
		pid        string
		scopeStr   string
		content    string
		hash       string
		tagsRaw    sql.NullString
		tokenCount int
		createdRaw any
		usedRaw    any
	)
	if err := row.Scan(&id, &pid, &scopeStr, &content, &hash, &tagsRaw, &tokenCount, &createdRaw, &usedRaw); err != nil {
		return nil, err
	}
	rec := buildMemoryRecord(id, pid, scopeStr, content, hash, tagsRaw, tokenCount, createdRaw, usedRaw)
	return &rec, nil
}

func scanMemoryRows(rows *sql.Rows) ([]MemoryRecord, error) {
	out := make([]MemoryRecord, 0)
	for rows.Next() {
		var (
			id         int64
			pid        string
			scopeStr   string
			content    string
			hash       string
			tagsRaw    sql.NullString
			tokenCount int
			createdRaw any
			usedRaw    any
		)
		if err := rows.Scan(&id, &pid, &scopeStr, &content, &hash, &tagsRaw, &tokenCount, &createdRaw, &usedRaw); err != nil {
			return nil, fmt.Errorf("memory scan row: %w", err)
		}
		out = append(out, buildMemoryRecord(id, pid, scopeStr, content, hash, tagsRaw, tokenCount, createdRaw, usedRaw))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory rows err: %w", err)
	}
	return out, nil
}

func buildMemoryRecord(
	id int64,
	projectID string,
	scopeStr string,
	content string,
	hash string,
	tagsRaw sql.NullString,
	tokenCount int,
	createdRaw any,
	usedRaw any,
) MemoryRecord {
	scope := MemoryScope(scopeStr)
	return MemoryRecord{
		ID:          strconv.FormatInt(id, 10),
		ProjectID:   projectID,
		Scope:       scope,
		Content:     content,
		ContentHash: hash,
		Tags:        unmarshalTags(tagsRaw.String),
		TokenCount:  tokenCount,
		Pinned:      scope == ScopePinned,
		CreatedAt:   parseSQLiteTime(createdRaw),
		LastUsedAt:  parseSQLiteTime(usedRaw),
	}
}

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		key := strings.ToLower(t)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	return out
}

func marshalTags(tags []string) string {
	norm := normalizeTags(tags)
	if len(norm) == 0 {
		return "[]"
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func unmarshalTags(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return []string{}
	}
	var tags []string
	if err := json.Unmarshal([]byte(raw), &tags); err != nil || tags == nil {
		return []string{}
	}
	return tags
}

func parseSQLiteTime(v any) time.Time {
	switch tv := v.(type) {
	case time.Time:
		return tv.UTC()
	case []byte:
		return parseTimeString(string(tv))
	case string:
		return parseTimeString(tv)
	default:
		return time.Time{}
	}
}

func parseTimeString(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func recordTokens(rec MemoryRecord) int {
	if rec.TokenCount > 0 {
		return rec.TokenCount
	}
	return EstimateTokens(rec.Content)
}

func computeTokenSavings(raw, forwarded int64) (saved int64, pct float64) {
	if raw > forwarded {
		saved = raw - forwarded
	}
	if raw > 0 {
		pct = (float64(saved) / float64(raw)) * 100.0
	}
	return saved, pct
}

// buildFTSQuery converts an arbitrary user query string into a safe SQLite FTS5
// MATCH expression by extracting alphanumeric tokens, double-quoting each token
// (neutralizing FTS5 operators/punctuation), and joining with OR.
func buildFTSQuery(raw string, prefixMatch bool, filterStopwords bool) string {
	tokens := extractSearchTokens(raw, filterStopwords)
	if len(tokens) == 0 && filterStopwords {
		// If every word was a stopword, fall back to unfiltered tokens.
		tokens = extractSearchTokens(raw, false)
	}
	if len(tokens) == 0 {
		return ""
	}
	if len(tokens) > maxFTSQueryTerms {
		tokens = tokens[:maxFTSQueryTerms]
	}

	parts := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if prefixMatch && len(tok) >= 2 {
			parts = append(parts, `"`+tok+`"*`)
		} else {
			parts = append(parts, `"`+tok+`"`)
		}
	}
	return strings.Join(parts, " OR ")
}

func extractSearchTokens(raw string, filterStopwords bool) []string {
	var tokens []string
	var singleCharTokens []string
	seen := make(map[string]struct{})

	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := strings.ToLower(cur.String())
		cur.Reset()
		if _, dup := seen[tok]; dup {
			return
		}
		if len(tok) == 1 {
			singleCharTokens = append(singleCharTokens, tok)
			return
		}
		if filterStopwords {
			if _, stop := retrievalStopwords[tok]; stop {
				return
			}
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
	}

	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()

	if len(tokens) == 0 && len(singleCharTokens) > 0 {
		for _, tok := range singleCharTokens {
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			tokens = append(tokens, tok)
		}
	}
	return tokens
}

func tokenSet(text string) map[string]struct{} {
	set := make(map[string]struct{})
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		set[strings.ToLower(cur.String())] = struct{}{}
		cur.Reset()
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return set
}

func extractQuerySignals(query string) (filenames []string, idents []string) {
	seenFiles := make(map[string]struct{})
	for _, match := range filenameRegex.FindAllString(query, -1) {
		m := strings.ToLower(strings.Trim(match, ".,;:()[]{}'\"`"))
		if m == "" {
			continue
		}
		if _, dup := seenFiles[m]; dup {
			continue
		}
		seenFiles[m] = struct{}{}
		filenames = append(filenames, m)
	}

	seenIdents := make(map[string]struct{})
	for _, match := range identRegex.FindAllString(query, -1) {
		if !isCodeIdentifier(match) {
			continue
		}
		key := strings.ToLower(match)
		if _, dup := seenIdents[key]; dup {
			continue
		}
		seenIdents[key] = struct{}{}
		idents = append(idents, match)
	}
	return filenames, idents
}

// isCodeIdentifier detects snake_case, camelCase, and PascalCase identifiers.
func isCodeIdentifier(s string) bool {
	if len(s) < 4 {
		return false
	}
	if strings.ContainsRune(s, '_') {
		hasAlnumBefore := false
		hasAlnumAfter := false
		seenUnderscore := false
		for _, r := range s {
			if r == '_' {
				seenUnderscore = true
				continue
			}
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				if !seenUnderscore {
					hasAlnumBefore = true
				} else {
					hasAlnumAfter = true
				}
			}
		}
		if hasAlnumBefore && hasAlnumAfter {
			return true
		}
	}

	// camelCase or PascalCase: must have a lower-to-upper transition (e.g. writeMu, NewStore, ResolveProjectID).
	hasLower := false
	hasTransition := false
	var prev rune
	for i, r := range s {
		if unicode.IsLower(r) {
			hasLower = true
		}
		if i > 0 && unicode.IsLower(prev) && unicode.IsUpper(r) {
			hasTransition = true
		}
		prev = r
	}
	return hasLower && hasTransition
}
