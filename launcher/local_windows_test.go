package launcher

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Chrome writing DevToolsActivePort makes a concurrent read fail with a sharing
// violation. An exclusive handle produces the same error.
func TestWaitForDevToolsActivePortOutlastsSharingViolation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "DevToolsActivePort")
	if err := os.WriteFile(file, []byte("43210\n/devtools/browser/test\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	name, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		t.Fatalf("UTF16PtrFromString() error = %v", err)
	}
	const noSharing = 0
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ, noSharing, nil,
		syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile() error = %v", err)
	}
	released := make(chan error, 1)
	time.AfterFunc(200*time.Millisecond, func() { released <- syscall.CloseHandle(handle) })

	got, err := waitForDevToolsActivePort(t.Context(), file, nil, 5*time.Second, time.Millisecond)
	if closeErr := <-released; closeErr != nil {
		t.Fatalf("CloseHandle() error = %v", closeErr)
	}
	if err != nil {
		t.Fatalf("waitForDevToolsActivePort() error = %v", err)
	}
	if want := "http://127.0.0.1:43210"; got != want {
		t.Fatalf("waitForDevToolsActivePort() = %q, want %q", got, want)
	}
}
