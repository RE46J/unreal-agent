package opencodego

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

const officialUsage = `{"usage":{
	"rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},
	"weekly":{"status":"rate-limited","percent":100,"resetsAt":"2026-11-23T00:00:00.000Z"},
	"monthly":{"status":"ok","percent":50,"resetsAt":"2026-12-01T00:00:00.000Z"}
}}`

func TestUsageAfterLogicalHTTPResponse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		posts []int // zero means no HTTP response
		final int
	}{
		{"success", []int{200}, 200},
		{"empty_headers_error", []int{400}, 400},
		{"exhaustion", []int{429}, 429},
		{"retried", []int{503, 503, 200}, 200},
		{"http_only_after_transport_failure", []int{0, 200}, 200},
		{"retried_then_transport_failure", []int{503, 0}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				key := "fixture-" + tc.name
				var posts, gets, admissions int
				unblock := make(chan struct{})
				var activity []llm.ActivityRecord
				client, err := NewClient(Config{APIKey: key, MaxAttempts: new(len(tc.posts)), HTTPClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						switch r.Method {
						case http.MethodPost:
							posts++
							if posts > len(tc.posts) || r.URL.String() != BaseURL+"/responses" ||
								r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("x-opencode-session") == "" {
								t.Error("wrong inference request")
								return nil, errors.New("wrong inference request")
							}
							status := tc.posts[posts-1]
							switch status {
							case 0:
								return nil, errors.New("synthetic transport failure")
							case 200:
								return reply(status, nil, completed), nil
							case 429:
								return reply(status, http.Header{"Retry-After": {"3600"}}, `{"error":{"message":"limited"}}`), nil
							default:
								return &http.Response{StatusCode: status, Body: http.NoBody}, nil
							}
						case http.MethodGet:
							gets++
							if posts != len(tc.posts) || r.URL.String() != "https://opencode.ai/inference/go/v1/usage" ||
								len(r.Header) != 1 || r.Header.Get("Authorization") != "Bearer "+key || r.Body != http.NoBody {
								t.Error("usage request carried wrong URL, body or headers")
							}
							<-unblock
							return reply(200, nil, officialUsage), nil
						default:
							return nil, errors.New("unexpected HTTP method")
						}
					}),
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				opt := llm.RequestOptions{CacheKey: "private-session", Identity: llm.RequestIdentity{TurnID: "fixture-turn"},
					StartBackground: func(work func(context.Context)) bool {
						admissions++
						go work(t.Context())
						return true
					},
					RecordActivity: func(_ context.Context, a llm.ActivityRecord) error { activity = append(activity, a); return nil },
				}
				type result struct {
					r llm.Response
					e error
				}
				done := make(chan result, 1)
				go func() {
					r, e := client.Respond(ctx, llm.Request{Model: llm.Model{ID: "fixture-model"}}, opt)
					done <- result{r, e}
				}()
				// Let the POST retry timers advance, but not the GET completion.
				select {
				case got := <-done:
					if tc.final == 200 {
						if got.e != nil || got.r.ID != "r" {
							t.Errorf("inference result = %+v", got)
						}
					} else if got.e == nil {
						t.Error("inference error was lost")
					} else if tc.final != 0 {
						var api *responsesapi.APIError
						if !errors.As(got.e, &api) || api.StatusCode != tc.final || tc.final == 429 && api.Code != "usage_limit_reached" {
							t.Errorf("inference error changed: %v", got.e)
						}
					}
				case <-time.After(time.Minute):
					t.Error("Respond waited for GET")
				}
				cancel() // The finished Respond's cancellation must not cancel its owner's GET.
				synctest.Wait()
				if posts != len(tc.posts) || gets != 1 || admissions != 1 || len(activity) != 0 {
					t.Errorf("before GET completion: POST=%d GET=%d admissions=%d activity=%d", posts, gets, admissions, len(activity))
				}
				close(unblock)
				synctest.Wait()
				if len(activity) != 1 || gets != 1 {
					t.Fatalf("after GET completion: GET=%d activity=%d", gets, len(activity))
				}
				a := activity[0]
				if a.Kind != llm.ActivitySubscriptionUsage || a.Provider != ProviderID || a.ID != "fixture-turn" ||
					a.Model != "fixture-model" || len(a.Subscription) != 3 {
					t.Fatalf("unexpected activity: %+v", a)
				}
				for i, want := range []struct {
					window, status, reset string
					used                  float64
				}{
					{"five_hour", "ok", "2026-11-21T15:00:00Z", 30},
					{"seven_day", "rate-limited", "2026-11-23T00:00:00Z", 100},
					{"monthly", "ok", "2026-12-01T00:00:00Z", 50},
				} {
					w := a.Subscription[i]
					if w.Window != want.window || w.Status != want.status || w.UsedPercent == nil ||
						*w.UsedPercent != want.used || w.ResetsAt.Format(time.RFC3339) != want.reset {
						t.Errorf("unexpected window: %+v", w)
					}
				}
				data, err := json.Marshal(a)
				if err != nil || strings.Contains(string(data), key) || strings.Contains(string(data), opt.CacheKey) {
					t.Error("activity serialization failed or leaked request metadata")
				}
			})
		})
	}
}

func TestUsageNoGETWithoutCompletedInferenceOrOwner(t *testing.T) {
	for _, name := range []string{"transport", "request_build", "permission", "canceled_after_status", "no_recorder", "no_owner", "closing_owner"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var sends, admissions int
				client, err := NewClient(Config{APIKey: "fixture-key", MaxAttempts: new(1), HTTPClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method != http.MethodPost {
							t.Error("sent usage request")
							return nil, errors.New("unexpected usage request")
						}
						sends++
						if name == "transport" {
							return nil, errors.New("synthetic transport failure")
						}
						return reply(200, nil, completed), nil
					}),
				}, Trace: func(responsesapi.Exchange) {
					if name == "canceled_after_status" {
						cancel()
					}
				},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				opt := llm.RequestOptions{
					StartBackground: func(work func(context.Context)) bool {
						admissions++
						if name == "closing_owner" {
							return false
						}
						go work(t.Context())
						return true
					},
					RecordActivity: func(context.Context, llm.ActivityRecord) error { t.Error("recorded usage"); return nil },
				}
				var req llm.Request
				wantAdmissions, wantSends := 0, 1
				switch name {
				case "request_build":
					req.Input = []llm.Item{{Type: llm.ItemMessage, Data: make(chan int)}}
					wantSends = 0
				case "permission":
					ctx = permission.WithPolicy(ctx, permission.DenyAll())
					wantSends = 0
				case "no_recorder":
					opt.RecordActivity = nil
				case "no_owner":
					opt.StartBackground = nil
				case "closing_owner":
					wantAdmissions = 1
				}
				_, _ = client.Respond(ctx, req, opt)
				synctest.Wait()
				if admissions != wantAdmissions || sends != wantSends {
					t.Fatalf("admissions=%d POST=%d, want admissions=%d POST=%d", admissions, sends, wantAdmissions, wantSends)
				}
			})
		})
	}
}

func TestUsageFailureKeepsPriorObservation(t *testing.T) {
	for _, name := range []string{"unavailable", "unauthorized", "redirect", "malformed", "invalid_windows", "revoked_policy", "owner_canceled"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var gets, records int
				var latest llm.SubscriptionObservations
				postPolicy := permission.NewController(t.Context(), permission.DenyAll(), permission.Unrestricted(), 0)
				defer postPolicy.Close()
				if err := postPolicy.Follow(permission.FullAccess); err != nil {
					t.Fatal(err)
				}
				ctx := permission.WithController(t.Context(), postPolicy)
				client, err := NewClient(Config{APIKey: "fixture-key", HTTPClient: &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost {
							return reply(200, nil, completed), nil
						}
						if r.Method != http.MethodGet || r.URL.Path != "/inference/go/v1/usage" {
							t.Error("usage request followed redirect or changed method")
							return nil, errors.New("unexpected request")
						}
						gets++
						if gets == 1 {
							return reply(200, nil, officialUsage), nil
						}
						switch name {
						case "unavailable":
							return reply(503, nil, officialUsage), nil
						case "unauthorized":
							return reply(401, nil, officialUsage), nil
						case "redirect":
							return reply(307, http.Header{"Location": {"https://opencode.ai/redirect-target"}}, officialUsage), nil
						case "malformed":
							return reply(200, nil, `{"usage":`), nil
						case "invalid_windows":
							return reply(200, nil, `{"usage":{
								"rolling":{"status":"ok","percent":-1,"resetsAt":"2026-11-21T15:00:00Z"},
								"weekly":{"status":"fixture-key","percent":50,"resetsAt":"2026-11-23T00:00:00Z"},
								"monthly":{"status":"ok","resetsAt":"2026-12-01T00:00:00Z"}
							}}`), nil
						default:
							t.Error("canceled or denied GET reached the transport")
							return nil, io.ErrUnexpectedEOF
						}
					}),
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				owner, stop := context.WithCancel(t.Context())
				defer stop()
				var pending func(context.Context)
				opt := llm.RequestOptions{
					StartBackground: func(work func(context.Context)) bool { pending = work; return true },
					RecordActivity: func(_ context.Context, a llm.ActivityRecord) error {
						records++
						latest.Observe(a, time.Now())
						return nil
					},
				}
				for range 2 {
					pending = nil
					if r, err := client.Respond(ctx, llm.Request{}, opt); err != nil || r.ID != "r" || pending == nil {
						t.Fatalf("inference or usage admission failed: %+v %v", r, err)
					}
					if gets == 1 {
						switch name {
						case "revoked_policy":
							if err := postPolicy.Follow(permission.ReadOnly); err != nil {
								t.Fatal(err)
							}
						case "owner_canceled":
							stop()
						}
					}
					pending(owner)
				}
				wantGETs := 2
				if name == "revoked_policy" || name == "owner_canceled" {
					wantGETs = 1
				}
				if gets != wantGETs || records != 1 || len(latest) != 3 || latest[0].UsedPercent == nil || *latest[0].UsedPercent != 30 {
					t.Fatalf("failure replaced prior observation: GET=%d records=%d snapshot=%+v", gets, records, latest)
				}
			})
		})
	}
}

func TestUsageDecodesWindowsIndependently(t *testing.T) {
	windows := usageWindows([]byte(`{"usage":{
		"rolling":{"status":"ok","percent":0,"resetsAt":"2026-11-21T15:00:00Z"},
		"weekly":{"status":"rate-limited","percent":101,"resetsAt":"2026-11-23T00:00:00Z"},
		"monthly":{"status":"ok","percent":0.5,"resetsAt":"fixture-key"},
		"extra":{"status":"ok","percent":90,"resetsAt":"2026-11-21T15:00:00Z"}
	}}`))
	if len(windows) != 1 || windows[0].Window != "five_hour" || windows[0].UsedPercent == nil || *windows[0].UsedPercent != 0 {
		t.Fatalf("invalid or unknown windows displaced a valid zero: %+v", windows)
	}
}
