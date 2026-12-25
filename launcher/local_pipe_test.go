//go:build !windows

package launcher

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	"github.com/albertocavalcante/navigo/internal/pipe"
)

// pipeHelperCommandContext runs the test binary as a browser speaking CDP over
// descriptors 3 and 4; see serveHelperPipe for the modes.
func pipeHelperCommandContext(mode string) func(context.Context, string, ...string) *exec.Cmd {
	return func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := helperCommandContext(ctx, name, args...)
		cmd.Env = append(cmd.Env, "NAVIGO_HELPER_PIPE="+mode)
		return cmd
	}
}

func launchPipeHelper(t *testing.T, mode string, opts Options) (*Process, error) {
	t.Helper()
	opts.ExecutablePath, opts.Pipe = os.Args[0], true
	if opts.StartupTimeout == 0 {
		opts.StartupTimeout = 10 * time.Second
	}
	return Local{CommandContext: pipeHelperCommandContext(mode)}.Launch(t.Context(), opts)
}

// runPipeConn runs a cdp.Conn over the browser's pipe and reports why it ended.
func runPipeConn(t *testing.T, process *Process) (*cdp.Conn, <-chan error) {
	t.Helper()
	conn := cdp.NewConn(process.Transport())
	ran := make(chan error, 1)
	go func() { ran <- conn.Run(context.Background()) }()
	t.Cleanup(func() { _ = conn.Close() })
	return conn, ran
}

func call(t *testing.T, conn *cdp.Conn, method string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var result struct{ Value string }
	err := conn.RootSession().Call(ctx, method, nil, &result)
	return result.Value, err
}

func TestLocalLaunchOverAPipe(t *testing.T) {
	process, err := launchPipeHelper(t, "serve", Options{})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	defer func() { _ = process.Close() }()
	if got := process.RemoteURL(); got != "" {
		t.Errorf("RemoteURL() = %q, want none", got)
	}
	conn, _ := runPipeConn(t, process)

	// The helper writes this reply in several pieces.
	got, err := call(t, conn, "Test.large")
	if err != nil || len(got) != 4<<20 {
		t.Fatalf("Test.large = (%d bytes, %v), want 4 MiB", len(got), err)
	}
	if err := process.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	if _, err := os.Stat(process.UserDataDir()); !os.IsNotExist(err) {
		t.Errorf("temporary profile still exists: %v", err)
	}
}

// Nothing reads here, so only Close can release the pipe's descriptors.
func TestLocalPipeCloseReleasesTheTransport(t *testing.T) {
	process, err := launchPipeHelper(t, "serve", Options{})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if err := process.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// io.EOF marks a transport closed here; one left open would get EPIPE.
	if err := process.Transport().Send(t.Context(), []byte("{}")); !errors.Is(err, io.EOF) {
		t.Errorf("Send() after Close() error = %v, want the closed transport", err)
	}
}

func TestLocalPipeBrowserExitingInTheMiddleOfAMessage(t *testing.T) {
	process, err := launchPipeHelper(t, "serve", Options{})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	defer func() { _ = process.Close() }()
	conn, ran := runPipeConn(t, process)

	if _, err := call(t, conn, "Test.cutOff"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Call() error = %v, want io.ErrUnexpectedEOF", err)
	}
	select {
	case err := <-ran:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Run() error = %v, want io.ErrUnexpectedEOF", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run() did not return after the browser exited")
	}
}

func TestLocalPipeMessageLimit(t *testing.T) {
	process, err := launchPipeHelper(t, "serve", Options{MaxMessageSize: 1 << 20})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	defer func() { _ = process.Close() }()
	conn, _ := runPipeConn(t, process)

	if _, err := call(t, conn, "Test.large"); !errors.Is(err, pipe.ErrMessageTooLarge) {
		t.Errorf("Call() error = %v, want ErrMessageTooLarge", err)
	}
}

func TestLocalPipeStartupFailures(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		timeout time.Duration
		want    error
		text    string
	}{
		{mode: "exit", want: io.EOF, text: "profile may be in use"},
		{mode: "silent", timeout: 500 * time.Millisecond, want: context.DeadlineExceeded},
		{mode: "refuse", text: "no such method"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var profileDir string
			local := Local{CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				for _, arg := range args {
					if dir, found := strings.CutPrefix(arg, "--user-data-dir="); found {
						profileDir = dir
					}
				}
				return pipeHelperCommandContext(tc.mode)(ctx, name, args...)
			}}
			timeout := tc.timeout
			if timeout == 0 {
				timeout = 10 * time.Second
			}
			process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], Pipe: true, StartupTimeout: timeout})
			if err == nil {
				_ = process.Close()
				t.Fatal("Launch() error = nil")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("Launch() error = %v, want %v", err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.text) {
				t.Errorf("Launch() error = %v, want it to mention %q", err, tc.text)
			}
			if _, statErr := os.Stat(profileDir); !os.IsNotExist(statErr) {
				t.Errorf("temporary profile still exists: %v", statErr)
			}
		})
	}
}

func TestLocalPipeRefusesACommandWithExtraFiles(t *testing.T) {
	local := Local{CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := pipeHelperCommandContext("serve")(ctx, name, args...)
		cmd.ExtraFiles = []*os.File{os.Stderr}
		return cmd
	}}
	process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], Pipe: true})
	if err == nil {
		_ = process.Close()
		t.Fatal("Launch() error = nil")
	}
	if !strings.Contains(err.Error(), "descriptors 3 and 4") {
		t.Errorf("Launch() error = %v", err)
	}
}

func TestPortLaunchHasNoTransport(t *testing.T) {
	local := Local{CommandContext: helperCommandContext, PollInterval: time.Millisecond}
	process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], StartupTimeout: time.Second})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	defer func() { _ = process.Close() }()
	if got := process.Transport(); got != nil {
		t.Errorf("Transport() = %v, want nil", got)
	}
}

func TestLaunchArgsPipeReplacesThePort(t *testing.T) {
	got := launchArgs("/tmp/profile", Options{Pipe: true})
	if !slices.Contains(got, "--remote-debugging-pipe") {
		t.Errorf("launchArgs() = %q, missing --remote-debugging-pipe", got)
	}
	for _, arg := range got {
		if strings.HasPrefix(arg, "--remote-debugging-port") {
			t.Errorf("launchArgs() = %q, still opens a port", got)
		}
	}
}

// serveHelperPipe is the browser side of the pipe in the helper process.
func serveHelperPipe(mode string) {
	in, out := os.NewFile(3, "in"), os.NewFile(4, "out")
	if mode == "exit" {
		os.Exit(0)
	}
	reader := bufio.NewReader(in)
	for {
		message, err := reader.ReadBytes(0)
		if err != nil {
			os.Exit(0) // the pipe closed, which ends a real browser too
		}
		var request struct {
			ID     int
			Method string
		}
		if json.Unmarshal(message[:len(message)-1], &request) != nil {
			os.Exit(5)
		}
		response := map[string]any{"id": request.ID, "result": map[string]string{}}
		switch {
		case mode == "silent":
			continue
		case mode == "refuse":
			response = map[string]any{"id": request.ID, "error": map[string]any{"code": -32601, "message": "no such method"}}
		case request.Method == "Test.large":
			response["result"] = map[string]string{"value": strings.Repeat("a", 4<<20)}
		case request.Method == "Test.cutOff":
			_, _ = io.WriteString(out, `{"id":`)
			os.Exit(0)
		}
		data, err := json.Marshal(response)
		if err != nil {
			os.Exit(6)
		}
		data = append(data, 0)
		for piece := range slices.Chunk(data, 1<<20) {
			if _, err := out.Write(piece); err != nil {
				os.Exit(0)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

func TestLocalChromeOverAPipe(t *testing.T) {
	if os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run against a local Chrome")
	}
	launch := func(t *testing.T, profileDir string) *Process {
		t.Helper()
		process, err := Local{}.Launch(t.Context(), Options{UserDataDir: profileDir, Headless: true, Pipe: true})
		if err != nil {
			t.Fatalf("Launch() error = %v", err)
		}
		t.Cleanup(func() { _ = process.Close() })
		return process
	}
	requireExit := func(t *testing.T, process *Process) error {
		t.Helper()
		exited := make(chan error, 1)
		go func() { exited <- process.Wait() }()
		select {
		case err := <-exited:
			return err
		case <-time.After(15 * time.Second):
			t.Fatal("the browser is still running")
			return nil
		}
	}

	t.Run("no port is opened", func(t *testing.T) {
		profileDir := chromeProfile(t)
		process := launch(t, profileDir)
		if _, err := os.Stat(profileDir + "/DevToolsActivePort"); !os.IsNotExist(err) {
			t.Errorf("DevToolsActivePort stat error = %v, want none written", err)
		}
		conn, ran := runPipeConn(t, process)
		if _, err := call(t, conn, "Browser.getVersion"); err != nil {
			t.Fatalf("Browser.getVersion error = %v", err)
		}
		if err := process.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if err := <-ran; !errors.Is(err, io.EOF) {
			t.Errorf("Run() error = %v, want io.EOF", err)
		}
	})

	t.Run("closing the transport ends the browser", func(t *testing.T) {
		process := launch(t, "")
		if err := process.Transport().Close(); err != nil {
			t.Fatalf("Transport().Close() error = %v", err)
		}
		if err := requireExit(t, process); err != nil {
			t.Errorf("Wait() error = %v, want a clean exit", err)
		}
	})

	t.Run("a killed browser ends the stream", func(t *testing.T) {
		process := launch(t, "")
		conn, ran := runPipeConn(t, process)
		if err := process.cmd.Process.Kill(); err != nil {
			t.Fatalf("Kill() error = %v", err)
		}
		select {
		case runErr := <-ran:
			t.Logf("Run() ended with %v", runErr)
		case <-time.After(15 * time.Second):
			t.Fatal("Run() did not return after the browser was killed")
		}
		if _, err := call(t, conn, "Browser.getVersion"); err == nil {
			t.Error("Browser.getVersion after the kill error = nil")
		}
	})

	t.Run("busy profile", func(t *testing.T) {
		profileDir := chromeProfile(t)
		first := launch(t, profileDir)
		conn, _ := runPipeConn(t, first)
		next, err := Local{}.Launch(t.Context(), Options{UserDataDir: profileDir, Headless: true, Pipe: true, StartupTimeout: 10 * time.Second})
		if err != nil {
			t.Logf("second Launch() on a busy profile: %v", err)
		} else {
			t.Log("second Launch() on a busy profile succeeded")
			_ = next.Close()
		}
		if _, err := call(t, conn, "Browser.getVersion"); err != nil {
			t.Errorf("the first browser stopped answering: %v", err)
		}
	})
}
