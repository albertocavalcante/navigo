package launcher

import (
	"errors"
	"os"
	"testing"
)

func serveHelperPipe(string) { os.Exit(7) }

func TestLocalLaunchPipeIsUnsupportedOnWindows(t *testing.T) {
	process, err := Local{CommandContext: helperCommandContext}.Launch(t.Context(), Options{ExecutablePath: os.Args[0], Pipe: true})
	if err == nil {
		_ = process.Close()
	}
	if !errors.Is(err, ErrPipeUnsupported) {
		t.Fatalf("Launch() error = %v, want ErrPipeUnsupported", err)
	}
}
