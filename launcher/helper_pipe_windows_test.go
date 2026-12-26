package launcher

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// helperPipeFiles opens the handles named by --remote-debugging-io-pipes in the
// helper process, as Chrome does.
func helperPipeFiles() (in, out *os.File) {
	for _, arg := range os.Args {
		value, found := strings.CutPrefix(arg, "--remote-debugging-io-pipes=")
		if !found {
			continue
		}
		read, write, _ := strings.Cut(value, ",")
		r, readErr := strconv.ParseUint(read, 10, 64)
		w, writeErr := strconv.ParseUint(write, 10, 64)
		if readErr == nil && writeErr == nil {
			return os.NewFile(uintptr(r), "in"), os.NewFile(uintptr(w), "out")
		}
	}
	os.Exit(8)
	return nil, nil
}

// Each of these would keep the handles, or their values, from the browser.
func TestLocalPipeRefusesACommandThatWouldLoseThePipe(t *testing.T) {
	for name, attr := range map[string]*syscall.SysProcAttr{
		"NoInheritHandles": {NoInheritHandles: true},
		"CmdLine":          {CmdLine: "browser.exe --remote-debugging-pipe"},
	} {
		t.Run(name, func(t *testing.T) {
			local := Local{CommandContext: func(ctx context.Context, path string, args ...string) *exec.Cmd {
				cmd := pipeHelperCommandContext("serve")(ctx, path, args...)
				cmd.SysProcAttr = attr
				return cmd
			}}
			process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], Pipe: true})
			if err == nil {
				_ = process.Close()
				t.Fatal("Launch() error = nil")
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("Launch() error = %v, want it to name %s", err, name)
			}
		})
	}
}

func TestLocalPipeKeepsTheCommandsSysProcAttr(t *testing.T) {
	shared := &syscall.SysProcAttr{HideWindow: true}
	var cmd *exec.Cmd
	local := Local{CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd = pipeHelperCommandContext("serve")(ctx, name, args...)
		cmd.SysProcAttr = shared
		return cmd
	}}
	process, err := local.Launch(t.Context(), Options{ExecutablePath: os.Args[0], Pipe: true})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	defer func() { _ = process.Close() }()
	if !cmd.SysProcAttr.HideWindow || len(cmd.SysProcAttr.AdditionalInheritedHandles) != 2 {
		t.Errorf("SysProcAttr = %+v, want HideWindow and two handles", cmd.SysProcAttr)
	}
	if len(shared.AdditionalInheritedHandles) != 0 {
		t.Error("the shared SysProcAttr was changed")
	}
}

// Close must let the browser end on its own when the pipe closes, not kill it:
// there is no port to ask it over.
func TestProcessCloseOverAPipeDoesNotKill(t *testing.T) {
	process, err := launchPipeHelper(t, "serve", Options{})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if err := process.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if code := process.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("exit code = %d, want 0 from a browser that saw its pipe close", code)
	}
}
