//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

// mobileInputRequest は POST /sessions/{id}/input の本文（4.1）。
type mobileInputRequest struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// serveInput は POST /sessions/{id}/input に答える（4章）。
func (b *mobileBridge) serveInput(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では POST だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	var request mobileInputRequest
	if err := json.UnmarshalDecode(jsontext.NewDecoder(r.Body), &request); err != nil {
		b.fail(w, r, mobileFail("invalid_input", err))
		return
	}
	if request.ID == "" || strings.TrimSpace(request.Text) == "" {
		b.fail(w, r, mobileFail("invalid_input", nil))
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileInputPart(r.Context(), view, inbox.ID(request.ID), request.Text))
}

// mobileInputPart は1行を 4.2 のコマンドかチャットに振り分ける。
func mobileInputPart(ctx context.Context, view *mobileView, inputID inbox.ID, text string) any {
	if line, command := mobileRoute(text); command {
		return mobileRunCommand(ctx, view, inputID, line)
	}
	return mobileSendChat(ctx, view, inputID, text)
}

// mobileInputProvider は失敗の通知に添える接続先（4.6）。
func mobileInputProvider(snap tui.Snapshot) string {
	if snap.Selection == nil {
		return ""
	}
	return snap.Selection.Provider
}

// mobileSendChat はチャットを1つ送って 4.5 の部品を返す（4.3）。
func mobileSendChat(ctx context.Context, view *mobileView, inputID inbox.ID, text string) any {
	payload, err := json.Marshal(text)
	if err != nil {
		// 行は JSON の文字列から来ていて UTF-8 として正しいので、ここには来ない。
		return mobileNotice(mobileLevelError, mobileFailureText(err, ""), false)
	}
	input := inbox.Input{ID: inputID, Kind: inbox.InputExternal, Payload: payload}
	snap := view.take()
	if _, err = view.host.Submit(ctx, view.name, snap.Generation, input); err != nil {
		view.rememberRetry(input)
		return mobileNotice(mobileLevelError, mobileFailureText(err, mobileInputProvider(snap)), true)
	}
	view.dropRetry()
	return mobileSent()
}

// mobileRunCommand はコマンドを1つ実行して 4.5 の部品を返す（5章、7章）。
func mobileRunCommand(ctx context.Context, view *mobileView, inputID inbox.ID, line string) any {
	parts := strings.Fields(line)
	switch parts[0] {
	case "/stop":
		return mobileInputStop(ctx, view, inputID, parts)
	case "/resume":
		snap := view.take()
		if _, err := view.host.Open(ctx, host.Resume, view.name); err != nil {
			return mobileNotice(mobileLevelError, mobileFailureText(err, mobileInputProvider(snap)), false)
		}
		return mobileNotice(mobileLevelInfo, "セッションを再開しました", false)
	case "/retry":
		return mobileInputRetry(ctx, view)
	case "/login":
		return mobileSheetReply{Kind: mobilePartSheet, Title: "ログイン", Text: strings.Join([]string{
			"Codex: Bash で codex login を実行してください。",
			"Claude: 別の Bash で claude を起動し、その中で /login を実行してください。",
			"ログイン後は /model refresh、または /model で接続先を選んでください。",
		}, "\n")}
	case "/help":
		return mobileNotice(mobileLevelInfo, "コマンドの一覧は、入力欄の左のボタンから開けます", false)
	case "/view", "/detach":
		return mobileNotice(mobileLevelInfo, "スマホでは使いません", false)
	case "/analyze",
		"/children", "/child", "/child-history", "/child-next", "/child-send", "/child-cancel", "/child-resume", "/child-retry":
		return mobileNotice(mobileLevelInfo, "スマホではまだ使えません。PC の TUI で使ってください", false)
	case "/permissions":
		if len(parts) > 1 {
			return mobileNotice(mobileLevelWarning, "使い方: /permissions", false)
		}
		return mobilePermissionPicker(view)
	case "/model":
		switch {
		case len(parts) == 1:
			return mobileStartModel(ctx, view, false)
		case len(parts) == 2 && parts[1] == "refresh":
			return mobileStartModel(ctx, view, true)
		case len(parts) == 2 && parts[1] == "versions":
			return mobileModelVersions(ctx, view, "")
		case len(parts) == 3 && parts[1] == "versions" && (parts[2] == "latest" || parts[2] == "all"):
			return mobileModelVersions(ctx, view, parts[2])
		case len(parts) >= 2 && parts[1] == "versions":
			return mobileNotice(mobileLevelWarning, "使い方: /model [refresh] | /model versions [latest | all]", false)
		}
		return mobileNotice(mobileLevelWarning, "使い方: /model [refresh]", false)
	case "/export":
		return mobileStartExport(ctx, view, strings.Join(parts[1:], " "))
	case "/copy":
		return mobileStartCopy(ctx, view, strings.Join(parts[1:], " "))
	}
	// mobileRoute は mobileCommandNames の名前しか通さないので、どれも上の case で返る。
	// コンパイラのために部品を返しておく（4.2）。
	return mobileNotice(mobileLevelInfo, "スマホではまだ使えません。PC の TUI で使ってください", false)
}

// mobileModelVersions runs /model versions [latest | all] (run.go:1206-1232).
func mobileModelVersions(ctx context.Context, view *mobileView, want string) any {
	snapshot := view.take()
	reply, err := modelExchange(ctx, view.host.Extension, modelRequest{Action: "model.versions", ID: view.name, ModelVersions: want})
	if err != nil {
		return mobileNotice(mobileLevelWarning, mobileFailureText(err, mobileInputProvider(snapshot)), false)
	}
	text := "モデルの版: " + reply.ModelVersions
	if reply.ModelVersionsProblem != "" {
		text += "\nmodel-versions.json が読めません（latest として扱います）: " + reply.ModelVersionsProblem
	}
	return mobileNotice(mobileLevelInfo, text, false)
}

// mobileInputStop は /stop を実行して 4.5 の部品を返す（5.2）。
func mobileInputStop(ctx context.Context, view *mobileView, inputID inbox.ID, parts []string) any {
	if len(parts) == 1 {
		return mobileStartStop(view)
	}
	var modes []inbox.ControlMode
	if len(parts) == 2 {
		modes = map[string][]inbox.ControlMode{
			"sub":      {inbox.CancelChildren},
			"main":     {inbox.InterruptAgent},
			"main+sub": {inbox.InterruptAgent, inbox.CancelChildren},
			"session":  {inbox.StopHard},
			"now":      {inbox.StopHard},
			"idle":     {inbox.StopWhenIdle},
		}[parts[1]]
	}
	if len(modes) == 0 {
		return mobileNotice(mobileLevelWarning, "使い方: /stop [sub | main | main+sub | session]", false)
	}
	snap := view.take()
	inputs := make([]inbox.Input, len(modes))
	for i, mode := range modes {
		payload, _ := json.Marshal(inbox.ControlMessage{Mode: mode, Reason: "mobile user requested stop"})
		inputs[i] = inbox.Input{ID: inbox.ID(string(inputID) + "." + strconv.Itoa(i+1)), Kind: inbox.InputControl, Payload: payload}
	}
	for _, input := range inputs {
		_, err := view.host.Submit(ctx, view.name, snap.Generation, input)
		if err == nil {
			continue
		}
		if len(inputs) == 1 {
			view.rememberRetry(inputs...)
		}
		return mobileNotice(mobileLevelError, mobileFailureText(err, mobileInputProvider(snap)), len(inputs) == 1)
	}
	if len(inputs) == 1 {
		view.dropRetry()
	}
	return mobileNotice(mobileLevelInfo, "停止を要求しました", false)
}

// mobileInputRetry は送れたか分からない入力を送り直す（5.4）。
func mobileInputRetry(ctx context.Context, view *mobileView) any {
	retry, ok := view.takeRetry()
	if !ok {
		return mobileNotice(mobileLevelInfo, "送り直す入力はありません", false)
	}
	snap := view.take()
	for _, input := range retry.inputs {
		if _, err := view.host.Submit(ctx, view.name, snap.Generation, input); err != nil {
			view.rememberRetry(retry.inputs...)
			return mobileNotice(mobileLevelError, mobileFailureText(err, mobileInputProvider(snap)), true)
		}
	}
	view.dropRetry()
	return mobileSent()
}
