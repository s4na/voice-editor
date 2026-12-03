package launcher

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestContainerSharesOnlySelectedWorkspaceAndNamedCredentials(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "private-api-key")
	t.Setenv("GIT_AUTHOR_NAME", "Test User")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Test User")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	t.Setenv("SSH_AUTH_SOCK", "/private/agent.sock")
	args, env := containerCommand(Options{Image: "voice-editor:test", Port: 4567, Token: "private-session-token"}, "/project with spaces", "test-instance", "http://127.0.0.1:4567")
	var mounts, published, forwarded []string
	for i, arg := range args[:len(args)-1] {
		switch arg {
		case "--volume", "--mount":
			mounts = append(mounts, args[i+1])
		case "--publish":
			published = append(published, args[i+1])
		case "--env":
			forwarded = append(forwarded, args[i+1])
		}
	}
	if !slices.Equal(mounts, []string{"/project with spaces:/workspace"}) {
		t.Fatalf("unexpected host mounts: %v", mounts)
	}
	if !slices.Equal(published, []string{"127.0.0.1:4567:8080"}) {
		t.Fatalf("port is not loopback-only: %v", published)
	}
	joined := strings.Join(args, " ")
	for _, secret := range []string{"private-api-key", "private-session-token", "SSH_AUTH_SOCK", "/private/agent.sock"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("unexpected credential or host socket in arguments: %q", secret)
		}
	}
	if !slices.Contains(forwarded, "OPENAI_API_KEY") || !slices.Contains(forwarded, "VOICE_EDITOR_TOKEN") {
		t.Fatalf("missing named credential forwarding: %v", forwarded)
	}
	if !slices.Contains(env, "VOICE_EDITOR_TOKEN=private-session-token") {
		t.Fatal("session token was not provided through the runtime environment")
	}
}

func TestWorkspaceResolvesSelectedSymlinkWithoutMountingItsParent(t *testing.T) {
	parent := t.TempDir()
	selected := filepath.Join(parent, "notes")
	if err := os.Mkdir(selected, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "selected")
	if err := os.Symlink(selected, link); err != nil {
		t.Fatal(err)
	}
	got, err := resolveWorkspace(link)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(selected)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("workspace = %q, want selected directory %q", got, want)
	}
}

func TestWorkspaceRejectsAmbiguousVolumePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes:extra")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorkspace(path); err == nil {
		t.Fatal("accepted a path that could change the volume arguments")
	}
}

func TestReadinessWaitsForSuccessfulHealthResponse(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("readiness requested %s", r.URL.Path)
		}
		if requests.Add(1) == 1 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := waitReady(ctx, server.URL); err != nil {
		t.Fatal(err)
	}
	if requests.Load() < 2 {
		t.Fatal("accepted a failing health response")
	}
}

func TestReadinessCanBeCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := waitReady(ctx, "http://127.0.0.1:1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitReady error = %v, want cancellation", err)
	}
}

func TestRuntimeCancellationStopsTheContainerDuringStartup(t *testing.T) {
	if os.Getuid() <= 0 {
		t.Skip("launcher intentionally rejects root")
	}
	dir := t.TempDir()
	startFile := filepath.Join(dir, "started")
	stopFile := filepath.Join(dir, "stopped")
	t.Setenv("VOICE_EDITOR_TEST_STARTED", startFile)
	t.Setenv("VOICE_EDITOR_TEST_STOPPED", stopFile)
	runtimeScript := `#!/bin/sh
case "$1" in
run)
  touch "$VOICE_EDITOR_TEST_STARTED"
  while [ ! -e "$VOICE_EDITOR_TEST_STOPPED" ]; do sleep 0.02; done
  ;;
stop) touch "$VOICE_EDITOR_TEST_STOPPED" ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(runtimeScript), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Runtime: "docker", Workspace: dir, Port: port, Token: "test-token", Output: io.Discard})
	}()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(startFile); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("runtime exited before starting: %v", err)
		case <-deadline:
			t.Fatal("runtime never started")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not stop the runtime")
	}
	if _, err := os.Stat(stopFile); err != nil {
		t.Fatal("the attached client exited without stopping its container")
	}
}

func TestDockerAllowsTheInnerSandboxWithoutAddingCapabilities(t *testing.T) {
	for _, kind := range []string{"docker", "container"} {
		t.Run(kind, func(t *testing.T) {
			args, _ := containerCommand(Options{Runtime: kind, Port: 3100}, t.TempDir(), "test", "http://127.0.0.1:3100")
			if !slices.Contains(args, "--cap-drop") || slices.Contains(args, "--cap-add") || slices.Contains(args, "--privileged") {
				t.Fatalf("unexpected capabilities: %v", args)
			}
			for _, flag := range []string{"seccomp=unconfined", "apparmor=unconfined"} {
				if slices.Contains(args, flag) != (kind == "docker") {
					t.Fatalf("runtime %s has incorrect %s configuration", kind, flag)
				}
			}
		})
	}
}
