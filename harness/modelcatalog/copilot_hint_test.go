package modelcatalog

import (
	"strings"
	"testing"
)

// The Copilot CLI route says why it is closed and what to do: install the CLI,
// sign in with /login, or update a CLI whose protocol Unreal does not speak.
// The other routes' wording is unchanged (U21).
func TestCopilotHintsNameTheCLIAndItsFix(t *testing.T) {
	t.Parallel()
	cases := map[AvailabilityReason][]string{
		AuthRequired:       {"copilot を起動して /login でログインしてください"},
		CLIMissing:         {"GitHub Copilot CLI をインストール", "/login でログイン", "copilot update"},
		CatalogUnavailable: {"GitHub Copilot CLI のモデル一覧", "ログイン状態を確認"},
		ProviderDisabled:   {"設定で無効"},
	}
	for reason, wants := range cases {
		hint := reason.ProviderHint("github-copilot")
		for _, want := range wants {
			if !strings.Contains(hint, want) {
				t.Fatalf("%s hint %q lacks %q", reason, hint, want)
			}
		}
	}
	if hint := AvailabilityReason("").ProviderHint("github-copilot"); hint != "" {
		t.Fatalf("an available route has a hint: %q", hint)
	}
	// The other routes keep their own wording.
	for _, tc := range []struct {
		reason   AvailabilityReason
		id, want string
	}{
		{AuthRequired, "openai-codex", "codex login でログインしてください"},
		{CLIMissing, "openai-codex", "Codex CLI をインストールしてから codex login でログインしてください"},
		{AuthRequired, "claude", "claude を起動して /login でログインしてください"},
		{CLIMissing, "claude-code", "Claude Code をインストールしてから claude を起動して /login でログインしてください"},
		{AuthRequired, "opencode-go", "/login の手順で API キーを保存し、/model refresh を実行してください"},
		{CatalogUnavailable, "opencode-go", "モデル一覧を読み取れません。通信を確認し、/model refresh を実行してください"},
		{AuthRequired, "openai", "選択した API キーの参照先と 0600 のファイル権限を確認してください（API は別課金）"},
	} {
		if got := tc.reason.ProviderHint(tc.id); got != tc.want {
			t.Fatalf("%s %s hint = %q, want %q", tc.id, tc.reason, got, tc.want)
		}
	}
}
