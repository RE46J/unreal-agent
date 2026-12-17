# 公開版の作業ルール

[English](../../AGENTS.md) | 日本語

公開版の `AGENTS.md` は人とコーディングエージェントが共有します。`CLAUDE.md` からも読み込めます。

## 作業と検証

- 機能に不要な上限、承認、停止条件を追加する場合は先に提案します。
- 変更ごとに対象テストを実行し、節目で全体の `-race` を実行します。期待値を緩めず、スキップを成功に数えません。
- キット配布前に実際にインストールし、起動とモデルへの問い合わせ1回を確認します。

## Git

- 機能や修正とテストをまとめてコミットします。パスを明示してステージし、`git diff --cached` と `git diff --cached --check` を確認します。`git add -A` は使いません。秘密情報、一時ファイル、ビルド成果物は除外します。
- push、PR、merge、tag、Release には対象コミットの事前承認が必要です。ローカルコミットの承認とは別です。
- 強制 push と履歴の書き換えは行いません。

## 維持する設計

- Host / Session の所有、正規の Operation と受領記録、Permission、Registry / Translator、複数プロバイダ、Context Engine、プロジェクト指示、TUI とオーケストレーション、Markdown 出力、LSP / DAP の境界を守ります。
- 自動切替は既定で無効です。[オーケストレーション設定](orchestration.md)に沿い、その用途で明示的に許可した候補だけに作業を渡します。接続の登録と切替の許可を分けます。
- 英語版と[日本語版](README.md)を一緒に更新します。
- Claude は `~/.local/bin/unreal-agent subagent` で委譲します。Unreal は Claude Code の Agent、Task、Monitor を無効化しています。子に渡したらターンを終えて完了通知で再開します。数秒以内に終わる場合だけ `wait` を使い、上限は `--timeout 60s` とします。

## ビルドとテスト

コミット前に `make prepush` を実行します。基点以降のコミットも含める場合は `make prepush BASE=<rev>` とします。

```bash
make build
make check
go test -race -count=1 -p 1 ./...
git diff --check
```
