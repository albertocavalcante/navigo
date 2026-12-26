//go:build !windows

package launcher

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"github.com/albertocavalcante/navigo/internal/pipe"
)

// attachPipe gives cmd the two pipes of --remote-debugging-pipe: the browser
// reads commands from descriptor 3 and writes to descriptor 4. It returns our
// ends as a transport, and the browser's ends to close once it has started.
func attachPipe(cmd *exec.Cmd, maxMessage int64) (*pipe.Conn, []*os.File, error) {
	// ExtraFiles start at descriptor 3, so another file would take its place.
	if len(cmd.ExtraFiles) != 0 {
		return nil, nil, errors.New("open browser pipe: the command already passes files, and the pipe needs descriptors 3 and 4")
	}
	conn, browserRead, browserWrite, err := pipe.NewPair(maxMessage)
	if err != nil {
		return nil, nil, err
	}
	cmd.ExtraFiles = []*os.File{browserRead, browserWrite}
	return conn, cmd.ExtraFiles, nil
}

// isPipeClosedByPeer reports that a write found nobody reading.
func isPipeClosedByPeer(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}
