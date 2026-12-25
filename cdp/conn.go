package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

type Conn struct {
	transport Transport

	nextID atomic.Int64

	// writeLock holds one token while a message is being sent. It is a channel
	// so that waiting for it can end with a context.
	writeLock chan struct{}

	pendingMu sync.Mutex
	pending   map[responseKey]chan response
	stopped   error // why Run returned; guarded by pendingMu

	sessionsMu sync.Mutex
	sessions   map[string]*Session
	// detached holds the ids of removed sessions; guarded by sessionsMu.
	detached map[string]struct{}

	closeOnce sync.Once
}

type message struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *Error          `json:"error,omitempty"`
}

type responseKey struct {
	id        int64
	sessionID string
}

type response struct {
	msg message
	err error
}

func NewConn(transport Transport) *Conn {
	conn := &Conn{
		transport: transport,
		writeLock: make(chan struct{}, 1),
		pending:   make(map[responseKey]chan response),
		sessions:  make(map[string]*Session),
		detached:  make(map[string]struct{}),
	}
	conn.sessions[""] = &Session{conn: conn, subscribers: make(map[int]*subscriber)}
	return conn
}

func (c *Conn) RootSession() *Session {
	return c.Session("")
}

// Session returns the session with the given id, creating it if needed. A
// detached id stays detached: its calls fail with ErrSessionDetached.
func (c *Conn) Session(id string) *Session {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()

	if session, ok := c.sessions[id]; ok {
		return session
	}

	session := &Session{conn: c, id: id, subscribers: make(map[int]*subscriber)}
	if _, gone := c.detached[id]; gone {
		session.closed = true
		session.detached.Store(true)
		return session
	}
	c.sessions[id] = session

	return session
}

// lookupSession returns an existing session without creating one. Event
// routing uses it so a peer cannot grow the session table by inventing ids.
func (c *Conn) lookupSession(id string) (*Session, bool) {
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()

	session, ok := c.sessions[id]

	return session, ok
}

func (c *Conn) Run(ctx context.Context) (runErr error) {
	defer c.closeSessions()
	defer func() {
		if runErr == nil {
			runErr = io.EOF
		}
		c.failPending(runErr)
	}()

	for {
		payload, err := c.transport.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				runErr = ctx.Err()
				return runErr
			}

			runErr = err
			return runErr
		}

		var msg message
		if err := json.Unmarshal(payload, &msg); err != nil {
			runErr = fmt.Errorf("decode CDP message: %w", err)
			return runErr
		}

		if msg.ID != 0 {
			c.resolvePending(msg)
			continue
		}

		// Events for sessions the client never created or attached are
		// dropped: the peer must not be able to allocate session state.
		session, ok := c.lookupSession(msg.SessionID)
		if !ok {
			continue
		}

		session.publish(Event{
			Method:    msg.Method,
			SessionID: msg.SessionID,
			Params:    msg.Params,
		})

		if msg.Method == methodDetachedFromTarget {
			c.removeDetached(msg.Params)
		}
	}
}

const (
	methodDetachedFromTarget = "Target.detachedFromTarget"
	methodDetachFromTarget   = "Target.detachFromTarget"
)

// removeSession forgets a client-attached session once it is detached, so a
// long-lived connection does not accumulate dead sessions. The root session is
// never removed. Subscribers see their channel close after the events already
// buffered, exactly as at connection shutdown.
func (c *Conn) removeSession(id string) {
	if id == "" {
		return
	}

	c.sessionsMu.Lock()
	session, ok := c.sessions[id]
	delete(c.sessions, id)
	if ok {
		c.detached[id] = struct{}{}
	}
	c.sessionsMu.Unlock()

	if ok {
		session.detached.Store(true)
		c.failDetached(id)
		session.closeSubscribers()
	}
}

// failDetached answers the pending commands of a detached session, which Chrome
// never will.
func (c *Conn) failDetached(sessionID string) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()

	for key, ch := range c.pending {
		if key.sessionID == sessionID {
			delete(c.pending, key)
			ch <- response{err: ErrSessionDetached}
		}
	}
}

func (c *Conn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.transport.Close()
	})

	return err
}

func (c *Conn) send(ctx context.Context, msg message) error {
	// The caller has registered for the response already, so a Run that ends
	// after this check still fails it.
	if err := c.stopCause(); err != nil {
		return fmt.Errorf("CDP connection stopped: %w", err)
	}

	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal CDP message: %w", err)
	}

	select {
	case c.writeLock <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("wait to send CDP message: %w", ctx.Err())
	}
	defer func() { <-c.writeLock }()

	if err := c.transport.Send(ctx, payload); err != nil {
		return fmt.Errorf("send CDP message: %w", err)
	}

	return nil
}

func (c *Conn) nextMessageID() int64 {
	return c.nextID.Add(1)
}

func (c *Conn) registerPending(key responseKey, ch chan response) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()

	c.pending[key] = ch
}

func (c *Conn) unregisterPending(key responseKey) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()

	delete(c.pending, key)
}

func (c *Conn) resolvePending(msg message) {
	key := responseKey{id: msg.ID, sessionID: msg.SessionID}

	c.pendingMu.Lock()
	ch, ok := c.pending[key]
	if ok {
		delete(c.pending, key)
	}
	c.pendingMu.Unlock()

	if ok {
		ch <- response{msg: msg}
	}
}

func (c *Conn) failPending(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()

	c.stopped = err
	for key, ch := range c.pending {
		delete(c.pending, key)
		ch <- response{err: err}
	}
}

func (c *Conn) stopCause() error {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()

	return c.stopped
}

func (c *Conn) closeSessions() {
	c.sessionsMu.Lock()
	sessions := make([]*Session, 0, len(c.sessions))
	for _, session := range c.sessions {
		sessions = append(sessions, session)
	}
	c.sessionsMu.Unlock()

	for _, session := range sessions {
		session.closeSubscribers()
	}
}

// removeDetached drops the session named by the params of a successful
// Target.detachFromTarget call.
func (c *Conn) removeDetached(params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) == nil {
		c.removeSession(p.SessionID)
	}
}
