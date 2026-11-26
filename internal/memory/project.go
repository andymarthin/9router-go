package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	sessionProjectPrefix = "session-"
	maxHeaderProjectLen  = 128
	maxGitFileReadBytes  = 4096
)

var (
	// XML / tag forms like <cwd>/path/to/repo</cwd> or <workspace>...</workspace>.
	xmlPathPattern = regexp.MustCompile(`(?is)<(?:cwd|working[_-]directory|workspace|project[_-]root)>\s*([^<>\r\n]+?)\s*</(?:cwd|working[_-]directory|workspace|project[_-]root)>`)

	// Quoted/backticked labeled paths: cwd: "/Users/dev/my app", working directory is `/path/to/repo`.
	quotedLabelPathPattern = regexp.MustCompile(`(?im)(?:^|[\s(\[*#-])(?:(?:primary|current|command|active)\s+)?(?:working\s+directory|work\s+dir|working_dir|working_directory|current\s+directory|workspace(?:\s+(?:root|dir|directory|path))?|workspace_root|project\s+(?:root|dir|directory|path)|root\s+directory|cwd)\s*(?::|=|\bis\b)\s*["'` + "`" + `]([^"'` + "`" + `\r\n]+)["'` + "`" + `]`)

	// Unquoted labeled paths: Working directory: /Users/dev/repo or cwd=/tmp/proj.
	unquotedLabelPathPattern = regexp.MustCompile(`(?im)(?:^|[\s(\[*#-])(?:(?:primary|current|command|active)\s+)?(?:working\s+directory|work\s+dir|working_dir|working_directory|current\s+directory|workspace(?:\s+(?:root|dir|directory|path))?|workspace_root|project\s+(?:root|dir|directory|path)|root\s+directory|cwd)\s*(?::|=|\bis\b)\s*([^\r\n"'` + "`" + `<>]+)`)

	// Multi-line bulleted workspace listing: "Active Workspaces:\n- /Users/dev/repo".
	bulletWorkspacePattern = regexp.MustCompile(`(?im)(?:active\s+)?workspaces?\s*:\s*\r?\n\s*[-*]\s*["'` + "`" + `]?([^\r\n"'` + "`" + `<>]+)["'` + "`" + `]?`)

	// Windows drive path prefix detector (e.g. C:\Users\dev or D:/repo).
	windowsDrivePattern = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// IsSessionProjectID reports whether projectID is an anonymous session fallback ID.
// Callers use this to restrict retrieval to global-scoped memories and skip
// writing project-specific episodic memories for anonymous sessions.
func IsSessionProjectID(projectID string) bool {
	return strings.HasPrefix(strings.TrimSpace(projectID), sessionProjectPrefix)
}

// ResolveProjectID derives a stable, deterministic project identifier from:
//  1. Explicit HTTP header override (X-9Router-Project or X-Project-ID).
//  2. Extracted cwd/workspace path from systemPrompt (or firstUserMsg), resolving
//     Git worktrees back to their main repository root when locally accessible,
//     formatted as "<repo-basename>-<8-char-sha256>".
//  3. Deterministic anonymous session fallback "session-<12-char-sha256>".
func ResolveProjectID(headers http.Header, systemPrompt string, firstUserMsg string) string {
	if headers != nil {
		raw := strings.TrimSpace(headers.Get(HeaderProjectID))
		if raw == "" {
			raw = strings.TrimSpace(headers.Get(HeaderProjectIDAlt))
		}
		if sanitized := sanitizeHeaderProjectID(raw); sanitized != "" {
			return sanitized
		}
	}

	rawPath := extractWorkspacePath(systemPrompt)
	if rawPath == "" {
		rawPath = extractWorkspacePath(firstUserMsg)
	}
	if rawPath != "" {
		canonical := ResolveGitWorktreeRoot(rawPath)
		if canonical != "" {
			return formatPathProjectID(canonical)
		}
	}

	seed := strings.TrimSpace(firstUserMsg)
	if seed == "" {
		seed = strings.TrimSpace(systemPrompt)
	}
	if seed == "" {
		seed = "anonymous"
	}
	sum := sha256.Sum256([]byte(seed))
	return sessionProjectPrefix + hex.EncodeToString(sum[:])[:12]
}

// ResolveGitWorktreeRoot resolves dir to the canonical main Git repository root
// when dir exists on disk and resides inside a Git repository or Git worktree.
// Both absolute and relative "gitdir:" entries (and worktree "commondir" files)
// are resolved back to the main repository root. If dir does not exist locally
// or is not inside a Git repository, ResolveGitWorktreeRoot fails safely and
// returns the cleaned path string.
func ResolveGitWorktreeRoot(dir string) string {
	cleaned := cleanExtractedPath(dir)
	if cleaned == "" {
		return ""
	}

	diskPath := expandHomeDir(cleaned)
	info, err := os.Stat(diskPath)
	if err != nil {
		// Path does not exist locally (e.g. remote client); fail-safe to cleaned path.
		return normalizePathString(cleaned)
	}

	startDir := diskPath
	if !info.IsDir() {
		startDir = filepath.Dir(diskPath)
	}
	startDir = canonicalizeLocalPath(startDir)

	curr := startDir
	for {
		dotGit := filepath.Join(curr, ".git")
		gitInfo, statErr := os.Stat(dotGit)
		if statErr == nil {
			if gitInfo.IsDir() {
				return canonicalizeLocalPath(curr)
			}
			if root := resolveGitFileMainRoot(curr, dotGit); root != "" {
				return canonicalizeLocalPath(root)
			}
			return canonicalizeLocalPath(curr)
		}

		parent := filepath.Dir(curr)
		if parent == curr {
			break
		}
		curr = parent
	}

	return startDir
}

func resolveGitFileMainRoot(worktreeDir, dotGitFile string) string {
	f, err := os.Open(dotGitFile)
	if err != nil {
		return ""
	}
	defer f.Close()

	buf := make([]byte, maxGitFileReadBytes)
	n, _ := f.Read(buf)
	if n == 0 {
		return ""
	}

	var gitdirRaw string
	for _, line := range strings.Split(string(buf[:n]), "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) >= 7 && strings.EqualFold(trimmed[:7], "gitdir:") {
			gitdirRaw = strings.TrimSpace(trimmed[7:])
			break
		}
	}
	if gitdirRaw == "" {
		return ""
	}

	gitdirPath := gitdirRaw
	if !filepath.IsAbs(gitdirPath) {
		gitdirPath = filepath.Join(worktreeDir, gitdirPath)
	}
	gitdirPath = filepath.Clean(gitdirPath)
	if _, err := os.Stat(gitdirPath); err == nil {
		gitdirPath = canonicalizeLocalPath(gitdirPath)
	}

	// 1. Prefer Git's explicit commondir file inside .git/worktrees/<name>/commondir.
	if common := readCommonDir(gitdirPath); common != "" {
		if filepath.Base(common) == ".git" {
			return filepath.Dir(common)
		}
		return common
	}

	// 2. Fallback: recognize <main-repo>/.git/worktrees/<wt> or any parent ".git" directory.
	if filepath.Base(gitdirPath) == ".git" {
		return filepath.Dir(gitdirPath)
	}
	probe := gitdirPath
	for {
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		if filepath.Base(probe) == ".git" {
			return parent
		}
		probe = parent
	}

	return ""
}

func readCommonDir(gitdirPath string) string {
	data, err := os.ReadFile(filepath.Join(gitdirPath, "commondir"))
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return ""
	}
	common := raw
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitdirPath, common)
	}
	common = filepath.Clean(common)
	if _, err := os.Stat(common); err == nil {
		common = canonicalizeLocalPath(common)
	}
	return common
}

func canonicalizeLocalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}

func expandHomeDir(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func extractWorkspacePath(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}

	if m := xmlPathPattern.FindStringSubmatch(text); len(m) > 1 {
		if candidate := cleanExtractedPath(m[1]); looksLikePath(candidate) {
			return candidate
		}
	}

	if m := quotedLabelPathPattern.FindStringSubmatch(text); len(m) > 1 {
		if candidate := cleanExtractedPath(m[1]); looksLikePath(candidate) {
			return candidate
		}
	}

	for _, m := range unquotedLabelPathPattern.FindAllStringSubmatch(text, -1) {
		if len(m) <= 1 {
			continue
		}
		if candidate := cleanUnquotedCandidate(m[1]); looksLikePath(candidate) {
			return candidate
		}
	}

	if m := bulletWorkspacePattern.FindStringSubmatch(text); len(m) > 1 {
		if candidate := cleanUnquotedCandidate(m[1]); looksLikePath(candidate) {
			return candidate
		}
	}

	return ""
}

func cleanUnquotedCandidate(raw string) string {
	s := strings.TrimSpace(raw)
	// Strip trailing prose/notes that follow an unquoted path on the same line.
	cutIdx := len(s)
	for _, sep := range []string{
		". ", ", ", "; ", " (", " [", " ; ", " | ", " — ", " -- ",
		" and ", " with ", " which ", " using ", " on ", " for ",
	} {
		if idx := strings.Index(s, sep); idx > 0 && idx < cutIdx {
			cutIdx = idx
		}
	}
	s = s[:cutIdx]
	return cleanExtractedPath(s)
}

func cleanExtractedPath(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "\"'`")
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ".,;)]}:")
	s = strings.Trim(s, "\"'`")
	return strings.TrimSpace(s)
}

func looksLikePath(p string) bool {
	if len(p) < 2 {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") {
		return true
	}
	return windowsDrivePattern.MatchString(p)
}

func normalizePathString(p string) string {
	if windowsDrivePattern.MatchString(p) {
		// Normalize Windows separators consistently without depending on host OS.
		norm := strings.ReplaceAll(p, "\\", "/")
		for strings.Contains(norm, "//") {
			norm = strings.ReplaceAll(norm, "//", "/")
		}
		if len(norm) > 3 {
			norm = strings.TrimRight(norm, "/")
		}
		return norm
	}
	return filepath.Clean(p)
}

func formatPathProjectID(canonicalPath string) string {
	norm := normalizePathString(canonicalPath)
	base := extractPathBaseName(norm)
	sanitizedBase := sanitizeBaseName(base)
	if sanitizedBase == "" {
		sanitizedBase = "project"
	}
	sum := sha256.Sum256([]byte(norm))
	return fmt.Sprintf("%s-%s", sanitizedBase, hex.EncodeToString(sum[:])[:8])
}

func extractPathBaseName(p string) string {
	trimmed := strings.TrimRight(strings.ReplaceAll(p, "\\", "/"), "/")
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

func sanitizeBaseName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	prevDash := false
	for _, r := range strings.ToLower(name) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func sanitizeHeaderProjectID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(s), maxHeaderProjectLen))
	prevSpace := false
	for _, r := range s {
		if b.Len() >= maxHeaderProjectLen {
			break
		}
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case r == ' ' || r == '\t':
			if !prevSpace && b.Len() > 0 {
				b.WriteByte('-')
				prevSpace = true
			}
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	return strings.Trim(b.String(), "-")
}
