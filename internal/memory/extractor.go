package memory

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// DefaultMaxExtractedCandidates caps the number of episodic facts extracted
	// from a single completed turn so noisy sessions never flood SQLite.
	DefaultMaxExtractedCandidates = 8

	// DefaultExtractTimeout bounds asynchronous SQLite upsert operations so
	// detached background goroutines never hang indefinitely.
	DefaultExtractTimeout = 5 * time.Second

	minConstraintChars       = 20
	maxCandidateChars        = 400
	maxErrorSnippetLen       = 160
	maxFixSnippetLen         = 200
	maxFileContextOut        = 3
	fileContextPrefix        = "Frequently referenced project file: "
	fileContextKeysSep       = " (config keys: "
	maxMergedFileContextKeys = 6
)

var (
	reInjectedMemoryBlock = regexp.MustCompile(`(?is)<project-memory\b[^>]*>.*?</project-memory>`)
	reCodeFenceBlock      = regexp.MustCompile("(?s)```.*?```")
	reConstraintPattern   = regexp.MustCompile(
		`(?i)\b(?:always\s+use|never\s+use|don'?t\s+use|do\s+not\s+use|must\s+use|must\s+not\s+use|` +
			`avoid\s+using|make\s+sure\s+to\s+always|make\s+sure\s+never|remember\s+that|` +
			`remember\s+to\s+always|strictly\s+use|only\s+use|prefer\s+[^\n.;!?]{2,80}\s+over|` +
			`(?:always|never)\s+(?:run|write|keep|put|format|commit|prefer|include|exclude|avoid|enable|disable|return|check|validate|test))\b`,
	)
	reQuestionStarter = regexp.MustCompile(`(?i)^(?:should|can|could|would|do|does|did|is|are|why|how|what|when|where)\b`)
	reStackNoise      = regexp.MustCompile(`(?i)(?:goroutine\s+\d+|traceback\s+\(most\s+recent|\bat\s+\S+\([^)]*:\d+:\d+\)|^\s*[\+\-]{3}\s+|^\s*@@\s+-\d+)`)

	reErrorSignal = regexp.MustCompile(
		`(?i)(?:\b(?:error|failed|panic|fatal|exception|undefined)\s*:|` +
			`\b(?:cannot\s+find|no\s+such\s+file|permission\s+denied|connection\s+refused|` +
			`syntax\s+error|type\s+error|import\s+error|exit\s+status\s+\d+|exit\s+code\s+\d+)\b|` +
			`\b(?:ERR_[A-Z0-9_]+|SQLITE_[A-Z0-9_]+|ENOENT|EACCES|ECONNREFUSED|ETIMEDOUT|EADDRINUSE)\b)`,
	)
	reFixSignal = regexp.MustCompile(
		`(?i)(?:\b(?:fixed|resolved|solved|handled|mitigated)\s+(?:by|in|with|via)\b|` +
			`\b(?:the\s+fix|root\s+cause)\s+(?:is|was)\b|` +
			`\bcaused\s+by\b|` +
			`\b(?:workaround|fix|solution|mitigation|root\s+cause)\s*:|` +
			`\b(?:fixed|resolved)\s+(?:this|it|the\s+issue)\s+by\b|` +
			`\b(?:changed|switched)\s+[^\n.;!?]{2,80}\s+to\b|` +
			`\binstead\s+of\s+failing\b|` +
			`\bto\s+(?:fix|resolve|prevent|avoid)\b|` +
			`\b(?:prevent|avoid)\s+[^\n.;!?]{0,60}(?:error|failure|timeout|lock|busy|SQLITE_)\b)`,
	)

	reProjectFileToken = regexp.MustCompile(
		`^(?:` +
			`/?(?:[A-Za-z0-9._-]+/)+[A-Za-z0-9._-]+\.(?:go|ts|tsx|js|jsx|svelte|yaml|yml|json|sql|toml|md|sh|py|rs|css|html)` +
			`|/?(?:[A-Za-z0-9._-]+/)*(?:go\.mod|go\.sum|Makefile|Dockerfile|docker-compose\.ya?ml|package\.json|tsconfig\.json|vite\.config\.[jt]s|svelte\.config\.[jt]s|Cargo\.toml|pyproject\.toml|requirements\.txt|AGENTS\.md|README\.md|\.env(?:\.[A-Za-z0-9_-]+)?)` +
			`|[A-Za-z0-9_-]+\.(?:go|ts|tsx|js|jsx|svelte|yaml|yml|json|sql|toml)` +
			`)$`,
	)
	reLineColSuffix = regexp.MustCompile(`:\d+(?::\d+)?$`)
	reEnvConfigKey  = regexp.MustCompile(`\b[A-Z][A-Z0-9]{1,}_[A-Z0-9_]{2,}\b`)
	reBulletPrefix  = regexp.MustCompile(`^(?:[-*•]+|\d+[.)])\s+`)
)

// ExtractCandidates deterministically extracts high-signal, durable episodic
// memory candidates from a completed conversation turn without calling any LLM.
//
// Extracted categories:
//   - Explicit user constraints (tag: "constraint")
//   - Resolved error-to-fix pairs (tag: "error-fix")
//   - Frequently referenced project file paths/configs (tag: "file-context")
func ExtractCandidates(msgs []NormalizedMessage, assistantResponse string) []ExtractedCandidate {
	candidates := make([]ExtractedCandidate, 0, DefaultMaxExtractedCandidates)
	seen := make(map[string]struct{}, DefaultMaxExtractedCandidates)

	addCandidate := func(content string, tags []string) {
		if len(candidates) >= DefaultMaxExtractedCandidates {
			return
		}
		clean := collapseWhitespace(content)
		if len(clean) < minConstraintChars {
			return
		}
		clean = truncateAtWordBoundary(clean, maxCandidateChars)
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, ExtractedCandidate{
			Content: clean,
			Tags:    tags,
			Scope:   ScopeEpisodic,
		})
	}

	// 1. Explicit user constraints from clean user messages.
	for _, c := range extractUserConstraints(msgs) {
		addCandidate(c, []string{"constraint"})
	}

	// 2. Resolved error-to-fix pairs combining prior error signals with final resolution.
	if ef := extractErrorFixPair(msgs, assistantResponse); ef != "" {
		addCandidate(ef, []string{"error-fix"})
	}

	// 3. Frequently referenced project file paths and config keys.
	for _, fc := range extractFrequentFileContext(msgs, assistantResponse) {
		addCandidate(fc, []string{"file-context"})
	}

	return candidates
}

// ExtractAsync extracts durable episodic candidates and upserts them into store
// on a detached background goroutine so the hot proxy response path is never
// blocked and client HTTP cancellations do not abort durable writes.
//
// Extraction is skipped cleanly when store is nil, projectID is empty, or
// projectID is an anonymous session fallback ("session-*").
func ExtractAsync(
	ctx context.Context,
	store MemoryStore,
	projectID string,
	msgs []NormalizedMessage,
	assistantResponse string,
	wg *sync.WaitGroup,
) {
	_ = ctx // Detached timeout context is used for durable background writes.
	trimmedProject := strings.TrimSpace(projectID)
	if store == nil || trimmedProject == "" || strings.HasPrefix(trimmedProject, "session-") {
		return
	}

	// Snapshot messages before handing off to the background goroutine so
	// concurrent caller mutations cannot race under -race.
	msgsCopy := cloneMessages(msgs)

	if wg != nil {
		wg.Add(1)
	}
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		defer func() {
			_ = recover()
		}()

		candidates := ExtractCandidates(msgsCopy, assistantResponse)
		if len(candidates) == 0 {
			return
		}

		writeCtx, cancel := context.WithTimeout(context.Background(), DefaultExtractTimeout)
		defer cancel()

		for _, c := range candidates {
			if writeCtx.Err() != nil {
				return
			}
			_, _ = store.Upsert(writeCtx, UpsertMemoryInput{
				ProjectID: trimmedProject,
				Scope:     c.Scope,
				Content:   c.Content,
				Tags:      c.Tags,
			})
		}
	}()
}

func extractUserConstraints(msgs []NormalizedMessage) []string {
	var out []string
	for i := range msgs {
		m := &msgs[i]
		if m.Role != RoleUser {
			continue
		}
		text := extractUserTextExcludingToolResults(*m)
		text = stripInjectedAndCode(text)
		if text == "" {
			continue
		}

		for _, sentence := range splitSentences(text) {
			s := strings.TrimSpace(reBulletPrefix.ReplaceAllString(sentence, ""))
			if len(s) < minConstraintChars || len(s) > maxCandidateChars*2 {
				continue
			}
			if reStackNoise.MatchString(s) {
				continue
			}
			if strings.HasSuffix(s, "?") && reQuestionStarter.MatchString(s) {
				continue
			}
			if !reConstraintPattern.MatchString(s) {
				continue
			}
			out = append(out, truncateAtWordBoundary(s, maxCandidateChars))
		}
	}
	return out
}

func extractErrorFixPair(msgs []NormalizedMessage, assistantResponse string) string {
	cleanResp := stripInjectedAndCode(assistantResponse)
	if strings.TrimSpace(cleanResp) == "" {
		return ""
	}

	fixLine := findResolutionSentence(cleanResp)
	if fixLine == "" {
		return ""
	}

	errLine := findMostRecentErrorLine(msgs)
	if errLine == "" {
		return ""
	}

	errSnippet := truncateAtWordBoundary(collapseWhitespace(errLine), maxErrorSnippetLen)
	fixSnippet := truncateAtWordBoundary(collapseWhitespace(fixLine), maxFixSnippetLen)
	if errSnippet == "" || fixSnippet == "" {
		return ""
	}

	return truncateAtWordBoundary(
		fmt.Sprintf("Error: %s -> Fix: %s", errSnippet, fixSnippet),
		maxCandidateChars,
	)
}

func findResolutionSentence(cleanResp string) string {
	for _, sentence := range splitSentences(cleanResp) {
		s := strings.TrimSpace(reBulletPrefix.ReplaceAllString(sentence, ""))
		if len(s) < 12 || reStackNoise.MatchString(s) {
			continue
		}
		if reFixSignal.MatchString(s) {
			return s
		}
	}
	return ""
}

func findMostRecentErrorLine(msgs []NormalizedMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := &msgs[i]
		if isSystemLikeRole(m.Role) {
			continue
		}
		raw := messageRawText(*m)
		raw = reInjectedMemoryBlock.ReplaceAllString(raw, " ")
		if strings.TrimSpace(raw) == "" {
			continue
		}

		lines := strings.Split(raw, "\n")
		// Scan backward within the message to grab the concrete error summary
		// rather than earlier log lines.
		for j := len(lines) - 1; j >= 0; j-- {
			line := strings.TrimSpace(lines[j])
			if len(line) < 8 {
				continue
			}
			if strings.HasPrefix(line, prunedToolOutputPrefix) {
				continue
			}
			if reStackNoise.MatchString(line) {
				continue
			}
			if reErrorSignal.MatchString(line) {
				return line
			}
		}
	}
	return ""
}

type fileRefStat struct {
	path  string
	count int
	keys  map[string]struct{}
}

func extractFrequentFileContext(msgs []NormalizedMessage, assistantResponse string) []string {
	stats := make(map[string]*fileRefStat)
	recordFile := func(rawPath string, surrounding string) {
		norm := normalizeExtractedFilePath(rawPath)
		if norm == "" {
			return
		}
		st, ok := stats[norm]
		if !ok {
			st = &fileRefStat{
				path: norm,
				keys: make(map[string]struct{}),
			}
			stats[norm] = st
		}
		st.count++
		if surrounding != "" {
			for _, k := range reEnvConfigKey.FindAllString(surrounding, 4) {
				if isLikelyConfigKey(k) {
					st.keys[k] = struct{}{}
				}
			}
		}
	}

	scanText := func(text string) {
		clean := reInjectedMemoryBlock.ReplaceAllString(text, " ")
		if clean == "" {
			return
		}
		for _, line := range strings.Split(clean, "\n") {
			fields := strings.Fields(line)
			seenInLine := make(map[string]struct{}, 4)
			for _, field := range fields {
				if strings.Contains(field, "://") {
					continue
				}
				tok := cleanFileToken(field)
				if tok == "" || !reProjectFileToken.MatchString(tok) {
					continue
				}
				norm := normalizeExtractedFilePath(tok)
				if norm == "" {
					continue
				}
				if _, dup := seenInLine[norm]; dup {
					continue
				}
				seenInLine[norm] = struct{}{}
				recordFile(norm, line)
			}
		}
	}

	for i := range msgs {
		m := &msgs[i]
		if isSystemLikeRole(m.Role) {
			continue
		}
		if m.Role == RoleAssistant {
			for _, tc := range collectMessageToolCalls(*m) {
				if tc.TargetPath != "" {
					recordFile(tc.TargetPath, tc.Arguments)
				}
			}
		}
		if m.Role == RoleUser {
			scanText(extractUserTextExcludingToolResults(*m))
		} else if m.Role == RoleAssistant {
			scanText(messageRawText(*m))
		}
	}
	scanText(assistantResponse)

	frequent := make([]*fileRefStat, 0, len(stats))
	for _, st := range stats {
		if st.count >= 2 {
			frequent = append(frequent, st)
		}
	}
	if len(frequent) == 0 {
		return nil
	}

	// Deterministic ranking: highest reference count first, then lexicographical path.
	sort.Slice(frequent, func(i, j int) bool {
		if frequent[i].count != frequent[j].count {
			return frequent[i].count > frequent[j].count
		}
		return frequent[i].path < frequent[j].path
	})

	limit := minInt(len(frequent), maxFileContextOut)
	out := make([]string, 0, limit)
	for _, st := range frequent[:limit] {
		keys := sortedKeys(st.keys, 4)
		// Deliberately omit raw counts so repeated turns referencing the same
		// file produce a stable content_hash for SQLite upsert deduplication.
		out = append(out, formatFileContextContent(st.path, keys))
	}
	return out
}

func extractUserTextExcludingToolResults(m NormalizedMessage) string {
	if len(m.Parts) > 0 {
		var b strings.Builder
		for i := range m.Parts {
			p := &m.Parts[i]
			if p.Type == "tool_result" {
				continue
			}
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(p.Text)
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
		if m.HasParts {
			return ""
		}
	}
	return m.Content
}

func messageRawText(m NormalizedMessage) string {
	if len(m.Parts) > 0 {
		if flat := flattenPartsText(m.Parts); flat != "" {
			return flat
		}
	}
	return m.Content
}

func stripInjectedAndCode(s string) string {
	if s == "" {
		return ""
	}
	s = reInjectedMemoryBlock.ReplaceAllString(s, " ")
	s = reCodeFenceBlock.ReplaceAllString(s, " ")
	return s
}

func splitSentences(text string) []string {
	var sentences []string
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		start := 0
		runes := []rune(trimmed)
		for i := 0; i < len(runes); i++ {
			ch := runes[i]
			if ch != '.' && ch != '!' && ch != '?' && ch != ';' {
				continue
			}
			// Avoid splitting inside file names like store.go or numbers like 3.14.
			if ch == '.' && i+1 < len(runes) && !unicode.IsSpace(runes[i+1]) {
				continue
			}
			seg := strings.TrimSpace(string(runes[start : i+1]))
			if seg != "" {
				sentences = append(sentences, seg)
			}
			start = i + 1
		}
		if start < len(runes) {
			if seg := strings.TrimSpace(string(runes[start:])); seg != "" {
				sentences = append(sentences, seg)
			}
		}
	}
	return sentences
}

func normalizeExtractedFilePath(raw string) string {
	p := normalizeFilePath(raw)
	if p == "" {
		return ""
	}
	p = strings.TrimPrefix(p, "./")
	lower := strings.ToLower(p)
	// Skip transient / system paths and obvious non-project artifacts.
	if strings.HasPrefix(lower, "/tmp/") || strings.HasPrefix(lower, "tmp/") ||
		strings.HasPrefix(lower, "/var/") || strings.HasPrefix(lower, "/proc/") {
		return ""
	}
	// Strip leading absolute workspace roots only? Preserve relative paths cleanly;
	// for absolute paths keep basename/tail only if clean, otherwise keep normalized path.
	base := filepath.Base(p)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	return p
}

func cleanFileToken(raw string) string {
	tok := strings.TrimLeft(raw, "\"'`([{<:,")
	tok = strings.TrimRight(tok, "\"'`)]}>,:;!?.")
	if tok == "" {
		return ""
	}
	tok = reLineColSuffix.ReplaceAllString(tok, "")
	tok = strings.TrimRight(tok, ":.")
	return tok
}

func isLikelyConfigKey(k string) bool {
	if len(k) < 4 || len(k) > 48 {
		return false
	}
	// Ignore common error/SQL/HTTP constants that are not config keys.
	switch {
	case strings.HasPrefix(k, "ERR_"),
		strings.HasPrefix(k, "SQLITE_"),
		strings.HasPrefix(k, "HTTP_"):
		return false
	default:
		return true
	}
}

func sortedKeys(m map[string]struct{}, limit int) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	return keys
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateAtWordBoundary(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	cut := s[:maxLen-3]
	if idx := strings.LastIndexByte(cut, ' '); idx > maxLen/2 {
		cut = cut[:idx]
	}
	return strings.TrimRight(cut, " ,;:-") + "..."
}

func formatFileContextContent(filePath string, keys []string) string {
	if len(keys) > 0 {
		return fileContextPrefix + filePath + fileContextKeysSep + strings.Join(keys, ", ") + ")"
	}
	return fileContextPrefix + filePath
}

func parseFileContextContent(content string) (filePath string, keys []string, ok bool) {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, fileContextPrefix) {
		return "", nil, false
	}
	rest := strings.TrimPrefix(trimmed, fileContextPrefix)
	if idx := strings.Index(rest, fileContextKeysSep); idx >= 0 {
		filePath = strings.TrimSpace(rest[:idx])
		if filePath == "" {
			return "", nil, false
		}
		keysPart := strings.TrimSpace(rest[idx+len(fileContextKeysSep):])
		keysPart = strings.TrimSuffix(keysPart, ")")
		for _, raw := range strings.Split(keysPart, ",") {
			if k := strings.TrimSpace(raw); k != "" {
				keys = append(keys, k)
			}
		}
		return filePath, keys, true
	}
	filePath = strings.TrimSpace(rest)
	if filePath == "" {
		return "", nil, false
	}
	return filePath, nil, true
}

func mergeFileContextKeys(existing, incoming []string, limit int) []string {
	if limit <= 0 {
		limit = maxMergedFileContextKeys
	}
	keySet := make(map[string]struct{}, len(existing)+len(incoming))
	for _, k := range existing {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			keySet[trimmed] = struct{}{}
		}
	}
	for _, k := range incoming {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			keySet[trimmed] = struct{}{}
		}
	}
	return sortedKeys(keySet, limit)
}
