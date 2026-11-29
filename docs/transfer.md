# 新規ファイル転送

エージェントは既定で走査だけを提供する。転送を許可するには、SSH で起動するエージェントの実行環境で `IRISYNC_AGENT_TRANSFER_CONFIG` に JSON 設定のパスを指定する。設定は SSH の転送要求から独立させ、同期対象の編集者が変更できない場所に置く。

```json
[
  {
    "pair": "documents",
    "root": "/srv/irisync/documents",
    "directions": ["local-to-remote", "remote-to-local"],
    "ledger": "/var/lib/irisync/documents-transfers"
  }
]
```

`pair` と `root` はコントローラー側のペア ID とリモートルートに一致させる。台帳のディレクトリは事前に作成し、すべての同期ルートの外に置いて、同期対象の編集者から保護する。コントローラー側の `syncplan.Executor` に渡すローカル台帳も同期ルートの外に置く。

受信先は Linux のローカル ext4 または Windows のローカル NTFS を使用する。Windows でも Irisync の起動に管理者権限は不要。同期を受信するユーザーには対象のファイルとディレクトリに対する読み取り・書き込み・作成・削除、および台帳への読み書きが必要。Irisync は変更したファイルと親ディレクトリを個別に同期する。転送中に同期ルートと祖先を移動したり、マウントや再解析ポイントを変更したりしない。転送で使う `.irisync-transfer-` の名前を運用上予約し、試行中と復旧前に外部から変更しない。

同期判定で新規コピーが選ばれた場合、コントローラーはキューを取得した後で `Executor.Execute` を呼ぶ。結果が確認待ちの場合は試行 ID を使って `Executor.Recover` を呼ぶ。復旧は台帳と保存済みの実体を照合する。既存先へのコピーは保留し、監視による実行と起動時の復旧呼び出しは後続 Issue で扱う。

ネイティブの反映試験を必須にする場合は、対応ファイルシステムと権限を用意して `IRISYNC_REQUIRE_NATIVE_TRANSFER_TEST=1` を設定し、`go test ./...` を実行する。

Windows の非昇格の試験では通常起動の PowerShell を使い、`IRISYNC_REQUIRE_UNELEVATED_NTFS=1` も設定する。一時フォルダーはローカル NTFS に置く。

## 単一ペアを一回同期する

コントローラーから、次のように明示的に実行する。

```text
controller sync-once --config settings.yaml --pair documents --ledger /var/lib/irisync/local-transfers
```

既存先の置換や削除も行う場合は、受信側の同期ルート直下に `.sync-conflicts` を事前に作成する。他の同期データを編集する利用者やプロセスが管理領域を編集できないようにアクセス権を設定する。管理領域の通常ファイル `identity` に運用者が決めた識別文字列を記入する。この文字列は認証情報ではなく、登録済みの退避領域を識別するために使う。

- コントローラーが受信する場合は `--backup-token <識別文字列>` を渡す。
- エージェントが受信する場合は、転送設定の該当ペアに `"backup": {"token": "<識別文字列>"}` を追加する。
- Linux の場合は `.sync-conflicts/writer.lock` を事前に作成し、対象ファイルを書き換え、削除、移動するすべての処理が、同じロックファイルに対する `flock` の排他ロックを変更前から変更完了まで保持するようにする。ロックファイルの実体を置き換えない。設定にはコントローラーの `--cooperative-writers` またはエージェントの `backup.cooperative: true` を指定する。
- Windows の場合は、退避領域の読み書きと、置換・削除するファイルへの通常のアクセス権を与える。書き込み共有や削除共有を必要とするハンドルが開いたままの場合は、置換・削除を保留する。

退避は試行ごとの `.sync-conflicts/.irisync-transfer-<試行 ID>.backup` に格納し、自動では削除しない。退避先の容量やアクセス権に問題がある場合は既存内容を保持する。`recover=<試行 ID>` が表示された場合は同じ設定・ペア・台帳を使い、`--recover <試行 ID>` を追加して結果を照合する。

## ペアの継続監視

`sync-watch` は `sync-once` と同じ台帳・退避設定で起動する。両側で監視を開始し、初回走査後は変更のあったパスを再観測する。コントローラーとエージェントには実体ルート検査に対応した版を使う。`--pair` を繰り返すと、選んだペアを同じプロセスで監視する。同一ホスト上のルートの一致と親子関係を開始時に検査する。

```text
controller sync-watch --config settings.yaml --pair documents --pair photos --ledger /var/lib/irisync/local-transfers
```

既定では、あるファイルの初回変更から60秒以上経過し、かつ最後の変更から5秒間更新がないと処理を開始できる。更新が継続しても初回変更から120秒で処理可能になり、実行枠が空き次第処理する。通知を取りこぼした場合に備え、既定30分ごとに双方を走査する。走査で初めて見つかった変更の待機は発見時刻から数える。

通知があふれた場合は、そのペアの反映を止めて監視を登録し直す。SSH 切断時は当該ペアだけが再接続し、待機は `sync.retry_interval` から上限まで延びる。どちらの場合も同じルートで双方の走査を完了してから処理を再開する。ルートが置き換わった場合や復旧時に走査の完全性を確認できない場合は、該当ペアの停止理由を表示する。

全体走査やファイル反映を同時に行うペアを `performance.max_concurrent_pairs`（既定5）、各ペアのファイル処理を `performance.max_transfers_per_pair`（既定2）で制限する。再試行には `sync.retry_interval`（既定5秒）を使う。再開時に既存の台帳から未確定の試行を再検証する。結果を確定できない試行は手動復旧の対象として保持する。

明示的なペア指定に代えて `--startup` を渡すと、各ペアの `startup` の設定を使う。 `restore` は SQLite に保存した希望状態を復元し、履歴がなければ停止する。

```text
controller sync-watch --config settings.yaml --startup --control-stdin --ledger /var/lib/irisync/local-transfers
```

`--control-stdin` を付けると、標準入力から次のような JSON を1行ずつ送れる。各応答は標準出力、同期の進捗は標準エラーに出る。`accepted` は要求の受理を表し、`actual_state` で停止の完了を確認できる。

```jsonl
{"action":"start","pair":"documents"}
{"action":"status"}
{"action":"reload"}
{"action":"stop","pair":"documents"}
{"action":"stop-now","pair":"photos"}
```

通常停止は開始済みの処理の完了を待つ。即時停止は実行中の処理を中断し、結果が不明な試行を次回の検証に残す。停止したペアは同じプロセスで再開できる。

`reload` は起動時に指定した設定ファイルを再読込する。変更後の候補を検証してから反映し、失敗した場合は直前の設定で同期を続ける。待機時間、並列上限、サイズ上限などは稼働中に変更できる。ルート、SSH、除外規則が変わる場合は対象ペアだけを通常停止し、両側を走査してから再開する。`--startup` で起動した場合はペアの追加・削除も反映する。

同じペア ID のルート実体を変更すると、以前の同期基準・キュー・履歴は旧世代として SQLite に保存され、新しいルートで初期同期を始める。旧ルートに未確定の転送や後片付け待ちがある場合は、その照合が終わるまでルート変更を拒否する。

## 履歴とメトリクス

通常イベントは既定で30日間保存する。YAML の `history.retention_days` で日数を変更でき、0 は期限なしを指定する。衝突や退避の監査記録、退避ファイル、転送の復旧情報、累計メトリクスは保持する。

```text
controller history --state-db settings.yaml.state.sqlite3 --pair documents --limit 50
controller metrics --state-db settings.yaml.state.sqlite3 --pair documents
controller conflicts --state-db settings.yaml.state.sqlite3 --pair documents
```

監視中は `--control-stdin` から `{"action":"history","pair":"documents","limit":50}` を送れる。`metrics` と `conflicts` も同じ形式で指定する。履歴は新しい順に返り、次のページは前ページ末尾の ID を `--before` または JSON の `before` に指定する。ペアの旧世代には `archived_generation` が付く。

転送量は確定したファイル内容のサイズを方向別に集計する。再接続後に転送結果を確定した場合も一度だけ加算する。同期待ち件数と初期進捗は現在のキューと進捗を反映する。除外の値は走査で観測した延べ件数なので、同じパスを繰り返し走査すると増える。

## HTTP API

```text
controller serve --config settings.yaml --ledger /var/lib/irisync/local-transfers
```

既定では `127.0.0.1:8080` で待ち受ける。外部から接続できるアドレスを `server.http.listen` に指定する場合は、`--tls-cert`、`--tls-key`、`--http-token-file` を指定する。トークンファイルには32文字以上の空白を含まないトークンを1行で保存し、REST と SSE の両方で `Authorization: Bearer` ヘッダーを使う。

- `GET /api/v1/status` と `GET /api/v1/pairs/{id}` で希望状態、実行状態、接続状態、進捗を確認できる。
- `POST /api/v1/pairs/{id}/start`、`/stop`、`/sync` は `202` と操作の照会先を返す。`/stop` に `{"immediate":true}` を渡すと即時停止する。手動同期は既存の同期スケジューラーに全体走査を要求する。
- `GET /api/v1/config` で運用設定を確認し、`POST /api/v1/config/reload` で YAML を再読込する。`PUT /api/v1/pairs/{id}/startup` は `{"mode":"restore"}` などで次回起動の方針を更新し、`{"mode":null}` で YAML の指定へ戻す。
- `GET /api/v1/stream` は SSE の `snapshot` イベントを返す。接続し直すと、その時点の状態と操作を取得できる。

### 履歴・メトリクス・競合の参照

- `GET /api/v1/events` は通常イベントを返す。`pair` で絞り込み、`kind=operation` で HTTP 操作の結果を取得できる。`GET /api/v1/metrics` も `pair` で絞り込める。`archived_generation` は旧ルート世代を示す。
- `GET /api/v1/pairs/{id}/files` は同期基準とキューを相対パス順で返す。`GET /api/v1/pairs/{id}/files/history` はファイル履歴を返し、URL エンコードした相対パスを `path` で指定できる。
- `GET /api/v1/conflicts` と `GET /api/v1/pairs/{id}/conflicts` で一覧を取得する。監査 ID は一覧の `operation_id` を使い、`GET /api/v1/conflicts/{id}` で詳細、`GET /api/v1/conflicts/{id}/diff` で記録時点の差分を取得する。`PUT /api/v1/conflicts/{id}/review` は確認状態を保存する。
- ページの上限は `limit` で指定できる。既定は100件、最大500件。応答の `next_before` は次回の `before`、`next_after` は次回の `after` に指定する。

差分は UTF-8（BOM ありを含む）と BOM 付き UTF-16 を対象に、片側256 KiB・1万行、出力64 KiBまで保存する。対応外の形式、上限超過、導入前の監査などでは差分を表示できない理由を返す。競合の確認と通常イベントの保存期間は、退避ファイルに影響しない。

`sync-once` と `sync-watch` はペアの `exclude` を共通に使う。パターンはルートからの相対パスに対し、大文字・小文字を区別して照合する。`*.tmp` はルート直下、`**/*.tmp` はすべての階層が対象。除外ディレクトリの子も除外され、既存の基準を削除扱いにしない。内部退避・転送用の名前、シンボリックリンク、ジャンクションは常に同期対象外となる。
