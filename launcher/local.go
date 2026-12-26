package launcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpbrowser "github.com/albertocavalcante/navigo/cdp/proto/browser"
	"github.com/albertocavalcante/navigo/internal/egress"
	"github.com/albertocavalcante/navigo/internal/pipe"
	"github.com/albertocavalcante/navigo/internal/ws"
)

const (
	defaultStartupTimeout = 15 * time.Second
	defaultPollInterval   = 50 * time.Millisecond
	// A browser that has only just started can take seconds to answer.
	closeRequestTimeout = 5 * time.Second
	removeTimeout       = 5 * time.Second
	// lateWrites is how long after a crash the profile can be written to again.
	lateWrites = time.Second
)

// ErrPipeUnsupported reported that [Options.Pipe] could not be used on Windows.
//
// Deprecated: every platform supports a pipe now, and nothing returns it.
var ErrPipeUnsupported = errors.New("remote debugging over a pipe is not supported on this platform")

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
	// Guarded starts the browser the way navigo's Browser.Guard needs it: with
	// what sends requests that cannot be stopped turned off. It uses the profile
	// named Default in UserDataDir and changes it for good, even if the browser
	// then does not start: speculative loading is turned off, and all service
	// workers are removed, also those of extensions. The profile must not be in
	// use or contain links in place of what is changed. It cannot be combined
	// with Pipe, which takes only one connection.
	//
	// Web traffic then goes only through this program, which lets nothing out
	// before Browser.Guard, called in the same program. It makes the connections
	// itself: the proxy of the system is not used, and Args cannot name a proxy
	// or say how host names are resolved.
	Guarded bool
	// DecryptTLS has this program decrypt what a guarded browser sends, so that
	// Browser.Guard asks its rule about every request, also those that Chrome does
	// not report. It needs Guarded.
	//
	// This program is then the server of every HTTPS connection of the browser,
	// with a key that it creates for this one browser and keeps in memory. Nothing
	// is added to a trust store. The browser makes an exception for that key: it
	// ignores all that is wrong with a certificate if the key is in its chain. For
	// others its usual rules stay in place. The exception ends with the browser,
	// but what it has loaded stays in UserDataDir, if that is set.
	//
	// This program connects to the real server and checks its certificate, as
	// crypto/tls does it with the authorities of the system. A connection to a
	// server without a valid one fails, and Args cannot make an exception. Chrome's
	// additional checks, such as its revocation lists and certificate transparency,
	// are not made. Nothing is ever passed on without being decrypted.
	//
	// Servers see TLS and HTTP/1.1 as Go sends them, not Chrome, and some may
	// refuse that. Pages see the certificate of this program as a valid one. There
	// are no client certificates.
	DecryptTLS     bool
	Args           []string
	StartupTimeout time.Duration
	Stdout         io.Writer
	Stderr         io.Writer

	// Pipe connects over --remote-debugging-pipe instead of a port, so no
	// other program on the machine can reach the browser over the network.
	// [Process.Transport] carries the connection and [Process.RemoteURL] is
	// empty. Closing the transport ends the browser. On Windows the browser
	// inherits the pipe as handles, and a context that ends while a message is
	// blocked part way closes the pipe even if none of it was sent.
	Pipe bool
	// MaxMessageSize caps one CDP message over the pipe, in bytes. Zero means
	// 64 MiB. A larger message from the browser closes the pipe, which ends the
	// browser; a larger one to the browser is only refused. It has no effect
	// without Pipe: see [Remote.MaxMessageSize].
	MaxMessageSize int64
}

// Process is a launched local browser. Close terminates only this process and
// removes its user-data directory only when Local created that directory.
type Process struct {
	cmd       *exec.Cmd
	remoteURL string
	// pipe is set only for a browser launched with Options.Pipe.
	pipe *pipe.Conn
	// gate is set only for a browser launched with Options.Guarded.
	gate        *egress.Gate
	userDataDir string
	temporary   bool

	waitOnce sync.Once
	waitErr  error
	exitedAt time.Time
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

// Transport returns the connection to a browser launched with [Options.Pipe],
// for [cdp.NewConn] or navigo.ConnectTransport. It is nil otherwise. A pipe
// serves one client: use the transport for one connection only.
func (p *Process) Transport() cdp.Transport {
	if p == nil || p.pipe == nil {
		return nil
	}
	return p.pipe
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
		_ = p.removeProfile()
	}
	return err
}

// reap waits for the process itself and records that it has exited.
func (p *Process) reap() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
		p.exitedAt = time.Now()
		if p.gate != nil {
			p.gate.Close()
		}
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
			if p.gate != nil {
				// A browser that is interrupted can let go of requests.
				p.gate.Close()
			}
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
	if p.pipe != nil {
		if err := p.pipe.Close(); err != nil && closeErr == nil {
			closeErr = fmt.Errorf("close browser pipe: %w", err)
		}
	}
	if p.temporary {
		if err := p.removeProfile(); err != nil && closeErr == nil {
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
// deliver an interrupt, so there a browser on a pipe has the pipe closed, and
// one on a port is asked over CDP, and killed at once if it cannot be asked.
func (p *Process) requestExit() error {
	if runtime.GOOS != "windows" {
		if err := p.cmd.Process.Signal(os.Interrupt); !isProcessGone(err) {
			return fmt.Errorf("interrupt browser process: %w", err)
		}
		return nil
	}
	if p.pipe != nil {
		// A browser ends itself when its pipe closes. Close reports the error.
		_ = p.pipe.Close()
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

// Launch starts a browser and waits until its CDP discovery endpoint is ready,
// or with [Options.Pipe] until it answers over the pipe.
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
	if opts.DecryptTLS {
		if !opts.Guarded {
			return nil, errors.New("start browser process: DecryptTLS needs Guarded")
		}
		if err := checkDecryptArgs(opts.Args); err != nil {
			return nil, err
		}
	}
	if opts.Guarded {
		if opts.Pipe {
			return nil, errors.New("start browser process: Guarded cannot be used with Pipe")
		}
		args, err := guardedArgs(opts.Args)
		if err != nil {
			return nil, err
		}
		opts.Args = args
	}
	executable, err := l.executable(opts.ExecutablePath)
	if err != nil {
		return nil, err
	}

	profileDir, temporary, err := prepareProfile(opts.UserDataDir)
	if err != nil {
		return nil, err
	}
	var gate *egress.Gate
	cleanup := func() {
		if gate != nil {
			gate.Close()
		}
		if temporary {
			_ = os.RemoveAll(profileDir)
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		cleanup()
		return nil, fmt.Errorf("start browser process: %w", ctxErr)
	}

	if opts.Guarded {
		if guardErr := prepareGuardedProfile(profileDir); guardErr != nil {
			cleanup()
			return nil, guardErr
		}
		gate, err = egress.Open(opts.DecryptTLS)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("start browser process: %w", err)
		}
		opts.Args = append(opts.Args, gate.Switches()...)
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
	var conn *pipe.Conn
	var browserEnds []*os.File
	if opts.Pipe {
		conn, browserEnds, err = attachPipe(cmd, opts.MaxMessageSize)
		if err != nil {
			cleanup()
			return nil, err
		}
	}
	startErr := cmd.Start()
	// The browser has its own copies now. Keeping these open would hide its exit.
	closeFiles(browserEnds)
	if startErr != nil {
		if conn != nil {
			_ = conn.Close()
		}
		cleanup()
		return nil, fmt.Errorf("start browser process: %w", startErr)
	}

	process := &Process{cmd: cmd, pipe: conn, gate: gate, userDataDir: profileDir, temporary: temporary, exited: make(chan struct{}), earlierEndpoint: earlierEndpoint}
	// Notice an exit even when nobody is waiting, so Close knows about it. The
	// profile stays until startup ends: a wrapper may exit before its browser.
	go func() { _ = process.reap() }()
	timeout := opts.StartupTimeout
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	if conn != nil {
		err = waitForPipe(ctx, conn, timeout)
	} else {
		pollInterval := l.PollInterval
		if pollInterval <= 0 {
			pollInterval = defaultPollInterval
		}
		process.remoteURL, err = waitForDevToolsActivePort(ctx, portFile, earlierEndpoint, timeout, pollInterval)
	}
	if err != nil {
		_ = process.Close()
		return nil, err
	}
	if temporary {
		// Remove the profile after an exit that nobody else is waiting for.
		go func() { _ = process.Wait() }()
	}
	return process, nil
}

func closeFiles(files []*os.File) {
	for _, file := range files {
		_ = file.Close()
	}
}

// waitForPipe waits until the browser answers a command, the only sign of
// readiness without a port. It consumes nothing but that answer, which carries
// an id that a cdp.Conn started afterwards has not used yet.
func waitForPipe(ctx context.Context, transport cdp.Transport, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	const id = 1
	request := fmt.Appendf(nil, `{"id":%d,"method":%q}`, id, cdpbrowser.CommandGetVersion)
	// A failed Send that matters makes Read return it, as the Transport
	// contract requires.
	_ = transport.Send(waitCtx, request)
	for {
		data, err := transport.Read(waitCtx)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || isPipeClosedByPeer(err) {
				return fmt.Errorf("wait for the browser to answer: it closed the pipe (the profile may be in use): %w", err)
			}
			return fmt.Errorf("wait for the browser to answer: %w", err)
		}
		var response struct {
			ID    int        `json:"id"`
			Error *cdp.Error `json:"error"`
		}
		if err := json.Unmarshal(data, &response); err != nil {
			return fmt.Errorf("decode the browser's first message: %w", err)
		}
		if response.ID != id {
			continue
		}
		if response.Error != nil {
			return fmt.Errorf("ask the browser for its version: %w", response.Error)
		}
		return nil
	}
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

// removeProfile removes the profile of a browser that has exited. When a browser
// crashes or is killed, its other processes end a little later, and one may save
// its state first, which would bring the profile back.
func (p *Process) removeProfile() error {
	for {
		err := removeProfile(p.userDataDir)
		if err != nil || p.waitErr == nil || time.Since(p.exitedAt) > lateWrites {
			return err
		}
		time.Sleep(defaultPollInterval)
	}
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
	debugging := "--remote-debugging-port=0"
	if opts.Pipe {
		debugging = "--remote-debugging-pipe"
	}
	args := []string{
		debugging,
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
		"--remote-debugging-io-pipes",
		"--remote-debugging-pipe",
		"--remote-debugging-port",
		"--user-data-dir",
	}
	for _, arg := range args {
		if slices.Contains(reserved, switchName(arg)) {
			return fmt.Errorf("browser argument %q is managed by launcher options", arg)
		}
	}
	return nil
}

// switchName returns the name of a switch as "--name", in whichever form Chrome
// accepts it, or "" for another argument.
func switchName(arg string) string {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(arg)), "=")
	prefixes := []string{"--", "-"}
	if runtime.GOOS == "windows" {
		prefixes = append(prefixes, "/")
	}
	for _, prefix := range prefixes {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			return "--" + rest
		}
	}
	return ""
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
