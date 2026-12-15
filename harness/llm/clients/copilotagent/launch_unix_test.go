//go:build linux || darwin

package copilotagent

import (
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

const (
	// fakeFIFOEnv names a FIFO that the fake CLI's child holds open for
	// writing while it lives, so the test sees its end as EOF.
	fakeFIFOEnv = "COPILOTAGENT_FIFO"
	// fakeIgnoreTermEnv makes the fake CLI and its child ignore SIGTERM.
	fakeIgnoreTermEnv = "COPILOTAGENT_IGNORE_TERM"
)

func init() {
	// stubborn starts a child in its process group, never answers and stays
	// after stdin ends, until a signal ends it.
	fakeScenarios["stubborn"] = func(f *fakeCLI) int {
		ignoreTermIfAsked()
		if !f.handshake(protocolVersion) {
			return f.failf("no connect")
		}
		self, err := os.Executable()
		if err != nil {
			return f.failf("executable: %v", err)
		}
		child := exec.Command(self)
		child.Env = append(os.Environ(), fakeScenarioEnv+"=group_child", fakeRecordEnv+"=", fakeLogEnv+"=")
		if err := child.Start(); err != nil {
			return f.failf("child: %v", err)
		}
		for f.next() != nil {
		}
		time.Sleep(time.Hour)
		return 0
	}
	fakeScenarios["group_child"] = func(f *fakeCLI) int {
		ignoreTermIfAsked()
		fifo, err := os.OpenFile(os.Getenv(fakeFIFOEnv), os.O_WRONLY, 0)
		if err != nil {
			return f.failf("fifo: %v", err)
		}
		defer fifo.Close()
		time.Sleep(time.Hour)
		return 0
	}
}

func ignoreTermIfAsked() {
	if os.Getenv(fakeIgnoreTermEnv) != "" {
		signal.Ignore(syscall.SIGTERM)
	}
}

func TestCloseStopsTheProcessGroup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		ignoreTerm bool
	}{
		{"SIGTERM ends it", false},
		{"SIGTERM is ignored", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fifo := filepath.Join(t.TempDir(), "child.fifo")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			env := []string{fakeFIFOEnv + "=" + fifo}
			if tc.ignoreTerm {
				env = append(env, fakeIgnoreTermEnv+"=1")
			}
			l, files := fakeLaunch(t, "stubborn", env...)
			l.shutdownWait, l.exitGrace = 10*time.Millisecond, 50*time.Millisecond
			type openResult struct {
				file *os.File
				err  error
			}
			opened := make(chan openResult, 1)
			go func() {
				// Opening for reading returns once the child opens for writing.
				f, err := os.OpenFile(fifo, os.O_RDONLY, 0)
				opened <- openResult{f, err}
			}()
			p, err := start(t.Context(), l)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(p.close)
			open := receive(t, opened, "the CLI's child to start")
			if open.err != nil {
				t.Fatal(open.err)
			}
			child := open.file
			defer child.Close()

			p.close()
			select {
			case <-p.done():
			default:
				t.Fatal("close returned before the CLI exited")
			}
			// EOF: no process holds the FIFO for writing, so the child is gone.
			ended := make(chan error, 1)
			go func() {
				_, err := io.Copy(io.Discard, child)
				ended <- err
			}()
			if err := receive(t, ended, "the CLI's child to end"); err != nil {
				t.Fatal(err)
			}
			if got := files.readLog(t); !slices.Equal(got, []string{methodConnect}) {
				t.Fatalf("the CLI saw %q", got)
			}
		})
	}
}

// receive returns the next value from ch. Its bound only turns a hang into a
// failure; passing never depends on it.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("no sign of %s within a minute", what)
		panic("unreachable")
	}
}
