package ws

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"testing"
)

// readCut runs a Read that is canceled once it has consumed wire.
func readCut(t *testing.T, conn *Conn, server net.Conn, wire []byte) error {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	read := async(func() error {
		_, err := conn.Read(ctx)
		return err
	})

	if len(wire) > 0 {
		if _, err := server.Write(wire); err != nil {
			t.Fatalf("peer write: %v", err)
		}
	}
	cancel()

	return within(t, "Read", read)
}

func TestReadCutMidMessagePoisonsConn(t *testing.T) {
	t.Parallel()

	whole := serverFrame(true, opcodeText, []byte("hello world"))
	long := serverFrame(true, opcodeText, make([]byte, 200))
	fragment := serverFrame(false, opcodeText, []byte("hel"))

	tests := []struct {
		name string
		wire []byte
	}{
		{"header without its payload", whole[:2]},
		{"part of the payload", whole[:6]},
		{"part of the extended length", long[:3]},
		{"between fragments", fragment},
		{"between fragments, after part of a header", slices.Concat(fragment, []byte{finalBit})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, server := pipeConn(t)

			first := readCut(t, conn, server, tt.wire)
			if !errors.Is(first, os.ErrDeadlineExceeded) {
				t.Fatalf("first Read() error = %v, want a read timeout", first)
			}

			second := within(t, "second Read", async(func() error {
				_, err := conn.Read(context.Background())
				return err
			}))
			if second == nil || second.Error() != first.Error() {
				t.Errorf("second Read() error = %v, want %v", second, first)
			}

			send := within(t, "Send", async(func() error { return conn.Send(context.Background(), []byte("x")) }))
			if !errors.Is(send, os.ErrDeadlineExceeded) {
				t.Errorf("Send() error = %v, want the read failure", send)
			}

			if _, err := server.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Errorf("peer read error = %v, want a closed connection", err)
			}
		})
	}
}

// A timeout that takes nothing of the next message leaves the stream aligned.
func TestReadTimeoutBetweenMessagesLeavesConnUsable(t *testing.T) {
	t.Parallel()

	wire := serverFrame(true, opcodeText, []byte("hello"))

	tests := []struct {
		name string
		sent int // bytes of the frame that arrive before the timeout
	}{
		{"idle", 0},
		{"one header byte", 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, server := pipeConn(t)

			if err := readCut(t, conn, server, wire[:tt.sent]); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("first Read() error = %v, want a read timeout", err)
			}

			go func() { _, _ = server.Write(wire[tt.sent:]) }()

			var got []byte
			err := within(t, "second Read", async(func() (err error) {
				got, err = conn.Read(context.Background())
				return err
			}))
			if err != nil || string(got) != "hello" {
				t.Fatalf("second Read() = %q, %v; want hello", got, err)
			}
		})
	}
}
