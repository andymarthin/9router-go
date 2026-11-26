package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveProjectID_HeaderOverrides(t *testing.T) {
	t.Run("X-9Router-Project takes precedence over X-Project-ID and system prompt", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderProjectID, "  my custom/project  ")
		h.Set(HeaderProjectIDAlt, "alt-project")
		got := ResolveProjectID(h, "cwd: /tmp/should-be-ignored", "hello")
		if got != "my-custom/project" {
			t.Fatalf("got %q, want %q", got, "my-custom/project")
		}
	})

	t.Run("X-Project-ID fallback header", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderProjectIDAlt, "backend-api")
		got := ResolveProjectID(h, "Working directory: /nonexistent/other", "hi")
		if got != "backend-api" {
			t.Fatalf("got %q, want %q", got, "backend-api")
		}
	})

	t.Run("blank header falls through to prompt extraction", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderProjectID, "   ")
		got := ResolveProjectID(h, "cwd: /nonexistent/acme-service", "hi")
		if !strings.HasPrefix(got, "acme-service-") {
			t.Fatalf("got %q, expected prefix acme-service-", got)
		}
	})
}

func TestResolveProjectID_PromptPathExtraction(t *testing.T) {
	cases := []struct {
		name       string
		sysPrompt  string
		firstUser  string
		wantPrefix string
	}{
		{
			name:       "xml cwd tag",
			sysPrompt:  "Env:\n<cwd>/nonexistent/alpha-repo</cwd>\nEnd",
			wantPrefix: "alpha-repo-",
		},
		{
			name:       "xml workspace tag",
			sysPrompt:  "<workspace>/nonexistent/beta_app</workspace>",
			wantPrefix: "beta-app-",
		},
		{
			name:       "quoted working directory",
			sysPrompt:  `Current working directory is "/nonexistent/My Cool Repo"`,
			wantPrefix: "my-cool-repo-",
		},
		{
			name:       "unquoted cwd label with trailing prose",
			sysPrompt:  "Working directory: /nonexistent/gamma-svc and run tests.",
			wantPrefix: "gamma-svc-",
		},
		{
			name:       "unquoted workspace label",
			sysPrompt:  "workspace=/nonexistent/delta-web",
			wantPrefix: "delta-web-",
		},
		{
			name:       "bulleted active workspaces",
			sysPrompt:  "Active Workspaces:\n- /nonexistent/epsilon-cli\n",
			wantPrefix: "epsilon-cli-",
		},
		{
			name:       "extracted from first user message when system prompt has no path",
			sysPrompt:  "You are a helpful coding assistant.",
			firstUser:  "cwd: /nonexistent/zeta-tool\nplease fix main.go",
			wantPrefix: "zeta-tool-",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveProjectID(nil, tc.sysPrompt, tc.firstUser)
			if !strings.HasPrefix(got, tc.wantPrefix) {
				t.Fatalf("ResolveProjectID() = %q, want prefix %q", got, tc.wantPrefix)
			}
			suffix := strings.TrimPrefix(got, tc.wantPrefix)
			if len(suffix) != 8 {
				t.Fatalf("hash suffix %q has len %d, want 8", suffix, len(suffix))
			}
			if _, err := hex.DecodeString(suffix); err != nil {
				t.Fatalf("hash suffix %q is not valid hex: %v", suffix, err)
			}
			if IsSessionProjectID(got) {
				t.Fatalf("expected non-session project ID, got %q", got)
			}
		})
	}
}

func TestResolveProjectID_GitWorktreeRelativeAndAbsolute(t *testing.T) {
	baseTmp := t.TempDir()
	// Resolve symlinks on macOS (/var -> /private/var) so expectations match canonical paths.
	canonicalBase, err := filepath.EvalSymlinks(baseTmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	mainRepo := filepath.Join(canonicalBase, "main", "9router-go")
	mainSubdir := filepath.Join(mainRepo, "internal", "memory")
	wt1GitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt1")
	wt2GitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt2")
	wtNoCommonGitDir := filepath.Join(mainRepo, ".git", "worktrees", "wt3")

	for _, dir := range []string{mainSubdir, wt1GitDir, wt2GitDir, wtNoCommonGitDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}

	// Write commondir files matching real git worktree metadata.
	if err := os.WriteFile(filepath.Join(wt1GitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatalf("write wt1 commondir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt2GitDir, "commondir"), []byte(filepath.Join(mainRepo, ".git")+"\n"), 0o644); err != nil {
		t.Fatalf("write wt2 commondir: %v", err)
	}

	// Worktree 1: nested directory with RELATIVE gitdir pointer (../../main/9router-go/.git/worktrees/wt1).
	wtRel := filepath.Join(canonicalBase, "worktrees", "feat-rel")
	wtRelSub := filepath.Join(wtRel, "cmd", "app")
	if err := os.MkdirAll(wtRelSub, 0o755); err != nil {
		t.Fatalf("MkdirAll wtRelSub: %v", err)
	}
	relGitDir := filepath.Join("..", "..", "main", "9router-go", ".git", "worktrees", "wt1")
	if err := os.WriteFile(filepath.Join(wtRel, ".git"), []byte("gitdir: "+relGitDir+"\n"), 0o644); err != nil {
		t.Fatalf("write wtRel .git: %v", err)
	}

	// Worktree 2: ABSOLUTE gitdir pointer.
	wtAbs := filepath.Join(canonicalBase, "worktrees", "feat-abs")
	if err := os.MkdirAll(wtAbs, 0o755); err != nil {
		t.Fatalf("MkdirAll wtAbs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtAbs, ".git"), []byte("gitdir: "+wt2GitDir+"\n"), 0o644); err != nil {
		t.Fatalf("write wtAbs .git: %v", err)
	}

	// Worktree 3: no commondir file (exercises fallback .git parent walk).
	wtFallback := filepath.Join(canonicalBase, "worktrees", "feat-fallback")
	if err := os.MkdirAll(wtFallback, 0o755); err != nil {
		t.Fatalf("MkdirAll wtFallback: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtFallback, ".git"), []byte("gitdir: "+wtNoCommonGitDir+"\n"), 0o644); err != nil {
		t.Fatalf("write wtFallback .git: %v", err)
	}

	sum := sha256.Sum256([]byte(mainRepo))
	wantID := "9router-go-" + hex.EncodeToString(sum[:])[:8]

	paths := map[string]string{
		"main root":          mainRepo,
		"main subdir":        mainSubdir,
		"relative worktree":  wtRel,
		"relative wt subdir": wtRelSub,
		"absolute worktree":  wtAbs,
		"fallback worktree":  wtFallback,
	}

	for label, p := range paths {
		t.Run(label, func(t *testing.T) {
			if gotRoot := ResolveGitWorktreeRoot(p); gotRoot != mainRepo {
				t.Fatalf("ResolveGitWorktreeRoot(%s) = %q, want %q", p, gotRoot, mainRepo)
			}
			gotID := ResolveProjectID(nil, "Working directory: "+p, "fix tests")
			if gotID != wantID {
				t.Fatalf("ResolveProjectID(%s) = %q, want %q", label, gotID, wantID)
			}
		})
	}
}

func TestResolveProjectID_InaccessiblePathFailSafe(t *testing.T) {
	remotePath := "/remote-only/does-not-exist/my_project"
	gotRoot := ResolveGitWorktreeRoot(remotePath)
	if gotRoot != remotePath {
		t.Fatalf("ResolveGitWorktreeRoot(%q) = %q, want %q", remotePath, gotRoot, remotePath)
	}

	gotID := ResolveProjectID(nil, "cwd: "+remotePath, "hello")
	sum := sha256.Sum256([]byte(remotePath))
	wantID := "my-project-" + hex.EncodeToString(sum[:])[:8]
	if gotID != wantID {
		t.Fatalf("ResolveProjectID = %q, want %q", gotID, wantID)
	}
}

func TestResolveProjectID_SessionFallbackAndIsSession(t *testing.T) {
	id1 := ResolveProjectID(nil, "You are a helpful assistant.", "Explain goroutines")
	id2 := ResolveProjectID(nil, "You are a helpful assistant.", "Explain goroutines")
	id3 := ResolveProjectID(nil, "You are a helpful assistant.", "Explain channels")

	if !IsSessionProjectID(id1) {
		t.Fatalf("expected session project ID, got %q", id1)
	}
	if !strings.HasPrefix(id1, "session-") || len(id1) != len("session-")+12 {
		t.Fatalf("unexpected session ID format: %q", id1)
	}
	if id1 != id2 {
		t.Fatalf("session ID should be deterministic: %q != %q", id1, id2)
	}
	if id1 == id3 {
		t.Fatalf("distinct prompts should produce distinct session IDs: %q", id1)
	}

	emptyID := ResolveProjectID(nil, "", "")
	if !IsSessionProjectID(emptyID) || len(emptyID) != len("session-")+12 {
		t.Fatalf("empty fallback should produce valid session ID, got %q", emptyID)
	}

	if IsSessionProjectID("9router-go-12345678") {
		t.Fatal("IsSessionProjectID returned true for project ID")
	}
	if IsSessionProjectID("global") {
		t.Fatal("IsSessionProjectID returned true for global")
	}
}
