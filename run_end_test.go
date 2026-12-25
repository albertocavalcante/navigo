package navigo

import (
	"errors"
	"io"
	"testing"
)

// awaitRunEnd waits for Conn.Run to return after the connection was closed.
func awaitRunEnd(t *testing.T, done <-chan error) {
	t.Helper()

	if err := <-done; err != nil && !errors.Is(err, io.EOF) {
		t.Errorf("Conn.Run() error = %v, want io.EOF", err)
	}
}
