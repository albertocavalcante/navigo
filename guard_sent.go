package navigo

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albertocavalcante/navigo/internal/egress"
)

// guardPassTime is how long a request that the rule has allowed may take to get
// to the proxy, for example because it waits for a free connection.
const guardPassTime = time.Minute

// passes are the requests that Chrome reported and the rule allowed, and that the
// proxy has not seen yet. They are what keeps it from asking twice.
//
// Chrome could be told to mark them with a header, which would be exact. But when
// it is given headers, it no longer shortens the Referer on a redirect to another
// site, which would tell that site more than without a guard.
type passes struct {
	mu   sync.Mutex
	open []pass // by age
}

type pass struct {
	request [sha256.Size]byte
	since   time.Time
}

// passFor holds all that a request on its way has in common with what Chrome
// reported about it. It adds other headers, and the body may not be known.
func passFor(req GuardedRequest) [sha256.Size]byte {
	server, target, _ := egress.Split(req.URL)
	part := slices.ContainsFunc(req.Headers, func(h Header) bool { return strings.EqualFold(h.Name, "Range") })
	hasBody := len(req.Body) > 0 || req.BodyIncomplete

	return sha256.Sum256(fmt.Appendf(nil, "%q %q %q %t %t", req.Method, server, target, part, hasBody))
}

func (p *passes) add(req GuardedRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropOld()
	p.open = append(p.open, pass{passFor(req), time.Now()})
}

// use reports whether req may leave, which each pass is good for once.
func (p *passes) use(req GuardedRequest) bool {
	request := passFor(req)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropOld()
	i := slices.IndexFunc(p.open, func(other pass) bool { return other.request == request })
	if i < 0 {
		return false
	}
	p.open = slices.Delete(p.open, i, i+1)

	return true
}

func (p *passes) dropOld() {
	now := time.Now()
	fresh := slices.IndexFunc(p.open, func(other pass) bool { return now.Sub(other.since) < guardPassTime })
	if fresh < 0 {
		fresh = len(p.open)
	}
	p.open = slices.Delete(p.open, 0, fresh)
}

// judgeSent lets a request go to its server only if the rule has allowed it, and
// asks the rule if Chrome did not. It is the last to see a request: whatever
// changes one must come before.
func (g *guard) judgeSent(address string, sent *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	if g.failure() != nil {
		return egress.Refusal(sent), nil
	}
	req := GuardedRequest{URL: address, Method: sent.Method, BodyIncomplete: sent.ContentLength != 0}
	for name, values := range sent.Header {
		for _, value := range values {
			req.Headers = append(req.Headers, Header{Name: name, Value: value})
		}
	}
	slices.SortStableFunc(req.Headers, func(a, b Header) int { return strings.Compare(a.Name, b.Name) })
	if g.passes.use(req) {
		return send(sent)
	}

	body := sent.Body
	start, err := io.ReadAll(io.LimitReader(body, guardMaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	if len(start) > 0 {
		sent.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(start), body), body}
	}
	req.Body = start[:min(len(start), guardMaxBody)]
	req.BodyIncomplete = len(start) > guardMaxBody

	allow, reason := false, errGuardServiceWorker
	if !slices.ContainsFunc(req.Headers, isServiceWorkerScript) {
		allow, reason = g.ask(sent.Context(), req)
	}
	if allow && g.failure() != nil {
		allow, reason = false, errors.New("the guard has ended")
	}
	if !allow {
		g.report(req, reason)
		return egress.Refusal(sent), nil
	}

	return send(sent)
}
