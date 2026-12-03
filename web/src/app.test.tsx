import { createRoot } from "remix/component";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { App } from "./app";
import type { Document as DocumentFile, State } from "./api";
import type { Recognition } from "./speech";

class FakeEventSource extends EventTarget {
  static latest: FakeEventSource;
  close = vi.fn();
  constructor() {
    super();
    FakeEventSource.latest = this;
  }
}

let root: ReturnType<typeof createRoot>;
let container: HTMLDivElement;
let state: State;
let file: DocumentFile;
let submitStatus: number;
let savedRevision: string | undefined;
let submittedText: string | undefined;

function json(data: unknown, status = 200) {
  return new Response(JSON.stringify(data), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

async function ready(assertion: () => void) {
  await vi.waitFor(() => {
    root.flush();
    assertion();
  });
}

function textarea(id: string): HTMLTextAreaElement {
  return container.querySelector<HTMLTextAreaElement>(`#${id}`)!;
}

function type(id: string, value: string) {
  const target = textarea(id);
  target.value = value;
  target.dispatchEvent(new Event("input", { bubbles: true }));
  root.flush();
}

function button(label: string): HTMLButtonElement {
  return [...container.querySelectorAll("button")].find(
    (item) => item.textContent?.trim() === label,
  )!;
}

function fileButton(path: string): HTMLButtonElement {
  return [...container.querySelectorAll<HTMLButtonElement>("nav button")].find((item) =>
    item.textContent?.endsWith(path),
  )!;
}

beforeEach(async () => {
  state = {
    workspace: "/workspace",
    files: [{ path: "goals.md", revision: "original" }],
    comments: [],
    operation: { status: "idle" },
  };
  file = {
    path: "goals.md",
    revision: "original",
    content: "# 作りたいもの\n人間の意思を整理する。",
  };
  submitStatus = 202;
  savedRevision = undefined;
  submittedText = undefined;
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, options?: RequestInit) => {
      if (url === "/api/state") return json(state);
      if (url.startsWith("/api/document?")) return json(file);
      if (url === "/api/submit") {
        if (typeof options?.body !== "string") throw new Error("Expected a JSON request body");
        submittedText = JSON.parse(options.body).text;
        if (submitStatus !== 202) return json({ error: "Codex に接続できません" }, submitStatus);
        state.operation = { id: "turn-1", status: "running" };
        return json({ operation: state.operation }, 202);
      }
      if (url === "/api/document") {
        if (typeof options?.body !== "string") throw new Error("Expected a JSON request body");
        const body: DocumentFile = JSON.parse(options.body);
        savedRevision = body.revision;
        if (body.revision !== file.revision) return json({ error: "文書が変更されています" }, 409);
        file = { ...body, revision: "saved" };
        state.files = [{ path: file.path, revision: file.revision }];
        return json(file);
      }
      throw new Error(`Unexpected request: ${url}`);
    }),
  );
  container = document.createElement("div");
  document.body.append(container);
  root = createRoot(container);
  root.render(<App />);
  await ready(() => expect(textarea("document-content")?.value).toBe(file.content));
});

afterEach(() => {
  root.dispose();
  container.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("文書エディター", () => {
  it("マイクから登録したときは停止後の最終結果を送る", async () => {
    const native: { current?: Recognition } = {};
    vi.stubGlobal(
      "SpeechRecognition",
      class implements Recognition {
        lang = "";
        continuous = false;
        interimResults = false;
        onresult: Recognition["onresult"] = null;
        onerror: Recognition["onerror"] = null;
        onend: Recognition["onend"] = null;
        start() {}
        stop() {}
        abort() {}
        constructor() {
          native.current = this;
        }
      },
    );
    root.dispose();
    container.replaceChildren();
    root = createRoot(container);
    root.render(<App />);
    await ready(() => expect(button("マイク")?.disabled).toBe(false));
    button("マイク").click();
    root.flush();
    native.current!.onresult?.({ results: [{ 0: { transcript: "途中の結果" }, isFinal: false }] });
    root.flush();
    button("登録↗").click();
    root.flush();
    await Promise.resolve();
    expect(submittedText).toBeUndefined();
    native.current!.onresult?.({ results: [{ 0: { transcript: "最終的な発言" }, isFinal: true }] });
    native.current!.onend?.();
    await ready(() => expect(submittedText).toBe("最終的な発言"));
  });

  it("登録リクエストが失敗しても発言を消さない", async () => {
    submitStatus = 503;
    type("input", "バックエンドは Go がいいかもしれない");
    button("登録↗").click();
    await ready(() => expect(container.textContent).toContain("Codex に接続できません"));
    expect(submittedText).toBe("バックエンドは Go がいいかもしれない");
    expect(textarea("input").value).toBe(submittedText);
  });

  it("登録したターンが成功した後にだけ入力欄をクリアする", async () => {
    type("input", "話していないことを勝手に書かない");
    button("登録↗").click();
    await ready(() => expect(submittedText).toBe("話していないことを勝手に書かない"));
    expect(textarea("input").value).toBe(submittedText);
    state.operation = { id: "turn-1", status: "succeeded", message: "整理しました" };
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() => expect(textarea("input").value).toBe(""));
  });

  it("非同期処理が失敗したら入力を保持し再試行できる", async () => {
    type("input", "元の内容");
    button("登録↗").click();
    await ready(() => expect(submittedText).toBe("元の内容"));
    state.operation = { id: "turn-1", status: "failed", message: "認証が必要です" };
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() => expect(container.textContent).toContain("認証が必要です"));
    expect(textarea("input").value).toBe("元の内容");
    expect(button("登録↗").disabled).toBe(false);
  });

  it("外部更新で編集中の文章を上書きせず、古いリビジョンの保存を強行しない", async () => {
    type("document-content", "保存前の下書き");
    file = { ...file, revision: "external", content: "別のエディターで変更した内容" };
    state.files = [{ path: file.path, revision: file.revision }];
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() => expect(container.textContent).toContain("ファイルが外部で更新されました"));
    expect(textarea("document-content").value).toBe("保存前の下書き");
    button("文書を保存").click();
    await ready(() => expect(savedRevision).toBe("original"));
    await ready(() => expect(container.textContent).toContain("文書が変更されています"));
    expect(textarea("document-content").value).toBe("保存前の下書き");
  });

  it("切り替え先の読み込みが失敗しても、元の文書名と下書きを保ち再試行できる", async () => {
    const nextFile = { path: "requirements.md", revision: "second", content: "# 要件" };
    state.files.push({ path: nextFile.path, revision: nextFile.revision });
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() => expect(fileButton(nextFile.path)).toBeDefined());
    type("document-content", "保存前の下書き");
    vi.stubGlobal(
      "confirm",
      vi.fn(() => true),
    );
    vi.mocked(fetch).mockResolvedValueOnce(json({ error: "文書を読み込めません" }, 404));

    fileButton(nextFile.path).click();
    await ready(() => expect(container.textContent).toContain("文書を読み込めません"));
    expect(container.querySelector(".document-toolbar h2")?.textContent).toBe("goals.md");
    expect(fileButton("goals.md").getAttribute("aria-current")).toBe("page");
    expect(fileButton(nextFile.path).hasAttribute("aria-current")).toBe(false);
    expect(textarea("document-content").value).toBe("保存前の下書き");

    state.workspace = "/workspace-refreshed";
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() =>
      expect(container.querySelector(".workspace-name")?.textContent).toBe(state.workspace),
    );
    expect(container.querySelector(".document-toolbar h2")?.textContent).toBe("goals.md");
    expect(textarea("document-content").value).toBe("保存前の下書き");
    button("文書を保存").click();
    await ready(() => expect(file.content).toBe("保存前の下書き"));
    expect(file.path).toBe("goals.md");
    await ready(() => expect(button("文書を保存").disabled).toBe(true));

    state.files.push({ path: nextFile.path, revision: nextFile.revision });
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() => expect(fileButton(nextFile.path)).toBeDefined());
    vi.mocked(fetch).mockResolvedValueOnce(json(nextFile));
    fileButton(nextFile.path).click();
    await ready(() => expect(textarea("document-content").value).toBe(nextFile.content));
    expect(container.querySelector(".document-toolbar h2")?.textContent).toBe(nextFile.path);
    expect(fileButton(nextFile.path).getAttribute("aria-current")).toBe("page");
  });

  it("未編集の文書はファイル変更通知に追従し、本文の HTML を実行しない", async () => {
    file = { ...file, revision: "new", content: '<img src=x onerror="alert(1)">\n新しい文書' };
    state.files = [{ path: file.path, revision: file.revision }];
    state.comments = [
      {
        id: "1",
        path: file.path,
        quote: "",
        body: "<script>alert(1)</script>",
        status: "pending",
        stale: true,
      },
    ];
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() => expect(textarea("document-content").value).toBe(file.content));
    expect(container.querySelector("img, script")).toBeNull();
    expect(button("採用").disabled).toBe(true);
    expect(button("却下").disabled).toBe(false);
  });

  it("参照先のファイルがなくなったコメントも確認・却下できる", async () => {
    state.comments = [
      {
        id: "orphan",
        path: "removed.md",
        quote: "元の文章",
        body: "確認したい内容",
        status: "pending",
        stale: true,
      },
    ];
    FakeEventSource.latest.dispatchEvent(new Event("state"));
    await ready(() => expect(container.textContent).toContain("参照先: removed.md"));
    expect(button("採用").disabled).toBe(true);
    expect(button("却下").disabled).toBe(false);
  });
});
