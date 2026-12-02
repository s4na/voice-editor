package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/s4na/voice-editor/internal/codex"
	"github.com/s4na/voice-editor/internal/gitops"
	"github.com/s4na/voice-editor/internal/workspace"
)

type Editor interface {
	Edit(context.Context, string) (codex.Result, error)
}

type Config struct {
	Workspace    string
	Origin       string
	Token        string
	Assets       fs.FS
	Editor       func(string) Editor
	PollInterval time.Duration
}

type Operation struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Commit  string `json:"commit,omitempty"`
}

type State struct {
	Workspace string              `json:"workspace"`
	Files     []workspace.File    `json:"files"`
	Comments  []workspace.Comment `json:"comments"`
	Operation Operation           `json:"operation"`
	Voice     struct {
		Available bool   `json:"available"`
		Source    string `json:"source"`
	} `json:"voice"`
}

type Server struct {
	config      Config
	workspace   *workspace.Workspace
	origin      *url.URL
	cookieName  string
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	mu          sync.Mutex
	operation   Operation
	subscribers map[chan struct{}]struct{}
	handler     http.Handler
}

func New(ctx context.Context, config Config) (*Server, error) {
	origin, err := url.Parse(config.Origin)
	if err != nil || origin.Host == "" || (origin.Scheme != "http" && origin.Scheme != "https") || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, errors.New("--origin にブラウザで開く URL の origin を指定してください")
	}
	if len(config.Token) < 32 {
		return nil, errors.New("セッショントークンは 32 文字以上必要です")
	}
	if config.Editor == nil || config.Assets == nil {
		return nil, errors.New("Editor と UI assets が必要です")
	}
	w, err := workspace.Open(config.Workspace)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Server{config: config, workspace: w, origin: origin, cookieName: "voice-editor-" + workspace.Revision([]byte(config.Origin))[:16], ctx: ctx, cancel: cancel, operation: Operation{Status: "idle", Message: "入力を登録すると文書に反映します"}, subscribers: make(map[chan struct{}]struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /api/session", s.session)
	mux.Handle("GET /api/state", s.authorize(http.HandlerFunc(s.state)))
	mux.Handle("GET /api/document", s.authorize(http.HandlerFunc(s.document)))
	mux.Handle("PUT /api/document", s.authorize(http.HandlerFunc(s.saveDocument)))
	mux.Handle("POST /api/submit", s.authorize(http.HandlerFunc(s.submit)))
	mux.Handle("POST /api/comments/{id}/{action}", s.authorize(http.HandlerFunc(s.comment)))
	mux.Handle("GET /api/events", s.authorize(http.HandlerFunc(s.events)))
	mux.HandleFunc("GET /api/", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, errors.New("API が見つかりません"))
	})
	mux.Handle("GET /", http.FileServerFS(config.Assets))
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path != "/healthz" && r.Host != s.origin.Host {
			fail(w, http.StatusForbidden, errors.New("許可されていないホストです"))
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != config.Origin {
			fail(w, http.StatusForbidden, errors.New("許可されていない origin です"))
			return
		}
		mux.ServeHTTP(w, r)
	})
	s.wg.Go(s.poll)
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) Close() error {
	s.cancel()
	s.wg.Wait()
	return s.workspace.Close()
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		fail(w, http.StatusUnsupportedMediaType, errors.New("JSON を送信してください"))
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*workspace.MaxDocumentBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		fail(w, http.StatusBadRequest, errors.New("入力の JSON を読み取れません"))
		return false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, errors.New("入力の JSON に余分な内容があります"))
		return false
	}
	return true
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &body) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.config.Token)) != 1 {
		fail(w, http.StatusUnauthorized, errors.New("CLI に表示された URL から開き直してください"))
		return
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookieName, Value: s.config.Token, Path: "/", HttpOnly: true, Secure: s.origin.Scheme == "https", SameSite: http.SameSiteStrictMode})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(s.cookieName)
		if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.config.Token)) != 1 {
			fail(w, http.StatusUnauthorized, errors.New("CLI に表示された URL から接続してください"))
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != s.config.Origin {
			fail(w, http.StatusForbidden, errors.New("許可されていない origin です"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) snapshot() (State, error) {
	documents, err := s.workspace.Snapshot()
	if err != nil {
		return State{}, err
	}
	comments, err := s.workspace.Comments()
	if err != nil {
		return State{}, err
	}
	s.mu.Lock()
	op := s.operation
	s.mu.Unlock()
	state := State{Workspace: filepath.Base(s.workspace.Path), Files: workspace.Files(documents), Comments: comments, Operation: op}
	state.Voice.Available = true
	state.Voice.Source = "browser"
	return state, nil
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	state, err := s.snapshot()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) document(w http.ResponseWriter, r *http.Request) {
	doc, err := s.workspace.Read(r.URL.Query().Get("path"))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) begin() (Operation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.operation.Status == "running" || s.ctx.Err() != nil {
		return Operation{}, false
	}
	s.operation = Operation{ID: workspace.ID(), Status: "running", Message: "文書を整理しています"}
	s.notifyLocked()
	return s.operation, true
}

func (s *Server) finish(op Operation, message, commit string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op.Status = "succeeded"
	op.Message = message
	op.Commit = commit
	if err != nil {
		op.Status = "failed"
		op.Message = err.Error()
	}
	s.operation = op
	s.notifyLocked()
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if !decode(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Text) == "" || len(body.Text) > 64*1024 {
		fail(w, http.StatusBadRequest, errors.New("登録内容は空でない 64 KiB 以下のテキストにしてください"))
		return
	}
	op, ok := s.begin()
	if !ok {
		fail(w, http.StatusConflict, errors.New("現在の処理が終わるまでお待ちください"))
		return
	}
	s.wg.Go(func() { s.edit(op, body.Text, nil) })
	writeJSON(w, http.StatusAccepted, map[string]Operation{"operation": op})
}

func (s *Server) edit(op Operation, text string, accepted *workspace.Comment) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()
	message, commit, err := s.runEdit(ctx, text, accepted)
	s.finish(op, message, commit, err)
}

func (s *Server) runEdit(ctx context.Context, text string, accepted *workspace.Comment) (string, string, error) {
	repo := gitops.Repo{Dir: s.workspace.Path}
	before := repo.Before(ctx)
	stage, err := s.workspace.Prepare()
	if err != nil {
		return "", "", err
	}
	defer stage.Close()
	result, err := s.config.Editor(stage.Path).Edit(ctx, text)
	if err != nil {
		return "", "", err
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	changes, err := stage.Changes()
	if err != nil {
		return "", "", err
	}
	comments, err := s.workspace.Comments()
	if err != nil {
		return "", "", err
	}
	if accepted != nil {
		index := slices.IndexFunc(comments, func(c workspace.Comment) bool { return c.ID == accepted.ID })
		if index < 0 || comments[index].Status != "pending" || comments[index].Stale || comments[index].Body != accepted.Body || comments[index].Quote != accepted.Quote || comments[index].Path != accepted.Path {
			return "", "", workspace.ErrConflict
		}
		comments[index].Status = "accepted"
	}
	for _, suggestion := range result.Comments {
		if (suggestion.Path != "" && !workspace.ValidDocumentPath(suggestion.Path)) || strings.TrimSpace(suggestion.Body) == "" || len(suggestion.Body) > 16*1024 || len(suggestion.Quote) > 16*1024 {
			return "", "", errors.New("Codex のコメント形式が不正です。文書は反映していません")
		}
		comments = append(comments, workspace.Comment{ID: workspace.ID(), Path: suggestion.Path, Quote: suggestion.Quote, Body: suggestion.Body, Status: "pending"})
	}
	if err := s.workspace.Apply(changes); err != nil {
		return "", "", err
	}
	expected := make(map[string][]byte, len(changes)+1)
	for _, change := range changes {
		if change.Document == nil {
			expected[change.Path] = nil
		} else {
			expected[change.Path] = []byte(change.Document.Content)
		}
	}
	if accepted != nil || len(result.Comments) > 0 {
		if err := s.workspace.SaveComments(comments); err != nil {
			return "", "", fmt.Errorf("文書は保存しましたがコメント保存に失敗しました: %w", err)
		}
		data, err := os.ReadFile(filepath.Join(s.workspace.Path, ".voice-editor", "comments.json"))
		if err != nil {
			return "", "", err
		}
		expected[".voice-editor/comments.json"] = data
	}
	sha, note, err := repo.Commit(ctx, before, expected, "登録した発言を文書に反映")
	if err != nil {
		return "", sha, fmt.Errorf("文書は保存しましたが自動コミットに失敗しました: %w", err)
	}
	return result.Summary + " / " + note, sha, nil
}

func (s *Server) saveDocument(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path     string `json:"path"`
		Content  string `json:"content"`
		Revision string `json:"revision"`
	}
	if !decode(w, r, &body) {
		return
	}
	op, ok := s.begin()
	if !ok {
		fail(w, http.StatusConflict, errors.New("現在の処理が終わるまでお待ちください"))
		return
	}
	repo := gitops.Repo{Dir: s.workspace.Path}
	before := repo.Before(r.Context())
	doc, err := s.workspace.Put(body.Path, body.Content, body.Revision)
	if err != nil {
		s.finish(op, "", "", err)
		status := http.StatusBadRequest
		if errors.Is(err, workspace.ErrConflict) {
			status = http.StatusConflict
		}
		fail(w, status, err)
		return
	}
	sha, note, commitErr := repo.Commit(r.Context(), before, map[string][]byte{doc.Path: []byte(doc.Content)}, "文書の手動編集を保存")
	if commitErr != nil {
		note = "本文は保存しました。自動コミットに失敗しました: " + commitErr.Error()
	}
	s.finish(op, note, sha, nil)
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) comment(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "accept" && action != "reject" {
		fail(w, http.StatusNotFound, errors.New("操作が見つかりません"))
		return
	}
	op, ok := s.begin()
	if !ok {
		fail(w, http.StatusConflict, errors.New("現在の処理が終わるまでお待ちください"))
		return
	}
	comments, err := s.workspace.Comments()
	if err != nil {
		s.finish(op, "", "", err)
		fail(w, http.StatusInternalServerError, err)
		return
	}
	index := slices.IndexFunc(comments, func(c workspace.Comment) bool { return c.ID == r.PathValue("id") })
	if index < 0 || comments[index].Status != "pending" || (action == "accept" && comments[index].Stale) {
		err := errors.New("この提案は採否済みか、参照先が変わっています。最新の内容を確認してください")
		s.finish(op, "", "", err)
		fail(w, http.StatusConflict, err)
		return
	}
	if action == "accept" {
		comment := comments[index]
		text := fmt.Sprintf("私は次の提案を採用します。明示された内容だけを反映してください。\n対象: %s\n参照: %s\n採用内容: %s", comment.Path, comment.Quote, comment.Body)
		s.wg.Go(func() { s.edit(op, text, &comment) })
		writeJSON(w, http.StatusAccepted, map[string]Operation{"operation": op})
		return
	}
	repo := gitops.Repo{Dir: s.workspace.Path}
	before := repo.Before(r.Context())
	comments[index].Status = "rejected"
	err = s.workspace.SaveComments(comments)
	var sha, note string
	if err == nil {
		var data []byte
		data, err = os.ReadFile(filepath.Join(s.workspace.Path, ".voice-editor", "comments.json"))
		if err == nil {
			sha, note, err = repo.Commit(r.Context(), before, map[string][]byte{".voice-editor/comments.json": data}, "AI の提案を却下")
		}
	}
	s.finish(op, "提案を却下しました / "+note, sha, err)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	op.Status = "succeeded"
	op.Message = "提案を却下しました / " + note
	op.Commit = sha
	writeJSON(w, http.StatusOK, map[string]Operation{"operation": op})
}

func (s *Server) notifyLocked() {
	for subscriber := range s.subscribers {
		select {
		case subscriber <- struct{}{}:
		default:
		}
	}
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, errors.New("SSE を利用できません"))
		return
	}
	updates := make(chan struct{}, 1)
	updates <- struct{}{}
	s.mu.Lock()
	s.subscribers[updates] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subscribers, updates); s.mu.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-r.Context().Done():
			return
		case <-updates:
			if _, err := io.WriteString(w, "event: state\ndata: {}\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) poll() {
	interval := s.config.PollInterval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	previous := ""
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			state, err := s.snapshot()
			var value []byte
			if err != nil {
				value = []byte(err.Error())
			} else {
				value, _ = json.Marshal(state)
			}
			fingerprint := workspace.Revision(value)
			if fingerprint != previous {
				previous = fingerprint
				s.mu.Lock()
				s.notifyLocked()
				s.mu.Unlock()
			}
		}
	}
}
