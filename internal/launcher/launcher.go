// Package launcher runs the isolated local application and owns its lifetime.
package launcher

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const DefaultImage = "voice-editor:dev"
const DefaultPort = 3100

type Options struct {
	Workspace   string
	Runtime     string
	Image       string
	Port        int
	Token       string
	OpenBrowser bool
	Output      io.Writer
}

// Run starts a container, waits for HTTP readiness, then stays attached until
// cancellation or container exit. It never mounts the user's home or a socket.
func Run(ctx context.Context, options Options) (resultErr error) {
	if options.Output == nil {
		options.Output = os.Stderr
	}
	workspace, err := resolveWorkspace(options.Workspace)
	if err != nil {
		return err
	}
	runtimePath, err := findRuntime(options.Runtime)
	if err != nil {
		return err
	}
	options.Runtime = filepath.Base(runtimePath)
	if options.Image == "" {
		options.Image = DefaultImage
	}
	if options.Port == 0 {
		options.Port = DefaultPort
	}
	if options.Port < 1 || options.Port > 65535 {
		return errors.New("ポート番号は 1〜65535 を指定してください")
	}
	if os.Getuid() <= 0 {
		return errors.New("一般ユーザーとして実行してください")
	}
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(options.Port))
	probe, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("ポート %d を利用できません。--port で別のポートを指定してください: %w", options.Port, err)
	}
	if err := probe.Close(); err != nil {
		return err
	}
	if options.Token == "" {
		options.Token = randomID(32)
	}
	name := "voice-editor-" + randomID(8)
	origin := "http://" + address
	args, env := containerCommand(options, workspace, name, origin)
	command := exec.Command(runtimePath, args...)
	command.Env = env
	command.Stdout = options.Output
	command.Stderr = options.Output
	if err := command.Start(); err != nil {
		return fmt.Errorf("コンテナを起動できません: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	exited := false
	defer func() {
		if !exited {
			stopContext, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			// The runtime owns the container, so killing only its attached client
			// is insufficient. Stop by our random name before reaping the client.
			stop := exec.CommandContext(stopContext, runtimePath, "stop", name)
			stop.Stdout, stop.Stderr = io.Discard, options.Output
			stopErr := stop.Run()
			select {
			case <-done:
			case <-stopContext.Done():
				_ = command.Process.Kill()
				<-done
				resultErr = errors.Join(resultErr, fmt.Errorf("コンテナ %s の停止を確認できません: %w", name, errors.Join(stopErr, stopContext.Err())))
			}
		}
	}()
	readyContext, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ready := make(chan error, 1)
	go func() { ready <- waitReady(readyContext, origin) }()
	select {
	case err := <-done:
		exited = true
		if err == nil {
			return errors.New("Web サーバーの起動前にコンテナが終了しました")
		}
		return exitedError(err)
	case err := <-ready:
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("Web サーバーの起動を確認できません: %w", err)
		}
	case <-ctx.Done():
		return nil
	}
	launchURL := origin + "/#token=" + url.QueryEscape(options.Token)
	fmt.Fprintf(options.Output, "Voice Editor: %s\n終了するには Ctrl+C を押してください。\n", launchURL)
	if options.OpenBrowser {
		if err := openBrowser(ctx, launchURL); err != nil {
			fmt.Fprintln(options.Output, "ブラウザを開けませんでした。上の URL を開いてください。")
		}
	}
	select {
	case err := <-done:
		exited = true
		return exitedError(err)
	case <-ctx.Done():
		return nil
	}
}

func resolveWorkspace(path string) (string, error) {
	if path == "" {
		path = "."
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("作業ディレクトリを確認できません: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("作業対象はディレクトリを指定してください")
	}
	// Both runtimes use ':' as the separator in the single bind-mount flag.
	if strings.ContainsAny(resolved, ":\n\r") {
		return "", errors.New("作業ディレクトリのパスにコロンや改行は使用できません")
	}
	return resolved, nil
}

func findRuntime(name string) (string, error) {
	if name == "" || name == "auto" {
		if runtime.GOOS == "darwin" {
			if path, err := exec.LookPath("container"); err == nil {
				return path, nil
			}
		}
		name = "docker"
	}
	if name != "container" && name != "docker" {
		return "", errors.New("--runtime は auto、container、docker のいずれかを指定してください")
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s が見つかりません。Apple Container または Docker を起動してください: %w", name, err)
	}
	return path, nil
}

func containerCommand(options Options, workspace, name, origin string) ([]string, []string) {
	args := []string{
		"run", "--rm", "--init", "--name", name,
		"--cap-drop", "ALL",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--publish", fmt.Sprintf("127.0.0.1:%d:8080", options.Port),
		"--volume", workspace + ":/workspace",
		"--workdir", "/workspace",
		"--env", "VOICE_EDITOR_TOKEN", "--env", "CODEX_HOME=/tmp/voice-editor-codex",
	}
	if options.Runtime == "docker" {
		// Codex's inner bubblewrap sandbox creates unprivileged namespaces.
		// Keep capabilities dropped; only these Docker policies otherwise
		// blocking that inner sandbox are relaxed. The host mount stays scoped.
		args = append(args, "--security-opt", "seccomp=unconfined", "--security-opt", "apparmor=unconfined")
	}
	env := append(os.Environ(), "VOICE_EDITOR_TOKEN="+options.Token)
	for _, key := range []string{"OPENAI_API_KEY", "GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		value := os.Getenv(key)
		if value == "" && strings.HasPrefix(key, "GIT_") {
			configKey := "user.name"
			if strings.HasSuffix(key, "EMAIL") {
				configKey = "user.email"
			}
			configContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			output, err := exec.CommandContext(configContext, "git", "-C", workspace, "config", "--get", configKey).Output()
			cancel()
			if err == nil {
				value = strings.TrimSpace(string(output))
			}
		}
		if value != "" {
			args = append(args, "--env", key)
			env = append(env, key+"="+value)
		}
	}
	args = append(args, options.Image, "serve", "--workspace", "/workspace", "--listen", ":8080", "--origin", origin)
	return args, env
}

func waitReady(ctx context.Context, origin string) error {
	client := &http.Client{Timeout: time.Second}
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/healthz", nil)
		if err != nil {
			return err
		}
		response, err := client.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func openBrowser(ctx context.Context, address string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	openContext, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(openContext, name, address).Run()
}

func randomID(size int) string {
	value := make([]byte, size)
	_, _ = rand.Read(value)
	return hex.EncodeToString(value)
}

func exitedError(err error) error {
	if err != nil {
		return fmt.Errorf("コンテナが終了しました。ランタイムの起動状態とイメージを確認してください: %w", err)
	}
	return nil
}
