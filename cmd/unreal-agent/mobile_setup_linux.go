//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The defaults of setup on Linux (3.2).
const (
	mobileSetupDefaultName = "unreal-agent"
	mobileSetupDefaultPort = 8787
)

// mobileSetup runs the steps of 3.2.
func mobileSetup(ctx context.Context, home, name string, port int, output io.Writer) error {
	// 1. Linger keeps the user's services running without a login. Check it
	// first because enable-linger fails without a logind session (ua-mobile)
	// even when linger is already on.
	if out, err := mobileLoginctl(ctx, "show-user", mobileUserName(), "--property=Linger", "--value"); err != nil || strings.TrimSpace(string(out)) != "yes" {
		if _, err := mobileLoginctl(ctx, "enable-linger"); err != nil {
			return fmt.Errorf("loginctl enable-linger に失敗しました。sudo loginctl enable-linger %s を実行してください: %w", mobileUserName(), err)
		}
	}
	// 2. The stopped bridge releases the tailnet state directory for step 4.
	stopped := false
	if _, err := os.Stat(mobileUnitPath(home)); err == nil {
		if err = mobileRunSystemctl(ctx, output, "--user", "stop", mobileUnitName); err != nil {
			return err
		}
		stopped = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// 3.2: a failure of step 3 or 4 leaves no file and starts the stopped unit
	// again.
	abort := func(err error) error {
		if stopped {
			_, _ = mobileSystemctl(context.Background(), "--user", "start", mobileUnitName)
		}
		return err
	}
	// 3. The loopback port must be free before anything is written.
	if err := mobileCheckPort(port); err != nil {
		return abort(fmt.Errorf("127.0.0.1:%d はほかで使われています", port))
	}
	// 4. Join the tailnet once to log in and learn the URL, then close the
	// listen and the tailnet so that the service is the only one using its state
	// directory.
	tailnet, err := newMobileTailnet(home, name, output)
	if err != nil {
		return abort(fmt.Errorf("tailscale: %w", err))
	}
	listener, url, err := tailnet.Listen(ctx)
	if err != nil {
		_ = tailnet.Close()
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return abort(nil)
		}
		return abort(fmt.Errorf("tailscale: %w", err))
	}
	_ = listener.Close()
	_ = tailnet.Close()
	// 5. Write the unit file (3.3).
	if err = mobileWriteUnit(home, name, port); err != nil {
		return err
	}
	// 6. Reload, enable and restart the unit.
	for _, args := range [][]string{
		{"--user", "daemon-reload"},
		{"--user", "enable", mobileUnitName},
		{"--user", "restart", mobileUnitName},
	} {
		if err = mobileRunSystemctl(ctx, output, args...); err != nil {
			return err
		}
	}
	// 7. A new pairing code, as mobile pair does (6.1).
	auth := mobileAuthFor(home)
	code, err := auth.mobilePairCode()
	if err != nil {
		return err
	}
	expires := auth.now().Add(10 * time.Minute)
	err = auth.mobileUpdateState(func(state *mobileState) error {
		state.Pairing = &mobilePairing{CodeHash: mobilePairHash(code), ExpiresAt: expires.UTC()}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output,
		"自動起動を登録しました（unreal-agent-mobile.service）。PC を起動すると、ブリッジが動きます。\n"+
			"接続先の URL: %s\n"+
			"ペアリングコード: %s\n"+
			"期限: %s まで（10分）\n"+
			"iPhone のアプリに、この URL とコードを入れてください。\n",
		url, mobilePairDisplay(code), expires.In(time.Local).Format("15:04"))
	return err
}

// mobileUninstall removes the unit file and prints 3.5 (3.4). The tailscale
// state, the pairing and linger stay.
func mobileUninstall(ctx context.Context, home string, output io.Writer) error {
	path := mobileUnitPath(home)
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_, err = fmt.Fprintln(output, "自動起動は登録されていません")
		return err
	}
	if err := mobileRunSystemctl(ctx, output, "--user", "disable", "--now", mobileUnitName); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := mobileRunSystemctl(ctx, output, "--user", "daemon-reload"); err != nil {
		return err
	}
	_, err := fmt.Fprint(output,
		"自動起動を外しました。Tailscale の状態とペアリングは残しています。\n"+
			"Tailscale の管理画面の端末は、要らなければ消してください。\n")
	return err
}

// mobileRunSystemctl runs one systemctl command and shows its output when it
// fails (3.2).
func mobileRunSystemctl(ctx context.Context, output io.Writer, args ...string) error {
	out, err := mobileSystemctl(ctx, args...)
	if err == nil {
		return nil
	}
	if len(out) > 0 {
		_, _ = output.Write(out)
		if out[len(out)-1] != '\n' {
			_, _ = fmt.Fprintln(output)
		}
	}
	return fmt.Errorf("systemctl %s に失敗しました: %w", strings.Join(args, " "), err)
}

// mobileUnitPath is the unit file of the bridge (3.3).
func mobileUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", mobileUnitName)
}

// mobileWriteUnit writes the unit file of 3.3 with mode 0600, creating its
// directory 0700 when it is missing.
func mobileWriteUnit(home, name string, port int) error {
	path := mobileUnitPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(mobileUnitContent(home, name, port, os.Getenv("PATH"))), 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

// mobileUnitContent builds the unit file of 3.3.
func mobileUnitContent(home, name string, port int, path string) string {
	execStart := strings.Join([]string{
		mobileSystemdValue(filepath.Join(home, ".local", "bin", "unreal-agent"), true),
		"mobile",
		"--port",
		strconv.Itoa(port),
		"--tailscale",
		mobileSystemdValue(name, true),
	}, " ")
	environment := mobileSystemdValue("PATH="+path, false)
	return "[Unit]\n" +
		"Description=Unreal Agent mobile bridge\n" +
		"\n" +
		"[Service]\n" +
		"Type=exec\n" +
		"ExecStart=" + execStart + "\n" +
		"Environment=" + environment + "\n" +
		"KillMode=process\n" +
		"Restart=on-failure\n" +
		"RestartSec=10\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
}

// mobileSystemdValue escapes and, when needed, quotes one value of the unit
// file (3.3): % becomes %%, $ becomes $$ in ExecStart, and \ and " are escaped.
func mobileSystemdValue(value string, exec bool) string {
	quoted := strings.ContainsAny(value, " \t\n\r\"'\\%$")
	escaped := strings.ReplaceAll(value, "%", "%%")
	if exec {
		escaped = strings.ReplaceAll(escaped, "$", "$$")
	}
	escaped = strings.ReplaceAll(escaped, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	if quoted {
		return `"` + escaped + `"`
	}
	return escaped
}

// mobileUserName is the name the linger guidance tells the user to pass (3.2).
func mobileUserName() string {
	if current, err := user.Current(); err == nil && current.Username != "" {
		return current.Username
	}
	return os.Getenv("USER")
}
