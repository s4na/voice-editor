package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func fixture(t *testing.T) *Workspace {
	t.Helper()
	w, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConfinedDocumentAccess(t *testing.T) {
	w := fixture(t)
	outside := t.TempDir()
	write(t, outside, "secret.md", "outside")
	write(t, w.Path, "safe.md", "inside")
	if err := os.Symlink(outside, filepath.Join(w.Path, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("safe.md", filepath.Join(w.Path, "alias.md")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../secret.md", "/secret.md", "link/secret.md", "alias.md", ".git/config", "a/../../safe.md", "safe.md\x00"} {
		if _, err := w.Read(name); err == nil {
			t.Errorf("read %q unexpectedly succeeded", name)
		}
	}
	docs, err := w.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs["safe.md"].Content != "inside" {
		t.Fatalf("unexpected docs: %v", docs)
	}
}

func TestStagePublishesOnlyVerifiedDocuments(t *testing.T) {
	w := fixture(t)
	write(t, w.Path, "old.md", "old")
	write(t, w.Path, "goals.md", "before")
	write(t, w.Path, "secret.txt", "never copied")
	stage, err := w.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	if _, err := os.Stat(filepath.Join(stage.Path, "secret.txt")); !os.IsNotExist(err) {
		t.Fatal("non-document copied")
	}
	write(t, stage.Path, "goals.md", "after")
	write(t, stage.Path, "nested/new.md", "new")
	if err := os.Remove(filepath.Join(stage.Path, "old.md")); err != nil {
		t.Fatal(err)
	}
	changes, err := stage.Changes()
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 3 {
		t.Fatalf("changes=%v", changes)
	}
	if err := w.Apply(changes); err != nil {
		t.Fatal(err)
	}
	doc, err := w.Read("goals.md")
	if err != nil || doc.Content != "after" {
		t.Fatalf("doc=%v err=%v", doc, err)
	}
	if _, err := w.Read("old.md"); !os.IsNotExist(err) {
		t.Fatal("deleted document remains")
	}
	if content, err := os.ReadFile(filepath.Join(w.Path, "secret.txt")); err != nil || string(content) != "never copied" {
		t.Fatal("non-document changed")
	}
}

func TestStageRejectsConflictBeforeApplyingAnyFile(t *testing.T) {
	w := fixture(t)
	write(t, w.Path, "a.md", "original a")
	write(t, w.Path, "b.md", "original b")
	stage, err := w.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	write(t, stage.Path, "a.md", "AI a")
	write(t, stage.Path, "b.md", "AI b")
	write(t, w.Path, "b.md", "human b")
	changes, err := stage.Changes()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Apply(changes); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	a, _ := w.Read("a.md")
	b, _ := w.Read("b.md")
	if a.Content != "original a" || b.Content != "human b" {
		t.Fatal("conflict overwrote documents")
	}
}

func TestStageRejectsUnexpectedOutputs(t *testing.T) {
	for _, kind := range []string{"executable", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			w := fixture(t)
			stage, err := w.Prepare()
			if err != nil {
				t.Fatal(err)
			}
			defer stage.Close()
			if kind == "executable" {
				write(t, stage.Path, "hack.sh", "echo hack")
			} else {
				if err := os.Symlink("/etc/passwd", filepath.Join(stage.Path, "readme.md")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := stage.Changes(); err == nil {
				t.Fatal("unexpected output accepted")
			}
		})
	}
}

func TestRevisionAndCommentAnchors(t *testing.T) {
	w := fixture(t)
	write(t, w.Path, "goals.md", "may use Go")
	doc, _ := w.Read("goals.md")
	comments := []Comment{{ID: "one", Path: "goals.md", Quote: "may use Go", Body: "decide later", Status: "pending"}}
	if err := w.SaveComments(comments); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Put("goals.md", "human update", "wrong"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := w.Put("goals.md", "human update", doc.Revision); err != nil {
		t.Fatal(err)
	}
	loaded, err := w.Comments()
	if err != nil || len(loaded) != 1 || !loaded[0].Stale {
		t.Fatalf("comments=%v err=%v", loaded, err)
	}
	if err := os.Remove(filepath.Join(w.Path, ".voice-editor", "comments.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "outside.json"), filepath.Join(w.Path, ".voice-editor", "comments.json")); err != nil {
		t.Fatal(err)
	}
	if err := w.SaveComments(comments); err == nil {
		t.Fatal("symlink comments accepted")
	}
}

func TestNamedPipeIsSkippedAndDirectReadDoesNotBlock(t *testing.T) {
	w := fixture(t)
	write(t, w.Path, "normal.md", "ordinary document")
	if err := syscall.Mkfifo(filepath.Join(w.Path, "blocked.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if _, err := w.Read("blocked.md"); err == nil {
			done <- errors.New("FIFO was accepted")
			return
		}
		docs, err := w.Snapshot()
		if err == nil && (len(docs) != 1 || docs["normal.md"].Content != "ordinary document") {
			err = errors.New("unexpected document list")
		}
		if err == nil {
			err = os.Mkdir(filepath.Join(w.Path, ".voice-editor"), 0o755)
		}
		if err == nil {
			err = syscall.Mkfifo(filepath.Join(w.Path, ".voice-editor", "comments.json"), 0o600)
		}
		if err == nil {
			if _, readErr := w.Comments(); readErr == nil {
				err = errors.New("FIFO comment store was accepted")
			}
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("named pipe blocked a read or snapshot")
	}
}
