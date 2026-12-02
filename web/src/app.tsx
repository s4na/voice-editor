import { on } from "remix/component";
import type { Handle } from "remix/component";
import { APIError, establishSession, request } from "./api";
import type { Document, Operation, State } from "./api";
import { recognitionConstructor, SpeechInput } from "./speech";

function message(error: unknown): string {
  return error instanceof Error ? error.message : "処理に失敗しました。もう一度お試しください。";
}

export function App(handle: Handle) {
  let state: State | undefined;
  let selected = "";
  let document: Document | undefined;
  let buffer = "";
  let input = "";
  let error = "";
  let connected = false;
  let loading = false;
  let busy = false;
  let externalChange = false;
  let documentRequest = 0;
  let refreshing = false;
  let refreshAgain = false;
  let source: EventSource | undefined;
  let submitted: { id: string; text: string } | undefined;
  let speech: SpeechInput | undefined;
  let interim = false;
  let speechPrefix = "";
  const SpeechRecognition = recognitionConstructor();
  const update = () => {
    if (!handle.signal.aborted) void handle.update();
  };
  const dirty = () => !!document && buffer !== document.content;
  const running = () => busy || state?.operation.status === "running";

  async function loadDocument(path: string, discard = false) {
    const sequence = ++documentRequest;
    selected = path;
    loading = true;
    update();
    try {
      const next = await request<Document>(`/api/document?path=${encodeURIComponent(path)}`, {
        signal: handle.signal,
      });
      if (sequence !== documentRequest) return;
      // An external refresh must never replace a draft typed while this request was in flight.
      if (!discard && dirty()) {
        externalChange = document?.revision !== next.revision;
      } else {
        document = next;
        buffer = next.content;
        externalChange = false;
      }
    } catch (caught) {
      if (sequence === documentRequest && !handle.signal.aborted) {
        selected = document?.path ?? "";
        error = message(caught);
      }
    } finally {
      if (sequence === documentRequest) loading = false;
      update();
    }
  }

  async function refresh() {
    if (refreshing) {
      refreshAgain = true;
      return;
    }
    refreshing = true;
    try {
      do {
        refreshAgain = false;
        const next = await request<State>("/api/state", { signal: handle.signal });
        state = next;
        connected = true;
        if (submitted && next.operation.id === submitted.id) {
          if (next.operation.status === "succeeded") {
            if (input === submitted.text) input = "";
            submitted = undefined;
          } else if (next.operation.status === "failed") {
            submitted = undefined;
          }
        }
        const file = next.files.find((item) => item.path === selected);
        if (!file && dirty()) {
          externalChange = true;
        } else if (!file) {
          document = undefined;
          buffer = "";
          selected = "";
          if (next.files[0]) await loadDocument(next.files[0].path);
        } else if (file.revision !== document?.revision) {
          if (dirty()) externalChange = true;
          else await loadDocument(file.path);
        }
        update();
      } while (refreshAgain && !handle.signal.aborted);
    } catch (caught) {
      if (!handle.signal.aborted) {
        connected = false;
        error =
          caught instanceof APIError && caught.status === 401
            ? "セッションを確認できません。CLI に表示された URL から開き直してください。"
            : message(caught);
      }
    } finally {
      refreshing = false;
      update();
    }
  }

  async function connect() {
    error = "";
    try {
      await establishSession();
      await refresh();
      if (!connected || handle.signal.aborted) return;
      source?.close();
      source = new EventSource("/api/events");
      source.addEventListener("state", () => void refresh());
      source.addEventListener("open", () => void refresh());
      source.addEventListener("error", () => {
        connected = false;
        update();
      });
    } catch (caught) {
      error = message(caught);
    }
    update();
  }

  async function selectDocument(path: string) {
    if (path === selected) return;
    if (dirty() && !window.confirm("編集中の変更を破棄して、別の文書を開きますか？")) return;
    error = "";
    await loadDocument(path, true);
  }

  async function saveDocument() {
    if (!document || running() || !dirty()) return;
    const current = document;
    const content = buffer;
    busy = true;
    error = "";
    update();
    try {
      const saved = await request<Document>("/api/document", {
        method: "PUT",
        body: JSON.stringify({ path: current.path, content, revision: current.revision }),
      });
      if (document?.path === saved.path) {
        document = saved;
        externalChange = false;
      }
      await refresh();
    } catch (caught) {
      if (caught instanceof APIError && caught.status === 409) externalChange = true;
      error = message(caught);
    } finally {
      busy = false;
      update();
    }
  }

  async function submit() {
    if (running() || dirty()) return;
    busy = true;
    error = "";
    update();
    try {
      if (speech?.active) await speech.stop();
      interim = false;
      if (!input.trim()) return;
      const text = input;
      const result = await request<{ operation: Operation }>("/api/submit", {
        method: "POST",
        body: JSON.stringify({ text }),
      });
      if (result.operation.id) submitted = { id: result.operation.id, text };
      if (state) state.operation = result.operation;
      await refresh();
    } catch (caught) {
      error = message(caught);
    } finally {
      busy = false;
      update();
    }
  }

  async function decideComment(id: string, decision: "accept" | "reject") {
    if (running() || dirty()) return;
    busy = true;
    error = "";
    update();
    try {
      await request(`/api/comments/${encodeURIComponent(id)}/${decision}`, {
        method: "POST",
        body: "{}",
      });
      await refresh();
    } catch (caught) {
      error = message(caught);
    } finally {
      busy = false;
      update();
    }
  }

  async function toggleMicrophone() {
    error = "";
    try {
      if (speech?.active) {
        await speech.stop();
        interim = false;
      } else if (SpeechRecognition) {
        speech?.dispose();
        speechPrefix = input ? `${input.trimEnd()}\n` : "";
        speech = new SpeechInput(
          SpeechRecognition,
          (text, isInterim) => {
            input = speechPrefix + text;
            interim = isInterim;
            update();
          },
          () => {
            if (speech?.error) error = speech.error;
            if (!speech?.active) interim = false;
            update();
          },
        );
        speech.start();
      }
    } catch (caught) {
      error = message(caught);
    }
    update();
  }

  handle.queueTask(() => {
    void connect();
    window.addEventListener(
      "beforeunload",
      (event) => {
        if (dirty() || input.trim()) {
          event.preventDefault();
          event.returnValue = "";
        }
      },
      { signal: handle.signal },
    );
    handle.signal.addEventListener("abort", () => {
      source?.close();
      speech?.dispose();
    });
  });

  return () => {
    const pending = state?.comments.filter((comment) => comment.status === "pending") ?? [];
    const comments = pending.filter(
      (comment) =>
        !comment.path ||
        comment.path === selected ||
        !state?.files.some((file) => file.path === comment.path),
    );
    const operation = state?.operation;
    const working = running();
    const status = working
      ? "文書を整理しています"
      : operation?.status === "failed"
        ? "処理に失敗しました"
        : "入力を待っています";
    return (
      <div class="workspace">
        <header class="topbar">
          <a class="brand" href="/" aria-label="Voice Editor ホーム">
            <span class="brand-symbol" aria-hidden="true">
              v.
            </span>
            Voice Editor
          </a>
          <span class="workspace-name" title={state?.workspace}>
            {state?.workspace ?? "ワークスペースに接続中"}
          </span>
          <span class={`connection ${connected ? "online" : ""}`} role="status">
            {connected ? "接続中" : "再接続待ち"}
          </span>
        </header>
        <main class="main">
          <aside class="sidebar" aria-label="ドキュメント一覧">
            <div class="section-heading">
              <h1>ドキュメント</h1>
              <span>{state?.files.length ?? 0}</span>
            </div>
            <nav>
              {(state?.files ?? []).map((file) => (
                <button
                  type="button"
                  class={`file ${selected === file.path ? "selected" : ""}`}
                  key={file.path}
                  aria-current={selected === file.path ? "page" : undefined}
                  mix={on("click", () => void selectDocument(file.path))}
                >
                  <span class="file-icon" aria-hidden="true">
                    ≡
                  </span>
                  <span>{file.path}</span>
                </button>
              ))}
            </nav>
            {state && state.files.length === 0 && (
              <p class="muted empty-list">
                まだ文書はありません。
                <br />
                下の入力欄から始めましょう。
              </p>
            )}
            <p class="sidebar-note">
              あなたの言葉を、
              <br />
              手元のドキュメントに。
            </p>
          </aside>
          <section class="document-panel" aria-label="文書">
            <div class="document-toolbar">
              <div>
                <span class="eyebrow">DOCUMENT</span>
                <h2>{selected || "ここから、言葉をまとめる"}</h2>
              </div>
              {document && (
                <button
                  type="button"
                  class="button secondary"
                  disabled={!dirty() || working || loading || !connected}
                  mix={on("click", () => void saveDocument())}
                >
                  {busy ? "保存中…" : "文書を保存"}
                </button>
              )}
            </div>
            {externalChange && (
              <div class="notice" role="status">
                <span>ファイルが外部で更新されました。編集中の文章は保持しています。</span>
                <button
                  type="button"
                  class="text-button"
                  disabled={working}
                  mix={on("click", () => {
                    if (window.confirm("編集中の変更を破棄して、保存済みの最新版を開きますか？"))
                      void loadDocument(selected, true);
                  })}
                >
                  最新版を開く
                </button>
              </div>
            )}
            {document ? (
              <>
                <label class="sr-only" for="document-content">
                  文書の内容
                </label>
                <textarea
                  id="document-content"
                  class="document-editor"
                  value={buffer}
                  spellcheck={false}
                  readOnly={working || loading}
                  aria-busy={loading}
                  mix={on("input", (event) => {
                    buffer = event.currentTarget.value;
                    update();
                  })}
                />
                <div class="document-meta">
                  <span>
                    {dirty() ? "未保存の変更があります" : "保存済み"}
                    {loading ? " ・ 読み込み中…" : ""}
                  </span>
                  <span>Markdown</span>
                </div>
              </>
            ) : (
              <div class="welcome">
                <span class="welcome-mark" aria-hidden="true">
                  “
                </span>
                <h2>まだ整っていない言葉から。</h2>
                <p>
                  作りたいもの、気になること、決めたこと。
                  <br />
                  話すか、書いて、登録してください。
                </p>
                <p class="muted">話した内容をもとに、Codex が文書を整理します。</p>
              </div>
            )}
          </section>
          <aside class="comments-panel" aria-label="AI コメント">
            <div class="section-heading">
              <h2>AI コメント</h2>
              <span>{comments.length}</span>
            </div>
            <p class="muted comment-intro">採用した提案だけ、本文に反映します。</p>
            {comments.map((comment) => (
              <article class="comment" key={comment.id}>
                <div class="comment-label">提案・確認</div>
                {comment.path && comment.path !== selected && (
                  <p class="muted">参照先: {comment.path}</p>
                )}
                {comment.quote && <blockquote>{comment.quote}</blockquote>}
                <p>{comment.body}</p>
                {comment.stale && (
                  <p class="stale">
                    参照先が変わっています。内容を再確認して、入力欄から登録してください。
                  </p>
                )}
                <div class="comment-actions">
                  <button
                    type="button"
                    class="button small secondary"
                    disabled={working || dirty() || !connected || comment.stale}
                    mix={on("click", () => void decideComment(comment.id, "accept"))}
                  >
                    採用
                  </button>
                  <button
                    type="button"
                    class="text-button"
                    disabled={working || dirty() || !connected}
                    mix={on("click", () => void decideComment(comment.id, "reject"))}
                  >
                    却下
                  </button>
                </div>
              </article>
            ))}
            {!comments.length && (
              <div class="empty-comments">
                <span aria-hidden="true">◌</span>
                <p>この文書への提案はありません。</p>
              </div>
            )}
          </aside>
          <section class="composer" aria-label="発言を登録">
            <div class="composer-header">
              <label for="input">伝えたいこと</label>
              <span class="muted">
                {speech?.active
                  ? interim
                    ? "文字起こし中…"
                    : "聞いています…"
                  : "音声でも、テキストでも。"}
              </span>
            </div>
            <textarea
              id="input"
              class="input"
              value={input}
              placeholder="どんなゴールにしたい？ 今の考えを、そのまま。"
              readOnly={working || !!speech?.active}
              rows={3}
              mix={on("input", (event) => {
                input = event.currentTarget.value;
                update();
              })}
            />
            <div class="composer-actions">
              <div class="voice-controls">
                <button
                  type="button"
                  class={`button microphone ${speech?.active ? "recording" : ""}`}
                  disabled={!SpeechRecognition || working || !connected}
                  aria-pressed={speech?.active ?? false}
                  mix={on("click", () => void toggleMicrophone())}
                >
                  <svg width="17" height="18" viewBox="0 0 18 20" fill="none" aria-hidden="true">
                    <rect
                      x="6"
                      y="1"
                      width="6"
                      height="11"
                      rx="3"
                      stroke="currentColor"
                      stroke-width="1.5"
                    />
                    <path
                      d="M3 8v2a6 6 0 0 0 12 0V8M9 16v3M6 19h6"
                      stroke="currentColor"
                      stroke-width="1.5"
                      stroke-linecap="round"
                    />
                  </svg>
                  {speech?.active ? "マイクを停止" : "マイク"}
                </button>
                <span class="voice-note">
                  {SpeechRecognition
                    ? "ブラウザの音声認識を使用します"
                    : "このブラウザでは音声入力を利用できません"}
                </span>
              </div>
              <button
                type="button"
                class="button primary"
                disabled={working || (!input.trim() && !speech?.active) || dirty() || !connected}
                mix={on("click", () => void submit())}
              >
                {working ? "整理中…" : "登録"}
                <span aria-hidden="true">↗</span>
              </button>
            </div>
            {dirty() && <p class="composer-hint">登録する前に、編集中の文書を保存してください。</p>}
            {error && (
              <div class="error" role="alert">
                <span>{error}</span>
                {!connected && (
                  <button type="button" class="text-button" mix={on("click", () => void connect())}>
                    再接続
                  </button>
                )}
              </div>
            )}
          </section>
        </main>
        <footer class="statusbar" aria-live="polite">
          <span>
            <span class={`status-dot ${working ? "working" : ""}`} />
            {status}
          </span>
          <span>
            {operation?.message}
            {operation?.commit ? ` ・ commit ${operation.commit.slice(0, 7)}` : ""}
          </span>
        </footer>
      </div>
    );
  };
}
