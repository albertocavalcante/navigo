package cdp

import "context"

// Transport carries CDP messages. When a failed Send leaves the stream
// unusable, the transport must close itself so that Read returns an error:
// that is how Conn learns to fail its pending commands.
type Transport interface {
	Send(ctx context.Context, data []byte) error
	Read(ctx context.Context) ([]byte, error)
	Close() error
}
