//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// mobileApprovalLimit is the page the reads of 5.2 ask for. The Host refuses a
// page that is not positive, and these reads are only for the generation and
// the permission state.
const mobileApprovalLimit = 1

// The notices of 5.3. "決定済み" is not an error: the card goes away with the
// stream's remove (5.3).
const (
	mobileApprovalAllowedText = "許可しました"
	mobileApprovalDeniedText  = "拒否しました"
	mobileApprovalDecidedText = "この操作は、すでに決まっています"
	mobileApprovalFailedText  = "決定できませんでした。PC で操作されているかもしれません。もう一度押してください"
	mobileApprovalNotSentText = "承認を送れませんでした。もう一度押してください"
)

// mobileApprovalRequest is the body of POST /sessions/{id}/approvals/{operation}
// (5.1). The pointer tells a missing allow from allow: false.
type mobileApprovalRequest struct {
	Allow *bool `json:"allow"`
}

// serveApproval answers POST /sessions/{id}/approvals/{operation} (5.1).
func (b *mobileBridge) serveApproval(w http.ResponseWriter, r *http.Request, id, operation string) {
	if r.Method != http.MethodPost {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では POST だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	var request mobileApprovalRequest
	if err := json.UnmarshalDecode(jsontext.NewDecoder(r.Body), &request); err != nil {
		b.fail(w, r, mobileFail("invalid_input", err))
		return
	}
	if operation == "" || request.Allow == nil {
		b.fail(w, r, mobileFail("invalid_input", nil))
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileDecide(r.Context(), view, operation, *request.Allow))
}

// mobileDecide decides one approval and returns the notice of 5.3 (5.2).
func mobileDecide(ctx context.Context, view *mobileView, operation string, allow bool) any {
	// 0. Read the generation and the state first: an operation the Host no
	// longer waits for is not sent at all, so pressing a decided operation
	// does not move the right to decide.
	current, err := view.permissions.Inspect(ctx, view.name, 0, mobileApprovalLimit)
	if err != nil {
		return mobileNotice(mobileLevelError, mobileApprovalNotSentText, false)
	}
	if !mobileApprovalWaits(current.Permissions, operation) {
		return mobileNotice(mobileLevelInfo, mobileApprovalDecidedText, false)
	}
	// 1. Open a new watch on the generation just read (4.2).
	watch, err := mobileOpenWatch(view, current.Generation)
	if err != nil {
		return mobileNotice(mobileLevelError, mobileApprovalNotSentText, false)
	}
	// 2. The first reply may already be past the operation; the watch stays
	// held, and the stream's remove takes the card away.
	if !mobileApprovalWaits(watch.connection.Initial, operation) {
		return mobileNotice(mobileLevelInfo, mobileApprovalDecidedText, false)
	}
	// 3. Decide with the revision of the first reply.
	_, err = watch.connection.Request(ctx, permission.ControlRequest{Action: "decide", Expected: watch.connection.Initial.Revision, Operation: operation, Allow: allow})
	switch {
	case err == nil:
		return mobileApprovalText(allow)
	case !mobileApprovalStale(err):
		// 5. A failure that is not a stale revision did not reach the Host.
		return mobileNotice(mobileLevelError, mobileApprovalNotSentText, false)
	}
	// 4. The state moved on after the watch opened: read it again and resend
	// once with the revision read now (5.2).
	latest, err := view.permissions.Inspect(ctx, view.name, 0, mobileApprovalLimit)
	if err != nil {
		return mobileNotice(mobileLevelWarning, mobileApprovalFailedText, false)
	}
	if latest.Generation != current.Generation || !mobileApprovalWaits(latest.Permissions, operation) {
		return mobileNotice(mobileLevelInfo, mobileApprovalDecidedText, false)
	}
	if _, err = watch.connection.Request(ctx, permission.ControlRequest{Action: "decide", Expected: latest.Permissions.Revision, Operation: operation, Allow: allow}); err != nil {
		return mobileNotice(mobileLevelWarning, mobileApprovalFailedText, false)
	}
	return mobileApprovalText(allow)
}

// mobileApprovalWaits reports whether the state still waits for the operation.
func mobileApprovalWaits(state permission.ModeSnapshot, operation string) bool {
	for _, pending := range state.Pending {
		if pending.ID == operation {
			return true
		}
	}
	return false
}

// mobileApprovalStale reports whether the Host refused the decide because the
// revision or the key is out of date (5.2 step 4).
func mobileApprovalStale(err error) bool {
	var failure *gateway.Error
	return errors.As(err, &failure) && failure.Code == "stale_permission_control"
}

// mobileApprovalText is the notice of a decision that went through (5.3).
func mobileApprovalText(allow bool) mobileNoticeReply {
	if allow {
		return mobileNotice(mobileLevelInfo, mobileApprovalAllowedText, false)
	}
	return mobileNotice(mobileLevelInfo, mobileApprovalDeniedText, false)
}
