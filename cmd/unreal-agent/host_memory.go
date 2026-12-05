package main

import (
	"bufio"
	"context"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// A long-running Host restores large Session histories at start and then
// keeps far less live data. Go keeps the freed heap from the OS by default,
// so the process stayed several GiB above its live heap and, together with
// tests and builds, pushed a 15 GiB sandbox into the OOM killer. These are
// a soft limit and a periodic return of freed memory; neither stops work.
const (
	// Half of the machine or cgroup: the jh Host keeps ~3.5 GiB live, and a
	// quarter made the collector run almost continuously just below it.
	hostMemoryShare   = 2
	hostMemoryFloor   = 1 << 30
	hostMemoryCeiling = 12 << 30
	hostMemoryRelease = 10 * time.Minute
)

// configureHostMemory sets a soft memory limit unless GOMEMLIMIT is given,
// returns freed heap to the OS after start and then periodically. main writes
// a heap profile on SIGUSR1 (allocation sites only, no Session content).
func configureHostMemory(ctx context.Context) {
	if os.Getenv("GOMEMLIMIT") == "" {
		if limit := hostMemoryLimit(memTotal(), cgroupMemoryMax()); limit > 0 {
			debug.SetMemoryLimit(limit)
		}
	}
	go func() {
		first := time.NewTimer(2 * time.Minute)
		defer first.Stop()
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			debug.FreeOSMemory()
		}
		tick := time.NewTicker(hostMemoryRelease)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				debug.FreeOSMemory()
			}
		}
	}()
}

// hostMemoryLimit is half of the smaller known memory size, kept between
// the floor and the ceiling; zero when no size is known.
func hostMemoryLimit(total, cgroup int64) int64 {
	size := total
	if cgroup > 0 && (size <= 0 || cgroup < size) {
		size = cgroup
	}
	if size <= 0 {
		return 0
	}
	return min(max(size/hostMemoryShare, hostMemoryFloor), hostMemoryCeiling)
}

func memTotal() int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kib, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil || kib <= 0 {
				return 0
			}
			return kib * 1024
		}
	}
	return 0
}

func cgroupMemoryMax() int64 {
	raw, err := os.ReadFile("/sys/fs/cgroup/memory.max")
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
