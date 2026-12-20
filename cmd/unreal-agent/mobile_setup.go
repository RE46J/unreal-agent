//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os/exec"
	"strconv"
)

// The fixed values of setup and uninstall (3.2, 3.4). The defaults of the name
// and the port live with each OS.
const (
	mobileUnitName = "unreal-agent-mobile.service"
)

// The commands of setup and uninstall (6). The tests replace them, so that no
// test calls the real systemctl, loginctl or a busy port.
var (
	mobileSystemctl = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	}
	mobileLoginctl = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "loginctl", args...).CombinedOutput()
	}
	mobileCheckPort = func(port int) error {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			return err
		}
		return listener.Close()
	}
)

// mobileRunSetup runs `unreal-agent mobile setup [--name <名前>] [--port <n>]`
// (3.2).
func mobileRunSetup(ctx context.Context, home string, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("unreal-agent mobile setup", flag.ContinueOnError)
	flags.SetOutput(output)
	name := flags.String("name", mobileSetupDefaultName, "tailnet device name")
	port := flags.Int("port", mobileSetupDefaultPort, "bridge port")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New(mobileUsage)
	}
	return mobileSetup(ctx, home, *name, *port, output)
}

// mobileRunUninstall runs `unreal-agent mobile uninstall` (3.4).
func mobileRunUninstall(ctx context.Context, home string, args []string, output io.Writer) error {
	if len(args) != 0 {
		return errors.New(mobileUsage)
	}
	return mobileUninstall(ctx, home, output)
}
