package coordinator

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// enableReplyPath turns the reply path on and scripts the forked call on the
// run's fake adapter.
func enableReplyPath(run *stopTestRun, reply func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error)) *fakeAdapter {
	run.current.dependencies.ReplyPath = true
	adapter := run.current.dependencies.LLM.(*fakeAdapter)
	adapter.reply = reply
	return adapter
}

func replyRecords(run *stopTestRun) []sessionstore.Reply {
	var records []sessionstore.Reply
	for _, record := range run.store.appendedHostRecords {
		if record.Kind == sessionstore.HostReply && record.Reply != nil {
			records = append(records, *record.Reply)
		}
	}
	return records
}

func TestParseReplyTag(t *testing.T) {
	for _, tc := range []struct {
		text, class, answer string
	}{
		{"[answer]\n進んでいます", sessionstore.ReplyClassAnswer, "進んでいます"},
		{"[forward]\n受け取りました。作業の道に渡します。", sessionstore.ReplyClassForward, "受け取りました。作業の道に渡します。"},
		{"[stop:main]\n止めます。", sessionstore.ReplyClassStopMain, "止めます。"},
		{"[stop:main+sub]\n止めます。", sessionstore.ReplyClassStopMainSub, "止めます。"},
		{"札なしの答え", sessionstore.ReplyClassForward, "札なしの答え"},
		{"", sessionstore.ReplyClassForward, ""},
	} {
		class, answer := parseReplyTag(tc.text)
		if class != tc.class || answer != tc.answer {
			t.Fatalf("parseReplyTag(%q) = (%q, %q), want (%q, %q)", tc.text, class, answer, tc.class, tc.answer)
		}
	}
}

// ReplyPath off: a deferred user input starts no forked call and records
// nothing, exactly as before.
func TestReplyPathOffStartsNoFork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := run.current.dependencies.LLM.(*fakeAdapter)
		adapter.reply = func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			t.Error("reply path started with ReplyPath off")
			return llm.ReplyResult{Text: "[answer]\n進んでいます"}, nil
		}
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		if got := adapter.replyRequestsSnapshot(); len(got) != 0 {
			t.Fatalf("reply calls = %d, want 0 with ReplyPath off", len(got))
		}
		if records := replyRecords(run); len(records) != 0 {
			t.Fatalf("reply records = %v, want none with ReplyPath off", records)
		}
		run.respond(t, 0, textResponse("done"))
	})
}

// During a model call, a deferred user input forks exactly once; a second
// input while it runs starts no second call. Success writes one reply record
// and does not interrupt the working call.
func TestReplyPathStartsOnceDuringModelCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		release := make(chan struct{})
		adapter := enableReplyPath(run, func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
			if !strings.Contains(req.Prompt, "how far?") {
				t.Errorf("reply prompt lacks the user text: %q", req.Prompt)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return llm.ReplyResult{}, ctx.Err()
			}
			return llm.ReplyResult{Text: "[answer]\n半分です", FirstTextMS: 12, TotalMS: 34, Usage: llm.Usage{InputTokens: 10, OutputTokens: 3}}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		if got := adapter.replyRequestsSnapshot(); len(got) != 1 {
			t.Fatalf("reply calls = %d, want 1", len(got))
		}
		if run.current.replyRunningID != "question" {
			t.Fatalf("running reply input = %q, want question", run.current.replyRunningID)
		}
		run.input(t, externalEvent(t, 2, "second", "and then?"))
		if got := adapter.replyRequestsSnapshot(); len(got) != 1 {
			t.Fatalf("reply calls = %d, want still 1 while one runs", len(got))
		}
		close(release)
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		records := replyRecords(run)
		if len(records) != 1 || records[0].InputID != "question" || records[0].Class != sessionstore.ReplyClassAnswer || records[0].Text != "半分です" {
			t.Fatalf("reply records = %+v, want one answer for question", records)
		}
		if records[0].FirstTextMS != 12 || records[0].TotalMS != 34 || records[0].Usage == nil || records[0].Usage.InputTokens != 10 {
			t.Fatalf("reply record timing/usage = %+v", records[0])
		}
		if run.current.replyRunningID != "" {
			t.Fatal("reply still marked running after accept")
		}
		if run.calls[0].ctx.Err() != nil {
			t.Fatal("reply path interrupted the working model call")
		}
		run.respond(t, 0, textResponse("done"))
	})
}

// During a tool batch (the Claude path's steering boundary), a deferred user
// input also forks once and interrupts nothing.
func TestReplyPathStartsDuringToolBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[answer]\n道具の途中です"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "task", "delegate"))
		opt := run.current.dependencies.LLM.(*fakeAdapter).requestOptionsSnapshot()[0]
		if err := opt.BeginTools(run.calls[0].ctx, false); err != nil {
			t.Fatal(err)
		}
		run.input(t, externalEvent(t, 1, "question", "answer first"))
		if got := adapter.replyRequestsSnapshot(); len(got) != 1 {
			t.Fatalf("reply calls = %d, want 1 during the tool batch", len(got))
		}
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		if records := replyRecords(run); len(records) != 1 || records[0].Text != "道具の途中です" {
			t.Fatalf("reply records = %+v, want one", records)
		}
		if run.calls[0].ctx.Err() != nil || len(run.calls) != 1 {
			t.Fatal("reply path interrupted the tool batch")
		}
		run.respond(t, 0, textResponse("answered"))
	})
}

// While waiting for a child, a user input that is deferred (queued behind
// earlier deferred context) forks once.
func TestReplyPathStartsWhileWaitingForChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 1)
		adapter := enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[answer]\n子はまだ動いています"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 1, "work", "check progress"))
		// The working call is in flight; a user input queues as deferred.
		run.input(t, externalEvent(t, 2, "question", "how is the child?"))
		if got := adapter.replyRequestsSnapshot(); len(got) != 1 {
			t.Fatalf("reply calls = %d, want 1 while waiting", len(got))
		}
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		if records := replyRecords(run); len(records) != 1 || records[0].InputID != "question" {
			t.Fatalf("reply records = %+v, want one for question", records)
		}
		run.respond(t, 0, textResponse("done"))
	})
}

// A failed forked call writes no record and leaves the working call alone.
func TestReplyPathFailureWritesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{}, errors.New("fork exploded")
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		if records := replyRecords(run); len(records) != 0 {
			t.Fatalf("reply records = %+v, want none on failure", records)
		}
		if run.current.replyRunningID != "" {
			t.Fatal("failed reply still marked running")
		}
		if run.calls[0].ctx.Err() != nil {
			t.Fatal("failed reply interrupted the working call")
		}
		run.respond(t, 0, textResponse("done"))
	})
}

// stop:main submits InterruptAgent (and only that) through the Inbox, and
// the working call is interrupted by that control like any /stop main.
func TestReplyPathStopMainSubmitsInterrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 1)
		enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[stop:main]\n止めます。"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 1, "work", "check progress"))
		run.input(t, externalEvent(t, 2, "stop-it", "止めて"))
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		records := replyRecords(run)
		if len(records) != 1 || records[0].Class != sessionstore.ReplyClassStopMain || records[0].Text != "止めます。" {
			t.Fatalf("reply records = %+v, want one stop:main", records)
		}
		// InterruptAgent cancels the run's own operation and interrupts the
		// model call, via the ordinary control path.
		if run.calls[0].ctx.Err() == nil {
			t.Fatal("stop:main did not interrupt the working call")
		}
		if len(run.operations.cancels) != 1 {
			t.Fatalf("operation cancels = %v, want the own operation only", run.operations.cancels)
		}
		run.update(t, 0, operation.StatusCanceled)
		run.assertRunning(t)
	})
}

// stop:main+sub submits InterruptAgent and CancelChildren.
func TestReplyPathStopMainSubSubmitsBoth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 1)
		enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[stop:main+sub]\n止めます。"}, nil
		})
		// A running child the reply path must cancel too.
		spec, err := operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: "subagent", Version: 1, Data: jsontext.Value(`{"Action":"start"}`)})
		if err != nil {
			t.Fatal(err)
		}
		run.store.resume.Operations = append(run.store.resume.Operations, operation.Operation{
			ID: "child-op", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusAwaiting,
		})
		run.current.dependencies.Restored.Operations = run.store.resume.Operations
		run.start(t)
		run.input(t, externalEvent(t, 1, "work", "check progress"))
		run.input(t, externalEvent(t, 2, "stop-all", "全部止めて"))
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		records := replyRecords(run)
		if len(records) != 1 || records[0].Class != sessionstore.ReplyClassStopMainSub {
			t.Fatalf("reply records = %+v, want one stop:main+sub", records)
		}
		canceled := map[operation.ID]bool{}
		for _, id := range run.operations.cancels {
			canceled[id] = true
		}
		if !canceled["operation-0"] || !canceled["child-op"] {
			t.Fatalf("cancels = %v, want own operation and child", run.operations.cancels)
		}
	})
}

// forward: the record is written and no control is submitted; the working
// call is not interrupted.
func TestReplyPathForwardWritesRecordOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[forward]\n受け取りました。作業の道に渡します。方針を変更します。"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "change", "方針を変えて"))
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		records := replyRecords(run)
		if len(records) != 1 || records[0].Class != sessionstore.ReplyClassForward {
			t.Fatalf("reply records = %+v, want one forward", records)
		}
		if run.calls[0].ctx.Err() != nil || len(run.operations.cancels) != 0 {
			t.Fatal("forward interrupted the working call")
		}
		run.respond(t, 0, textResponse("done"))
	})
}
