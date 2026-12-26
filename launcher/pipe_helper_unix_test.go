//go:build !windows

package launcher

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// helperPipeFiles returns the browser's ends of the pipe in the helper process.
func helperPipeFiles() (in, out *os.File) {
	return os.NewFile(3, "in"), os.NewFile(4, "out")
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
