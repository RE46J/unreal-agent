package opencodego

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

func startUsageObservation(ctx context.Context, remote *primitives.RemoteClient, endpoint, authorization string, model llm.Model, options llm.RequestOptions) {
	record := options.RecordActivity
	if options.StartBackground == nil || record == nil || ctx.Err() != nil {
		return
	}
	turn := options.Identity.TurnID
	var policy *permission.Policy
	if permission.Configured(ctx) {
		policy = permission.FromContext(ctx)
	}
	options.StartBackground(func(owner context.Context) {
		// Use the owner's lifetime, carrying only the request's permissions.
		if policy != nil {
			owner = permission.WithPolicy(owner, policy)
		}
		if windows := fetchUsage(owner, remote, endpoint, authorization); len(windows) > 0 && owner.Err() == nil {
			_ = record(owner, llm.ActivityRecord{
				Kind: llm.ActivitySubscriptionUsage, Provider: ProviderID, ID: turn,
				Model: model.ID, Effort: string(model.ReasoningEffort), Subscription: windows,
			})
		}
	})
}

func fetchUsage(ctx context.Context, remote *primitives.RemoteClient, endpoint, authorization string) []llm.SubscriptionUsage {
	if ctx.Err() != nil {
		return nil
	}
	request := primitives.DefaultRemoteRequest("llm.opencode-go.usage", primitives.CorrelationID(uuid.New().String()), endpoint)
	request.RetryPolicy.MaxAttempts = 1
	request.Headers["Authorization"] = []string{authorization}
	events := make(chan primitives.PrimitiveEvent)
	remote.SendRequest(ctx, request, events)
	var status int
	var body []byte
	for {
		event := <-events
		switch event.Type {
		case primitives.PrimitiveEventRemoteResponseStarted:
			status = event.Result.(primitives.RemoteResponseStartedResult).StatusCode
		case primitives.PrimitiveEventRemoteOutput:
			if status >= http.StatusOK && status < http.StatusMultipleChoices {
				body = append(body, event.Result.(primitives.RemoteOutputResult).Data...)
			}
		case primitives.PrimitiveEventRemoteCompleted:
			return usageWindows(body)
		case primitives.PrimitiveEventFailed, primitives.PrimitiveEventCanceled:
			return nil
		}
	}
}

func usageWindows(body []byte) []llm.SubscriptionUsage {
	var payload struct {
		Usage map[string]jsontext.Value `json:"usage"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return nil
	}
	var windows []llm.SubscriptionUsage
	for _, name := range []struct{ key, window string }{
		{"rolling", "five_hour"}, {"weekly", "seven_day"}, {"monthly", "monthly"},
	} {
		var value struct {
			Status   string    `json:"status"`
			Percent  *int      `json:"percent"`
			ResetsAt time.Time `json:"resetsAt"`
		}
		if json.Unmarshal(payload.Usage[name.key], &value) != nil || value.Percent == nil ||
			*value.Percent < 0 || *value.Percent > 100 || value.ResetsAt.IsZero() ||
			(value.Status != "ok" && value.Status != "rate-limited") {
			continue
		}
		windows = append(windows, llm.SubscriptionUsage{
			Window: name.window, Status: value.Status, UsedPercent: new(float64(*value.Percent)), ResetsAt: value.ResetsAt,
		})
	}
	return windows
}
