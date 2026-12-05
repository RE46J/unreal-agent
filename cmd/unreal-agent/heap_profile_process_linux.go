package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func readProcessMemoryStats() processMemoryStats {
	var m processMemoryStats
	if status, err := os.ReadFile("/proc/self/status"); err == nil {
		m.RSSBytes = procKiB(status, "VmRSS:")
		m.VmHWMBytes = procKiB(status, "VmHWM:")
	}
	if rollup, err := os.ReadFile("/proc/self/smaps_rollup"); err == nil {
		m.PSSBytes = procKiB(rollup, "Pss:")
	}
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		// ReadDir itself opens a descriptor included in the listing.
		n := len(entries) - 1
		m.FDCount = &n
	}
	if members, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		if mounts, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
			m.Cgroup = readCgroupV2Memory(members, mounts)
		}
	}
	return m
}

func procKiB(data []byte, key string) *uint64 {
	for line := range strings.SplitSeq(string(data), "\n") {
		raw, found := strings.CutPrefix(line, key)
		if !found {
			continue
		}
		fields := strings.Fields(raw)
		if len(fields) == 2 && fields[1] == "kB" {
			if kib, err := strconv.ParseUint(fields[0], 10, 54); err == nil {
				bytes := kib * 1024
				return &bytes
			}
		}
		break
	}
	return nil
}

var cgroupMountEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func readCgroupV2Memory(members, mounts []byte) *cgroupMemoryStats {
	for line := range strings.SplitSeq(string(members), "\n") {
		member, ok := strings.CutPrefix(line, "0::/")
		if !ok {
			continue
		}
		member = "/" + member
		for line := range strings.SplitSeq(string(mounts), "\n") {
			left, right, ok := strings.Cut(line, " - ")
			if !ok || !strings.HasPrefix(right, "cgroup2 ") {
				continue
			}
			fields := strings.Fields(left)
			if len(fields) < 5 {
				continue
			}
			root, mount := cgroupMountEscapes.Replace(fields[3]), cgroupMountEscapes.Replace(fields[4])
			switch {
			case member == root:
				if m := readCgroupMemoryAt(mount); m != nil {
					return m
				}
			case strings.HasPrefix(member, strings.TrimSuffix(root, "/")+"/"):
				if m := readCgroupMemoryAt(filepath.Join(mount, strings.TrimPrefix(member, root))); m != nil {
					return m
				}
			default:
				// A private cgroup namespace can report the membership relative
				// to its root even when mountinfo names the host-side mount root.
				if m := readCgroupMemoryAt(filepath.Join(mount, member)); m != nil {
					return m
				}
			}
		}
		return nil
	}
	return nil
}

func readCgroupMemoryAt(dir string) *cgroupMemoryStats {
	var m cgroupMemoryStats
	if data, err := os.ReadFile(filepath.Join(dir, "memory.current")); err == nil {
		if n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil {
			m.CurrentBytes = &n
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
		if value := strings.TrimSpace(string(data)); value == "max" {
			m.Unlimited = true
		} else if n, err := strconv.ParseUint(value, 10, 64); err == nil {
			m.MaxBytes = &n
		}
	}
	if m.CurrentBytes == nil && m.MaxBytes == nil && !m.Unlimited {
		return nil
	}
	return &m
}
