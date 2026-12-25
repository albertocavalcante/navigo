package navigo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
)

type WaitState string

const (
	WaitStateAttached WaitState = "attached"
	WaitStateVisible  WaitState = "visible"
	WaitStateHidden   WaitState = "hidden"
)

type WaitOption func(*waitConfig)

type waitConfig struct {
	state        WaitState
	pollInterval time.Duration
}

func defaultWaitConfig() waitConfig {
	return waitConfig{
		state:        WaitStateVisible,
		pollInterval: 50 * time.Millisecond,
	}
}

func WithWaitState(state WaitState) WaitOption {
	return func(config *waitConfig) {
		config.state = state
	}
}

func WithPollInterval(interval time.Duration) WaitOption {
	return func(config *waitConfig) {
		config.pollInterval = interval
	}
}

// WaitForSelector polls until selector reaches the wanted state or ctx ends.
// A poll that fails because the document was being replaced, by a navigation
// or reload, is retried. Other failures, such as an invalid selector, are
// returned at once.
//
// Give ctx a deadline: a page whose execution context stays stale or missing
// looks like one that is still loading, and is retried until ctx ends.
func (p *Page) WaitForSelector(ctx context.Context, selector string, opts ...WaitOption) (*Element, error) {
	config := defaultWaitConfig()
	for _, opt := range opts {
		opt(&config)
	}

	if config.pollInterval <= 0 {
		config.pollInterval = time.Millisecond
	}

	if err := validateWaitState(config.state); err != nil {
		return nil, err
	}

	ticker := time.NewTicker(config.pollInterval)
	defer ticker.Stop()

	// retried is the latest poll's transient failure, reported if ctx ends.
	var retried error
	ended := func() error {
		if retried != nil {
			return fmt.Errorf("wait for selector %q: %w (last attempt: %w)", selector, ctx.Err(), retried)
		}
		return fmt.Errorf("wait for selector %q: %w", selector, ctx.Err())
	}
	// interrupted reports whether err is only ctx ending in the middle of a poll.
	interrupted := func(err error) bool {
		return ctx.Err() != nil && errors.Is(err, ctx.Err())
	}

	for {
		element, err := p.QuerySelector(ctx, selector)
		if err == nil {
			var ready bool
			ready, err = elementMatchesWaitState(ctx, element, config.state)
			if err == nil && ready {
				return element, nil
			}
			if releaseErr := releaseTransientElement(ctx, element); releaseErr != nil {
				if interrupted(releaseErr) {
					return nil, ended()
				}
				return nil, fmt.Errorf("wait for selector %q: %w", selector, errors.Join(err, releaseErr))
			}
		}
		if interrupted(err) {
			return nil, ended()
		}
		if err != nil && !isDocumentReplaced(err) {
			return nil, err
		}
		retried = err

		select {
		case <-ctx.Done():
			return nil, ended()
		case <-ticker.C:
		}
	}
}

// ErrStaleReference is matched with errors.Is when a call failed because what
// it referred to is gone, usually because a navigation or reload replaced the
// document. Elements and handles of that document stay unusable; query again.
//
// A match does not mean that nothing happened: a script that reloads the page,
// run with [Page.Evaluate], can report it after taking effect. Repeat a call
// only when doing its work twice is safe.
//
// Not every use of something outdated matches:
//
//   - A handle of an old document passed to [Page.CallFunction] or
//     [Page.CallFunctionHandle] fails with "Argument should belong to the same
//     JavaScript world as target object". Chrome says the same about a live
//     handle of another frame.
//   - [Element.Click], [Element.ScrollIntoView] and [Element.Screenshot] on a
//     node removed from a document that is still in place fail with "Node is
//     detached from document".
var ErrStaleReference = cdp.ErrStaleReference

func isDocumentReplaced(err error) bool {
	return errors.Is(err, ErrStaleReference)
}

func validateWaitState(state WaitState) error {
	switch state {
	case WaitStateAttached, WaitStateVisible, WaitStateHidden:
		return nil
	default:
		return fmt.Errorf("wait for selector: unsupported wait state %q", state)
	}
}

func elementMatchesWaitState(ctx context.Context, element *Element, state WaitState) (bool, error) {
	switch state {
	case WaitStateAttached:
		return element != nil, nil
	case WaitStateVisible:
		if element == nil {
			return false, nil
		}
		return element.IsVisible(ctx)
	case WaitStateHidden:
		if element == nil {
			return true, nil
		}
		visible, err := element.IsVisible(ctx)
		if err != nil {
			return false, err
		}
		return !visible, nil
	default:
		return false, errors.New("wait for selector: invalid wait state")
	}
}

func releaseTransientElement(ctx context.Context, element *Element) error {
	if element == nil {
		return nil
	}

	if err := element.Release(ctx); err != nil {
		return fmt.Errorf("release transient element handle: %w", err)
	}

	return nil
}
