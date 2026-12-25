package launcher

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"

	"github.com/albertocavalcante/navigo/internal/pipe"
)

// errorNoData is what a write gets once the other end of a pipe is closed. Like
// ERROR_BROKEN_PIPE it does not match EPIPE.
const errorNoData = syscall.Errno(232)

// attachPipe gives cmd the two pipes of --remote-debugging-pipe. Windows has no
// descriptors to pass: the browser inherits the two handles and is told their
// values by --remote-debugging-io-pipes. It returns our ends as a transport, and
// the browser's ends to close once it has started.
func attachPipe(cmd *exec.Cmd, maxMessage int64) (*pipe.Conn, []*os.File, error) {
	var attr syscall.SysProcAttr
	if cmd.SysProcAttr != nil {
		attr = *cmd.SysProcAttr // the caller's may be shared between commands
	}
	// Either would keep the handles from reaching the browser.
	if attr.NoInheritHandles || attr.ParentProcess != 0 {
		return nil, nil, errors.New("open browser pipe: the command's NoInheritHandles or ParentProcess keeps the pipe from the browser")
	}
	// It replaces cmd.Args, which is where the handles are named.
	if attr.CmdLine != "" {
		return nil, nil, errors.New("open browser pipe: the command's CmdLine would leave out the pipe")
	}
	conn, browserRead, browserWrite, err := pipe.NewPair(maxMessage)
	if err != nil {
		return nil, nil, err
	}

	read, write := browserRead.Fd(), browserWrite.Fd()
	attr.AdditionalInheritedHandles = append(slices.Clone(attr.AdditionalInheritedHandles), syscall.Handle(read), syscall.Handle(write))
	cmd.SysProcAttr = &attr
	// Next to --remote-debugging-pipe rather than at the end, where a "--" or
	// the initial URL may come first.
	at := slices.Index(cmd.Args, "--remote-debugging-pipe") + 1
	if at == 0 {
		at = len(cmd.Args)
	}
	cmd.Args = slices.Insert(cmd.Args, at, fmt.Sprintf("--remote-debugging-io-pipes=%d,%d", read, write))

	return conn, []*os.File{browserRead, browserWrite}, nil
}

// isPipeClosedByPeer reports that a write found nobody reading.
func isPipeClosedByPeer(err error) bool {
	return errors.Is(err, syscall.ERROR_BROKEN_PIPE) || errors.Is(err, errorNoData)
}
