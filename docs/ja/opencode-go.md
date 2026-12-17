# OpenCode Go

[English](../opencode-go.md) | 日本語

`/login` →「OpenCode Go」の非表示欄でサブスク用キーを保存・変更します。チャット欄やコマンド引数にキーを貼らないでください。接続先とモデルは `/model` で選びます。[その他の互換サービス](connections.md)は別の接続名と送信先を使います。

## CLI でキーを管理する

ソースからのビルドでは `make build` 後にリポジトリ直下で次を実行します。キットでは `AUTH` を同梱の `unreal-agent-auth` の絶対パスに、保存先をその環境の認証ストアに合わせてください。Bash がキーを非表示で読み取るので、クリップボード用のコマンドは不要です。

```bash
AUTH=./bin/unreal-agent-auth
STORE="${XDG_STATE_HOME:-$HOME/.local/state}/unreal-agent/credentials"
(
  read -rs -p 'OpenCode Go key: ' KEY || exit 1
  printf '\n'
  printf %s "$KEY" | "$AUTH" login --store "$STORE" --provider opencode-go --id primary --key-stdin
)
```

macOS なら同じ login コマンドに `pbpaste` の結果を渡す方法もあります。外部で変更したら Unreal で `/model refresh` を実行します。このストアからキーを削除するには `"$AUTH" logout --store "$STORE" --provider opencode-go --id primary` を使います。

<a id="roles"></a>
## サブエージェントのモデルを選ぶ

用途別の候補は[オーケストレーション設定](orchestration.md)で選びます。Session のシェルから組み込みの役割ごとの既定値も設定できます。次の例では以後に起動する作業者を変更します。モデルは手元の一覧にあるものに置き換えてください。

```sh
unreal-agent subagent model show
unreal-agent subagent model set --role worker --provider opencode-go --model deepseek-v4.1-flash
unreal-agent subagent model show --role worker
```

対象は `lead`、`worker`、`collector`、`all` です。worker の設定は各作業者テンプレートに適用します。`--effort` を指定する場合はモデルの対応範囲から選びます。省略すると lead と worker-max は対応する最大、worker-low と collector は最小です。その他の作業者は自身の強度が使えればそれを使い、使えなければ既定値か直下の対応値を使います。対応する強度がない場合はこの選択を省きます。

起動済みの子は開始時の設定を維持します。共通ランチャーは初期値の `subagent-model.json` をワークスペース間で共有し、Session の保存済み設定は個別に保持します。適用範囲と `--all-sessions` は[プロバイダ設定](providers.md)を参照してください。役割を設定するだけでは自動切替を許可しません。

## モデル一覧と上限

- [この版の対応モデル](../../harness/llm/clients/opencodego/client.go)と `https://opencode.ai/inference/go/v1/models` の両方にあるモデルを表示します。公開一覧の取得にはキーを送りません。一覧の更新で候補が変わる場合があります。[無効版](distribution.md#opencode-go-を無効にした配布物)にはこの接続がありません。
- 推論は `https://opencode.ai/inference/go/openai/v1/responses` を使い、Session ごとのハッシュを `x-opencode-session` で送ります。Go アダプタはリダイレクトや Zen など Go の範囲外への接続を拒否します。
- 提供元の Extra Usage 設定を確認してください。超過分が課金される場合があります。[課金額と課金区分](opencode-go-billing.md)も参照してください。利用枠の報告がある場合は `/usage` で直近・週・月の残りを、`/analyze` のサブスクリプション利用枠で観測日時とリセット時刻を確認できます。未観測や期限を過ぎた値から現在の残量は判断できません。
- 一時的な混雑は再試行し、利用枠の枯渇は回復まで待機する場合があります。別のモデルへの自動切替による再開は[明示的に許可した候補と対象の失敗](orchestration.md)に限ります。

## 検証

オフラインでモデル一覧、ストリーム、権限、再試行のテストを実行できます。実通信の試験は別途明示的に有効にする必要があり、利用枠を消費します。[以前の接続検証、試験手順、未確認事項](https://github.com/TomyFovos/unreal-agent/blob/19cf5468c70d63188bbb064242377eb31a2a62b1/docs/opencode-go.md)は当時の記録です。使用可能なモデルは現在の選択画面で確認してください。
