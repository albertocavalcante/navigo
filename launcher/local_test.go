package launcher

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLocalLaunchAndCloseTemporaryProfile(t *testing.T) {
	local := Local{
		CommandContext: helperCommandContext,
		PollInterval:   time.Millisecond,
	}
	process, err := local.Launch(t.Context(), Options{
		ExecutablePath: os.Args[0],
		InitialURL:     "https://example.test/start",
		StartupTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	profileDir := process.UserDataDir()
	if got, want := process.RemoteURL(), "http://127.0.0.1:43210"; got != want {
		t.Fatalf("RemoteURL() = %q, want %q", got, want)
	}
	// Windows has no Unix permission bits: every directory reports 0777.
	if info, err := os.Stat(profileDir); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o700) {
		t.Fatalf("profile stat = (%v, %v), want mode 0700", info, err)
	}
	if err := process.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(profileDir); !os.IsNotExist(err) {
		t.Fatalf("temporary profile still exists: %v", err)
	}
}

func TestLocalLaunchPreservesConfiguredProfile(t *testing.T) {
	profileDir := filepath.Join(t.TempDir(), "profile")
	local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
	process, err := local.Launch(t.Context(), Options{
		ExecutablePath: os.Args[0],
		UserDataDir:    profileDir,
		StartupTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if err := process.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(profileDir); err != nil {
		t.Fatalf("configured profile was removed: %v", err)
	}
}

func TestProcessCloseIsPromptWhenBrowserCannotBeAsked(t *testing.T) {
	// The helper serves no DevTools endpoint, so only a signal or kill works.
	local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
	process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], StartupTimeout: time.Second})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	start := time.Now()
	if err := process.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 1900*time.Millisecond {
		t.Errorf("Close() took %v, want less than the 2s kill timeout", elapsed)
	}
	if err := process.Close(); err != nil {
		t.Errorf("second Close() error = %v", err)
	}
}

func TestProcessCloseWithLocalChrome(t *testing.T) {
	if os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run against a local Chrome")
	}
	for _, tc := range []struct {
		name       string
		unasked    bool // hide the DevTools endpoint from Close
		cleanExits bool
	}{
		{name: "asked to close", cleanExits: runtime.GOOS == "windows"},
		{name: "endpoint unknown", unasked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			process, err := Local{}.Launch(t.Context(), Options{ExecutablePath: localChrome(t), Headless: true})
			if err != nil {
				t.Fatalf("Launch() error = %v", err)
			}
			profileDir := process.UserDataDir()
			if tc.unasked {
				if err := os.Remove(filepath.Join(profileDir, "DevToolsActivePort")); err != nil {
					t.Errorf("remove DevToolsActivePort: %v", err)
				}
			}
			start := time.Now()
			if err := process.Close(); err != nil {
				t.Errorf("Close() error = %v", err)
			}
			t.Logf("Close() took %v", time.Since(start))
			// Exit status 0 shows the browser shut itself down, not that it was killed.
			if err := process.Wait(); tc.cleanExits && err != nil {
				t.Errorf("Wait() error = %v, want a clean exit", err)
			}
			if _, err := os.Stat(profileDir); !os.IsNotExist(err) {
				t.Errorf("temporary profile still exists: %v", err)
			}
		})
	}
}

func TestProcessCloseAfterExitLeavesTheProfileAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit func(*testing.T, *Process)
	}{
		{name: "closed", exit: func(t *testing.T, p *Process) {
			if err := p.Close(); err != nil {
				t.Fatalf("first Close() error = %v", err)
			}
		}},
		{name: "crashed", exit: func(t *testing.T, p *Process) {
			if err := p.cmd.Process.Kill(); err != nil {
				t.Fatalf("Kill() error = %v", err)
			}
			_ = p.Wait()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profileDir := t.TempDir()
			local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
			process, err := local.Launch(t.Context(), Options{
				ExecutablePath: os.Args[0],
				UserDataDir:    profileDir,
				StartupTimeout: time.Second,
			})
			if err != nil {
				t.Fatalf("Launch() error = %v", err)
			}
			tc.exit(t, process)

			// Stands for the next browser started on the same profile.
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("Listen() error = %v", err)
			}
			defer func() { _ = listener.Close() }()
			contacted := make(chan struct{}, 1)
			go func() {
				conn, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				contacted <- struct{}{}
				_ = conn.Close()
			}()
			_, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatalf("SplitHostPort() error = %v", err)
			}
			endpoint := []byte(port + "\n/devtools/browser/next\n")
			if err := os.WriteFile(filepath.Join(profileDir, "DevToolsActivePort"), endpoint, 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			if err := process.Close(); err != nil {
				t.Errorf("Close() after exit error = %v", err)
			}
			select {
			case <-contacted:
				t.Error("Close() contacted the next browser on the profile")
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

func TestProcessCloseAgainLeavesNextChromeRunning(t *testing.T) {
	if os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run against a local Chrome")
	}
	// Not t.TempDir: its cleanup fails while Windows still holds profile files.
	profileDir, tempErr := os.MkdirTemp("", "navigo-test-profile-")
	if tempErr != nil {
		t.Fatalf("MkdirTemp() error = %v", tempErr)
	}
	t.Cleanup(func() {
		if removeErr := removeAllEventually(profileDir); removeErr != nil {
			t.Errorf("remove profile: %v", removeErr)
		}
	})
	options := Options{ExecutablePath: localChrome(t), UserDataDir: profileDir, Headless: true}
	first, err := Local{}.Launch(t.Context(), options)
	if err != nil {
		t.Fatalf("first Launch() error = %v", err)
	}
	if closeErr := first.Close(); closeErr != nil {
		t.Fatalf("first Close() error = %v", closeErr)
	}
	// Chrome can leave the file behind, and Launch would take it for the new one.
	stale := filepath.Join(profileDir, "DevToolsActivePort")
	if removeErr := os.Remove(stale); removeErr != nil && !os.IsNotExist(removeErr) {
		t.Fatalf("Remove() error = %v", removeErr)
	}
	next, err := Local{}.Launch(t.Context(), options)
	if err != nil {
		t.Fatalf("second Launch() error = %v", err)
	}
	if closeErr := first.Close(); closeErr != nil {
		t.Errorf("repeated Close() error = %v", closeErr)
	}
	exited := make(chan error, 1)
	go func() { exited <- next.Wait() }()
	select {
	case err := <-exited:
		t.Errorf("closing the first browser again ended the next one: %v", err)
	// Chrome can take a few seconds to exit after Browser.close.
	case <-time.After(8 * time.Second):
	}
	if err := next.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func removeAllEventually(dir string) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := os.RemoveAll(dir)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// localChrome returns Chrome's default Windows path, which is not on PATH, and
// defers to discovery elsewhere.
func localChrome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return ""
	}
	return filepath.Join(os.Getenv("ProgramFiles"), "Google", "Chrome", "Application", "chrome.exe")
}

func TestLocalResolveExecutable(t *testing.T) {
	local := Local{}
	resolved, err := local.ResolveExecutable(os.Args[0])
	if err != nil {
		t.Fatalf("ResolveExecutable() error = %v", err)
	}
	if resolved != os.Args[0] {
		t.Fatalf("ResolveExecutable() = %q, want %q", resolved, os.Args[0])
	}
}

func TestParseDevToolsActivePort(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "valid", input: "9222\n/devtools/browser/abc\n", want: "http://127.0.0.1:9222"},
		{name: "missing path", input: "9222\n", wantErr: true},
		{name: "bad port", input: "70000\n/devtools/browser/abc\n", wantErr: true},
		{name: "bad path", input: "9222\n/devtools/page/abc\n", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDevToolsActivePort([]byte(tc.input))
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseDevToolsActivePort() error = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("parseDevToolsActivePort() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLaunchArgsVisibleByDefault(t *testing.T) {
	got := launchArgs("/tmp/profile", Options{InitialURL: "https://example.test", Args: []string{"--lang=en-US"}})
	for _, want := range []string{"--remote-debugging-port=0", "--user-data-dir=/tmp/profile", "--lang=en-US", "https://example.test"} {
		if !slices.Contains(got, want) {
			t.Fatalf("launchArgs() = %q, missing %q", got, want)
		}
	}
	if slices.Contains(got, "--headless=new") {
		t.Fatalf("launchArgs() = %q, unexpectedly headless", got)
	}
}

func TestValidateAdditionalArgs(t *testing.T) {
	for _, arg := range []string{
		"--headless",
		"--headless=old",
		"--remote-debugging-address=0.0.0.0",
		"--remote-debugging-port=9222",
		"--user-data-dir=/tmp/shared",
	} {
		t.Run(arg, func(t *testing.T) {
			if err := validateAdditionalArgs([]string{arg}); err == nil {
				t.Fatalf("validateAdditionalArgs(%q) error = nil", arg)
			}
		})
	}
	if err := validateAdditionalArgs([]string{"--lang=en-US"}); err != nil {
		t.Fatalf("validateAdditionalArgs() error = %v", err)
	}
}

func helperCommandContext(ctx context.Context, _ string, args ...string) *exec.Cmd {
	cmdArgs := []string{"-test.run=TestLocalBrowserHelperProcess", "--"}
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], cmdArgs...)
	cmd.Env = append(os.Environ(), "NAVIGO_HELPER_PROCESS=1")
	return cmd
}

func TestLocalBrowserHelperProcess(t *testing.T) {
	if os.Getenv("NAVIGO_HELPER_PROCESS") != "1" {
		return
	}
	args := os.Args
	separator := slices.Index(args, "--")
	if separator < 0 {
		os.Exit(2)
	}
	var profileDir string
	for _, arg := range args[separator+1:] {
		if strings.HasPrefix(arg, "--user-data-dir=") {
			profileDir = strings.TrimPrefix(arg, "--user-data-dir=")
		}
	}
	if profileDir == "" {
		os.Exit(3)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "DevToolsActivePort"), []byte("43210\n/devtools/browser/test\n"), 0o600); err != nil {
		os.Exit(4)
	}
	// Not select{}: the runtime would report a deadlock and exit at once.
	time.Sleep(time.Minute)
}
