package viewer

import (
	"context"
	"errors"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// InspectTopology returns the requested page for a verified descendant.
func (r ParentReader) InspectTopology(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	if id == r.ParentID {
		return r.Inspect(ctx, id, after, limit)
	}
	return r.childPage(ctx, id, after, limit, true, true)
}

func observeModelProgress(v *host.View, owner *host.Session, path []session.ID) {
	p := owner.ChildModelProgress(path)
	v.ModelPhase = p.Phase
	if !p.UsageRetryAt.IsZero() {
		v.Progress = &host.Progress{Mode: "usage_limit_wait", RetryAt: p.UsageRetryAt}
	}
}

func (r Remote) InspectTopology(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	reply, err := r.exchange(ctx, extensionRequest{Action: "inspect_topology", ParentID: r.ParentID, ID: id, After: after, Limit: limit})
	var extension *ExtensionError
	if errors.As(err, &extension) && extension.Code == "unsupported_action" {
		return r.Inspect(ctx, id, after, limit)
	}
	if err != nil {
		return host.View{}, err
	}
	if reply.View == nil || reply.View.Session.Session.ID != id {
		return host.View{}, &ExtensionError{Code: "invalid_reply"}
	}
	return *reply.View, nil
}
