// Package workspace owns the Markdown files and the separate comment store.
package workspace

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const MaxDocumentBytes = 1 << 20

var ErrConflict = errors.New("本文が別の場所で更新されています。内容を再読み込みしてください")

type Document struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

type File struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
}

type Comment struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Quote  string `json:"quote"`
	Body   string `json:"body"`
	Status string `json:"status"`
	Stale  bool   `json:"stale"`
}

type Workspace struct {
	Path string
	root *os.Root
}

func Open(dir string) (*Workspace, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	absolute, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(absolute)
	if err != nil {
		return nil, err
	}
	return &Workspace{Path: absolute, root: root}, nil
}

func (w *Workspace) Close() error { return w.root.Close() }

func ID() string {
	var value [16]byte
	_, _ = rand.Read(value[:])
	return hex.EncodeToString(value[:])
}

func Revision(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func ValidDocumentPath(name string) bool {
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00\r\n") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(part, ".") || part == "node_modules" || part == "vendor" || part == "dist" {
			return false
		}
	}
	ext := strings.ToLower(path.Ext(name))
	return ext == ".md" || ext == ".markdown"
}

func (w *Workspace) noSymlinks(name string) error {
	parts := strings.Split(name, "/")
	for i := range parts {
		info, err := w.root.Lstat(strings.Join(parts[:i+1], "/"))
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("シンボリックリンクは対象外です: %s", name)
		}
	}
	return nil
}

func (w *Workspace) Read(name string) (Document, error) {
	if !ValidDocumentPath(name) {
		return Document{}, errors.New("作業ディレクトリ内の Markdown を指定してください")
	}
	f, err := w.openRegular(name)
	if err != nil {
		return Document{}, err
	}
	defer f.Close()
	content, err := io.ReadAll(io.LimitReader(f, MaxDocumentBytes+1))
	if err != nil {
		return Document{}, err
	}
	if len(content) > MaxDocumentBytes {
		return Document{}, fmt.Errorf("文書は 1 MiB 以下にしてください: %s", name)
	}
	return Document{Path: name, Content: string(content), Revision: Revision(content)}, nil
}

func (w *Workspace) openRegular(name string) (*os.File, error) {
	if err := w.noSymlinks(name); err != nil {
		return nil, err
	}
	info, err := w.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("通常のファイルだけを開けます")
	}
	// Nonblocking open also prevents a concurrent replacement with a FIFO from
	// blocking the HTTP request or filesystem poll before the second type check.
	f, err := w.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("通常のファイルだけを開けます")
	}
	return f, nil
}

func (w *Workspace) Snapshot() (map[string]Document, error) {
	documents := make(map[string]Document)
	err := fs.WalkDir(w.root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") || slices.Contains([]string{"node_modules", "vendor", "dist"}, entry.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !ValidDocumentPath(name) {
			return nil
		}
		if len(documents) >= 2000 {
			return errors.New("文書が 2,000 件を超えています。対象ディレクトリを絞ってください")
		}
		doc, err := w.Read(name)
		if err != nil {
			return err
		}
		documents[name] = doc
		return nil
	})
	return documents, err
}

func Files(documents map[string]Document) []File {
	files := make([]File, 0, len(documents))
	for _, doc := range documents {
		files = append(files, File{Path: doc.Path, Revision: doc.Revision})
	}
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return files
}

func (w *Workspace) Put(name, content, revision string) (Document, error) {
	if len(content) > MaxDocumentBytes {
		return Document{}, errors.New("文書は 1 MiB 以下にしてください")
	}
	current, err := w.Read(name)
	if err != nil {
		return Document{}, err
	}
	if current.Revision != revision {
		return Document{}, ErrConflict
	}
	info, err := w.root.Stat(name)
	if err != nil {
		return Document{}, err
	}
	if err := w.writeAtomic(name, []byte(content), info.Mode().Perm()); err != nil {
		return Document{}, err
	}
	return Document{Path: name, Content: content, Revision: Revision([]byte(content))}, nil
}

func (w *Workspace) Comments() ([]Comment, error) {
	const name = ".voice-editor/comments.json"
	f, err := w.openRegular(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []Comment{}, nil
		}
		return nil, err
	}
	defer f.Close()
	content, err := io.ReadAll(io.LimitReader(f, MaxDocumentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > MaxDocumentBytes {
		return nil, errors.New("コメントファイルが大きすぎます")
	}
	comments := []Comment{}
	if err := json.Unmarshal(content, &comments); err != nil {
		return nil, fmt.Errorf("comments.json を読み取れません: %w", err)
	}
	seen := map[string]bool{}
	for i := range comments {
		comment := &comments[i]
		if comment.ID == "" || seen[comment.ID] || (comment.Path != "" && !ValidDocumentPath(comment.Path)) || !slices.Contains([]string{"pending", "accepted", "rejected"}, comment.Status) {
			return nil, errors.New("comments.json の形式が不正です")
		}
		seen[comment.ID] = true
		comment.Stale = w.Stale(*comment)
	}
	return comments, nil
}

func (w *Workspace) Stale(comment Comment) bool {
	if comment.Path == "" {
		return false
	}
	doc, err := w.Read(comment.Path)
	return err != nil || (comment.Quote != "" && !strings.Contains(doc.Content, comment.Quote))
}

func (w *Workspace) SaveComments(comments []Comment) error {
	if err := w.root.Mkdir(".voice-editor", 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := w.noSymlinks(".voice-editor"); err != nil {
		return err
	}
	if err := w.noSymlinks(".voice-editor/comments.json"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Staleness is computed from the current document, never treated as stored truth.
	stored := slices.Clone(comments)
	for i := range stored {
		stored[i].Stale = false
	}
	data, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}
	if len(data) > MaxDocumentBytes {
		return errors.New("コメントファイルが 1 MiB を超えています")
	}
	return w.writeAtomic(".voice-editor/comments.json", append(data, '\n'), 0o644)
}

func (w *Workspace) writeAtomic(name string, content []byte, mode fs.FileMode) error {
	temp := path.Join(path.Dir(name), ".voice-editor-"+ID()+".tmp")
	f, err := w.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer w.root.Remove(temp)
	_, writeErr := f.Write(content)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return w.root.Rename(temp, name)
}
