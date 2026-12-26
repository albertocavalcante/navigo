// Package pipe carries CDP messages over the two pipes Chrome opens for
// --remote-debugging-pipe. Each message ends with a NUL byte.
package pipe

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"time"
)

// writeCountTrusted reports that a canceled write says how much it wrote. On
// Windows it can report 0 bytes although the peer has received some.
const writeCountTrusted = runtime.GOOS != "windows"

// DefaultMaxMessageSize is the largest message accepted in either direction,
// the same as over a WebSocket.
const DefaultMaxMessageSize = 64 << 20

const readBufferSize = 64 << 10

// writeGrace is how long a write already started may still take once its
// context has ended. It is generous because a closed pipe cannot be reopened,
// and closing it ends the browser.
const writeGrace = time.Second

var (
	// ErrMessageTooLarge reports a message above the size limit.
	ErrMessageTooLarge = errors.New("CDP pipe message exceeds size limit")

	// errClosed matches io.EOF: a local Close ends the stream on purpose.
	errClosed = fmt.Errorf("CDP pipe closed: %w", io.EOF)
)

// Conn is a cdp.Transport over a pair of pipes. Read must not be called
// concurrently with itself.
type Conn struct {
	in         *os.File
	out        *os.File
	reader     *bufio.Reader
	maxMessage int64
	// partial is the start of a message whose Read ended with its context.
	partial []byte

	// writeLock holds one token while a message is being written. It is a
	// channel so that waiting for it can end with a context. The write deadline
	// belongs to its holder.
	writeLock chan struct{}

	failMu sync.Mutex
	failed error

	closeOnce sync.Once
	closeErr  error
}

// New returns a Conn reading from in and writing to out, and takes ownership of
// both. Both must support deadlines, without which a context could not stop a
// blocked call. A non-positive maxMessage means DefaultMaxMessageSize.
func New(in, out *os.File, maxMessage int64) (*Conn, error) {
	if err := errors.Join(in.SetReadDeadline(time.Time{}), out.SetWriteDeadline(time.Time{})); err != nil {
		return nil, fmt.Errorf("open CDP pipe: %w", err)
	}
	if maxMessage <= 0 {
		maxMessage = DefaultMaxMessageSize
	}

	return &Conn{
		in:         in,
		out:        out,
		reader:     bufio.NewReaderSize(in, readBufferSize),
		maxMessage: maxMessage,
		writeLock:  make(chan struct{}, 1),
	}, nil
}

// Send writes data as one message. A message that is refused, or a ctx that
// ends before the write starts, leaves the connection usable. A message being
// written when ctx ends has writeGrace to finish, and Send then returns nil. If
// the grace runs out with nothing written, Send returns ctx's error and the
// connection stays usable, except on Windows, which cannot tell that nothing
// was written. Any other failed write closes it, because part of the message
// may be in the pipe, and every later Send and Read returns that failure.
func (c *Conn) Send(ctx context.Context, data []byte) error {
	if int64(len(data)) > c.maxMessage {
		return fmt.Errorf("send CDP pipe message: %w (limit %d bytes)", ErrMessageTooLarge, c.maxMessage)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return errors.New("send CDP pipe message: message contains a NUL byte")
	}

	select {
	case c.writeLock <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("send CDP pipe message: %w", ctx.Err())
	}
	defer func() { <-c.writeLock }()

	if err := c.failure(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send CDP pipe message: %w", err)
	}

	// One write, so that a message the pipe takes atomically is never left
	// without its NUL.
	message := append(append(make([]byte, 0, len(data)+1), data...), 0)

	defer interrupt(ctx, c.out.SetWriteDeadline, writeGrace)()

	written, err := c.out.Write(message)
	if err == nil {
		return nil
	}
	ctxErr := ctx.Err()
	interrupted := ctxErr != nil && errors.Is(err, os.ErrDeadlineExceeded)
	if ctxErr != nil {
		err = ctxErr
	}
	err = fmt.Errorf("send CDP pipe message: %w", err)
	if interrupted && written == 0 && writeCountTrusted {
		return err // nothing reached the pipe
	}

	return c.fail(err)
}

// Read returns the next message. A ctx that ends leaves the connection usable,
// and the next Read carries on where this one stopped. Everything else, the
// browser closing the pipe or a message above the limit included, closes the
// connection and is returned by every later Read. The end of the stream is
// io.EOF between messages and io.ErrUnexpectedEOF inside one.
func (c *Conn) Read(ctx context.Context) ([]byte, error) {
	if err := c.failure(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read CDP pipe message: %w", err)
	}

	defer interrupt(ctx, c.in.SetReadDeadline, 0)()

	for {
		chunk, err := c.reader.ReadSlice(0)
		if err == nil {
			chunk = chunk[:len(chunk)-1]
		}
		if int64(len(c.partial))+int64(len(chunk)) > c.maxMessage {
			c.partial = nil

			return nil, c.fail(fmt.Errorf("read CDP pipe message: %w (limit %d bytes)", ErrMessageTooLarge, c.maxMessage))
		}
		c.partial = append(c.partial, chunk...)

		switch {
		case err == nil:
			message := c.partial
			c.partial = nil

			return message, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		}

		// A failed write or a Close closes the files under a blocked read;
		// report the cause rather than the resulting read error.
		if failed := c.failure(); failed != nil {
			return nil, failed
		}
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, fmt.Errorf("read CDP pipe message: %w", ctxErr)
		}
		if errors.Is(err, io.EOF) {
			if len(c.partial) == 0 {
				return nil, c.fail(io.EOF)
			}
			err = io.ErrUnexpectedEOF
		}

		return nil, c.fail(fmt.Errorf("read CDP pipe message: %w", err))
	}
}

// Close closes both pipes, which unblocks Read and Send. A browser ends itself
// when its pipe closes.
func (c *Conn) Close() error {
	_ = c.record(errClosed)

	return c.closeFiles()
}

func (c *Conn) failure() error {
	c.failMu.Lock()
	defer c.failMu.Unlock()

	return c.failed
}

// record keeps err if it is the first fatal one, and returns that first one.
func (c *Conn) record(err error) error {
	c.failMu.Lock()
	defer c.failMu.Unlock()

	if c.failed == nil {
		c.failed = err
	}

	return c.failed
}

// fail records the first fatal error, closes the connection and returns the
// recorded error.
func (c *Conn) fail(err error) error {
	err = c.record(err)
	_ = c.closeFiles()

	return err
}

func (c *Conn) closeFiles() error {
	c.closeOnce.Do(func() {
		c.closeErr = errors.Join(c.out.Close(), c.in.Close())
	})

	return c.closeErr
}

// interrupt ends a blocked call once ctx has ended and grace has passed, by
// setting its deadline. The returned function must run when the call returns.
func interrupt(ctx context.Context, setDeadline func(time.Time) error, grace time.Duration) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = setDeadline(time.Now().Add(grace))
	})

	return func() {
		if !stop() {
			<-done // or a late cancel would set a deadline after the reset
			_ = setDeadline(time.Time{})
		}
	}
}
