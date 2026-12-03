package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/s4na/voice-editor/internal/codex"
	"github.com/s4na/voice-editor/internal/launcher"
	"github.com/s4na/voice-editor/internal/server"
	"github.com/s4na/voice-editor/internal/workspace"
	"github.com/s4na/voice-editor/web"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "voice-editor:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "serve" {
		return serve(ctx, args[1:])
	}
	flags := flag.NewFlagSet("voice-editor", flag.ContinueOnError)
	runtime := flags.String("runtime", "auto", "コンテナランタイム: auto, container, docker")
	image := flags.String("image", launcher.DefaultImage, "実行するコンテナイメージ")
	port := flags.Int("port", launcher.DefaultPort, "localhost で開くポート番号")
	noOpen := flags.Bool("no-open", false, "ブラウザを自動で開かない")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "使い方: voice-editor [オプション] [作業ディレクトリ]\n指定しない場合は現在のディレクトリを開きます。")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 1 {
		return errors.New("作業ディレクトリは 1 つだけ指定してください")
	}
	dir := "."
	if flags.NArg() == 1 {
		dir = flags.Arg(0)
	}
	return launcher.Run(ctx, launcher.Options{Workspace: dir, Runtime: *runtime, Image: *image, Port: *port, OpenBrowser: !*noOpen})
}

// serve is also useful during development. The CLI normally invokes it inside
// the container, with a random session token and an explicitly scoped workspace.
func serve(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("voice-editor serve", flag.ContinueOnError)
	dir := flags.String("workspace", ".", "対象ディレクトリ")
	listen := flags.String("listen", "127.0.0.1:8787", "HTTP の待受アドレス")
	origin := flags.String("origin", "", "ブラウザで開く origin（例: http://127.0.0.1:8787）")
	binary := flags.String("codex", "codex", "Codex バイナリのパス")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("serve の作業ディレクトリは --workspace で指定してください")
	}
	if *origin == "" {
		host, _, err := net.SplitHostPort(*listen)
		if err != nil || (host != "localhost" && host != "127.0.0.1" && host != "::1") {
			return errors.New("全インターフェースで待ち受ける場合は --origin が必要です")
		}
		*origin = "http://" + *listen
	}
	if codexHome := os.Getenv("CODEX_HOME"); codexHome != "" {
		if !filepath.IsAbs(codexHome) {
			return errors.New("CODEX_HOME は絶対パスで指定してください")
		}
		if err := os.MkdirAll(codexHome, 0o700); err != nil {
			return fmt.Errorf("Codex の保存先を作成できません: %w", err)
		}
	}
	token := os.Getenv("VOICE_EDITOR_TOKEN")
	if token == "" {
		token = workspace.ID() + workspace.ID()
	}
	app, err := server.New(ctx, server.Config{Workspace: *dir, Origin: *origin, Token: token, Assets: web.Assets(), Editor: func(stage string) server.Editor {
		return codex.New(codex.Config{Workspace: stage, Binary: *binary, APIKey: os.Getenv("OPENAI_API_KEY"), Stderr: os.Stderr})
	}})
	if err != nil {
		return err
	}
	defer app.Close()
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	httpServer := &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 * 1024}
	done := make(chan error, 1)
	go func() { done <- httpServer.Serve(listener) }()
	// A fragment is not sent in HTTP requests or referrer headers.
	fmt.Fprintf(os.Stderr, "Voice Editor: %s/#token=%s\n", strings.TrimSuffix(*origin, "/"), token)
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdown); err != nil {
			_ = httpServer.Close()
		}
		return nil
	}
}
