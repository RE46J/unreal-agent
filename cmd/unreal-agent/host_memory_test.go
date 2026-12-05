package main

import "testing"

func TestHostMemoryLimit(t *testing.T) {
	const gib = int64(1) << 30
	for _, tc := range []struct {
		total, cgroup, want int64
	}{
		{16 * gib, 0, 8 * gib},        // half of a 16 GiB sandbox
		{64 * gib, 16 * gib, 8 * gib}, // the cgroup is smaller
		{16 * gib, 64 * gib, 8 * gib}, // the machine is smaller
		{1 * gib, 0, gib},             // floor
		{128 * gib, 0, 12 * gib},      // ceiling
		{0, 0, 0},                     // unknown: leave Go's default
		{0, 12 * gib, 6 * gib},        // only the cgroup is known
	} {
		if got := hostMemoryLimit(tc.total, tc.cgroup); got != tc.want {
			t.Errorf("hostMemoryLimit(%d, %d) = %d, want %d", tc.total, tc.cgroup, got, tc.want)
		}
	}
}
