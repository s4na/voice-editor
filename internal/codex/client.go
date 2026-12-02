// Package codex runs an isolated App Server conversation for each registration.
package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// Version is the App Server protocol version shipped in the container image.
const Version = "0.173.0"

type Config struct {
	Workspace string
	Binary    string
	APIKey    string
	Stderr    io.Writer
}

// Client has no shared conversation state. The caller serializes workspace edits.
type Client struct{ config Config }

type Comment struct {
	Path  string `json:"path"`
	Quote string `json:"quote"`
	Body  string `json:"body"`
}

type Result struct {
	Summary  string    `json:"summary"`
	Comments []Comment `json:"comments"`
}

func New(config Config) *Client {
	if config.Binary == "" {
		config.Binary = "codex"
	}
	if config.Stderr == nil {
		config.Stderr = io.Discard
	}
	return &Client{config: config}
}

// Edit does not retry automatically: a failed turn may already have edited files.
// A fresh process keeps previous conversation history out of the next instruction
// and makes an EOF, cancellation or protocol failure recoverable on the next call.
func (c *Client) Edit(ctx context.Context, text string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if strings.TrimSpace(text) == "" {
		return Result{}, errors.New("登録するテキストがありません")
	}
	cmd := exec.CommandContext(ctx, c.config.Binary, "app-server", "--listen", "stdio://")
	cmd.Dir = c.config.Workspace
	cmd.Stderr = c.config.Stderr
	cmd.WaitDelay = 2 * time.Second
	configureProcess(cmd)
	input, err := cmd.StdinPipe()
	if err != nil {
		return Result{}, fmt.Errorf("Codex の入力接続: %w", err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return Result{}, fmt.Errorf("Codex の出力接続: %w", err)
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return Result{}, fmt.Errorf("Codex App Server を起動できません: %w", err)
	}
	defer func() {
		// Kill the process group before waiting so descendants cannot keep pipes
		// open or continue editing after the HTTP operation has ended.
		_ = cmd.Cancel()
		input.Close()
		output.Close()
		_ = cmd.Wait()
	}()

	s := session{ctx: ctx, encoder: json.NewEncoder(input), scanner: bufio.NewScanner(output)}
	s.scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	if err := s.call("initialize", map[string]any{
		"clientInfo": map[string]string{"name": "voice-editor", "title": "Voice Editor", "version": "0.1.0"},
	}, nil); err != nil {
		return Result{}, err
	}
	if err := s.write(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return Result{}, err
	}
	if c.config.APIKey != "" {
		if err := s.call("account/login/start", map[string]string{"type": "apiKey", "apiKey": c.config.APIKey}, nil); err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			// Do not include the server's login error: it may echo credentials.
			return Result{}, errors.New("Codex の API キー認証に失敗しました。OPENAI_API_KEY を確認してください")
		}
	}
	var thread struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := s.call("thread/start", map[string]any{
		"cwd":                   c.config.Workspace,
		"ephemeral":             true,
		"approvalPolicy":        "never",
		"sandbox":               "workspace-write",
		"developerInstructions": editorInstructions,
	}, &thread); err != nil {
		return Result{}, err
	}
	if thread.Thread.ID == "" {
		return Result{}, errors.New("Codex がスレッド ID を返しませんでした")
	}
	s.threadID = thread.Thread.ID
	var started struct {
		Turn turn `json:"turn"`
	}
	if err := s.call("turn/start", map[string]any{
		"threadId":     s.threadID,
		"input":        []map[string]any{{"type": "text", "text": text}},
		"outputSchema": resultSchema,
		"sandboxPolicy": map[string]any{
			"type": "workspaceWrite", "writableRoots": []string{c.config.Workspace},
			"networkAccess": false, "excludeSlashTmp": true, "excludeTmpdirEnvVar": true,
		},
	}, &started); err != nil {
		return Result{}, err
	}
	if started.Turn.ID == "" || (s.turnID != "" && s.turnID != started.Turn.ID) {
		return Result{}, errors.New("Codex のターン ID が一致しません")
	}
	s.turnID = started.Turn.ID
	for s.completed == nil {
		message, err := s.read()
		if err != nil {
			return Result{}, err
		}
		if err := s.event(message); err != nil {
			return Result{}, err
		}
	}
	if s.completed.Status != "completed" {
		if s.completed.Error != nil {
			return Result{}, fmt.Errorf("Codex の編集が完了しませんでした: %s", s.completed.Error.Message)
		}
		return Result{}, fmt.Errorf("Codex の編集が完了しませんでした（%s）", s.completed.Status)
	}
	var result Result
	decoder := json.NewDecoder(strings.NewReader(s.finalText))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return Result{}, fmt.Errorf("Codex の編集結果を読み取れません: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return Result{}, errors.New("Codex の編集結果に余分な内容があります")
	}
	if strings.TrimSpace(result.Summary) == "" || result.Comments == nil {
		return Result{}, errors.New("Codex の編集結果に summary または comments がありません")
	}
	return result, nil
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type item struct {
	Type  string `json:"type"`
	Phase string `json:"phase"`
	Text  string `json:"text"`
}

type turn struct {
	ID     string    `json:"id"`
	Status string    `json:"status"`
	Items  []item    `json:"items"`
	Error  *rpcError `json:"error"`
}

type session struct {
	ctx       context.Context
	encoder   *json.Encoder
	scanner   *bufio.Scanner
	nextID    int
	threadID  string
	turnID    string
	finalText string
	completed *turn
}

func (s *session) write(value any) error {
	if err := s.encoder.Encode(value); err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		return fmt.Errorf("Codex への送信: %w", err)
	}
	return nil
}

func (s *session) read() (rpcMessage, error) {
	for s.scanner.Scan() {
		if len(s.scanner.Bytes()) == 0 {
			continue
		}
		var message rpcMessage
		if err := json.Unmarshal(s.scanner.Bytes(), &message); err != nil {
			return message, fmt.Errorf("Codex から不正な JSON-RPC 応答: %w", err)
		}
		return message, nil
	}
	if s.ctx.Err() != nil {
		return rpcMessage{}, s.ctx.Err()
	}
	if err := s.scanner.Err(); err != nil {
		return rpcMessage{}, fmt.Errorf("Codex の応答読取: %w", err)
	}
	return rpcMessage{}, errors.New("Codex App Server との接続が終了しました。ファイルに途中の変更が残っている可能性があります")
}

func (s *session) call(method string, params any, result any) error {
	s.nextID++
	id := s.nextID
	if err := s.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		message, err := s.read()
		if err != nil {
			return err
		}
		if message.Method != "" {
			if err := s.event(message); err != nil {
				return err
			}
			continue
		}
		var responseID int
		if err := json.Unmarshal(message.ID, &responseID); err != nil || responseID != id {
			return errors.New("Codex の JSON-RPC 応答 ID が一致しません")
		}
		if message.Error != nil {
			return fmt.Errorf("Codex %s: %s（%d）", method, message.Error.Message, message.Error.Code)
		}
		if result != nil {
			if err := json.Unmarshal(message.Result, result); err != nil {
				return fmt.Errorf("Codex %s の応答: %w", method, err)
			}
		}
		return nil
	}
}

func (s *session) event(message rpcMessage) error {
	if len(message.ID) != 0 && string(message.ID) != "null" {
		response := map[string]any{"id": message.ID}
		switch message.Method {
		case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
			response["result"] = map[string]string{"decision": "cancel"}
		case "item/permissions/requestApproval":
			response["result"] = map[string]any{"permissions": map[string]any{}, "scope": "turn"}
		default:
			response["error"] = rpcError{Code: -32601, Message: "Voice Editor does not support interactive server requests"}
		}
		if err := s.write(response); err != nil {
			return err
		}
		return fmt.Errorf("Codex が対話・追加承認を要求したため処理を停止しました（%s）", message.Method)
	}
	if message.Method != "item/completed" && message.Method != "turn/completed" {
		return nil
	}
	var event struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Item     item   `json:"item"`
		Turn     turn   `json:"turn"`
	}
	if err := json.Unmarshal(message.Params, &event); err != nil {
		return fmt.Errorf("Codex の完了通知: %w", err)
	}
	if event.ThreadID != s.threadID || s.threadID == "" {
		return nil
	}
	if message.Method == "turn/completed" {
		event.TurnID = event.Turn.ID
	}
	if event.TurnID == "" {
		return errors.New("Codex の完了通知にターン ID がありません")
	}
	if s.turnID != "" && event.TurnID != s.turnID {
		return nil
	}
	s.turnID = event.TurnID
	if message.Method == "item/completed" {
		s.capture(event.Item)
	} else {
		for _, entry := range event.Turn.Items {
			s.capture(entry)
		}
		s.completed = &event.Turn
	}
	return nil
}

func (s *session) capture(entry item) {
	if entry.Type == "agentMessage" && entry.Phase != "commentary" {
		s.finalText = entry.Text
	}
}
