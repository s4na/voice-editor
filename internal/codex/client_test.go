package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeClient(t *testing.T, scenario string) *Client {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	wrapper := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(executable, "'", "'\\''") + "' -test.run=^TestAppServerProcess$ -- \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOICE_EDITOR_TEST_SCENARIO", scenario)
	t.Setenv("VOICE_EDITOR_TEST_WORKSPACE", workspace)
	return New(Config{Workspace: workspace, Binary: wrapper})
}

func TestEditRoundTrip(t *testing.T) {
	for _, scenario := range []string{"early-completion", "final-turn-items", "api-key"} {
		t.Run(scenario, func(t *testing.T) {
			client := fakeClient(t, scenario)
			if scenario == "api-key" {
				client.config.APIKey = "test-key-not-a-secret"
			}
			result, err := client.Edit(t.Context(), "Go がいいかもしれない。\nまだ決めない。")
			if err != nil {
				t.Fatal(err)
			}
			if result.Summary != "発言を整理しました" || len(result.Comments) != 1 || result.Comments[0].Body != "採用しますか？" {
				t.Fatalf("unexpected result: %#v", result)
			}
		})
	}
}

func TestEditReportsFailures(t *testing.T) {
	for _, scenario := range []string{"rpc-error", "eof", "invalid-json", "failed-turn", "interrupted-turn", "invalid-result", "extra-result", "approval"} {
		t.Run(scenario, func(t *testing.T) {
			client := fakeClient(t, scenario)
			if _, err := client.Edit(t.Context(), "内容"); err == nil {
				t.Fatal("expected an error instead of a successful registration")
			}
		})
	}
}

func TestEditCancellationStopsProcess(t *testing.T) {
	client := fakeClient(t, "hang")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := client.Edit(ctx, "内容")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("cancellation did not stop the subprocess promptly")
	}
}

func TestLoginFailureDoesNotExposeKey(t *testing.T) {
	client := fakeClient(t, "login-error")
	client.config.APIKey = "test-key-not-a-secret"
	_, err := client.Edit(t.Context(), "内容")
	if err == nil || strings.Contains(err.Error(), client.config.APIKey) {
		t.Fatalf("login error must not include credentials: %v", err)
	}
}

func TestRejectsServerRequests(t *testing.T) {
	for _, method := range []string{
		"item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"item/permissions/requestApproval", "item/tool/requestUserInput", "unknown/request",
	} {
		t.Run(method, func(t *testing.T) {
			var output bytes.Buffer
			s := session{ctx: t.Context(), encoder: json.NewEncoder(&output)}
			err := s.event(rpcMessage{ID: json.RawMessage(`"server-id"`), Method: method})
			if err == nil {
				t.Fatal("unexpected interactive request must stop the turn")
			}
			var response struct {
				ID     string         `json:"id"`
				Result map[string]any `json:"result"`
				Error  *rpcError      `json:"error"`
			}
			if err := json.Unmarshal(output.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.ID != "server-id" {
				t.Fatal("response id lost")
			}
			switch method {
			case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
				if response.Result["decision"] != "cancel" {
					t.Fatalf("not denied: %s", output.String())
				}
			case "item/permissions/requestApproval":
				if len(response.Result["permissions"].(map[string]any)) != 0 {
					t.Fatal("granted permissions")
				}
			default:
				if response.Error == nil || response.Error.Code != -32601 {
					t.Fatal("unknown method not rejected")
				}
			}
		})
	}
}

// This helper runs only in a subprocess started by fakeClient. It implements the
// versioned wire contract, without real credentials or inference requests.
func TestAppServerProcess(t *testing.T) {
	scenario := os.Getenv("VOICE_EDITOR_TEST_SCENARIO")
	if scenario == "" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	emit := func(v any) { _ = encoder.Encode(v) }
	respond := func(id json.RawMessage, v any) { emit(map[string]any{"id": id, "result": v}) }
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			os.Exit(30)
		}
		switch request.Method {
		case "initialize":
			if scenario == "hang" {
				for {
					time.Sleep(time.Hour)
				}
			}
			if scenario == "rpc-error" {
				emit(map[string]any{"id": request.ID, "error": rpcError{Code: -32000, Message: "unauthenticated"}})
				continue
			}
			if scenario == "invalid-json" {
				fmt.Println("invalid protocol line")
				continue
			}
			respond(request.ID, map[string]string{"userAgent": "codex-test"})
		case "initialized":
			if len(request.ID) != 0 {
				os.Exit(31)
			}
		case "account/login/start":
			if request.Params["type"] != "apiKey" || request.Params["apiKey"] != "test-key-not-a-secret" {
				os.Exit(32)
			}
			if scenario == "login-error" {
				emit(map[string]any{"id": request.ID, "error": rpcError{Code: -32000, Message: "rejected: test-key-not-a-secret"}})
				continue
			}
			respond(request.ID, map[string]string{"type": "apiKey"})
		case "thread/start":
			if request.Params["cwd"] != os.Getenv("VOICE_EDITOR_TEST_WORKSPACE") || request.Params["approvalPolicy"] != "never" || request.Params["sandbox"] != "workspace-write" || request.Params["ephemeral"] != true || request.Params["developerInstructions"] == "" {
				os.Exit(33)
			}
			respond(request.ID, map[string]any{"thread": map[string]string{"id": "thread-1"}})
		case "turn/start":
			if scenario == "early-completion" || scenario == "final-turn-items" || scenario == "api-key" {
				input := request.Params["input"].([]any)
				if len(input) != 1 || input[0].(map[string]any)["type"] != "text" || input[0].(map[string]any)["text"] != "Go がいいかもしれない。\nまだ決めない。" {
					os.Exit(35)
				}
			}
			if scenario == "eof" {
				os.Exit(0)
			}
			policy := request.Params["sandboxPolicy"].(map[string]any)
			if request.Params["threadId"] != "thread-1" || policy["type"] != "workspaceWrite" || policy["networkAccess"] != false || request.Params["outputSchema"] == nil {
				os.Exit(34)
			}
			if scenario == "approval" {
				emit(map[string]any{"id": "approval-1", "method": "item/commandExecution/requestApproval", "params": map[string]any{}})
				continue
			}
			text := `{"summary":"発言を整理しました","comments":[{"path":"goal.md","quote":"Go がいいかもしれない。","body":"採用しますか？"}]}`
			if scenario == "invalid-result" {
				text = `{"summary":"done"}`
			}
			if scenario == "extra-result" {
				text += `{}`
			}
			final := item{Type: "agentMessage", Phase: "final_answer", Text: text}
			completed := turn{ID: "turn-1", Status: "completed", Items: []item{}}
			if scenario == "failed-turn" {
				completed.Status = "failed"
				completed.Error = &rpcError{Message: "inference unavailable"}
			}
			if scenario == "interrupted-turn" {
				completed.Status = "interrupted"
			}
			if scenario != "early-completion" {
				respond(request.ID, map[string]any{"turn": turn{ID: "turn-1", Status: "inProgress"}})
			}
			// A notification belonging to another thread must never finish this one.
			emit(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "other-thread", "turn": turn{ID: "other-turn", Status: "failed"}}})
			if scenario == "final-turn-items" {
				completed.Items = []item{final}
			} else {
				emit(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "thread-1", "turnId": "turn-1", "item": item{Type: "agentMessage", Phase: "commentary", Text: "編集中"}}})
				emit(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "thread-1", "turnId": "turn-1", "item": final}})
			}
			emit(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread-1", "turn": completed}})
			if scenario == "early-completion" {
				respond(request.ID, map[string]any{"turn": turn{ID: "turn-1", Status: "inProgress"}})
			}
		}
	}
	os.Exit(0)
}
