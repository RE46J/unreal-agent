package subagent_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
)

// Synchronize initial delegation, so OS scheduling cannot let a grandchild
// race the last lead for a slot. No production scheduler behavior changes.
func waitForWorkerGate(ctx context.Context, dir string) error {
	for {
		if _, err := os.Stat(filepath.Join(dir, "start-workers")); !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// This measures queue behavior, not inference throughput. In particular the
// hold interval is imposed by the fixture, and proves only a lower bound.
func TestEightSlotDelegationCapacity(t *testing.T) {
	for _, n := range []int{2, 4, 8} {
		t.Run(fmt.Sprintf("%d-leads", n), func(t *testing.T) {
			dir := t.TempDir()
			release := func(file string) {
				if err := os.WriteFile(filepath.Join(dir, file), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			idle := adapter(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
				return llm.Response{Stop: llm.StopComplete}, nil
			})
			_, parent, templates := ledgerParent(t, dir, host.Create, 8, idle)
			reader, err := sub.OpenUsageReader(dir)
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			leads := make([]operation.ID, n)
			for i := range leads {
				leads[i] = startLedgerChild(t, parent, templates, fmt.Sprintf("lead%d", i), "lead", "capacity-lead", 0)
			}
			for _, lead := range leads {
				if !ledgerHandle(t, parent, lead).Started {
					t.Fatal("lead did not obtain a slot", lead)
				}
			}
			release("start-workers")
			workerState := "awaiting"
			if n == 8 {
				workerState = "queued"
			}
			workersReady := func(tree sub.UsageReport) bool {
				workers := 0
				for _, row := range tree.Sessions {
					if row.Template == "worker" && row.State == workerState {
						workers++
					}
				}
				return workers == n
			}
			waitLedger(t, reader, parent.ID, workersReady)
			requested := time.Now()
			review := startLedgerChild(t, parent, templates, "review", "default", "finish", 0)
			if n == 2 {
				// Unsaturated control: the review can finish while both workers
				// are held. Neither lead has to complete first.
				if op := awaitTerminalChild(t, parent, review); op.Status != operation.StatusCompleted {
					t.Fatal("review failed with free capacity", op.Status)
				}
				reviewTime := time.Since(requested)
				snapshot, err := reader.Read(t.Context(), parent.ID, time.Now(), time.Hour)
				if err != nil || !workersReady(snapshot) {
					t.Fatalf("workers changed during control %v %v", snapshot.Sessions, err)
				}
				release("release-child")
				for _, lead := range leads {
					if op := awaitTerminalChild(t, parent, lead); op.Status != operation.StatusCompleted {
						t.Fatal("control lead failed", op.Status)
					}
				}
				t.Logf("8 slots: 2 leads, 2 awaiting workers; review completed before release=%s total=%s", reviewTime, time.Since(started))
				return
			}
			if h := ledgerHandle(t, parent, review); h.QueuedAhead == nil || h.Started {
				t.Fatal("additional reviewer did not queue")
			}
			// Observe at least two complete 200ms admission polling intervals.
			time.Sleep(450 * time.Millisecond)
			snapshot, err := reader.Read(t.Context(), parent.ID, time.Now(), time.Hour)
			if err != nil || !workersReady(snapshot) || ledgerChild(snapshot, review).State != "queued" {
				t.Fatalf("lost saturated state: %v, %v", snapshot.Sessions, err)
			}
			released := time.Now()
			release("release-child")
			if n == 8 {
				// All workers are quiescent in the queue and cannot generate
				// a completion. Model an operator deliberately freeing a slot.
				cancelLedgerChild(t, parent, leads[0])
				leads = leads[1:]
			}
			if op := awaitTerminalChild(t, parent, review); op.Status != operation.StatusCompleted {
				t.Fatalf("review failed after release %v", op.Status)
			}
			reviewDone := time.Now()
			for _, lead := range leads {
				if op := awaitTerminalChild(t, parent, lead); op.Status != operation.StatusCompleted {
					t.Fatalf("lead failed %s %v", lead, op.Status)
				}
			}
			t.Logf("8 slots: %d leads, %d %s workers; setup=%s reviewer held=%s release to reviewer complete=%s total=%s", n, n, workerState, requested.Sub(started), released.Sub(requested), reviewDone.Sub(released), time.Since(started))
		})
	}
}
