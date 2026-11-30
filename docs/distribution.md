# Windows・Linux への導入と更新

## 配布物を取得する

GitHub Actions の **Irisync Distribution** を実行し、同じ実行から `irisync-windows-amd64` または `irisync-linux-amd64` の成果物を取得します。Controller と Agent はそれぞれ実行するホストの OS に合う ZIP から取り出します。各 ZIP の `VERSION` にビルド元のコミットと対象 OS が記録されています。動作環境の例は Windows のローカル NTFS と Linux のローカル ext4 です。実行先に Go、Node.js、npm は不要です。

成果物に含まれる ZIP の SHA-256 を同梱の `.zip.sha256` と照合します。

~~~powershell
(Get-FileHash -Algorithm SHA256 .\irisync-windows-amd64.zip).Hash.ToLowerInvariant()
Get-Content .\irisync-windows-amd64.zip.sha256
Expand-Archive .\irisync-windows-amd64.zip -DestinationPath .\irisync
~~~

~~~sh
sha256sum -c irisync-linux-amd64.zip.sha256
unzip irisync-linux-amd64.zip -d irisync
chmod +x irisync/irisync-controller irisync/irisync-agent
~~~

ソースから配布物を作る場合は、Go と Node.js を用意し、クリーンな Git worktree で次を実行します。PowerShell 7 を使います。

~~~powershell
./scripts/build-distribution.ps1 -TargetOS windows
./scripts/build-distribution.ps1 -TargetOS linux
~~~

## Agent を準備する

1. Agent ホストに OpenSSH サーバーと専用の通常ユーザーを用意します。Irisync の実行に管理者権限は不要です。OpenSSH サーバーの導入・サービス設定に必要な権限は OS の手順に従います。
2. 実行ユーザーが非対話 SSH セッションで `irisync-agent` を起動できるよう、保護された実行ディレクトリを PATH に追加します。Windows のファイル名は `irisync-agent.exe` です。固定コマンドを使う運用では、当該 SSH ユーザーまたは専用鍵の起動先を配布物の `irisync-agent --stdio` に設定します。起動環境やラッパーから標準出力に案内を出さないようにします。
3. 対象 OS の [転送ポリシー例](examples/) を環境に合わせて編集し、Agent の非対話実行環境で `IRISYNC_AGENT_TRANSFER_CONFIG` に絶対パスを設定します。ポリシーと台帳は同期ルート外に置き、同期編集者が変更できないようにします。
4. 両方の同期ルートに保護した `.sync-conflicts` と `identity` を用意します。ポリシーの退避識別文字列と一致させます。Linux 側では `writer.lock` を準備し、すべての書き込み処理に同じ `flock` を使います。必要な権限と予約名は [転送の手順](transfer.md) を参照してください。

## Controller を起動する

1. Controller の通常ユーザーが使う OpenSSH 設定に Agent の接続先エイリアスを登録します。鍵のパスと SSH ユーザーは実環境の値を使い、サーバーのホスト鍵を別経路で照合してから `known_hosts` に登録します。
2. [設定例](examples/) をコピーし、ペア ID と Agent のルートをポリシーに合わせます。Windows の Agent ルートは、パス区切りや大文字・小文字を含め、Controller とポリシーで同じ表記を使います。Controller の同期ルートと、その外にある台帳ディレクトリを作成します。[設定リファレンス](configuration.md) を参照してください。
3. `irisync-controller scan-remote --config settings.yaml --pair documents` で SSH 経由の走査を確認してから Controller を起動します。Linux の受信ルートを使う場合は `--cooperative-writers` を指定します。Windows では実行ファイル名を `irisync-controller.exe` にします。

~~~sh
irisync-controller serve --config settings.yaml --ledger /var/lib/irisync/controller-transfers --backup-token documents-backup --cooperative-writers
~~~

4. `http://127.0.0.1:8080/` を開き、ペアを開始します。最初は検証用ファイルを使い、逆方向も確認してから運用を開始します。外部 HTTP 待受は TLS と Bearer 認証の両方を構成します。

## 更新と復旧

1. 対象ペアを通常停止し、画面または API で停止を確認します。確認待ちの転送を解消してから Controller を終了します。
2. 旧バイナリ、同じ停止時点の設定・SQLite・台帳と、必要な退避ファイルを保全します。SQLite のバックアップは Controller を停止してから取得します。退避領域は同期結果の証拠として保持します。
3. 同一コミットの新しいバイナリへ切り替え、まず Agent の SSH 起動と走査を確認します。Controller 起動後、監視・キュー・履歴・競合を確認してから運用を再開します。
4. 更新後に状態が変更された場合、旧版に戻すときはバイナリとそれに対応する状態をそろえます。同期ルートに更新後の変更がある場合はデータを保全したうえで未確定試行を確認します。退避した内容の照合には競合監査 ID と試行 ID を使います。
