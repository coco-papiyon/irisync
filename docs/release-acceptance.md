# 初回配布の受入試験

## OpenSSH の4組み合わせ

Windows → Windows、Windows → Linux、Linux → Windows、Linux → Linux の順に、[配布物の導入手順](distribution.md) で構成した Controller と Agent を使用します。各回で OS、ファイルシステム、通常ユーザーでの起動、ZIP の SHA-256、実測した mtime 許容差、試験結果を記録します。試験フォルダー、台帳、鍵は実データと分離します。

両方の試験ルートを操作できる環境では、リポジトリの `scripts/acceptance-matrix.py` が初回コピー、両方向の更新・置換・削除、競合退避、通常・即時停止、SSH 切断後の再走査と収束を確認します。Controller の HTTP は試験専用のループバック、ペア ID は `acceptance`、初期状態は停止、競合優先側はローカルに設定します。ルートには準備済みの `.sync-conflicts` だけを置き、毎回新しい台帳を使います。Agent は配布したバイナリで起動します。

切断試験用に Controller の SSH エイリアスを試験用リレーのポートへ向けます。SSH のホスト鍵はリレーの向こう側の Agent ホストの鍵を事前登録します。実際の sshd には手を加えず、試験用リレーだけが接続を中断します。Linux の試験ルートはドライバーからも ext4 上の実体にアクセスし、`--local-flock` または `--remote-flock` を指定します。mtime は各ルートで `utime`／`stat` により精度を測定し、観測差とファイルシステムの精度をもとに `--mtime-tolerance-ns` を指定します。

~~~sh
python3 scripts/acceptance-matrix.py \
  --url http://127.0.0.1:18080 --relay-port 14022 \
  --ssh-host 127.0.0.1 --ssh-port 15022 \
  --local-root /tmp/irisync-test/controller-root --local-flock \
  --remote-root /tmp/irisync-test/agent-root --remote-flock \
  --mtime-tolerance-ns 1000
~~~

同じホストから両方の実ルートを安全に操作できない場合は、書き込み・ハッシュ・時刻・退避を各ホスト上で確認します。接続中断中に両側で変更し、再接続と反映を API または同梱画面で確認します。同梱画面を閉じた後も同期を継続できることを確認します。

## 異常系と既存試験の対応

| 基本設計の項目 | 検証 |
| --- | --- |
| 初回コピー、片側更新、競合、削除 | 4組み合わせの実 OpenSSH 試験と `TestExecuteNewFileInBothDirections` |
| 転送直前の再編集、同じサイズと更新日時の変更 | `TestReceiverPreservesLateDestination`、`TestSourceRevalidatesNamedContent`、`TestSameSizeUpdateWithPreservedModTimeInvalidatesSnapshot` |
| 退避と異常終了後の復旧 | `TestMutationRecoveryRetainsBackup`、`TestMutationRecoveryAfterProcessExit`。Controller のプロセス中断は試験専用の実行と台帳に限る |
| SSH 切断・再走査、停止と再開 | 実 OpenSSH 試験、`TestSSHReconnectWaitsForRecoveryScan`、`TestPairStopClosesClaimsAndControlsActiveWork` |
| 更新待機、定期走査、大量イベント | `TestChangeDeadlinesAndSubtreeSelection`、`TestPeriodicWatchScanDiscoversMissedChange`、`TestPairAndFileLimitsMakeProgressUnderLoad` |
| サイズ上限、名前衝突、除外 | 転送試験、`TestPlanProtectsCrossSideNamingAndUnverifiedAbsence`、`TestExclusionPatternSemantics` |
| SSE、認証、同梱配信 | `TestAPIAsyncOperationsAndSSEReconnect`、`TestExternalEndpointRequiresTLSAndBearerForRESTAndSSE`、`TestDashboardIsPublicOnlyWhenEmbeddedAndKeepsAPIAuthorized`、Edge のダッシュボード試験 |

第18章の確定事項は次の検証で確認する。

| No. | 検証 |
| --- | --- |
| 1・2・6・8・10・12・17 | 配布物を使う OpenSSH の4組み合わせ。初回の双方異内容は `TestExecuteNewFileInBothDirections` の競合試験でも確認する |
| 3・7 | `TestReceiverPreservesLateDestination`、`TestSourceRevalidatesNamedContent`、転送と復旧の試験 |
| 4・5・13 | `TestExclusionPatternSemantics`、OS 別の走査試験、`TestPlanProtectsCrossSideNamingAndUnverifiedAbsence` |
| 9・11・19・20 | HTTP API と SSE・同梱配信試験、Edge のダッシュボード試験 |
| 14・15・16・18 | スケジューラー、SQLite、テレメトリーと設定上限の Go 試験 |

### 容量不足

Issue #46 では依頼者の指示により容量不足の実機試験を省略した。以下は、専用ボリュームを用意できる環境で実施する場合の手順。

受信ルートとその転送一時ファイルだけを専用の小容量 NTFS／ext4 ボリュームに置き、台帳と Controller の SQLite は十分な容量のある別領域に置きます。試験環境だけで Controller のサイズ制限を緩め、受信可能な初期版を確定させてから、受信側の空き容量より大きい内容を送ります。OS の容量不足を確認し、元と既存の受信版の SHA-256、SQLite 基準、退避の状態を比較します。空きを戻した後に再試行で収束することを確認します。既存テストの書き込み失敗シミュレーションと、実ボリュームの結果は区別して記録します。

ネイティブ反映の検証では `IRISYNC_REQUIRE_NATIVE_TRANSFER_TEST=1` を指定します。Windows の標準ユーザー試験はローカル NTFS の一時フォルダーを使い、`IRISYNC_REQUIRE_UNELEVATED_NTFS=1` も指定します。Go の試験や検証用 Agent を実行する場所も同期ルート外にします。
