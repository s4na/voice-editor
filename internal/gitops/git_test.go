package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func put(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func repository(t *testing.T) Repo {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "Voice Editor Test")
	git(t, dir, "config", "user.email", "voice-editor@example.invalid")
	put(t, dir, "goals.md", "before\n")
	git(t, dir, "add", "goals.md")
	git(t, dir, "commit", "-m", "initial")
	return Repo{Dir: dir}
}

func TestCommitOnlyExpectedBytesAndKeepIndexClean(t *testing.T) {
	r := repository(t)
	before := r.Before(t.Context())
	put(t, r.Dir, "goals.md", "after\n")
	put(t, r.Dir, "new.md", "new\n")
	sha, _, err := r.Commit(t.Context(), before, map[string][]byte{"goals.md": []byte("after\n"), "new.md": []byte("new\n")}, "文書を整理")
	if err != nil || sha == "" {
		t.Fatalf("sha=%q err=%v", sha, err)
	}
	if got := git(t, r.Dir, "show", "HEAD:goals.md"); got != "after" {
		t.Fatalf("committed %q", got)
	}
	if status := git(t, r.Dir, "status", "--porcelain"); status != "" {
		t.Fatalf("not clean: %s", status)
	}
	before = r.Before(t.Context())
	if err := os.Remove(filepath.Join(r.Dir, "new.md")); err != nil {
		t.Fatal(err)
	}
	sha, _, err = r.Commit(t.Context(), before, map[string][]byte{"new.md": nil}, "文書を統合")
	if err != nil || sha == "" {
		t.Fatalf("deletion sha=%q err=%v", sha, err)
	}
	if status := git(t, r.Dir, "status", "--porcelain"); status != "" {
		t.Fatalf("not clean: %s", status)
	}
}

func TestDirtyIndexIsNeverIncludedOrRewritten(t *testing.T) {
	r := repository(t)
	put(t, r.Dir, "personal.txt", "staged")
	git(t, r.Dir, "add", "personal.txt")
	before := r.Before(t.Context())
	indexBefore, err := os.ReadFile(filepath.Join(r.Dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	head := git(t, r.Dir, "rev-parse", "HEAD")
	put(t, r.Dir, "goals.md", "after")
	sha, note, err := r.Commit(t.Context(), before, map[string][]byte{"goals.md": []byte("after")}, "文書を整理")
	if err != nil || sha != "" || note == "" {
		t.Fatalf("sha=%q note=%q err=%v", sha, note, err)
	}
	indexAfter, _ := os.ReadFile(filepath.Join(r.Dir, ".git", "index"))
	if string(indexBefore) != string(indexAfter) || git(t, r.Dir, "rev-parse", "HEAD") != head {
		t.Fatal("user git state changed")
	}
}

func TestConcurrentWorkSkipsCommit(t *testing.T) {
	for _, kind := range []string{"external-file", "external-same-file", "index", "head", "lock"} {
		t.Run(kind, func(t *testing.T) {
			r := repository(t)
			before := r.Before(t.Context())
			put(t, r.Dir, "goals.md", "after")
			switch kind {
			case "external-file":
				put(t, r.Dir, "other.md", "external")
			case "external-same-file":
				put(t, r.Dir, "goals.md", "external")
			case "index":
				git(t, r.Dir, "add", "goals.md")
			case "head":
				git(t, r.Dir, "commit", "--allow-empty", "-m", "external")
			case "lock":
				put(t, filepath.Join(r.Dir, ".git"), "index.lock", "locked")
			}
			head := git(t, r.Dir, "rev-parse", "HEAD")
			sha, note, err := r.Commit(t.Context(), before, map[string][]byte{"goals.md": []byte("after")}, "文書を整理")
			if err != nil || sha != "" || note == "" {
				t.Fatalf("sha=%s note=%s err=%v", sha, note, err)
			}
			if git(t, r.Dir, "rev-parse", "HEAD") != head {
				t.Fatal("HEAD changed")
			}
		})
	}
}

func TestHooksDoNotRun(t *testing.T) {
	r := repository(t)
	for _, hook := range []string{"pre-commit", "commit-msg", "reference-transaction"} {
		if err := os.WriteFile(filepath.Join(r.Dir, ".git", "hooks", hook), []byte("#!/bin/sh\ntouch hook-ran\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	before := r.Before(t.Context())
	put(t, r.Dir, "goals.md", "after")
	sha, _, err := r.Commit(t.Context(), before, map[string][]byte{"goals.md": []byte("after")}, "文書を整理")
	if err != nil || sha == "" {
		t.Fatalf("sha=%s err=%v", sha, err)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, "hook-ran")); !os.IsNotExist(err) {
		t.Fatal("hook ran")
	}
}

func TestUnbornRepositoryCanCommit(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "Test")
	git(t, dir, "config", "user.email", "test@example.invalid")
	r := Repo{Dir: dir}
	before := r.Before(t.Context())
	put(t, dir, "goals.md", "first")
	sha, _, err := r.Commit(t.Context(), before, map[string][]byte{"goals.md": []byte("first")}, "文書を作成")
	if err != nil || sha == "" {
		t.Fatalf("sha=%s err=%v", sha, err)
	}
}

func TestCleanFiltersDoNotRunDuringStatusOrCommit(t *testing.T) {
	for _, source := range []string{"local", "include", "worktree"} {
		t.Run(source, func(t *testing.T) {
			r := repository(t)
			put(t, r.Dir, ".gitattributes", "*.md filter=trap\n")
			git(t, r.Dir, "add", ".gitattributes")
			git(t, r.Dir, "commit", "-m", "attributes")
			configPath := filepath.Join(r.Dir, ".git", "config")
			if source == "include" {
				configPath = filepath.Join(r.Dir, ".git", "filter-config")
				git(t, r.Dir, "config", "include.path", configPath)
			} else if source == "worktree" {
				git(t, r.Dir, "config", "extensions.worktreeConfig", "true")
				configPath = filepath.Join(r.Dir, ".git", "config.worktree")
			}
			git(t, r.Dir, "config", "--file", configPath, "filter.trap.clean", "touch filter-ran; cat")
			git(t, r.Dir, "config", "--file", configPath, "filter.trap.required", "true")
			before := r.Before(t.Context())
			// Equal byte lengths make git status inspect the content through the
			// filter path rather than detecting the modification from size alone.
			put(t, r.Dir, "goals.md", "after!\n")
			sha, _, err := r.Commit(t.Context(), before, map[string][]byte{"goals.md": []byte("after!\n")}, "文書を整理")
			if err != nil || sha == "" {
				t.Fatalf("sha=%s err=%v", sha, err)
			}
			if _, err := os.Stat(filepath.Join(r.Dir, "filter-ran")); !os.IsNotExist(err) {
				t.Fatal("clean filter ran")
			}
		})
	}
}

func TestIgnoredUntrackedDocumentsNeverEnterHistory(t *testing.T) {
	for _, tracked := range []bool{false, true} {
		t.Run(map[bool]string{false: "untracked", true: "already-tracked"}[tracked], func(t *testing.T) {
			r := repository(t)
			put(t, r.Dir, ".gitignore", "private.md\n")
			put(t, r.Dir, "private.md", "existing private text")
			git(t, r.Dir, "add", ".gitignore")
			if tracked {
				git(t, r.Dir, "add", "--force", "private.md")
			}
			git(t, r.Dir, "commit", "-m", "ignore rules")
			before := r.Before(t.Context())
			head := git(t, r.Dir, "rev-parse", "HEAD")
			put(t, r.Dir, "goals.md", "updated goal")
			put(t, r.Dir, "private.md", "existing private text and new input")
			sha, note, err := r.Commit(t.Context(), before, map[string][]byte{"goals.md": []byte("updated goal"), "private.md": []byte("existing private text and new input")}, "文書を整理")
			if err != nil {
				t.Fatal(err)
			}
			if tracked {
				if sha == "" {
					t.Fatalf("tracked file should commit: %s", note)
				}
			} else {
				if sha != "" || note == "" {
					t.Fatalf("ignored file committed: %s / %s", sha, note)
				}
				if git(t, r.Dir, "rev-parse", "HEAD") != head || git(t, r.Dir, "ls-files", "private.md") != "" {
					t.Fatal("ignored file entered history")
				}
				if content, _ := os.ReadFile(filepath.Join(r.Dir, "private.md")); string(content) != "existing private text and new input" {
					t.Fatal("working document lost")
				}
			}
		})
	}
}
