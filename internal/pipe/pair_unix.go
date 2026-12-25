//go:build !windows

package pipe

import (
	"errors"
	"fmt"
	"os"
)

// NewPair opens the two pipes of --remote-debugging-pipe. It returns our ends as
// a Conn, and the browser's: the one it reads commands from and the one it
// writes replies to. The caller closes those once the browser has them.
func NewPair(maxMessage int64) (conn *Conn, browserRead, browserWrite *os.File, err error) {
	browserRead, commands, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open CDP pipe: %w", err)
	}
	replies, browserWrite, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, errors.Join(fmt.Errorf("open CDP pipe: %w", err), browserRead.Close(), commands.Close())
	}
	conn, err = New(replies, commands, maxMessage)
	if err != nil {
		return nil, nil, nil, errors.Join(err, browserRead.Close(), commands.Close(), replies.Close(), browserWrite.Close())
	}

	return conn, browserRead, browserWrite, nil
}
