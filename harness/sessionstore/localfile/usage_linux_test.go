package localfile

import (
	"errors"
	"golang.org/x/sys/unix"
	"testing"
)

func TestReadUsageUnchangedDoesNotOpenOrAllocateReadBuffer(t *testing.T) {
	s, err := New(t.TempDir())
	mustCheckpoint(t, err)
	ctx := t.Context()
	const id = "usage-open"
	_, err = s.Create(ctx, id)
	mustCheckpoint(t, err)
	cursor, n, err := s.ReadUsage(ctx, id, UsageCursor{}, nil, func(UsageRecord) {})
	mustCheckpoint(t, err)
	if n == 0 {
		t.Fatal("first read did not open the log")
	}
	// IN_OPEN observes the canonical inode, without replacing filesystem or
	// Go allocator hooks. Allocation measures the 128 KiB buffer separately.
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	mustCheckpoint(t, err)
	defer unix.Close(fd)
	_, err = unix.InotifyAddWatch(fd, s.sessionPath(id), unix.IN_OPEN)
	mustCheckpoint(t, err)
	measure := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			_, n, err := s.ReadUsage(ctx, id, cursor, func() { b.Fatal("cursor reset") }, func(UsageRecord) { b.Fatal("record decoded") })
			if n != 0 || err != nil {
				b.Fatalf("unchanged read: bytes=%d err=%v", n, err)
			}
		}
	})
	var events [4096]byte
	if got, err := unix.Read(fd, events[:]); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("unchanged canonical log opened: event bytes=%d err=%v", got, err)
	}
	if got := measure.AllocedBytesPerOp(); got >= 128<<10 {
		t.Fatalf("unchanged read allocated %d B/op, including a possible read buffer", got)
	}
	t.Logf("unchanged canonical log: no opens, %d B/op (%d allocs/op)", measure.AllocedBytesPerOp(), measure.AllocsPerOp())
}
