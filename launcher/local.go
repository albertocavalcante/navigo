package launcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpbrowser "github.com/albertocavalcante/navigo/cdp/proto/browser"
	"github.com/albertocavalcante/navigo/internal/ws"
)

const (
	defaultStartupTimeout = 15 * time.Second
	defaultPollInterval   = 50 * time.Millisecond
	// A browser that has only just started can take seconds to answer.
	closeRequestTimeout = 5 * time.Second
	removeTimeout       = 5 * time.Second
)

var errEarlierEndpoint = errors.New("DevToolsActivePort is left from an earlier browser; the profile may be in use")

// Local launches a system-installed Chromium browser with a dedicated CDP
// endpoint. CommandContext and LookPath are optional test seams. The context
// passed to CommandContext is never canceled, so it cannot end the browser.
type Local struct {
	CommandContext func(context.Context, string, ...string) *exec.Cmd
	LookPath       func(string) (string, error)
	PollInterval   time.Duration
}

// Options configures a local browser launch. The browser is visible unless
// Headless is explicitly enabled.
type Options struct {
	ExecutablePath string
	UserDataDir    string
	InitialURL     string
	Headless       bool
	Args           []string
	StartupTimeout time.Duration
	Stdout         io.Writer
	Stderr         io.Writer
}

// Process is a launched local browser. Close terminates only this process and
// removes its user-data directory only when Local created that directory.
type Process struct {
	cmd         *exec.Cmd
	remoteURL   string
	userDataDir string
	temporary   bool

	waitOnce sync.Once
	waitErr  error
	// exited is closed once the browser has exited and been waited for.
	exited chan struct{}
	// earlierEndpoint is the DevToolsActivePort found before the browser
	// started. It describes some other browser, never this one.
	earlierEndpoint []byte
}

// ResolveExecutable returns the explicit or discovered Chrome/Chromium binary
// without starting a process.
func (l Local) ResolveExecutable(explicit string) (string, error) {
	return l.executable(explicit)
}

// RemoteURL returns the HTTP discovery endpoint accepted by [Remote.Connect].
func (p *Process) RemoteURL() string {
	if p == nil {
		return ""
	}
	return p.remoteURL
}

// UserDataDir returns the dedicated browser profile directory.
func (p *Process) UserDataDir() string {
	if p == nil {
		return ""
	}
	return p.userDataDir
}

// Wait waits for the browser process to exit, then removes a temporary profile.
func (p *Process) Wait() error {
	if p == nil || p.cmd == nil {
		return nil
	}
	err := p.reap()
	if p.temporary {
		// Close removes it again and reports the error if this failed.
		_ = removeProfile(p.userDataDir)
	}
	return err
}

// reap waits for the process itself and records that it has exited.
func (p *Process) reap() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
		close(p.exited)
	})
	return p.waitErr
}

// Close terminates the browser process and cleans up a temporary profile.
func (p *Process) Close() error {
	if p == nil {
		return nil
	}
	var closeErr error
	if p.cmd != nil && p.cmd.Process != nil {
		// An exited browser has nothing to ask or kill, and its profile may
		// by now belong to another one.
		if !p.hasExited() {
			if err := p.requestExit(); err != nil {
				closeErr = err
			}
			select {
			case <-p.exited:
			case <-time.After(exitGrace()):
				if err := p.cmd.Process.Kill(); !isProcessGone(err) && closeErr == nil {
					closeErr = fmt.Errorf("kill browser process: %w", err)
				}
			}
		}
		if err := p.reap(); err != nil && !isExpectedProcessExit(err) && closeErr == nil {
			closeErr = fmt.Errorf("wait for browser process: %w", err)
		}
	}
	if p.temporary {
		if err := removeProfile(p.userDataDir); err != nil && closeErr == nil {
			closeErr = fmt.Errorf("remove temporary browser profile: %w", err)
		}
	}
	return closeErr
}

func (p *Process) hasExited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// exitGrace is how long Close waits after requestExit before killing. Windows
// Chrome that has only just started can take over 2s to honor Browser.close.
func exitGrace() time.Duration {
	if runtime.GOOS == "windows" {
		return 5 * time.Second
	}
	return 2 * time.Second
}

// requestExit starts the shutdown that Close then waits for. Windows cannot
// deliver an interrupt, so there the browser is asked over CDP, and killed at
// once if it cannot be asked.
func (p *Process) requestExit() error {
	if runtime.GOOS != "windows" {
		if err := p.cmd.Process.Signal(os.Interrupt); !isProcessGone(err) {
			return fmt.Errorf("interrupt browser process: %w", err)
		}
		return nil
	}
	if p.askToClose() {
		return nil
	}
	if err := p.cmd.Process.Kill(); !isProcessGone(err) {
		return fmt.Errorf("kill browser process: %w", err)
	}
	return nil
}

// askToClose sends Browser.close and reports whether it reached a DevTools
// endpoint. It reads DevToolsActivePort again for the browser's unguessable
// WebSocket path, so another browser that reused the port is never closed.
func (p *Process) askToClose() bool {
	data, err := os.ReadFile(filepath.Join(p.userDataDir, "DevToolsActivePort"))
	if err != nil || isEarlierEndpoint(data, p.earlierEndpoint) {
		return false
	}
	remoteURL, err := parseDevToolsActivePort(data)
	if err != nil {
		return false
	}
	browserPath := strings.TrimSpace(strings.Split(strings.TrimSpace(string(data)), "\n")[1])

	ctx, cancel := context.WithTimeout(context.Background(), closeRequestTimeout)
	defer cancel()
	transport, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(remoteURL, "http")+browserPath)
	if err != nil {
		return false
	}
	conn := cdp.NewConn(transport)
	defer func() { _ = conn.Close() }()
	go func() { _ = conn.Run(ctx) }()
	// The browser may drop the connection before it replies, so an error here
	// does not mean the request was lost.
	_ = cdpbrowser.Close().Do(ctx, conn.RootSession())
	return true
}

// Launch starts a browser and waits until its CDP discovery endpoint is ready.
//
// A DevToolsActivePort already in the profile is ignored, not removed, since
// its browser may still be running. Launch then fails if the new browser hands
// over to that one instead of starting.
//
// ctx bounds startup only: canceling it after Launch returns leaves the browser
// running. End the browser with [Process.Close]. A temporary profile is also
// removed if the browser exits on its own while this program keeps running.
func (l Local) Launch(ctx context.Context, opts Options) (*Process, error) {
	if err := validateAdditionalArgs(opts.Args); err != nil {
		return nil, err
	}
	executable, err := l.executable(opts.ExecutablePath)
	if err != nil {
		return nil, err
	}

	profileDir, temporary, err := prepareProfile(opts.UserDataDir)
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		if temporary {
			_ = os.RemoveAll(profileDir)
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		cleanup()
		return nil, fmt.Errorf("start browser process: %w", ctxErr)
	}

	args := launchArgs(profileDir, opts)
	commandContext := l.CommandContext
	if commandContext == nil {
		commandContext = exec.CommandContext
	}
	portFile := filepath.Join(profileDir, "DevToolsActivePort")
	// A missing or unreadable file leaves nothing to ignore.
	earlierEndpoint, _ := os.ReadFile(portFile)
	cmd := commandContext(context.WithoutCancel(ctx), executable, args...)
	cmd.Stdout = opts.Stdout
	cmd.Stderr = opts.Stderr
	if startErr := cmd.Start(); startErr != nil {
		cleanup()
		return nil, fmt.Errorf("start browser process: %w", startErr)
	}

	process := &Process{cmd: cmd, userDataDir: profileDir, temporary: temporary, exited: make(chan struct{}), earlierEndpoint: earlierEndpoint}
	// Notice an exit even when nobody is waiting, so Close knows about it. The
	// profile stays until startup ends: a wrapper may exit before its browser.
	go func() { _ = process.reap() }()
	timeout := opts.StartupTimeout
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	pollInterval := l.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	remoteURL, err := waitForDevToolsActivePort(ctx, portFile, earlierEndpoint, timeout, pollInterval)
	if err != nil {
		_ = process.Close()
		return nil, err
	}
	process.remoteURL = remoteURL
	if temporary {
		// Remove the profile after an exit that nobody else is waiting for.
		go func() { _ = process.Wait() }()
	}
	return process, nil
}

func (l Local) executable(explicit string) (string, error) {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		info, err := os.Stat(explicit)
		if err != nil {
			return "", fmt.Errorf("stat browser executable: %w", err)
		}
		if info.IsDir() {
			return "", errors.New("browser executable is a directory")
		}
		return explicit, nil
	}

	lookPath := l.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	for _, candidate := range browserCandidates(runtime.GOOS) {
		if filepath.IsAbs(candidate) {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, nil
			}
			continue
		}
		if resolved, err := lookPath(candidate); err == nil {
			return resolved, nil
		}
	}
	return "", errors.New("find browser executable: Chrome or Chromium is not installed")
}

func browserCandidates(goos string) []string {
	switch goos {
	case "darwin":
		return []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Google Chrome Canary.app/Contents/MacOS/Google Chrome Canary",
		}
	case "windows":
		return windowsBrowserCandidates()
	default:
		return []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"}
	}
}

// windowsBrowserCandidates lists the default Chrome and Edge install paths
// before the PATH names: neither installer adds itself to PATH.
func windowsBrowserCandidates() []string {
	chrome := []string{"Google", "Chrome", "Application", "chrome.exe"}
	edge := []string{"Microsoft", "Edge", "Application", "msedge.exe"}
	installs := []struct {
		rootEnv string
		path    []string
	}{
		{"ProgramFiles", chrome},
		{"ProgramFiles(x86)", chrome},
		{"LocalAppData", chrome},
		{"ProgramFiles(x86)", edge},
		{"ProgramFiles", edge},
	}
	var candidates []string
	for _, install := range installs {
		// An unset or relative root would name a file under the working directory.
		if root := os.Getenv(install.rootEnv); filepath.IsAbs(root) {
			candidates = append(candidates, filepath.Join(append([]string{root}, install.path...)...))
		}
	}
	return append(candidates, "chrome.exe", "msedge.exe", "chromium.exe")
}

func prepareProfile(configured string) (string, bool, error) {
	if strings.TrimSpace(configured) == "" {
		dir, err := os.MkdirTemp("", "navigo-profile-")
		if err != nil {
			return "", false, fmt.Errorf("create temporary browser profile: %w", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", false, fmt.Errorf("secure temporary browser profile: %w", err)
		}
		return dir, true, nil
	}

	dir, err := filepath.Abs(configured)
	if err != nil {
		return "", false, fmt.Errorf("resolve browser profile: %w", err)
	}
	if mkdirErr := os.MkdirAll(dir, 0o700); mkdirErr != nil {
		return "", false, fmt.Errorf("create browser profile: %w", mkdirErr)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", false, fmt.Errorf("inspect browser profile: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", false, errors.New("browser profile must be a real directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", false, fmt.Errorf("secure browser profile: %w", err)
	}
	return dir, false, nil
}

// removeProfile retries because on Windows the browser's child processes can
// hold profile files for a moment after the main process has exited.
func removeProfile(dir string) error {
	deadline := time.Now().Add(removeTimeout)
	for {
		err := os.RemoveAll(dir)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(defaultPollInterval)
	}
}

func launchArgs(profileDir string, opts Options) []string {
	args := []string{
		"--remote-debugging-port=0",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
	}
	if opts.Headless {
		args = append(args, "--headless=new")
	}
	args = append(args, opts.Args...)
	if initialURL := strings.TrimSpace(opts.InitialURL); initialURL != "" {
		args = append(args, initialURL)
	}
	return args
}

func validateAdditionalArgs(args []string) error {
	reserved := []string{
		"--headless",
		"--remote-debugging-address",
		"--remote-debugging-port",
		"--user-data-dir",
	}
	for _, arg := range args {
		arg = strings.ToLower(strings.TrimSpace(arg))
		for _, flag := range reserved {
			if arg == flag || strings.HasPrefix(arg, flag+"=") {
				return fmt.Errorf("browser argument %q is managed by launcher options", arg)
			}
		}
	}
	return nil
}

func waitForDevToolsActivePort(ctx context.Context, file string, earlier []byte, timeout, pollInterval time.Duration) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastErr error
	for {
		data, err := os.ReadFile(file)
		switch {
		case err == nil && isEarlierEndpoint(data, earlier):
			lastErr = errEarlierEndpoint
		case err == nil:
			remoteURL, parseErr := parseDevToolsActivePort(data)
			if parseErr == nil {
				return remoteURL, nil
			}
			// Chrome may expose the file before both lines are flushed.
			lastErr = parseErr
		case !errors.Is(err, os.ErrNotExist):
			// Windows refuses a read while Chrome is writing the file.
			lastErr = fmt.Errorf("read DevToolsActivePort: %w", err)
		}
		// Keep polling until the complete file is readable or startup expires.
		select {
		case <-waitCtx.Done():
			if lastErr != nil {
				return "", fmt.Errorf("wait for DevToolsActivePort: %w: %w", waitCtx.Err(), lastErr)
			}
			return "", fmt.Errorf("wait for DevToolsActivePort: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

// isEarlierEndpoint reports that the file still holds what it held before the
// launch. Each browser start writes a new random WebSocket path.
func isEarlierEndpoint(data, earlier []byte) bool {
	return len(earlier) > 0 && bytes.Equal(data, earlier)
}

func parseDevToolsActivePort(data []byte) (string, error) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		return "", errors.New("parse DevToolsActivePort: expected port and browser path")
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port <= 0 || port > 65535 {
		return "", errors.New("parse DevToolsActivePort: invalid port")
	}
	if browserPath := strings.TrimSpace(lines[1]); !strings.HasPrefix(browserPath, "/devtools/browser/") {
		return "", errors.New("parse DevToolsActivePort: invalid browser websocket path")
	}
	return "http://127.0.0.1:" + strconv.Itoa(port), nil
}

// isProcessGone reports that signaling or killing the process needs no
// further action. Once Wait has released the handle, Windows reports EINVAL
// instead of os.ErrProcessDone.
func isProcessGone(err error) bool {
	return err == nil || errors.Is(err, os.ErrProcessDone) ||
		(runtime.GOOS == "windows" && errors.Is(err, syscall.EINVAL))
}

func isExpectedProcessExit(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}
