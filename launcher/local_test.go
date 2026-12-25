package launcher

import (
	"context"
	"errors"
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
			process, err := Local{}.Launch(t.Context(), Options{Headless: true})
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

func TestWaitRemovesProfileWrittenAfterCrash(t *testing.T) {
	local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
	process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], StartupTimeout: time.Second})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if err := process.cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill() error = %v", err)
	}

	// Stands for Chrome's network process, which outlives the main one.
	<-process.exited
	written := make(chan error, 1)
	time.AfterFunc(300*time.Millisecond, func() {
		written <- os.MkdirAll(filepath.Join(process.UserDataDir(), "Default", "Cache"), 0o700)
	})
	_ = process.Wait()
	if err := <-written; err != nil {
		t.Fatalf("write to the profile: %v", err)
	}
	if _, err := os.Stat(process.UserDataDir()); !os.IsNotExist(err) {
		t.Errorf("temporary profile still exists: %v", err)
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
	options := Options{UserDataDir: profileDir, Headless: true}
	first, err := Local{}.Launch(t.Context(), options)
	if err != nil {
		t.Fatalf("first Launch() error = %v", err)
	}
	if closeErr := first.Close(); closeErr != nil {
		t.Fatalf("first Close() error = %v", closeErr)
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

func TestLocalLaunchContextBoundsStartupOnly(t *testing.T) {
	// helperCommandContext uses exec.CommandContext, like a caller's own seam might.
	local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
	ctx, cancel := context.WithCancel(t.Context())
	process, err := local.Launch(ctx, Options{ExecutablePath: os.Args[0], StartupTimeout: time.Second})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	cancel()
	requireStillRunning(t, process)
	if err := process.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(process.UserDataDir()); !os.IsNotExist(err) {
		t.Fatalf("temporary profile still exists: %v", err)
	}
}

func TestLocalLaunchCanceledContextStartsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var started bool
	local := Local{CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		started = true
		return helperCommandContext(ctx, name, args...)
	}}
	_, err := local.Launch(ctx, Options{ExecutablePath: os.Args[0], StartupTimeout: time.Second})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Launch() error = %v, want context.Canceled", err)
	}
	if started {
		t.Fatal("Launch() built a browser command for a canceled context")
	}
}

func TestProcessExitOnItsOwnRemovesTemporaryProfile(t *testing.T) {
	local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
	process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], StartupTimeout: time.Second})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	// Stands for a crash or a user quitting: neither Close nor Wait is called.
	if err := process.cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill() error = %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(process.UserDataDir()); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			_ = process.Close()
			t.Fatal("temporary profile still exists after the browser exited")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := process.Close(); err != nil {
		t.Fatalf("Close() after exit error = %v", err)
	}
}

func TestLocalLaunchKeepsProfileWhenWrapperExitsDuringStartup(t *testing.T) {
	// Stands for a wrapper that exits at once, leaving its browser to report
	// the endpoint a little later.
	written := make(chan error, 1)
	local := Local{
		CommandContext: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			var profileDir string
			for _, arg := range args {
				if dir, found := strings.CutPrefix(arg, "--user-data-dir="); found {
					profileDir = dir
				}
			}
			time.AfterFunc(500*time.Millisecond, func() {
				written <- os.WriteFile(filepath.Join(profileDir, "DevToolsActivePort"), []byte("43210\n/devtools/browser/test\n"), 0o600)
			})
			return exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
		},
		PollInterval: time.Millisecond,
	}
	process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], StartupTimeout: 5 * time.Second})
	if writeErr := <-written; writeErr != nil {
		t.Fatalf("write DevToolsActivePort: %v", writeErr)
	}
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if err := process.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func TestLocalChromeOutlivesLaunchContext(t *testing.T) {
	if os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run against a local Chrome")
	}
	ctx, cancel := context.WithCancel(t.Context())
	process, err := Local{}.Launch(ctx, Options{Headless: true})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	cancel()
	requireStillRunning(t, process)
	if err := process.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

// requireStillRunning fails if the browser exits shortly after this call.
func requireStillRunning(t *testing.T, process *Process) {
	t.Helper()
	exited := make(chan error, 1)
	go func() { exited <- process.Wait() }()
	select {
	case err := <-exited:
		_ = process.Close()
		t.Fatalf("browser exited after the launch context was canceled: %v", err)
	case <-time.After(time.Second):
	}
}

func TestLocalLaunchIgnoresEndpointLeftByEarlierBrowser(t *testing.T) {
	profileDir := t.TempDir()
	file := filepath.Join(profileDir, "DevToolsActivePort")
	if err := os.WriteFile(file, []byte("1\n/devtools/browser/earlier\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
	process, err := local.Launch(t.Context(), Options{
		ExecutablePath: os.Args[0],
		UserDataDir:    profileDir,
		StartupTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if got, want := process.RemoteURL(), "http://127.0.0.1:43210"; got != want {
		t.Errorf("RemoteURL() = %q, want %q", got, want)
	}
	if err := process.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

// A browser that writes no endpoint of its own, as when it hands over to one
// already running on the profile, must neither borrow nor disturb that one.
func TestLocalLaunchLeavesAnotherBrowsersEndpointAlone(t *testing.T) {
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
	profileDir := t.TempDir()
	file := filepath.Join(profileDir, "DevToolsActivePort")
	endpoint := port + "\n/devtools/browser/other\n"
	if writeErr := os.WriteFile(file, []byte(endpoint), 0o600); writeErr != nil {
		t.Fatalf("WriteFile() error = %v", writeErr)
	}

	local := Local{CommandContext: silentCommandContext, PollInterval: time.Millisecond}
	process, err := local.Launch(t.Context(), Options{
		ExecutablePath: os.Args[0],
		UserDataDir:    profileDir,
		StartupTimeout: 500 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		_ = process.Close()
		t.Fatalf("Launch() error = %v, want context.DeadlineExceeded", err)
	}
	if got, readErr := os.ReadFile(file); readErr != nil || string(got) != endpoint {
		t.Errorf("DevToolsActivePort = (%q, %v), want it untouched", got, readErr)
	}
	select {
	case <-contacted:
		t.Error("Launch() contacted the other browser")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestLocalChromeRelaunchesOnUsedProfile(t *testing.T) {
	if os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run against a local Chrome")
	}
	for _, tc := range []struct {
		name string
		end  func(*testing.T, *Process)
	}{
		{name: "after Close", end: func(t *testing.T, p *Process) {
			if err := p.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
		}},
		{name: "after a crash", end: func(t *testing.T, p *Process) {
			if err := p.cmd.Process.Kill(); err != nil {
				t.Fatalf("Kill() error = %v", err)
			}
			_ = p.Wait()
		}},
		{name: "while still running", end: func(*testing.T, *Process) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := Options{UserDataDir: chromeProfile(t), Headless: true}
			first, err := Local{}.Launch(t.Context(), options)
			if err != nil {
				t.Fatalf("first Launch() error = %v", err)
			}
			t.Cleanup(func() { _ = first.Close() })
			running := tc.name == "while still running"
			tc.end(t, first)

			options.StartupTimeout = 10 * time.Second
			next, err := Local{}.Launch(t.Context(), options)
			if err != nil {
				if !running {
					t.Fatalf("second Launch() error = %v", err)
				}
				t.Logf("second Launch() on a busy profile: %v", err)
			} else {
				t.Cleanup(func() { _ = next.Close() })
				if next.RemoteURL() == first.RemoteURL() {
					t.Errorf("second Launch() returned the first browser's endpoint %s", next.RemoteURL())
				}
				if _, err := (Remote{}).Discover(t.Context(), next.RemoteURL()); err != nil {
					t.Errorf("Discover(next) error = %v", err)
				}
			}
			if running {
				if _, err := (Remote{}).Discover(t.Context(), first.RemoteURL()); err != nil {
					t.Errorf("the first browser stopped answering: %v", err)
				}
			}
		})
	}
}

// chromeProfile returns a profile directory for a real browser. It is not
// t.TempDir, whose cleanup fails while Windows still holds profile files.
func chromeProfile(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "navigo-test-profile-")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() {
		if removeErr := removeAllEventually(dir); removeErr != nil {
			t.Errorf("remove profile: %v", removeErr)
		}
	})
	return dir
}

func silentCommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := helperCommandContext(ctx, name, args...)
	cmd.Env = append(cmd.Env, "NAVIGO_HELPER_SILENT=1")
	return cmd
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

func TestBrowserCandidatesWindows(t *testing.T) {
	// Roots must be absolute on whichever host runs the test.
	programFiles, programFilesX86, localAppData := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("ProgramFiles", programFiles)
	t.Setenv("ProgramFiles(x86)", programFilesX86)
	t.Setenv("LocalAppData", localAppData)
	chrome := func(root string) string {
		return filepath.Join(root, "Google", "Chrome", "Application", "chrome.exe")
	}
	edge := func(root string) string {
		return filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe")
	}
	want := []string{
		chrome(programFiles),
		chrome(programFilesX86),
		chrome(localAppData),
		edge(programFilesX86),
		edge(programFiles),
		"chrome.exe", "msedge.exe", "chromium.exe",
	}
	if got := browserCandidates("windows"); !slices.Equal(got, want) {
		t.Fatalf("browserCandidates(windows) = %q, want %q", got, want)
	}
}

func TestBrowserCandidatesWindowsWithoutUsableRoots(t *testing.T) {
	// Neither may turn into a path relative to the working directory.
	for _, root := range []string{"", "relative"} {
		for _, name := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
			t.Setenv(name, root)
		}
		want := []string{"chrome.exe", "msedge.exe", "chromium.exe"}
		if got := browserCandidates("windows"); !slices.Equal(got, want) {
			t.Errorf("browserCandidates(windows) with root %q = %q, want %q", root, got, want)
		}
	}
}

// Proves discovery against a real installation, without any PATH entry.
func TestResolveExecutableFindsInstalledBrowserOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" || os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 on Windows with Chrome or Edge installed")
	}
	local := Local{LookPath: func(string) (string, error) { return "", exec.ErrNotFound }}
	resolved, err := local.ResolveExecutable("")
	if err != nil {
		t.Fatalf("ResolveExecutable() error = %v", err)
	}
	t.Logf("found %s", resolved)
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

func TestWaitForDevToolsActivePortOutlastsReadErrors(t *testing.T) {
	// A directory in the file's place makes every read fail.
	file := filepath.Join(t.TempDir(), "DevToolsActivePort")
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	replaced := make(chan error, 1)
	time.AfterFunc(200*time.Millisecond, func() {
		// Windows refuses both steps while a poll holds the directory open.
		deadline := time.Now().Add(3 * time.Second)
		for {
			err := os.RemoveAll(file)
			if err == nil {
				err = os.WriteFile(file, []byte("43210\n/devtools/browser/test\n"), 0o600)
			}
			if err == nil || time.Now().After(deadline) {
				replaced <- err
				return
			}
			time.Sleep(time.Millisecond)
		}
	})

	got, err := waitForDevToolsActivePort(t.Context(), file, nil, 5*time.Second, time.Millisecond)
	if replaceErr := <-replaced; replaceErr != nil {
		t.Fatalf("replace directory: %v", replaceErr)
	}
	if err != nil {
		t.Fatalf("waitForDevToolsActivePort() error = %v", err)
	}
	if want := "http://127.0.0.1:43210"; got != want {
		t.Fatalf("waitForDevToolsActivePort() = %q, want %q", got, want)
	}
}

func TestWaitForDevToolsActivePortReportsLastReadError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "DevToolsActivePort")
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	_, err := waitForDevToolsActivePort(t.Context(), file, nil, 100*time.Millisecond, time.Millisecond)
	var pathErr *os.PathError
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &pathErr) {
		t.Fatalf("waitForDevToolsActivePort() error = %v, want the deadline and the read error", err)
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
		"--remote-debugging-pipe",
		"--remote-debugging-io-pipes=3,4",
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
	if mode := os.Getenv("NAVIGO_HELPER_PIPE"); mode != "" {
		serveHelperPipe(mode)
	}
	if os.Getenv("NAVIGO_HELPER_SILENT") != "1" {
		if err := os.WriteFile(filepath.Join(profileDir, "DevToolsActivePort"), []byte("43210\n/devtools/browser/test\n"), 0o600); err != nil {
			os.Exit(4)
		}
	}
	// Not select{}: the runtime would report a deadlock and exit at once.
	time.Sleep(time.Minute)
}
