# 使用頻度が下がった子セッションを外部に保管する

[English](../cold-archive.md) | 日本語

終了して[ローカルアーカイブ](settled-child-archive.md)の索引に登録された子の会話記録を、子ごとに暗号化して持ち出せます。親の稼働中も使えます。対象は保存済みの JSONL または gzip の原本です。添付ファイル、操作の出力ファイル、索引、集計用の要約は手元に残ります。実行中のセッション、保留中の移動、使用中の書き込み先は退避できません。

この機能は保管と復元を扱います。クラウドへの転送と独立したダウンロードは、Windows 側などの同期担当が行います。SBX から OneDrive にログインする必要はありません。保管先の規程と資料の内容を確認してください。鍵は事前にバックアップし、転送領域と分けて管理します。GnuPG の対称暗号を使い、鍵ファイルの先頭行をパスフレーズとして読みます。復号には同じ鍵が必要です。

## 1　候補を確認する

以下では S を対象の sessions ディレクトリ、KEY を鍵ファイルのパス、READY を既存の受け渡しディレクトリとします。環境に合わせて値を指定します。コマンドには共通キットの `unreal-agent` を使います。 一覧で選んだ子の Session ID を `CHILD` に設定してから出力します。

```bash
unreal-agent archive list --sessions "$S" --older-than 720h
```

この例は最終変更、終了、アーカイブと記録された最終閲覧から30日を経過したものを表示します。LastOpened はこの版での子の RecordShow 成功時と復元時に記録します。過去の閲覧履歴がない場合は、他の3時点を使います。集計や検索による一括走査では更新しません。`--parent NAME` で親を絞れます。期間を省くと、復元可能な外部保管済みの子も含めて全件が JSON Lines で出ます。

## 2　選んだ子を暗号化する

```bash
unreal-agent archive export --sessions "$S" --child "$CHILD" --key-file "$KEY" --storage "$READY"
```

出力の SHA256 が転送用 ID です。`<SHA256>.zip` の中には暗号化した `sealed.gpg` だけが入ります。復号と元の記録の SHA-256 を照合し、索引を更新します。再出力しても過去の ZIP は上書きされません。1件を1ファイルとして扱うため、転送先にサイズ制限があるときは事前に ZIP のサイズを確認してください。

## 3　別に取得したファイルで確認して領域を空ける

同期担当が ZIP をクラウドへ転送し、ブラウザ等から新たにダウンロードしたファイルを INCOMING に指定します。ローカルの同期フォルダや転送用の ZIP だけではクラウドの保存を確認できません。`--cloud-verified` はダウンロード元を確認した担当者の申告です。Unreal Agent はクラウドの API を呼びません。

```bash
unreal-agent archive release --sessions "$S" --child "$CHILD" --key-file "$KEY" --returned "$INCOMING" --cloud-verified
```

ZIP と復号内容のハッシュ、手元の原本、書き込み権を再確認します。成功したときだけ手元の対象記録を外し、保管先で検索できる SHA-256 と復元情報を残します。転送済み ZIP と鍵は削除しません。原本が更新されていたら、更新後の記録をあらためて出力してください。

## 4　必要になったときに戻す

```bash
unreal-agent archive list --sessions "$S"
unreal-agent archive recall --sessions "$S" --child "$CHILD" --key-file "$KEY" --from "$INCOMING"
```

`--from` は取得済みの ZIP、または SHA-256 名の ZIP があるディレクトリです。照合後に元の場所に戻すため、既存の L3 の参照や再開手順を使えます。復元先に記録がある場合は上書きしません。外部保管中は `RecordShow` が必要な ZIP を案内し、`RecordFind` は検索できなかった枝の件数と最初の子を `archive_notice` として返します。集計済みの要約が使えないとき、使用量等の表示は復元するまで一部に限られます。
