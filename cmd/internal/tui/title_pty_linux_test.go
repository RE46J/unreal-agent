//go:build linux

package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A signal cancels the context Run writes with; the terminal still gets its
// title back before it leaves the alternate screen.
func TestTerminalRestoresTitleAfterCancellation(t *testing.T) {
	if os.Getenv("UA_TITLE_PTY_HELPER") == "1" {
		ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
		defer stop()
		theme := Theme{Plain: true}
		if err := Terminal(ctx, Config{Client: newFake(), ID: "jh", Theme: &theme}); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		return
	}
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	if err = unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 100}); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTerminalRestoresTitleAfterCancellation$")
	cmd.Env = append(os.Environ(), "UA_TITLE_PTY_HELPER=1", "NO_COLOR=1", "TERM=xterm-256color")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	var raw strings.Builder
	buffer := make([]byte, 4096)
	read := func() {
		n, _ := unix.Read(fd, buffer)
		if n > 0 {
			raw.Write(buffer[:n])
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(raw.String(), "\x1b]0;[1]jh\x07") {
		if time.Now().After(deadline) {
			t.Fatalf("title not written: %q", raw.String())
		}
		read()
		time.Sleep(time.Millisecond)
	}
	if err = cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled terminal hung")
	}
	for {
		n, _ := unix.Read(fd, buffer)
		if n <= 0 {
			break
		}
		raw.Write(buffer[:n])
	}
	out := raw.String()
	push, title := strings.Index(out, titlePush), strings.Index(out, "\x1b]0;[1]jh\x07")
	if push < 0 || push > title {
		t.Fatalf("title written before saving the terminal's own: %q", out[:min(len(out), 200)])
	}
	restore, leave := strings.Index(out, "\x1b]0;\x07"+titlePop), strings.Index(out, "\x1b[?1049l")
	if restore < 0 || leave < restore || strings.Count(out, titlePop) != 1 {
		t.Fatalf("title not restored before leaving the screen: %q", out[max(0, len(out)-200):])
	}
}
