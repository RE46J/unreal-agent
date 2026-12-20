//go:build linux || darwin

package main

import (
	"context"
	"errors"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// 6.1 と 6.3 のピッカーの種別。
const (
	mobilePickerPermission = "permission"
	mobilePickerFullAccess = "full-access"
)

// mobilePermissionOptions は 6.1 の選択肢。文言は TUI と同じ。
var mobilePermissionOptions = []string{"Read Only · 読むだけ", "Ask · 書き込みと実行の前に確認", "Full Access · 確認なし。OS の隔離ではありません"}

// mobileFullAccessDetail は 6.3 の本文。3行の文をそのまま置く。
const mobileFullAccessDetail = "・PC 上で、承認なしにコマンドやファイル変更が実行されます。OS の隔離ではありません。\n" +
	"・この設定は、このセッションだけのものではありません。ワークスペースに保存され、以後に開くセッションと再開するセッションの初めの権限になります。Host を起動し直しても残ります。\n" +
	"・切り替えた時点の承認待ちは、すべて拒否されます。実行中の操作は取り消されます（子エージェントの開始と、読むだけのコマンドは除きます）。"

// mobilePermissionPicker は /permissions のピッカーを返す（6.1）。
// 権限の状態は、表示が採っている状態を使う（4.4）。承認待ちは並べない（15章の1）。
func mobilePermissionPicker(view *mobileView) any {
	state := view.permissionState(view.take())
	picker := &mobilePickerState{
		kind:    mobilePickerPermission,
		title:   "権限 · " + state.Mode.Label(),
		hint:    "権限を選んでください",
		options: append([]string(nil), mobilePermissionOptions...),
	}
	if state.Stopped {
		picker.title = "権限 · 停止中"
		picker.options = nil
		picker.hint = "/resume で再開すると、前に選んだ権限を使います"
		return mobileStartPicker(view, picker)
	}
	if !state.Enabled {
		picker.options = nil
		picker.hint = "この設定では権限を変更できません。権限を選べる設定で起動してください"
		return mobileStartPicker(view, picker)
	}
	switch state.Mode {
	case permission.Ask:
		picker.selection = 1
	case permission.FullAccess:
		picker.selection = 2
	}
	return mobileStartPicker(view, picker)
}

// mobileFullAccessPicker は Full Access にする前の確認を返す（6.3）。
func mobileFullAccessPicker(view *mobileView) any {
	return mobileStartPicker(view, &mobilePickerState{
		kind:      mobilePickerFullAccess,
		title:     "Full Access にしますか？",
		detail:    mobileFullAccessDetail,
		options:   []string{"Full Access にする", "やめる"},
		selection: 1,
		back:      true,
	})
}

// mobileSetMode は権限モードを変えて、4.5 の部品を返す（6.4）。
// 採った状態は自分で書き換えない。watch が届ける（4.4）。
func mobileSetMode(ctx context.Context, view *mobileView, mode permission.Mode) any {
	snapshot, err := view.permissions.Inspect(ctx, view.name, 0, 1)
	if err != nil {
		return mobileNotice(mobileLevelError, "権限を変更できませんでした", false)
	}
	watch, err := mobileOpenWatch(view, snapshot.Generation)
	if err != nil {
		return mobileNotice(mobileLevelError, "承認を送れませんでした。もう一度押してください", false)
	}
	request := permission.ControlRequest{Action: "set_mode", Expected: watch.connection.Initial.Revision, Mode: mode}
	if _, err = watch.connection.Request(ctx, request); err == nil {
		return mobileNotice(mobileLevelInfo, "権限を変更しました: "+mode.Label(), false)
	}
	// 6.4 の4: stale_permission_control だけは、読み直して1回だけ送り直す。
	var control *gateway.Error
	if !errors.As(err, &control) || control.Code != "stale_permission_control" {
		return mobileNotice(mobileLevelError, "権限を変更できませんでした", false)
	}
	stale := mobileNotice(mobileLevelWarning, "変更できませんでした。PC で操作されているかもしれません。もう一度選んでください", false)
	reloaded, err := view.permissions.Inspect(ctx, view.name, 0, 1)
	if err != nil || reloaded.Generation != snapshot.Generation {
		return stale
	}
	request.Expected = reloaded.Permissions.Revision
	if _, err = watch.connection.Request(ctx, request); err != nil {
		return stale
	}
	return mobileNotice(mobileLevelInfo, "権限を変更しました: "+mode.Label(), false)
}
