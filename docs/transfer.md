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

受信先は Linux のローカル ext4 または Windows のローカル NTFS を使用する。Windows の受信プロセスはボリュームのフラッシュに必要な権限を持つこと。転送中に同期ルートと祖先を移動したり、マウントや再解析ポイントを変更したりしない。転送で使う `.irisync-transfer-` の名前を運用上予約し、試行中と復旧前に外部から変更しない。

同期判定で新規コピーが選ばれた場合、コントローラーはキューを取得した後で `Executor.Execute` を呼ぶ。結果が確認待ちの場合は試行 ID を使って `Executor.Recover` を呼ぶ。復旧は台帳と保存済みの実体を照合する。既存先へのコピーは保留し、監視による実行と起動時の復旧呼び出しは後続 Issue で扱う。

ネイティブの反映試験を必須にする場合は、対応ファイルシステムと権限を用意して `IRISYNC_REQUIRE_NATIVE_TRANSFER_TEST=1` を設定し、`go test ./...` を実行する。
