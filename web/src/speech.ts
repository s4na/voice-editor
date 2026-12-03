// SpeechRecognition is not included in the standard TypeScript DOM declarations.
export interface RecognitionResult {
  isFinal: boolean;
  [index: number]: { transcript: string };
}

export interface Recognition {
  lang: string;
  continuous: boolean;
  interimResults: boolean;
  onresult: ((event: { results: ArrayLike<RecognitionResult> }) => void) | null;
  onerror: ((event: { error: string }) => void) | null;
  onend: (() => void) | null;
  start(): void;
  stop(): void;
  abort(): void;
}

export type RecognitionConstructor = new () => Recognition;

export function recognitionConstructor(): RecognitionConstructor | undefined {
  const browser = window as unknown as {
    SpeechRecognition?: RecognitionConstructor;
    webkitSpeechRecognition?: RecognitionConstructor;
  };
  return browser.SpeechRecognition ?? browser.webkitSpeechRecognition;
}

const errorMessages: Record<string, string> = {
  "not-allowed": "マイクの利用を許可してください。入力済みの文章はそのまま残っています。",
  "audio-capture": "マイクを利用できません。接続とブラウザの設定を確認してください。",
  network: "音声認識サービスに接続できません。文章を確認してから登録してください。",
  "no-speech": "音声を認識できませんでした。もう一度話すか、文字で入力してください。",
};

export class SpeechInput {
  private recognition: Recognition;
  private completion: Promise<void> = Promise.resolve();
  private resolveCompletion?: () => void;
  private rejectCompletion?: (error: Error) => void;
  private stopping = false;
  private timeout?: ReturnType<typeof setTimeout>;
  active = false;
  error = "";

  constructor(
    Constructor: RecognitionConstructor,
    private onText: (text: string, interim: boolean) => void,
    private onState: () => void,
  ) {
    this.recognition = new Constructor();
    this.recognition.lang = "ja-JP";
    this.recognition.continuous = true;
    this.recognition.interimResults = true;
    this.recognition.onresult = ({ results }) => {
      let text = "";
      let interim = false;
      for (const result of Array.from(results)) {
        text += result[0]?.transcript ?? "";
        if (!result.isFinal) interim = true;
      }
      this.onText(text, interim);
    };
    this.recognition.onerror = ({ error }) => {
      if (error !== "aborted") {
        this.error = errorMessages[error] ?? `音声認識に失敗しました (${error})`;
      }
      this.onState();
    };
    this.recognition.onend = () => this.finish();
  }

  start(): void {
    if (this.active) return;
    this.error = "";
    this.stopping = false;
    this.recognition.start();
    this.active = true;
    this.completion = new Promise<void>((resolve, reject) => {
      this.resolveCompletion = resolve;
      this.rejectCompletion = reject;
    });
    // A recognition error can happen before the user asks to stop.
    void this.completion.catch(() => {});
    this.onState();
  }

  async stop(): Promise<void> {
    if (!this.active) {
      if (this.error) throw new Error(this.error);
      return;
    }
    if (!this.stopping) {
      this.stopping = true;
      this.timeout = setTimeout(() => {
        this.error = "音声認識の終了を確認できませんでした。文章を確認してから登録してください。";
        this.recognition.abort();
        this.finish();
      }, 10_000);
      this.recognition.stop();
    }
    // onresult may still arrive after stop(). Wait for onend before registering.
    await this.completion;
  }

  dispose(): void {
    clearTimeout(this.timeout);
    this.recognition.onresult = null;
    this.recognition.onerror = null;
    this.recognition.onend = null;
    this.recognition.abort();
    this.active = false;
    this.resolveCompletion?.();
  }

  private finish(): void {
    clearTimeout(this.timeout);
    this.active = false;
    if (this.error) this.rejectCompletion?.(new Error(this.error));
    else this.resolveCompletion?.();
    this.onState();
  }
}
