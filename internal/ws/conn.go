package ws

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type Conn struct {
	conn   net.Conn
	reader *bufio.Reader
	limits limits

	writeGrace time.Duration // writeGrace, unless a test changes it

	// writeLock holds one token while a frame is being written. It is a channel
	// so that waiting for it can end with a context. The write deadline belongs
	// to its holder.
	writeLock chan struct{}

	failMu sync.Mutex
	failed error

	closeSent atomic.Bool
}

// writeGrace is how long a write already started may still take once its
// context has ended. A healthy peer takes a frame well within it, so ending a
// context costs the connection only when the peer is not keeping up.
const writeGrace = 100 * time.Millisecond

// writeCountTrusted says whether a write that times out reports what it sent.
// Winsock reports nothing for a canceled send whose data may still go out.
const writeCountTrusted = runtime.GOOS != "windows"

// closeWriteBudget bounds how long a close frame may take to write or to wait
// for a concurrent writer.
const closeWriteBudget = 100 * time.Millisecond

// Dial opens a WebSocket connection. Options tighten or relax the default
// resource limits applied to the peer.
func Dial(ctx context.Context, rawURL string, opts ...Option) (*Conn, error) {
	lim := applyOptions(opts)

	conn, reader, err := dialWebSocket(ctx, rawURL, lim)
	if err != nil {
		return nil, err
	}

	return newConn(conn, reader, lim), nil
}

func newConn(conn net.Conn, reader *bufio.Reader, lim limits) *Conn {
	return &Conn{
		conn:       conn,
		reader:     reader,
		limits:     lim,
		writeGrace: writeGrace,
		writeLock:  make(chan struct{}, 1),
	}
}

// Send writes data as one text message. If ctx ends before the frame is
// started, the connection stays usable. A frame being written when ctx ends has
// writeGrace to finish, and Send then returns nil. A failed write closes the
// connection, because part of the frame may already be on the wire, and every
// later Send and Read returns that failure. The exception is a plain socket
// outside Windows that took nothing before ctx ended the wait: it returns ctx's
// error.
func (c *Conn) Send(ctx context.Context, data []byte) error {
	if err := c.writeFrame(ctx, opcodeText, data); err != nil {
		return fmt.Errorf("send websocket frame: %w", err)
	}

	return nil
}

func (c *Conn) writeFrame(ctx context.Context, opcode byte, payload []byte) error {
	select {
	case c.writeLock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.writeLock }()

	if err := c.failure(); err != nil {
		return err
	}

	// Nothing may follow a close frame (RFC 6455 5.5.1).
	if c.closeSent.Load() {
		return ErrClosed
	}

	// Built before the last look at ctx: masking a large payload takes long
	// enough for ctx to end, which is harmless while nothing has been written.
	out, err := buildClientFrame(opcode, payload)
	if err != nil {
		return err
	}

	if err = ctx.Err(); err != nil {
		return err
	}

	restoreDeadline := boundWrite(ctx, c.conn, c.writeGrace)
	defer restoreDeadline()

	written, err := writeFrameBytes(c.conn, out)
	if err == nil {
		return nil
	}

	// Over TLS the count says nothing: a record can leave in part and report
	// zero, and no write succeeds after one that timed out.
	_, secure := c.conn.(*tls.Conn)
	if writeCountTrusted && !secure && written == 0 && errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() != nil {
		return ctx.Err()
	}

	return c.fail(err)
}

// boundWrite gives a write on conn the grace to finish once ctx ends. The
// deadline of ctx is deliberately not set on the socket: it could pass just
// before a write that would have succeeded. The returned func clears the bound.
func boundWrite(ctx context.Context, conn net.Conn, grace time.Duration) func() {
	bounded := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(bounded)

		_ = conn.SetWriteDeadline(time.Now().Add(grace))
	})

	return func() {
		if !stop() {
			<-bounded // or a late bound would be set after the reset
		}
		_ = conn.SetWriteDeadline(time.Time{})
	}
}

// Read returns the next complete text message. A limit or protocol violation
// by the peer closes the connection and is returned by every later Read. So does
// any failure, a ctx that ends included, after part of a message was consumed:
// the rest of the stream can no longer be parsed. A ctx that ends between
// messages leaves the connection usable.
func (c *Conn) Read(ctx context.Context) ([]byte, error) {
	if err := c.failure(); err != nil {
		return nil, err
	}

	restoreDeadline, err := prepareRead(ctx, c.conn)
	if err != nil {
		return nil, err
	}
	defer restoreDeadline()

	writeControl := func(opcode byte, payload []byte) error {
		return c.writeControl(ctx, opcode, payload)
	}

	payload, err := readMessage(c.reader, writeControl, c.limits)
	if err != nil {
		// A failed write closes the connection under a blocked read; report
		// the cause rather than the resulting read error.
		if failed := c.failure(); failed != nil {
			return nil, failed
		}

		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}

		err = fmt.Errorf("read websocket frame: %w", err)
		var cut *cutError
		if isPeerViolation(err) || errors.As(err, &cut) {
			return nil, c.fail(err)
		}

		return nil, err
	}

	return payload, nil
}

func isPeerViolation(err error) bool {
	return errors.Is(err, ErrProtocol) || errors.Is(err, ErrMessageTooLarge) ||
		errors.Is(err, ErrTooManyFragments) || errors.Is(err, ErrTooManyControlFrames)
}

func (c *Conn) failure() error {
	c.failMu.Lock()
	defer c.failMu.Unlock()

	return c.failed
}

// fail records the first fatal error, closes the connection and returns the
// recorded error.
func (c *Conn) fail(err error) error {
	c.failMu.Lock()
	if c.failed == nil {
		c.failed = err
	}
	err = c.failed
	c.failMu.Unlock()

	// Over TLS, Close first sends close_notify and can wait seconds for a peer
	// that stopped reading. Closing the socket underneath skips that.
	if tlsConn, ok := c.conn.(*tls.Conn); ok {
		_ = tlsConn.NetConn().Close()
	}
	_ = c.conn.Close()

	return err
}

// cutError marks a failure that left a message partly consumed.
type cutError struct{ err error }

func (e *cutError) Error() string { return e.err.Error() }

func (e *cutError) Unwrap() error { return e.err }

// readMessage assembles the next text message from r, answering pings through
// writeFrame. It enforces every limit before allocating for the data.
func readMessage(r *bufio.Reader, writeFrame func(opcode byte, payload []byte) error, lim limits) ([]byte, error) {
	var (
		message   []byte
		inMessage bool
		fragments int
		controls  int
	)

	for {
		budget := lim.maxMessage - int64(len(message))

		// Peek consumes nothing, so a failure here between messages leaves the
		// stream where the next call can carry on.
		if _, err := r.Peek(2); err != nil {
			if errors.Is(err, io.EOF) && (inMessage || r.Buffered() > 0) {
				err = io.ErrUnexpectedEOF
			}
			if inMessage {
				err = &cutError{err}
			}

			return nil, err
		}

		f, err := readFrame(r, budget)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}

			return nil, &cutError{err}
		}

		switch f.opcode {
		case opcodePing, opcodePong, opcodeClose:
			controls++
			if controls > lim.maxControlFrame {
				return nil, ErrTooManyControlFrames
			}

			switch f.opcode {
			case opcodePing:
				if err := writeFrame(opcodePong, f.payload); err != nil {
					err = fmt.Errorf("respond to websocket ping: %w", err)
					if inMessage {
						err = &cutError{err}
					}

					return nil, err
				}
			case opcodeClose:
				// A close payload is empty or a two-byte status code plus an
				// optional reason; a single byte is malformed (RFC 6455 5.5.1).
				if len(f.payload) == 1 {
					return nil, protocolError("close frame has a 1-byte payload")
				}

				// Echo the status code back, best effort, then report EOF.
				_ = writeFrame(opcodeClose, f.payload[:min(len(f.payload), 2)])

				return nil, io.EOF
			}

			continue
		case opcodeText, opcodeContinuation:
			controls = 0
			if (f.opcode == opcodeText) == inMessage {
				return nil, protocolError("unexpected data frame opcode %#x", f.opcode)
			}

			fragments++
			if fragments > lim.maxFragments {
				return nil, ErrTooManyFragments
			}

			if !inMessage {
				inMessage = true
				message = f.payload
			} else {
				message = append(message, f.payload...)
			}

			if !f.fin {
				continue
			}

			if !utf8.Valid(message) {
				return nil, protocolError("text message is not valid UTF-8")
			}

			return message, nil
		default:
			return nil, protocolError("unsupported opcode %#x", f.opcode)
		}
	}
}

// writeControl writes a control frame on behalf of a Read bounded by ctx. Close
// frames go through sendClose.
func (c *Conn) writeControl(ctx context.Context, opcode byte, payload []byte) error {
	if opcode == opcodeClose {
		return c.sendClose(payload)
	}

	return c.writeFrame(ctx, opcode, payload)
}

// sendClose writes at most one close frame per connection. It never waits
// longer than closeWriteBudget, even when another writer is stuck holding the
// write lock, in which case the frame is skipped.
func (c *Conn) sendClose(payload []byte) error {
	if !c.closeSent.CompareAndSwap(false, true) {
		return nil
	}

	payload = closePayload(payload)

	deadline := time.Now().Add(closeWriteBudget)
	timer := time.NewTimer(closeWriteBudget)
	defer timer.Stop()

	select {
	case c.writeLock <- struct{}{}:
	case <-timer.C:
		return errors.New("send websocket close frame: writer busy")
	}
	defer func() { <-c.writeLock }()

	// A close frame must not follow a cut-off frame.
	if err := c.failure(); err != nil {
		return err
	}

	// Nothing is written after the close frame, so the short deadline is
	// cleared rather than left to expire on a later write.
	_ = c.conn.SetWriteDeadline(deadline)
	defer func() { _ = c.conn.SetWriteDeadline(time.Time{}) }()

	return writeClientFrame(c.conn, opcodeClose, payload)
}

// closePayload turns the peer's close payload into the one we send back: its
// status code when that is sendable (RFC 6455 7.4.1/7.4.2), otherwise 1000.
// The reason text is never echoed. An empty payload stays empty.
func closePayload(peer []byte) []byte {
	if len(peer) < 2 {
		return nil
	}

	code := binary.BigEndian.Uint16(peer[:2])
	if !sendableCloseCode(code) {
		code = 1000
	}

	return binary.BigEndian.AppendUint16(nil, code)
}

func sendableCloseCode(code uint16) bool {
	switch {
	case code >= 1000 && code <= 1003, code >= 1007 && code <= 1011, code >= 3000 && code <= 4999:
		return true
	default:
		return false
	}
}

// Close sends a close frame unless one was already echoed, then closes the
// connection. It does not wait for the peer.
func (c *Conn) Close() error {
	_ = c.sendClose(nil)

	// Over TLS, Close first sends close_notify and can wait seconds for a peer
	// that stopped reading. Past the budget, the socket is closed under it.
	var forced *time.Timer
	if tlsConn, ok := c.conn.(*tls.Conn); ok {
		forced = time.AfterFunc(closeWriteBudget, func() { _ = tlsConn.NetConn().Close() })
	}

	err := c.conn.Close()
	if forced != nil && !forced.Stop() {
		return nil // the connection is closed; only the goodbye was lost
	}
	if c.failure() != nil {
		return nil // the failure already closed the connection
	}

	return err
}

func prepareRead(ctx context.Context, conn net.Conn) (func(), error) {
	return prepareDeadline(ctx, conn.SetReadDeadline)
}

func prepareDeadline(ctx context.Context, setDeadline func(time.Time) error) (func(), error) {
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		if err := setDeadline(deadline); err != nil {
			return nil, fmt.Errorf("set connection deadline: %w", err)
		}
	}

	done := ctx.Done()
	if done == nil {
		return func() {
			_ = setDeadline(time.Time{})
		}, nil
	}

	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)

		select {
		case <-done:
			_ = setDeadline(time.Now())
		case <-stop:
		}
	}()

	return func() {
		close(stop)
		<-stopped // or a late cancel would set a deadline after the reset
		_ = setDeadline(time.Time{})
	}, nil
}
