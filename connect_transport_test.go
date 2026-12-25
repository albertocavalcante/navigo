package navigo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// versionTransport answers every command with the same result or error.
type versionTransport struct {
	reply  string
	sent   chan int64
	once   sync.Once
	closed chan struct{}
}

func newVersionTransport(reply string) *versionTransport {
	return &versionTransport{reply: reply, sent: make(chan int64, 8), closed: make(chan struct{})}
}

func (v *versionTransport) Send(_ context.Context, data []byte) error {
	var request struct{ ID int64 }
	if err := json.Unmarshal(data, &request); err != nil {
		return err
	}
	v.sent <- request.ID
	return nil
}

func (v *versionTransport) Read(ctx context.Context) ([]byte, error) {
	select {
	case id := <-v.sent:
		encoded, err := json.Marshal(id)
		return []byte(`{"id":` + string(encoded) + `,` + v.reply + `}`), err
	case <-v.closed:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (v *versionTransport) Close() error {
	v.once.Do(func() { close(v.closed) })
	return nil
}

func TestConnectTransport(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	browser, err := ConnectTransport(ctx, newVersionTransport(`"result":{"product":"Fake/1","protocolVersion":"1.3","userAgent":"agent","jsVersion":"9"}`))
	if err != nil {
		t.Fatalf("ConnectTransport() error = %v", err)
	}
	if got := browser.Version(); got.Browser != "Fake/1" || got.ProtocolVersion != "1.3" || got.UserAgent != "agent" || got.V8Version != "9" {
		t.Errorf("Version() = %+v", got)
	}
	if err := browser.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func TestConnectTransportClosesATransportThatDoesNotAnswer(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	transport := newVersionTransport(`"error":{"code":-32601,"message":"no"}`)
	if _, err := ConnectTransport(ctx, transport); err == nil {
		t.Fatal("ConnectTransport() error = nil")
	}
	select {
	case <-transport.closed:
	default:
		t.Error("the transport was not closed")
	}

	if _, err := ConnectTransport(ctx, nil); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("ConnectTransport(nil) error = %v", err)
	}
}
