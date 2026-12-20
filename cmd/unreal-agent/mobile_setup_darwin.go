//go:build darwin

package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The defaults and fixed values of setup and uninstall (2, 3.1, 3.2).
const (
	mobileSetupDefaultName = "unreal-agent-mac"
	mobileSetupDefaultPort = 8788
	mobileLaunchdLabel     = "unreal-agent-mobile"
)

// The commands of setup and uninstall (6). The tests replace them, so that no
// test calls the real launchctl.
var mobileLaunchctl = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
}

// mobileSetup runs the steps of 3.1.
func mobileSetup(ctx context.Context, home, name string, port int, output io.Writer) error {
	domain := mobileLaunchctlDomain()
	target := mobileLaunchctlTarget()
	plist := mobilePlistPath(home)
	// 2. A loaded bridge is stopped first, and bootout failure ends setup with
	// its output.
	stopped := false
	if _, err := mobileLaunchctl(ctx, "print", target); err == nil {
		if err = mobileRunLaunchctl(ctx, output, "bootout", target); err != nil {
			return err
		}
		stopped = true
	}
	// 3.1: a failure of step 3 or 4 leaves no file and loads the stopped bridge
	// again.
	abort := func(err error) error {
		if stopped {
			_, _ = mobileLaunchctl(context.Background(), "bootstrap", domain, plist)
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
	// 5. Write the plist (3.3).
	if err = mobileWritePlist(home, name, port); err != nil {
		return err
	}
	// 6. Enable and load the bridge.
	if err = mobileRunLaunchctl(ctx, output, "enable", target); err != nil {
		return err
	}
	if err = mobileRunLaunchctl(ctx, output, "bootstrap", domain, plist); err != nil {
		return err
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
		"自動起動を登録しました（unreal-agent-mobile）。Mac にログインすると、ブリッジが動きます。\n"+
			"接続先の URL: %s\n"+
			"ペアリングコード: %s\n"+
			"期限: %s まで（10分）\n"+
			"iPhone のアプリに、この URL とコードを入れてください。\n",
		url, mobilePairDisplay(code), expires.In(time.Local).Format("15:04"))
	return err
}

// mobileUninstall unloads and removes the plist and prints 3.4 (3.2). The
// tailscale state and the pairing stay.
func mobileUninstall(ctx context.Context, home string, output io.Writer) error {
	path := mobilePlistPath(home)
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_, err = fmt.Fprintln(output, "自動起動は登録されていません")
		return err
	}
	target := mobileLaunchctlTarget()
	if _, err := mobileLaunchctl(ctx, "print", target); err == nil {
		if err := mobileRunLaunchctl(ctx, output, "bootout", target); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err := fmt.Fprint(output,
		"自動起動を外しました。Tailscale の状態とペアリングは残しています。\n"+
			"Tailscale の管理画面の端末は、要らなければ消してください。\n")
	return err
}

// mobileRunLaunchctl runs one launchctl command and shows its output when it
// fails (3.1).
func mobileRunLaunchctl(ctx context.Context, output io.Writer, args ...string) error {
	out, err := mobileLaunchctl(ctx, args...)
	if err == nil {
		return nil
	}
	if len(out) > 0 {
		_, _ = output.Write(out)
		if out[len(out)-1] != '\n' {
			_, _ = fmt.Fprintln(output)
		}
	}
	return fmt.Errorf("launchctl %s に失敗しました: %w", strings.Join(args, " "), err)
}

// mobilePlistPath is the plist of the bridge (3.1).
func mobilePlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", mobileLaunchdLabel+".plist")
}

// mobileLaunchctlDomain is the launchd domain of the user (3.1).
func mobileLaunchctlDomain() string {
	return "gui/" + strconv.Itoa(os.Getuid())
}

// mobileLaunchctlTarget is the launchctl target of the bridge (3.1).
func mobileLaunchctlTarget() string {
	return mobileLaunchctlDomain() + "/" + mobileLaunchdLabel
}

// mobileWritePlist writes the plist of 3.3 with mode 0600, creating its two
// directories 0700 when they are missing.
func mobileWritePlist(home, name string, port int) error {
	path := mobilePlistPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(home, "Library", "Logs"), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(mobilePlistContent(home, name, port, os.Getenv("PATH"), os.Getenv("LANG"))), 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

// mobilePlistContent builds the plist of 3.3.
func mobilePlistContent(home, name string, port int, path, lang string) string {
	var plist strings.Builder
	plist.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	plist.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	plist.WriteString("<plist version=\"1.0\">\n")
	plist.WriteString("<dict>\n")
	plist.WriteString("\t<key>Label</key>\n")
	plist.WriteString("\t<string>" + mobileLaunchdLabel + "</string>\n")
	plist.WriteString("\t<key>ProgramArguments</key>\n")
	plist.WriteString("\t<array>\n")
	plist.WriteString("\t\t<string>" + mobilePlistText(filepath.Join(home, ".local", "bin", "unreal-mobile")) + "</string>\n")
	plist.WriteString("\t\t<string>--port</string>\n")
	plist.WriteString("\t\t<string>" + strconv.Itoa(port) + "</string>\n")
	plist.WriteString("\t\t<string>--tailscale</string>\n")
	plist.WriteString("\t\t<string>" + mobilePlistText(name) + "</string>\n")
	plist.WriteString("\t</array>\n")
	plist.WriteString("\t<key>EnvironmentVariables</key>\n")
	plist.WriteString("\t<dict>\n")
	plist.WriteString("\t\t<key>PATH</key>\n")
	plist.WriteString("\t\t<string>" + mobilePlistText(path) + "</string>\n")
	if lang != "" {
		plist.WriteString("\t\t<key>LANG</key>\n")
		plist.WriteString("\t\t<string>" + mobilePlistText(lang) + "</string>\n")
	}
	plist.WriteString("\t</dict>\n")
	plist.WriteString("\t<key>WorkingDirectory</key>\n")
	plist.WriteString("\t<string>" + mobilePlistText(home) + "</string>\n")
	plist.WriteString("\t<key>RunAtLoad</key>\n")
	plist.WriteString("\t<true/>\n")
	plist.WriteString("\t<key>KeepAlive</key>\n")
	plist.WriteString("\t<dict>\n")
	plist.WriteString("\t\t<key>SuccessfulExit</key>\n")
	plist.WriteString("\t\t<false/>\n")
	plist.WriteString("\t</dict>\n")
	plist.WriteString("\t<key>ThrottleInterval</key>\n")
	plist.WriteString("\t<integer>10</integer>\n")
	plist.WriteString("\t<key>AbandonProcessGroup</key>\n")
	plist.WriteString("\t<true/>\n")
	plist.WriteString("\t<key>StandardOutPath</key>\n")
	plist.WriteString("\t<string>" + mobilePlistText(filepath.Join(home, "Library", "Logs", "unreal-agent-mobile.log")) + "</string>\n")
	plist.WriteString("\t<key>StandardErrorPath</key>\n")
	plist.WriteString("\t<string>" + mobilePlistText(filepath.Join(home, "Library", "Logs", "unreal-agent-mobile.log")) + "</string>\n")
	plist.WriteString("</dict>\n")
	plist.WriteString("</plist>\n")
	return plist.String()
}

// mobilePlistText escapes one value of the plist (3.3).
func mobilePlistText(value string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(value))
	return escaped.String()
}
