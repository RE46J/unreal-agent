# OpenCode Go の課金記録

[English](../opencode-go-billing.md) | 日本語

Unreal は Responses の `usage.opencode` から、利用枠に計上した額 `allowance`、定価 `list_cost`、課金区分 `billing_source` を記録します。金額は米ドル単位です。旧記録では `Usage.Raw.opencode` を読みます。報告のない金額は不明です。`allowance` は利用枠に対する消費分です。残量や別請求額の確認には使えません。

2026-11-24 の観測では、課金区分が `go` から `go-plus` に切り替わり、`allowance` と `list_cost` の比が 0.60 から 1.20 に変わりました。倍率は応答ごとに異なり得ます。`unreal-agent usage` と `/analyze` の **Usage** で、記録された区分別の実額と呼出単価を比較できます。
