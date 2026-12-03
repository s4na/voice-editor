# voice-editor

音声・テキストで人間の意思を入力し、AIが意味を変えずにローカルのドキュメント群へ整理するエディター。

チャットではなく、現在の目的・要件・制約を表すファイルを中心に据える。AIの提案は本文と分離し、人間が採用するまで正式な仕様に反映しない。

- [要望](request.md) — ユーザーが示した要望の一覧
- [設計書](docs/design.md) — ゴール、UI、構成図、処理フロー、実装候補、未決定事項

## 初期実装

CLI からコンテナとブラウザを起動し、音声・テキストの登録、Markdown の直接編集、AI コメントの採用・却下、ファイル変更の表示、ローカル Git コミットまでを実装しています。

フロントエンドは **Remix 3.3.0 の `remix/component`** と TypeScript / plain CSS、開発ツールは **Vite+ 1.8.0**。Vite+ 経由で Vite / Rolldown / Oxc、Oxlint / Oxfmt、Vitest を使用します。Go サーバーへ静的 UI を埋め込むため、実行用コンテナに Node.js は入りません。

## 起動する

初回はこのリポジトリで CLI とコンテナイメージをビルドします。Go 1.26 以上、Node.js 24 以上、pnpm 11.25.0、および起動済みの Apple Container または Docker が必要です。Apple Container は Apple Silicon / macOS 26 以降を対象にします。

```sh
npm install --global pnpm@11.25.0
pnpm --dir web install --frozen-lockfile
pnpm --dir web build
go build -o bin/voice-editor ./cmd/voice-editor

# Apple Container
container system start
container build --tag voice-editor:dev .

# Docker を使う場合は、上の image build の代わりに実行
# docker build --tag voice-editor:dev .
```

`bin/voice-editor` を PATH 上へ置くか、絶対パスで実行します。イメージは選択したランタイム側でビルドしてください。

```sh
export OPENAI_API_KEY='利用する API キー'
cd /path/to/documents
/path/to/voice-editor/bin/voice-editor
```

macOS では `container` コマンドがあれば Apple Container、それ以外は Docker を選びます。ランタイム、ポート、自動ブラウザ起動は指定できます。

```sh
voice-editor --runtime docker --port 3101 /path/to/documents
voice-editor --no-open /path/to/documents
```

既定の URL は `http://127.0.0.1:3100`。CLI が表示するトークン付き URL から開くとセッションが確立します。Ctrl+C でコンテナを停止しても、文書とコミットはホストに残ります。

### 認証と音声

コンテナ起動では `OPENAI_API_KEY` を使用します。Go から App Server の `account/login/start` に標準入力で渡し、認証状態はコンテナ内の一時領域に置きます。ホストの Codex ログイン情報はマウントしません。ChatGPT アカウントのサインイン UI は実装していません。ホストで `serve` を直接起動する開発用途では、キーを省略して既存の Codex 認証を利用できます。

コンテナの Codex 保存先は `/tmp/voice-editor-codex` です。サーバー起動時に実行ユーザー専用のディレクトリを作成するため、ホストの UID で動かす場合も利用できます。開発用途で `CODEX_HOME` を指定する場合は絶対パスを使用してください。既存ディレクトリの内容・権限は変更しません。

モデル利用には接続先の認証・利用枠が必要です。文書と入力は Codex のモデルサービスへ送信されます。

音声にはブラウザの `SpeechRecognition` / `webkitSpeechRecognition` を使用します。日本語で文字起こしし、「登録」前に修正できます。録音中に登録した場合は、停止後の最終結果を待って送信します。非対応ブラウザではテキスト入力を利用できます。認識の提供元・送信先・対応状況はブラウザに依存し、アプリは録音データを保存・コミットしません。

Codex App Server には実験的なリアルタイム音声 API や音声入力型があります。この実装は文字起こしを確認してから、確定テキストで通常の編集ターンを開始します。

## 文書と提案の扱い

対象は `.md` / `.markdown`。隠しディレクトリ、`node_modules`、`vendor`、`dist`、シンボリックリンクは対象外です。1 文書は 1 MiB、1 ディレクトリは 2,000 文書まで。AI コメントは `.voice-editor/comments.json` に保存します。

```mermaid
flowchart TD
    Input["音声・テキストを確認して登録"] --> Stage["文書の一時コピーを作成"]
    Stage --> Codex["Codex App Server が Markdown を整理"]
    Codex --> Check["出力の種類と元の revision を確認"]
    Check -->|"競合なし"| Files["文書を反映・提案を別保存"]
    Check -->|"競合・失敗"| Keep["正本を保持しエラー表示"]
    Files --> Git["対象差分をローカルコミット"]
    Files --> UI["SSE で画面を再読込"]
```

登録ごとに新しい一時作業領域・Codex プロセス・スレッドを使います。現在の Markdown と確定入力を編集の根拠にし、意味・確実性の変更や未発言の要件追加をプロンプトで禁止します。提案は構造化した返答として受け取り、Go が本文とは別に保存します。意味の保存を機械的に保証するものではないため、更新された本文を画面で確認してください。

Codex は文書の一時コピーを編集します。ファイル種別と変更前の revision を確認して正本へ反映し、同じ文書が外部で更新されていれば競合として止めます。複数ファイルの反映はファイル単位の置換です。OS の書き込みエラーなどで途中まで反映された場合はエラーを表示し、ディレクトリ全体を巻き戻す処理は行いません。

提案の採用は新たな人間の入力として Codex に渡し、反映できた後に採用済みにします。却下は本文を変更しません。引用が消えた提案は古い参照として表示し、採用を止めます。編集欄の未保存内容は、SSE による外部更新で上書きしません。

### Git

- 作業ディレクトリ直下に独立した `.git` ディレクトリがある場合に自動コミットします。Git の初期化、push、リベース、履歴削除は行いません。worktree の `.git` ファイルや親ディレクトリのリポジトリは対象外です。
- 開始時に既存変更がある場合、操作中に HEAD / index が変わった場合、対象外の変更を検出した場合は、文書を保存して自動コミットを見送ります。未追跡のコミット候補が Git の除外設定に一致する場合も見送り、ignored 文書を勝手に追跡しません。
- Go が確定した内容を専用の Git index へ書き込みます。ユーザーの index をロックし、HEAD を比較して更新するため、別のステージ内容を取り込みません。
- Git フック、clean / process filter、コミット署名は実行しません。これらが必要なリポジトリでは通常の Git 操作で履歴を確認してください。
- 名義はホストの `GIT_AUTHOR_*` / `GIT_COMMITTER_*` または `git config user.name/user.email` を継承します。名義未設定などでコミットが失敗しても、保存した文書は残ります。

### コンテナと接続範囲

ホストから共有するのは、指定ディレクトリを `/workspace` にマウントする 1 件だけです。ホーム、SSH エージェント、管理ソケットは共有しません。Web ポートは loopback のみに公開し、ファイル API はセッション・Host・Origin を検証します。本文とコメントはテキストとして描画します。

Codex の `workspace-write` サンドボックスは一時作業領域への書き込みだけを許可し、追加承認を拒否します。サンドボックス内のコマンドにはネットワークを許可しません。モデルとの通信は App Server が行います。

Docker では内側の bubblewrap が名前空間を作れるよう、`seccomp=unconfined` と `apparmor=unconfined` を指定します。外側は非 root・`--cap-drop ALL`・限定マウントを維持します。内側サンドボックスが起動できない環境では編集を失敗とし、制限なしの実行へ切り替えません。

## 開発と検証

```sh
pnpm --dir web check
pnpm --dir web test
pnpm --dir web build
go test -race ./...
go vet ./...
go build ./...
```

Go のビルドには `web/dist` が必要です。先に `pnpm --dir web build` を実行してください。ビルド成果物と `node_modules` はコミットしません。

ホストでサーバーを起動する場合:

```sh
go run ./cmd/voice-editor serve --workspace /path/to/documents
```

ホットリロードする場合は Go にブラウザ側の origin を指定し、別ターミナルで Vite+ を起動します。Go に表示された URL の `#token=...` を含めて開きます。

```sh
go run ./cmd/voice-editor serve --workspace /path/to/documents \
  --listen 127.0.0.1:8787 --origin http://127.0.0.1:5173
pnpm --dir web dev --host 127.0.0.1
```

GitHub Actions は PR と main への push で次を実行します。PR の作成・更新時に検証し、main への反映後も検証します。同じ PR または main の古い実行はキャンセルし、PR と push の重複起動を避けます。

- Vite+ の format / lint / 型検査、Vitest、UI ビルド
- Go の format、race test、vet、ビルド、macOS arm64 クロスビルド
- コンテナのビルド、静的 UI、セッション認証、文書保存、終了後の永続性
- API キーなしの Codex native sandbox 起動と、許可外パスへの書き込み拒否

Ubuntu の CI では、[unprivileged user namespace の制限](https://documentation.ubuntu.com/release-notes/24.04/#unprivileged-user-namespace-restrictions)に合わせて、検証用コンテナだけが使用する AppArmor プロファイルをロードします。`VOICE_EDITOR_CI_APPARMOR_PROFILE` で smoke test に指定し、bubblewrap の user namespace 作成を許可します。コンテナの非 root・capability 全削除と、Codex 内側のファイル・ネットワーク制限を維持して検証します。

Docker の検証は `bash scripts/container-smoke.sh voice-editor:dev` でも実行できます。実モデルの編集、macOS / Apple Container の起動、実際のマイク認識は認証済みの実機で確認する必要があります。自動テストでは App Server の代替プロセスで RPC と異常系を検証します。

## 技術資料

- [Remix component](https://docs.remix.run/api/component/)
- [Vite+ Check](https://viteplus.dev/guide/check)
- [Codex App Server](https://developers.openai.com/codex/app-server)
- [Codex Linux sandbox](https://github.com/openai/codex/blob/main/codex-rs/linux-sandbox/README.md)
- [Apple Container command reference](https://github.com/apple/container/blob/main/docs/command-reference.md)
- [Docker run reference](https://docs.docker.com/reference/cli/docker/container/run/)
