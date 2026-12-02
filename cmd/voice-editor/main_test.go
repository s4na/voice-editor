package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func startAndStopServer(t *testing.T) error {
	t.Helper()
	t.Setenv("VOICE_EDITOR_TOKEN", "voice-editor-test-session-token-32-characters")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return serve(ctx, []string{"--workspace", t.TempDir(), "--listen", "127.0.0.1:0"})
}

func TestServeCreatesPrivateCodexHome(t *testing.T) {
	codexHome := filepath.Join(t.TempDir(), "codex")
	t.Setenv("CODEX_HOME", codexHome)
	if err := startAndStopServer(t); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected a private Codex directory, got %v", info.Mode())
	}
}

func TestServePreservesExistingCodexHome(t *testing.T) {
	codexHome := t.TempDir()
	if err := os.Chmod(codexHome, 0o750); err != nil {
		t.Fatal(err)
	}
	authFile := filepath.Join(codexHome, "auth.json")
	if err := os.WriteFile(authFile, []byte("existing test authentication"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codexHome)
	if err := startAndStopServer(t); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(authFile)
	if err != nil || string(content) != "existing test authentication" {
		t.Fatalf("existing authentication changed: %q, %v", content, err)
	}
	info, err := os.Stat(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o750 {
		t.Fatalf("existing permissions changed: %v", info.Mode())
	}
}

func TestServeRejectsInvalidCodexHome(t *testing.T) {
	notDirectory := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDirectory, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, codexHome := range map[string]string{"relative": "relative-codex", "file": notDirectory} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", codexHome)
			if err := startAndStopServer(t); err == nil {
				t.Fatal("expected startup to reject an invalid Codex directory")
			}
		})
	}
}
