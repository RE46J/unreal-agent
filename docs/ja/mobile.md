# モバイルブリッジ（`unreal-agent mobile`）

**言語:** [English](../mobile.md) | 日本語

`unreal-agent mobile`（ラッパー名 `unreal-mobile`）は、Linux と macOS でモバイルクライアント向けに動作するローカル HTTP/SSE ブリッジです。既存の Session の一覧取得、バックグラウンド Host への接続・再開、チャット表示・オーケストレーション状況・利用枠・通知の配信、および入力・コマンド・承認判断の転送をすべて Host の正規ゲートウェイ経由で行います。

## コマンド一覧

```bash
unreal-mobile [--port <n>] [--tailscale <名前>]
unreal-mobile pair [--url <URL>]
unreal-mobile devices
unreal-mobile revoke <id>
unreal-mobile setup [--name <名前>] [--port <n>]
unreal-mobile uninstall
```

- **ループバック起動:** `unreal-mobile` は `127.0.0.1` で待ち受けます（`--port` の既定は `8787`、`0` で空きポートを自動割当）。
- **Tailscale 配信（`--tailscale <名前>`）:** `tsnet` で Tailscale tailnet に参加し、ループバックと併せて tailnet 経由の HTTPS 配信を行います。初回ログイン時は認証 URL を 1 回表示します。
- **ペアリングと端末管理（`pair`, `devices`, `revoke`）:** `unreal-mobile pair` は 10 分間有効なペアリングコードを発行します（`--url` または保存済みの tailnet URL がある場合は端末に QR コードも表示します）。ペアリング済み端末は `~/.local/state/unreal-agent-mobile/` 配下のプライベート状態ファイルで管理され、bearer トークンで認証します。`devices` で一覧確認、`revoke <id>` で失効できます。

## 自動起動の登録と解除（`setup` / `uninstall`）

Linux・macOS の両方で Tailscale 経由の常駐起動を登録できます。

- **Linux（`systemd --user`）:**
  ```bash
  unreal-mobile setup [--name unreal-agent] [--port 8787]
  unreal-mobile uninstall
  ```
  `loginctl` の linger を確認し、tailnet に参加して URL を取得した上で `~/.config/systemd/user/unreal-agent-mobile.service` を作成・有効化・起動し、10 分有効なペアリングコードを表示します。
- **macOS（`launchd`）:**
  ```bash
  unreal-mobile setup [--name unreal-agent-mac] [--port 8788]
  unreal-mobile uninstall
  ```
  tailnet の URL を取得した上で `~/Library/LaunchAgents/unreal-agent-mobile.plist` を作成し、`launchctl` で登録・起動して 10 分有効なペアリングコードを表示します。ログは `~/Library/Logs/unreal-agent-mobile.log` に出力されます。

`uninstall` は自動起動の登録だけを解除・削除し、Tailscale の状態とペアリング済み端末は保持します。

## Session の探索と設計境界

- **Linux:** 共通開発キットのレイアウト（`~/.config/unreal-agent-common/`・`~/.local/state/unreal-agent-common/`）から Session を探索します。
- **macOS:** Mac ランチャーの `folders` レイアウト（`~/.config/unreal-agent/`・`~/.local/state/unreal-agent/`）から Session を探索します。
- **Host / Session 所有権の維持:** ブリッジは新規 Session の作成や設定不一致の稼働中 Host の停止・再起動を行わず、承認・権限モード切替・入力・コマンドをすべて Host の正規ゲートウェイ経由で処理します。
