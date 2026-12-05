package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHeapProfileProcKiB(t *testing.T) {
	data := []byte("VmRSS:\t7 kB\nVmHWM: 10 kB\nPss_Dirty: 120 kB\nPss: 3 kB\nVmBad: 3 MB\nVmOverflow: 18014398509481984 kB\n")
	for _, tc := range []struct {
		key  string
		want uint64
	}{{"VmRSS:", 7168}, {"VmHWM:", 10240}, {"Pss:", 3072}} {
		if got := procKiB(data, tc.key); got == nil || *got != tc.want {
			t.Errorf("%s = %v, want %d bytes", tc.key, got, tc.want)
		}
	}
	for _, key := range []string{"VmMissing:", "VmBad:", "VmOverflow:"} {
		if got := procKiB(data, key); got != nil {
			t.Errorf("%s = %d, want absent", key, *got)
		}
	}
}

func TestHeapProfileCgroupV2(t *testing.T) {
	for _, tc := range []struct {
		name, root, member, max string
		unlimited               bool
	}{
		{"systemd nested", "/user.slice", "/user.slice/worker.scope", "8192\n", false},
		{"cgroup namespace", "/system.slice", "/worker.scope", "max\n", true},
		{"normal root", "/", "/worker.scope", "8192\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount := filepath.Join(t.TempDir(), "mount with spaces")
			dir := filepath.Join(mount, "worker.scope")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte("1234\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(tc.max), 0o600); err != nil {
				t.Fatal(err)
			}
			info := fmt.Appendf(nil, "56 32 0:36 %s %s rw - cgroup2 cgroup rw\n", tc.root, strings.ReplaceAll(mount, " ", `\040`))
			got := readCgroupV2Memory([]byte("0::"+tc.member+"\n"), info)
			if got == nil || got.CurrentBytes == nil || *got.CurrentBytes != 1234 || got.Unlimited != tc.unlimited {
				t.Fatalf("wrong cgroup measurement: %+v", got)
			}
			if tc.unlimited && got.MaxBytes != nil || !tc.unlimited && (got.MaxBytes == nil || *got.MaxBytes != 8192) {
				t.Fatalf("wrong cgroup max: %+v", got)
			}
		})
	}
}
