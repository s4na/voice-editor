// Package gitops commits verified application changes without staging a user's
// unrelated work or executing repository hooks and clean filters.
package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/s4na/voice-editor/internal/workspace"
)

type Snapshot struct {
	Head   string
	Index  string
	Reason string
}

type Repo struct{ Dir string }

func (r Repo) command(ctx context.Context, index string, input []byte, args ...string) ([]byte, error) {
	flags := []string{"-C", r.Dir, "-c", "safe.directory=" + r.Dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "commit.gpgsign=false"}
	cmd := exec.CommandContext(ctx, "git", append(flags, args...)...)
	for _, value := range os.Environ() {
		name, _, _ := strings.Cut(value, "=")
		if strings.HasPrefix(name, "GIT_") && !slices.Contains([]string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"}, name) {
			continue
		}
		cmd.Env = append(cmd.Env, value)
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0")
	// Even `git status` can execute a configured clean/process filter while
	// refreshing the index. Disable repository filters before any operation.
	configArgs := append(slices.Clone(flags), "config", "--includes", "--name-only", "--get-regexp", `^filter\..*\.(clean|process|required)$`)
	config := exec.CommandContext(ctx, "git", configArgs...)
	config.Env = cmd.Env
	keys, configErr := config.Output()
	if configErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](configErr); !ok || exitErr.ExitCode() != 1 {
			return nil, fmt.Errorf("Git filter 設定を確認できません: %w", configErr)
		}
	}
	for key := range strings.SplitSeq(strings.TrimSpace(string(keys)), "\n") {
		if key == "" {
			continue
		}
		value := ""
		if strings.HasSuffix(key, ".required") {
			value = "false"
		}
		flags = append(flags, "-c", key+"="+value)
	}
	cmd.Args = append([]string{cmd.Args[0]}, append(flags, args...)...)
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	if args[0] == "check-ignore" {
		// check-ignore consumes literal paths on stdin and rejects pathspec magic,
		// including the magic implied by GIT_LITERAL_PATHSPECS=1.
		cmd.Env = append(cmd.Env, "GIT_LITERAL_PATHSPECS=0")
	}
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (r Repo) status(ctx context.Context) ([]byte, error) {
	return r.command(ctx, "", nil, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
}

func (r Repo) head(ctx context.Context) string {
	value, err := r.command(ctx, "", nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(value))
}

func (r Repo) Before(ctx context.Context) Snapshot {
	info, err := os.Lstat(filepath.Join(r.Dir, ".git"))
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Snapshot{Reason: "作業ディレクトリ直下に独立した Git リポジトリがないため、ファイルのみ保存しました"}
	}
	top, err := r.command(ctx, "", nil, "rev-parse", "--show-toplevel")
	if err != nil || filepath.Clean(strings.TrimSpace(string(top))) != filepath.Clean(r.Dir) {
		return Snapshot{Reason: "Git の作業ルートを確認できないため、ファイルのみ保存しました"}
	}
	status, err := r.status(ctx)
	if err != nil {
		return Snapshot{Reason: "Git の状態を取得できないため、ファイルのみ保存しました"}
	}
	if len(status) != 0 {
		return Snapshot{Reason: "開始時に既存の変更があったため、自動コミットを見送りました"}
	}
	index, err := os.ReadFile(filepath.Join(r.Dir, ".git", "index"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Snapshot{Reason: "Git index を読めないため、自動コミットを見送りました"}
	}
	return Snapshot{Head: r.head(ctx), Index: workspace.Revision(index)}
}

// Commit writes exactly the provided bytes. A nil value represents deletion.
// A private index is prepared while holding the real index lock; other staging
// operations cannot be swept into the commit. HEAD moves only if still equal to
// the initial value. Concurrent file edits are left as working-tree changes.
func (r Repo) Commit(ctx context.Context, before Snapshot, expected map[string][]byte, message string) (string, string, error) {
	if before.Reason != "" {
		return "", before.Reason, nil
	}
	if len(expected) == 0 {
		return "", "文書の変更はありません", nil
	}
	gitdir := filepath.Join(r.Dir, ".git")
	lock, err := os.OpenFile(filepath.Join(gitdir, "index.lock"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "別の Git 操作が進行しているため、自動コミットを見送りました", nil
	}
	defer lock.Close()
	defer os.Remove(lock.Name())
	index, err := os.ReadFile(filepath.Join(gitdir, "index"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	if workspace.Revision(index) != before.Index || r.head(ctx) != before.Head {
		return "", "Git の HEAD または index が変わったため、自動コミットを見送りました", nil
	}
	status, err := r.status(ctx)
	if err != nil {
		return "", "", err
	}
	for record := range strings.SplitSeq(string(status), "\x00") {
		if record == "" {
			continue
		}
		if len(record) < 4 || (record[0] != ' ' && record[:2] != "??") {
			return "", "別のステージ操作を検出したため、自動コミットを見送りました", nil
		}
		if _, ok := expected[record[3:]]; !ok {
			return "", "対象外の変更を検出したため、自動コミットを見送りました", nil
		}
	}
	for name, content := range expected {
		if !workspace.ValidDocumentPath(name) && name != ".voice-editor/comments.json" {
			return "", "", fmt.Errorf("コミット対象外: %s", name)
		}
		actual, err := os.ReadFile(filepath.Join(r.Dir, name))
		if content == nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", "外部編集を検出したため、自動コミットを見送りました", nil
			}
		} else if err != nil || !bytes.Equal(actual, content) {
			return "", "外部編集を検出したため、自動コミットを見送りました", nil
		}
	}
	// Ignored, untracked documents may be edited as files, but ignore rules are
	// not permission to introduce their previous contents into Git history.
	// check-ignore deliberately uses the real index, so already tracked paths
	// keep their normal Git behavior even if an ignore pattern matches them.
	var candidates strings.Builder
	for name := range expected {
		candidates.WriteString(name)
		candidates.WriteByte(0)
	}
	ignored, ignoreErr := r.command(ctx, "", []byte(candidates.String()), "check-ignore", "-z", "--stdin")
	if len(ignored) != 0 {
		return "", "Git の除外設定に一致するファイルがあるため、自動コミットを見送りました", nil
	}
	if ignoreErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](ignoreErr); !ok || exitErr.ExitCode() != 1 {
			return "", "", ignoreErr
		}
	}
	if len(status) == 0 {
		return "", "文書の変更はありません", nil
	}
	privateIndex := filepath.Join(gitdir, "voice-editor-index-"+workspace.ID())
	defer os.Remove(privateIndex)
	readTree := []string{"read-tree", before.Head}
	if before.Head == "" {
		readTree = []string{"read-tree", "--empty"}
	}
	if _, err := r.command(ctx, privateIndex, nil, readTree...); err != nil {
		return "", "", err
	}
	for name, content := range expected {
		if content == nil {
			if _, err := r.command(ctx, privateIndex, nil, "update-index", "--force-remove", "--", name); err != nil {
				return "", "", err
			}
			continue
		}
		hash, err := r.command(ctx, privateIndex, content, "hash-object", "-w", "--stdin", "--no-filters")
		if err != nil {
			return "", "", err
		}
		mode := "100644"
		if info, err := os.Stat(filepath.Join(r.Dir, name)); err == nil && info.Mode().Perm()&0o111 != 0 {
			mode = "100755"
		}
		if _, err := r.command(ctx, privateIndex, nil, "update-index", "--add", "--cacheinfo", mode, strings.TrimSpace(string(hash)), name); err != nil {
			return "", "", err
		}
	}
	tree, err := r.command(ctx, privateIndex, nil, "write-tree")
	if err != nil {
		return "", "", err
	}
	args := []string{"commit-tree", strings.TrimSpace(string(tree))}
	if before.Head != "" {
		args = append(args, "-p", before.Head)
	}
	commit, err := r.command(ctx, privateIndex, []byte(message+"\n"), args...)
	if err != nil {
		return "", "", err
	}
	sha := strings.TrimSpace(string(commit))
	f, err := os.Open(privateIndex)
	if err != nil {
		return "", "", err
	}
	_, err = io.Copy(lock, f)
	f.Close()
	if err != nil {
		return "", "", err
	}
	if err := lock.Sync(); err != nil {
		return "", "", err
	}
	if err := lock.Close(); err != nil {
		return "", "", err
	}
	old := before.Head
	if old == "" {
		old = strings.Repeat("0", len(sha))
	}
	if _, err := r.command(ctx, "", nil, "update-ref", "-m", "voice-editor: 文書を更新", "HEAD", sha, old); err != nil {
		return "", "", err
	}
	if err := os.Rename(lock.Name(), filepath.Join(gitdir, "index")); err != nil {
		return sha, "コミット済みですが Git index の更新に失敗しました", err
	}
	return sha, "変更をローカルコミットしました", nil
}
