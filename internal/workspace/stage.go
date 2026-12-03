package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// Stage gives Codex a disposable document-only working directory. The live
// workspace remains authoritative and is updated only after revision checks.
type Stage struct {
	*Workspace
	Base map[string]Document
}

type Change struct {
	Path     string
	Before   string    // Empty for a newly created document.
	Document *Document // Nil means deletion.
}

func (w *Workspace) Prepare() (*Stage, error) {
	base, err := w.Snapshot()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "voice-editor-documents-")
	if err != nil {
		return nil, err
	}
	stage, err := Open(dir)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	s := &Stage{Workspace: stage, Base: base}
	for name, doc := range base {
		if err := stage.root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			s.Close()
			return nil, err
		}
		if err := stage.writeAtomic(name, []byte(doc.Content), 0o644); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *Stage) Close() error {
	return errors.Join(s.Workspace.Close(), os.RemoveAll(s.Path))
}

func (s *Stage) Changes() ([]Change, error) {
	// Reject unexpected outputs rather than silently discarding or publishing
	// executable files, metadata, or symlinks created by the model.
	err := fs.WalkDir(s.root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." || entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() || !ValidDocumentPath(name) {
			return fmt.Errorf("Codex が対象外のファイルを作成しました: %s", name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	after, err := s.Snapshot()
	if err != nil {
		return nil, err
	}
	changes := []Change{}
	for name, doc := range after {
		before, exists := s.Base[name]
		if !exists || before.Revision != doc.Revision {
			changes = append(changes, Change{Path: name, Before: before.Revision, Document: new(doc)})
		}
	}
	for name, doc := range s.Base {
		if _, exists := after[name]; !exists {
			changes = append(changes, Change{Path: name, Before: doc.Revision})
		}
	}
	slices.SortFunc(changes, func(a, b Change) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	return changes, nil
}

func (w *Workspace) checkChange(change Change) error {
	current, err := w.Read(change.Path)
	if change.Before == "" {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: %w", change.Path, ErrConflict)
		}
		return nil
	}
	if err != nil || current.Revision != change.Before {
		return fmt.Errorf("%s: %w", change.Path, ErrConflict)
	}
	return nil
}

func (w *Workspace) Apply(changes []Change) error {
	// Check the entire edit before writing any file. Recheck each path immediately
	// before replacing it to catch editors that write during the operation.
	for _, change := range changes {
		if err := w.checkChange(change); err != nil {
			return err
		}
	}
	for _, change := range changes {
		if err := w.checkChange(change); err != nil {
			return err
		}
		if change.Document == nil {
			if err := w.root.Remove(change.Path); err != nil {
				return err
			}
			continue
		}
		if err := w.root.MkdirAll(filepath.Dir(change.Path), 0o755); err != nil {
			return err
		}
		if filepath.Dir(change.Path) != "." {
			if err := w.noSymlinks(filepath.ToSlash(filepath.Dir(change.Path))); err != nil {
				return err
			}
		}
		mode := fs.FileMode(0o644)
		if info, err := w.root.Stat(change.Path); err == nil {
			mode = info.Mode().Perm()
		}
		if err := w.writeAtomic(change.Path, []byte(change.Document.Content), mode); err != nil {
			return err
		}
	}
	return nil
}
