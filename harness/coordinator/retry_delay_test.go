package coordinator

import (
	"testing"
	"time"
)

func TestInferenceBackoffRouteLocalAndBounded(t *testing.T) {
	var a, b inferenceBackoff
	if d := a.next(1); d != 2*time.Second {
		t.Fatal(d)
	}
	for i := 2; i <= 35; i++ {
		d := a.next(1)
		limit := time.Second << min(i, 5)
		if d < limit/2 || d >= limit {
			t.Fatalf("try %d delay %v", i, d)
		}
	}
	if b.next(1) != 2*time.Second || a.next(2) != 2*time.Second {
		t.Fatal("unrelated session or runtime inherited backoff")
	}
}
