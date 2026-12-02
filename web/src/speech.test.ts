import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { SpeechInput } from "./speech";
import type { Recognition, RecognitionResult } from "./speech";

export class FakeRecognition implements Recognition {
  static latest: FakeRecognition;
  lang = "";
  continuous = false;
  interimResults = false;
  onresult: ((event: { results: ArrayLike<RecognitionResult> }) => void) | null = null;
  onerror: ((event: { error: string }) => void) | null = null;
  onend: (() => void) | null = null;
  stop = vi.fn();
  abort = vi.fn();
  start = vi.fn();

  constructor() {
    FakeRecognition.latest = this;
  }

  result(text: string, final = true) {
    this.onresult?.({ results: [{ 0: { transcript: text }, isFinal: final }] });
  }
}

afterEach(() => vi.useRealTimers());

describe("音声入力", () => {
  it("停止後に届く最終文字起こしを待ってから完了する", async () => {
    const onText = vi.fn();
    const input = new SpeechInput(FakeRecognition, onText, () => {});
    input.start();
    const native = FakeRecognition.latest;
    native.result("途中のことば", false);
    let finished = false;
    const stop = input.stop().then(() => {
      finished = true;
    });
    await Promise.resolve();
    expect(finished).toBe(false);
    native.result("確定した言葉");
    native.onend?.();
    await stop;
    expect(onText).toHaveBeenLastCalledWith("確定した言葉", false);
    expect(native.stop).toHaveBeenCalledTimes(1);
    expect(input.active).toBe(false);
    input.dispose();
  });

  it("認識エラー時は登録へ進まず、認識できたテキストを保持する", async () => {
    const onText = vi.fn();
    const input = new SpeechInput(FakeRecognition, onText, () => {});
    input.start();
    FakeRecognition.latest.result("入力済みの内容", false);
    const stopped = input.stop();
    const rejected = expect(stopped).rejects.toThrow("音声認識サービスに接続できません");
    FakeRecognition.latest.onerror?.({ error: "network" });
    FakeRecognition.latest.onend?.();
    await rejected;
    expect(onText).toHaveBeenLastCalledWith("入力済みの内容", true);
    input.dispose();
  });

  it("終了通知が来ない場合はタイムアウトしてマイクを解放する", async () => {
    vi.useFakeTimers();
    const input = new SpeechInput(
      FakeRecognition,
      () => {},
      () => {},
    );
    input.start();
    const rejected = expect(input.stop()).rejects.toThrow("終了を確認できません");
    await vi.advanceTimersByTimeAsync(10_000);
    await rejected;
    expect(FakeRecognition.latest.abort).toHaveBeenCalledOnce();
    expect(input.active).toBe(false);
    input.dispose();
  });
});
