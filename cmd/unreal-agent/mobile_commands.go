//go:build linux || darwin

package main

import (
	"net/http"
	"slices"
	"strings"
	"unicode"
)

// mobileCommandNames are the names of the registered commands (3.1). It is a
// copy of the first word of each command of the TUI, which is not importable.
// It is only used to route a line (4.2).
var mobileCommandNames = []string{
	"/stop",
	"/resume",
	"/retry",
	"/detach",
	"/login",
	"/children",
	"/child",
	"/child-history",
	"/child-next",
	"/child-send",
	"/child-cancel",
	"/child-resume",
	"/child-retry",
	"/model",
	"/permissions",
	"/analyze",
	"/view",
	"/export",
	"/copy",
	"/help",
}

// mobileCommandEntry is one row of GET /commands (3.3).
type mobileCommandEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// mobileCommandsReply is the body of GET /commands (3.3).
type mobileCommandsReply struct {
	Commands []mobileCommandEntry `json:"commands"`
}

// mobileCommandList is the list of 3.3, in order.
func mobileCommandList() []mobileCommandEntry {
	return []mobileCommandEntry{
		{Name: "/stop", Description: "止める（サブエージェント、メインエージェント、両方、セッション）"},
		{Name: "/resume", Description: "止まったセッションを再開する"},
		{Name: "/retry", Description: "送れたか分からない入力を、安全に送り直す"},
		{Name: "/model", Description: "接続先、モデル、推論の深さを選ぶ"},
		{Name: "/model refresh", Description: "ログインし直した接続先を探し直し、モデルの一覧を読み直す"},
		{Name: "/export", Description: "会話や応答を Markdown で共有する"},
		{Name: "/copy", Description: "会話や応答をコピーする"},
		{Name: "/permissions", Description: "権限（読むだけ、確認、Full Access）を選ぶ"},
	}
}

// mobileRoute splits a submitted line into a command or a chat line (4.2). A
// registered command comes back with its leading whitespace removed; a chat
// line comes back unchanged. Like the TUI, a registered command never becomes
// a chat input, even when the bridge cannot run it.
func mobileRoute(line string) (text string, command bool) {
	trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
	token := mobileCommandToken(trimmed)
	if strings.HasPrefix(token, "/") && slices.ContainsFunc(mobileCommandNames, func(name string) bool {
		return mobileCommandToken(name) == token
	}) {
		return trimmed, true
	}
	return line, false
}

// mobileCommandToken returns the first word of a line (4.2).
func mobileCommandToken(text string) string {
	if end := strings.IndexFunc(text, unicode.IsSpace); end >= 0 {
		return text[:end]
	}
	return text
}

// serveCommands answers GET /commands (3.3).
func (b *mobileBridge) serveCommands(w http.ResponseWriter, r *http.Request) {
	mobileReply(w, b.output, http.StatusOK, mobileCommandsReply{Commands: mobileCommandList()})
}
