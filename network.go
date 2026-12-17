package navigo

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/albertocavalcante/navigo/cdp"
	cdpnetwork "github.com/albertocavalcante/navigo/cdp/proto/network"
)

type NetworkEventKind string

const (
	NetworkEventRequestStarted   NetworkEventKind = "request_started"
	NetworkEventResponseReceived NetworkEventKind = "response_received"
	NetworkEventLoadingFinished  NetworkEventKind = "loading_finished"
	NetworkEventLoadingFailed    NetworkEventKind = "loading_failed"
)

type NetworkObserverOption func(*networkObserverConfig)

type networkObserverConfig struct {
	buffer int
}

// ErrNetworkEventDecode signals a malformed event without exposing its contents.
var ErrNetworkEventDecode = errors.New("decode network event")

// NetworkObserverStats separates session traffic from decoded network events.
// RawDelivered includes unrelated session events. RawDropped cannot be
// attributed to a particular event kind.
type NetworkObserverStats struct {
	RawDelivered uint64
	RawDropped   uint64
	Delivered    uint64 // queued for the reader, possibly still buffered
	Dropped      uint64 // decoded, but the reader queue was full
	Ignored      uint64 // unsupported session events
	Rejected     uint64 // malformed event that terminated the observer
	Abandoned    uint64 // raw events left queued after a decode failure
}

type NetworkObserver struct {
	events    <-chan NetworkEvent
	raw       *cdp.Subscription
	delivered atomic.Uint64
	dropped   atomic.Uint64
	ignored   atomic.Uint64
	abandoned atomic.Uint64
	rejected  atomic.Uint64
	mu        sync.Mutex
	err       error
	done      bool
}

type NetworkEvent struct {
	Kind            NetworkEventKind
	RequestID       string
	URL             string
	Method          string
	Status          int
	StatusText      string
	MIMEType        string
	ResourceType    string
	FrameID         string
	LoaderID        string
	ErrorText       string
	Canceled        bool
	EncodedDataSize float64
}

func defaultNetworkObserverConfig() networkObserverConfig {
	return networkObserverConfig{buffer: 32}
}

func WithNetworkObserverBuffer(size int) NetworkObserverOption {
	return func(config *networkObserverConfig) {
		config.buffer = size
	}
}

func (p *Page) ObserveNetwork(ctx context.Context, opts ...NetworkObserverOption) (*NetworkObserver, error) {
	config := defaultNetworkObserverConfig()
	for _, opt := range opts {
		opt(&config)
	}
	if config.buffer < 0 {
		config.buffer = 0
	}

	if err := cdpnetwork.Enable().Do(ctx, p.session); err != nil {
		return nil, fmt.Errorf("observe network: enable network domain: %w", err)
	}

	raw := p.session.SubscribeTracked(config.buffer)
	return newNetworkObserver(raw, config.buffer), nil
}

func newNetworkObserver(raw *cdp.Subscription, buffer int) *NetworkObserver {
	rawEvents := raw.Events
	decoded := make(chan NetworkEvent, buffer)

	observer := &NetworkObserver{events: decoded, raw: raw}
	go func() {
		defer close(decoded)
		defer func() {
			observer.mu.Lock()
			observer.done = true
			observer.mu.Unlock()
		}()
		defer raw.Cancel()

		for event := range rawEvents {
			decodedEvent, ok, err := decodeNetworkEvent(event)
			if err != nil {
				observer.rejected.Add(1)
				observer.mu.Lock()
				observer.err = ErrNetworkEventDecode
				observer.mu.Unlock()
				// Close the input before draining so this cannot race a producer
				// or retain queued event data for the lifetime of the observer.
				raw.Cancel()
				for range rawEvents {
					observer.abandoned.Add(1)
				}
				return
			}
			if !ok {
				observer.ignored.Add(1)
				continue
			}

			select {
			case decoded <- decodedEvent:
				observer.delivered.Add(1)
			default:
				observer.dropped.Add(1)
			}
		}
	}()

	return observer
}

func (o *NetworkObserver) Events() <-chan NetworkEvent {
	return o.events
}

// Stats returns a per-counter snapshot. After Events closes, RawDelivered
// equals Delivered + Dropped + Ignored + Rejected + Abandoned.
func (o *NetworkObserver) Stats() NetworkObserverStats {
	if o.raw == nil {
		return NetworkObserverStats{}
	}
	delivered, dropped := o.raw.Counts()
	return NetworkObserverStats{
		RawDelivered: delivered, RawDropped: dropped,
		Delivered: o.delivered.Load(), Dropped: o.dropped.Load(),
		Ignored: o.ignored.Load(), Rejected: o.rejected.Load(),
		Abandoned: o.abandoned.Load(),
	}
}

// Err reports ErrNetworkEventDecode, context.Canceled after explicit Close,
// or nil when the source closes. A queued decode error takes precedence over
// cancellation. The result is final once Events has closed.
func (o *NetworkObserver) Err() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.err
}

// Close stops new deliveries and lets the observer finish queued events.
// It is safe to call concurrently and after the source closes.
func (o *NetworkObserver) Close() {
	o.mu.Lock()
	if o.err == nil && !o.done && o.raw != nil {
		o.err = context.Canceled
	}
	o.mu.Unlock()
	if o.raw != nil {
		o.raw.Cancel()
	}
}

func (p *Page) ResponseBody(ctx context.Context, requestID string) ([]byte, error) {
	result, err := cdpnetwork.GetResponseBody(cdpnetwork.RequestID(requestID)).Do(ctx, p.session)
	if err != nil {
		return nil, fmt.Errorf("get response body: %w", err)
	}

	if result.Base64Encoded {
		data, err := base64.StdEncoding.DecodeString(result.Body)
		if err != nil {
			return nil, fmt.Errorf("get response body: decode body: %w", err)
		}
		return data, nil
	}

	return []byte(result.Body), nil
}

func decodeNetworkEvent(event cdp.Event) (NetworkEvent, bool, error) {
	switch event.Method {
	case cdpnetwork.EventRequestWillBeSent:
		decoded, err := cdpnetwork.DecodeRequestWillBeSent(event.Params)
		if err != nil {
			return NetworkEvent{}, false, fmt.Errorf("decode network request event: %w", err)
		}
		return NetworkEvent{
			Kind:         NetworkEventRequestStarted,
			RequestID:    string(decoded.RequestID),
			URL:          decoded.Request.URL,
			Method:       decoded.Request.Method,
			ResourceType: string(decoded.Type),
			FrameID:      string(decoded.FrameID),
			LoaderID:     string(decoded.LoaderID),
		}, true, nil
	case cdpnetwork.EventResponseReceived:
		decoded, err := cdpnetwork.DecodeResponseReceived(event.Params)
		if err != nil {
			return NetworkEvent{}, false, fmt.Errorf("decode network response event: %w", err)
		}
		return NetworkEvent{
			Kind:         NetworkEventResponseReceived,
			RequestID:    string(decoded.RequestID),
			URL:          decoded.Response.URL,
			Status:       decoded.Response.Status,
			StatusText:   decoded.Response.StatusText,
			MIMEType:     decoded.Response.MimeType,
			ResourceType: string(decoded.Type),
			FrameID:      string(decoded.FrameID),
			LoaderID:     string(decoded.LoaderID),
		}, true, nil
	case cdpnetwork.EventLoadingFinished:
		decoded, err := cdpnetwork.DecodeLoadingFinished(event.Params)
		if err != nil {
			return NetworkEvent{}, false, fmt.Errorf("decode network loading finished event: %w", err)
		}
		return NetworkEvent{
			Kind:            NetworkEventLoadingFinished,
			RequestID:       string(decoded.RequestID),
			EncodedDataSize: decoded.EncodedDataLength,
		}, true, nil
	case cdpnetwork.EventLoadingFailed:
		decoded, err := cdpnetwork.DecodeLoadingFailed(event.Params)
		if err != nil {
			return NetworkEvent{}, false, fmt.Errorf("decode network loading failed event: %w", err)
		}
		return NetworkEvent{
			Kind:         NetworkEventLoadingFailed,
			RequestID:    string(decoded.RequestID),
			ResourceType: string(decoded.Type),
			ErrorText:    decoded.ErrorText,
			Canceled:     decoded.Canceled,
		}, true, nil
	default:
		return NetworkEvent{}, false, nil
	}
}
