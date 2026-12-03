package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/s4na/voice-editor/internal/codex"
	"github.com/s4na/voice-editor/internal/workspace"
)

type editorFunc func(context.Context, string) (codex.Result, error)

func (f editorFunc) Edit(ctx context.Context, text string) (codex.Result, error) {
	return f(ctx, text)
}

type fixture struct {
	t         *testing.T
	app       *Server
	http      *httptest.Server
	workspace string
	token     string
}

func newFixture(t *testing.T, editor func(string) Editor) *fixture {
	t.Helper()
	if editor == nil {
		editor = func(string) Editor {
			return editorFunc(func(context.Context, string) (codex.Result, error) {
				return codex.Result{}, errors.New("unexpected editor call")
			})
		}
	}
	f := &fixture{t: t, workspace: t.TempDir(), token: workspace.ID() + workspace.ID()}
	f.http = httptest.NewUnstartedServer(nil)
	var err error
	f.app, err = New(t.Context(), Config{
		Workspace: f.workspace,
		Origin:    "http://" + f.http.Listener.Addr().String(),
		Token:     f.token,
		Assets:    fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>Voice Editor</title>")}},
		Editor:    editor, PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		f.http.Close()
		t.Fatal(err)
	}
	f.http.Config.Handler = f.app.Handler()
	f.http.Start()
	f.http.Client().Timeout = 4 * time.Second
	t.Cleanup(func() {
		_ = f.app.Close()
		f.http.Close()
	})
	return f
}

func (f *fixture) request(method, path string, body any, authenticated bool) *http.Request {
	f.t.Helper()
	var input bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&input).Encode(body); err != nil {
			f.t.Fatal(err)
		}
	}
	r, err := http.NewRequestWithContext(f.t.Context(), method, f.http.URL+path, &input)
	if err != nil {
		f.t.Fatal(err)
	}
	r.Header.Set("Origin", f.http.URL)
	r.Header.Set("Content-Type", "application/json")
	if authenticated {
		r.AddCookie(&http.Cookie{Name: f.app.cookieName, Value: f.token})
	}
	return r
}

func (f *fixture) send(r *http.Request, status int, result any) *http.Response {
	f.t.Helper()
	response, err := f.http.Client().Do(r)
	if err != nil {
		f.t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != status {
		body, _ := io.ReadAll(response.Body)
		f.t.Fatalf("%s %s: status %d, want %d: %s", r.Method, r.URL.Path, response.StatusCode, status, body)
	}
	if result != nil {
		if err := json.NewDecoder(response.Body).Decode(result); err != nil {
			f.t.Fatal(err)
		}
	}
	return response
}

func (f *fixture) state() State {
	f.t.Helper()
	var state State
	f.send(f.request("GET", "/api/state", nil, true), http.StatusOK, &state)
	return state
}

func (f *fixture) waitOperation(status string) State {
	f.t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		state := f.state()
		if state.Operation.Status != "running" {
			if state.Operation.Status != status {
				f.t.Fatalf("operation = %#v, want %s", state.Operation, status)
			}
			return state
		}
		select {
		case <-deadline.C:
			f.t.Fatal("operation did not finish")
		case <-ticker.C:
		}
	}
}

func (f *fixture) write(path, content string) {
	f.t.Helper()
	name := filepath.Join(f.workspace, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) content(path string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.workspace, path))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func TestSessionAndOrigin(t *testing.T) {
	f := newFixture(t, nil)
	f.send(f.request("GET", "/api/state", nil, false), http.StatusUnauthorized, nil)
	f.send(f.request("POST", "/api/session", map[string]string{"token": "incorrect"}, false), http.StatusUnauthorized, nil)
	r := f.request("POST", "/api/session", map[string]string{"token": f.token}, false)
	r.Header.Set("Origin", "http://attacker.invalid")
	f.send(r, http.StatusForbidden, nil)
	response := f.send(f.request("POST", "/api/session", map[string]string{"token": f.token}, false), http.StatusOK, nil)
	cookies := response.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookies: %#v", cookies)
	}
	r = f.request("GET", "/api/state", nil, false)
	r.AddCookie(cookies[0])
	f.send(r, http.StatusOK, nil)
	r = f.request("GET", "/api/state", nil, true)
	r.Header.Set("Origin", "http://attacker.invalid")
	f.send(r, http.StatusForbidden, nil)
	r = f.request("POST", "/api/submit", map[string]string{"text": "内容"}, true)
	r.Header.Del("Origin")
	f.send(r, http.StatusForbidden, nil)
	r = f.request("GET", "/api/state", nil, true)
	r.Host = "attacker.invalid"
	f.send(r, http.StatusForbidden, nil)
}

func TestSessionsOnDifferentPortsCoexistInOneBrowser(t *testing.T) {
	first, second := newFixture(t, nil), newFixture(t, nil)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 4 * time.Second}
	for _, instance := range []*fixture{first, second} {
		response, err := client.Do(instance.request("POST", "/api/session", map[string]string{"token": instance.token}, false))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("session status: %d", response.StatusCode)
		}
	}
	for _, instance := range []*fixture{first, second, first} {
		response, err := client.Get(instance.http.URL + "/api/state")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("one workspace invalidated another: %d", response.StatusCode)
		}
	}
}

func TestSubmitPublishesAfterCompletionAndSerializesEdits(t *testing.T) {
	started := make(chan string, 1)
	release := make(chan struct{})
	f := newFixture(t, func(dir string) Editor {
		return editorFunc(func(ctx context.Context, text string) (codex.Result, error) {
			if content, err := os.ReadFile(filepath.Join(dir, "goal.md")); err != nil || string(content) != "元の文書" {
				return codex.Result{}, errors.New("stage does not contain the original document")
			}
			started <- text
			select {
			case <-release:
			case <-ctx.Done():
				return codex.Result{}, ctx.Err()
			}
			err := os.WriteFile(filepath.Join(dir, "goal.md"), []byte("人間の発言だけ"), 0o644)
			return codex.Result{Summary: "整理しました", Comments: []codex.Comment{{Path: "goal.md", Quote: "人間の発言だけ", Body: "追加の提案"}}}, err
		})
	})
	f.write("goal.md", "元の文書")
	if f.state().Operation.Status != "idle" {
		t.Fatal("reading state must not run the editor")
	}
	f.send(f.request("POST", "/api/submit", map[string]string{"text": "登録した言葉"}, true), http.StatusAccepted, nil)
	select {
	case text := <-started:
		if text != "登録した言葉" {
			t.Fatalf("registration changed: %q", text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("editor did not start")
	}
	if f.content("goal.md") != "元の文書" {
		t.Fatal("live workspace changed before the turn completed")
	}
	f.send(f.request("POST", "/api/submit", map[string]string{"text": "二重登録"}, true), http.StatusConflict, nil)
	f.send(f.request("PUT", "/api/document", map[string]string{"path": "goal.md", "content": "同時保存", "revision": workspace.Revision([]byte("元の文書"))}, true), http.StatusConflict, nil)
	close(release)
	state := f.waitOperation("succeeded")
	if f.content("goal.md") != "人間の発言だけ" || len(state.Comments) != 1 || state.Comments[0].Status != "pending" || state.Comments[0].Body != "追加の提案" {
		t.Fatalf("document and proposal were not kept separate: %#v", state)
	}
}

func TestFailedEditPreservesLiveDocuments(t *testing.T) {
	f := newFixture(t, func(dir string) Editor {
		return editorFunc(func(context.Context, string) (codex.Result, error) {
			_ = os.WriteFile(filepath.Join(dir, "goal.md"), []byte("途中の変更"), 0o644)
			return codex.Result{}, errors.New("Codex の接続が終了しました")
		})
	})
	f.write("goal.md", "元の文書")
	f.send(f.request("POST", "/api/submit", map[string]string{"text": "登録した言葉"}, true), http.StatusAccepted, nil)
	f.waitOperation("failed")
	if f.content("goal.md") != "元の文書" {
		t.Fatal("partial stage changes leaked to the live workspace")
	}
}

func TestCommentDecisions(t *testing.T) {
	for _, action := range []string{"accept", "reject", "stale"} {
		t.Run(action, func(t *testing.T) {
			var calls atomic.Int32
			f := newFixture(t, func(dir string) Editor {
				return editorFunc(func(_ context.Context, text string) (codex.Result, error) {
					calls.Add(1)
					if !strings.Contains(text, "明示的な提案") {
						return codex.Result{}, errors.New("accepted proposal missing")
					}
					err := os.WriteFile(filepath.Join(dir, "goal.md"), []byte("元の文書と採用した提案"), 0o644)
					return codex.Result{Summary: "採用内容を反映", Comments: []codex.Comment{}}, err
				})
			})
			f.write("goal.md", "元の文書")
			f.write(".voice-editor/comments.json", `[{"id":"proposal","path":"goal.md","quote":"元の文書","body":"明示的な提案","status":"pending"}]`)
			if action == "stale" {
				f.write("goal.md", "引用箇所がなくなった")
				if !f.state().Comments[0].Stale {
					t.Fatal("changed quote was not marked stale")
				}
				f.send(f.request("POST", "/api/comments/proposal/accept", nil, true), http.StatusConflict, nil)
				if calls.Load() != 0 || f.content("goal.md") != "引用箇所がなくなった" {
					t.Fatal("stale proposal ran an edit")
				}
				return
			}
			status := http.StatusOK
			if action == "accept" {
				status = http.StatusAccepted
			}
			f.send(f.request("POST", "/api/comments/proposal/"+action, nil, true), status, nil)
			state := f.waitOperation("succeeded")
			if action == "accept" {
				if calls.Load() != 1 || state.Comments[0].Status != "accepted" || f.content("goal.md") != "元の文書と採用した提案" {
					t.Fatal("accepted proposal was not applied exactly once")
				}
			} else if calls.Load() != 0 || state.Comments[0].Status != "rejected" || f.content("goal.md") != "元の文書" {
				t.Fatal("rejection must preserve the document without invoking Codex")
			}
			f.send(f.request("POST", "/api/comments/proposal/accept", nil, true), http.StatusConflict, nil)
		})
	}
}

func TestExternalEditDuringTurnIsPreserved(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	f := newFixture(t, func(dir string) Editor {
		return editorFunc(func(ctx context.Context, _ string) (codex.Result, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return codex.Result{}, ctx.Err()
			}
			err := os.WriteFile(filepath.Join(dir, "goal.md"), []byte("Codex の変更"), 0o644)
			return codex.Result{Summary: "整理", Comments: []codex.Comment{}}, err
		})
	})
	f.write("goal.md", "開始時の本文")
	f.send(f.request("POST", "/api/submit", map[string]string{"text": "登録"}, true), http.StatusAccepted, nil)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("editor did not start")
	}
	f.write("goal.md", "外部エディターの変更")
	close(release)
	f.waitOperation("failed")
	if f.content("goal.md") != "外部エディターの変更" {
		t.Fatal("the external edit was overwritten")
	}
}

func TestSaveRequiresCurrentRevisionAndConfinedPath(t *testing.T) {
	f := newFixture(t, nil)
	f.write("goal.md", "開始時の本文")
	var original workspace.Document
	f.send(f.request("GET", "/api/document?path=goal.md", nil, true), http.StatusOK, &original)
	f.write("goal.md", "外部編集")
	f.send(f.request("PUT", "/api/document", map[string]string{"path": original.Path, "content": "古い画面から保存", "revision": original.Revision}, true), http.StatusConflict, nil)
	if f.content("goal.md") != "外部編集" {
		t.Fatal("stale revision overwrote external content")
	}
	var current workspace.Document
	f.send(f.request("GET", "/api/document?path=goal.md", nil, true), http.StatusOK, &current)
	var saved workspace.Document
	f.send(f.request("PUT", "/api/document", map[string]string{"path": current.Path, "content": "確認して保存", "revision": current.Revision}, true), http.StatusOK, &saved)
	if saved.Revision == current.Revision || f.content("goal.md") != "確認して保存" {
		t.Fatal("valid revision did not save")
	}
	f.send(f.request("GET", "/api/document?path=../outside.md", nil, true), http.StatusBadRequest, nil)
	f.send(f.request("PUT", "/api/document", map[string]string{"path": "../outside.md", "content": "escape", "revision": ""}, true), http.StatusBadRequest, nil)
}

func TestEventsNotifyInitiallyAndAfterExternalChange(t *testing.T) {
	f := newFixture(t, nil)
	f.write("goal.md", "開始時の本文")
	connect := func() (*http.Response, *bufio.Scanner) {
		t.Helper()
		response, err := f.http.Client().Do(f.request("GET", "/api/events", nil, true))
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("invalid SSE response: %#v", response)
		}
		t.Cleanup(func() { response.Body.Close() })
		return response, bufio.NewScanner(response.Body)
	}
	nextEvent := func(scanner *bufio.Scanner) {
		t.Helper()
		for scanner.Scan() {
			if scanner.Text() == "event: state" {
				return
			}
		}
		t.Fatalf("missing state event: %v", scanner.Err())
	}
	response, scanner := connect()
	nextEvent(scanner)
	f.write("goal.md", "外部から更新")
	nextEvent(scanner)
	state := f.state()
	if len(state.Files) != 1 || state.Files[0].Revision != workspace.Revision([]byte("外部から更新")) {
		t.Fatal("external change was not reflected in state")
	}
	response.Body.Close()
	_, reconnected := connect()
	nextEvent(reconnected)
}
