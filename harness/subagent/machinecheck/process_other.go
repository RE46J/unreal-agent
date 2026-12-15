//go:build !(linux || darwin)

package machinecheck

import (
	"os/exec"
	"time"
)

// isolate leaves the check command on its own on this platform; the child's
// stop still ends it through Cancel and WaitDelay.
func isolate(cmd *exec.Cmd) { cmd.WaitDelay = 5 * time.Second }

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
