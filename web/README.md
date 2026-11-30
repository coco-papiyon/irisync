# 同期ダッシュボード

配布用コントローラーは、リポジトリのルートで次のようにビルドします。フロントエンドのビルドには Node.js 20.19 以降の対応バージョンと npm が必要です。

~~~sh
npm --prefix web ci
npm --prefix web run build
go build -tags dashboard -o controller ./cmd/controller
go build -o agent ./cmd/agent
~~~

Windows では出力ファイルを `controller.exe` と `agent.exe` にします。Agent はリモートの OS に対応した別バイナリとして配置します。Controller 側に台帳ディレクトリを作成し、`controller serve --config <設定ファイル> --ledger <台帳ディレクトリ>` を実行します。設定の `server.http.listen` に対応する URL の `/` を開きます。例えば既定の待受先なら `http://127.0.0.1:8080/` です。`--http-token-file` を指定した構成では、画面でトークンを入力します。配布先では Controller と Agent の実行に Node.js は不要です。

ヘッダー下のナビゲーションから履歴、メトリクス、競合、設定を開けます。起動方針は次回の起動から適用されます。除外やサイズ上限などを変更する場合は [設定リファレンス](../docs/configuration.md) に従って Controller の YAML を編集し、設定画面から再読込します。

開発時はコントローラーを起動してから `npm --prefix web run dev` を実行します。Vite は API 要求を `http://127.0.0.1:8080` に転送します。別の待受先を使う場合は環境変数 `IRISYNC_DEV_API` を指定してください。

検証には `npm --prefix web run typecheck` と `npm --prefix web test` を使います。初回は `cd web` で移動して `npx playwright install chromium` を実行するか、環境変数 `IRISYNC_TEST_BROWSER` に Chromium 系ブラウザーの実行ファイルを指定します。Go の標準テストは Node.js なしで実行でき、ダッシュボードを同梱した API の検証はフロントエンドのビルド後に `go test -tags dashboard ./internal/httpapi` で実行できます。
