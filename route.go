package navigo

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpfetch "github.com/albertocavalcante/navigo/cdp/proto/fetch"
)

// routeCleanupTimeout bounds each step that undoes, removes or tears down
// routes: a wait for the route lock, or a CDP call.
const routeCleanupTimeout = 5 * time.Second

var errInterceptedRequestResolved = errors.New("intercepted request already resolved")

type RouteHandler func(context.Context, *InterceptedRequest)

type RouteOption func(*routeConfig)

type InterceptStage string

const (
	InterceptStageRequest  InterceptStage = "request"
	InterceptStageResponse InterceptStage = "response"
)

type routeConfig struct {
	stage InterceptStage
}

type routeEntry struct {
	pattern string
	stage   InterceptStage
	handler RouteHandler
}

type Header struct {
	Name  string
	Value string
}

type ContinueOption func(*continueConfig)

type continueConfig struct {
	url               string
	method            string
	postData          []byte
	headers           []Header
	interceptResponse bool
}

type FulfillOption func(*fulfillConfig)

type fulfillConfig struct {
	headers        []Header
	responsePhrase string
}

type InterceptedRequest struct {
	page    *Page
	request cdpfetch.RequestPaused
	stage   InterceptStage

	mu       sync.Mutex
	resolved bool
	cancel   context.CancelFunc
}

func defaultRouteConfig() routeConfig {
	return routeConfig{stage: InterceptStageRequest}
}

func WithRouteStage(stage InterceptStage) RouteOption {
	return func(config *routeConfig) {
		config.stage = stage
	}
}

func WithContinueURL(url string) ContinueOption {
	return func(config *continueConfig) {
		config.url = url
	}
}

func WithContinueMethod(method string) ContinueOption {
	return func(config *continueConfig) {
		config.method = method
	}
}

func WithContinuePostData(postData []byte) ContinueOption {
	return func(config *continueConfig) {
		config.postData = append([]byte(nil), postData...)
	}
}

func WithContinueHeaders(headers []Header) ContinueOption {
	return func(config *continueConfig) {
		config.headers = append([]Header(nil), headers...)
	}
}

func WithContinueHeader(name, value string) ContinueOption {
	return func(config *continueConfig) {
		config.headers = append(config.headers, Header{Name: name, Value: value})
	}
}

func WithInterceptResponse() ContinueOption {
	return func(config *continueConfig) {
		config.interceptResponse = true
	}
}

func WithFulfillHeaders(headers []Header) FulfillOption {
	return func(config *fulfillConfig) {
		config.headers = append([]Header(nil), headers...)
	}
}

func WithFulfillHeader(name, value string) FulfillOption {
	return func(config *fulfillConfig) {
		config.headers = append(config.headers, Header{Name: name, Value: value})
	}
}

func WithResponsePhrase(phrase string) FulfillOption {
	return func(config *fulfillConfig) {
		config.responsePhrase = phrase
	}
}

// Route calls handler for requests whose URL matches pattern, a CDP urlPattern:
// "*" is any run of characters, "?" is zero or one, and "\" escapes the next
// character. An empty pattern matches every request.
//
// The returned func removes the route. Fetch is disabled with the last one; if
// that fails, paused requests are still continued and calling it again retries.
func (p *Page) Route(ctx context.Context, pattern string, handler RouteHandler, opts ...RouteOption) (func(), error) {
	if handler == nil {
		return nil, errors.New("route request: nil handler")
	}

	config := defaultRouteConfig()
	for _, opt := range opts {
		opt(&config)
	}
	if config.stage != InterceptStageRequest && config.stage != InterceptStageResponse {
		return nil, fmt.Errorf("route request: unsupported intercept stage %q", config.stage)
	}
	if pattern == "" {
		pattern = "*"
	}

	entry := &routeEntry{
		pattern: pattern,
		stage:   config.stage,
		handler: handler,
	}

	unlock, err := p.lockRoutes(ctx)
	if err != nil {
		return nil, fmt.Errorf("route request: %w", err)
	}
	defer unlock()

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errors.New("route request: page closed")
	}
	id := p.nextRouteID
	p.nextRouteID++
	if p.routes == nil {
		p.routes = make(map[int]*routeEntry)
	}
	p.routes[id] = entry
	p.mu.Unlock()

	if err := p.ensureRouteLoop(); err != nil {
		p.removeRoute(id)
		return nil, err
	}
	if err := p.syncRoutes(ctx); err != nil {
		p.removeRoute(id)

		// ctx may be done, and Chrome may or may not have applied the new
		// patterns, so put the earlier ones back on a fresh context.
		undoCtx, undoCancel := context.WithTimeout(context.Background(), routeCleanupTimeout)
		defer undoCancel()

		return nil, errors.Join(err, p.applyRoutes(undoCtx))
	}
	if p.isClosed() {
		// Close gave up waiting for this call, so the teardown is left to it.
		undoCtx, undoCancel := context.WithTimeout(context.Background(), routeCleanupTimeout)
		defer undoCancel()

		return nil, errors.Join(errors.New("route request: page closed"), p.stopRoutes(undoCtx))
	}

	cancel := func() {
		p.removeRoute(id)

		lockCtx, lockCancel := context.WithTimeout(context.Background(), routeCleanupTimeout)
		defer lockCancel()

		unlock, err := p.lockRoutes(lockCtx)
		if err != nil {
			return
		}
		defer unlock()

		// A new deadline: the wait must not use up the time for the CDP calls.
		stopCtx, stopCancel := context.WithTimeout(context.Background(), routeCleanupTimeout)
		defer stopCancel()

		_ = p.applyRoutes(stopCtx)
	}

	return cancel, nil
}

// lockRoutes serializes changes to the route set together with the CDP calls
// that report it to Chrome. Without it an older set of patterns can arrive
// last, or a last cancel can clear a route that is being added. The route loop
// never takes this lock, so stopRoutes can wait for the loop while holding it.
func (p *Page) lockRoutes(ctx context.Context) (func(), error) {
	p.mu.Lock()
	if p.routeLock == nil {
		p.routeLock = make(chan struct{}, 1)
	}
	lock := p.routeLock
	p.mu.Unlock()

	unlock := func() { <-lock }

	// An uncontended lock is taken even if ctx is done, so that the caller
	// reports the error of the step that needed ctx.
	select {
	case lock <- struct{}{}:
		return unlock, nil
	default:
	}

	select {
	case lock <- struct{}{}:
		return unlock, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// applyRoutes makes Chrome match the registered routes. The caller must hold
// the route lock.
func (p *Page) applyRoutes(ctx context.Context) error {
	if p.routeCount() == 0 {
		return p.stopRoutes(ctx)
	}

	return p.syncRoutes(ctx)
}

func (p *Page) ensureRouteLoop() error {
	p.mu.Lock()
	if p.routeDone != nil {
		p.mu.Unlock()
		return nil
	}
	p.routeDone = make(chan struct{})
	done := p.routeDone
	p.mu.Unlock()

	// A dropped Fetch.requestPaused would leave its request hanging.
	events, cancel := p.session.SubscribeLossless()
	routeCtx, routeCancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.routeCancel = func() {
		routeCancel() // abandons a call the loop is waiting on
		cancel()
	}
	p.mu.Unlock()

	go func() {
		defer close(done)
		defer cancel()
		defer routeCancel()

		for event := range events {
			// A stopped loop must not take requests that belong to its successor.
			if routeCtx.Err() != nil {
				return
			}
			if event.Method != cdpfetch.EventRequestPaused {
				continue
			}

			paused, err := cdpfetch.DecodeRequestPaused(event.Params)
			if err != nil {
				continue
			}

			entry := p.matchRoute(*paused)
			if entry == nil {
				req := newInterceptedRequest(p, *paused)
				// The reply may be slow or lost; later requests must not wait.
				go func() { _ = req.continueUnresolved(routeCtx) }()
				continue
			}

			p.dispatchInterceptedRequest(routeCtx, entry, *paused)
		}
	}()

	return nil
}

// stopRoutes removes every route, disables Fetch and ends the route loop. If
// Fetch cannot be disabled the loop keeps running, so that requests Chrome
// still pauses are continued, and a later call tries again. The caller must
// hold the route lock.
func (p *Page) stopRoutes(ctx context.Context) error {
	p.mu.Lock()
	clear(p.routes)
	cancel := p.routeCancel
	done := p.routeDone
	p.mu.Unlock()

	if done == nil {
		return nil
	}

	if p.session != nil {
		// A detached session took its interception with it.
		err := cdpfetch.Disable().Do(ctx, p.session)
		if err != nil && !errors.Is(err, cdp.ErrSessionDetached) {
			return fmt.Errorf("route request: disable fetch domain: %w", err)
		}
	}

	if cancel != nil {
		cancel()
	}

	// Forget the loop first: a canceled one ends by itself, even if ctx is done.
	p.mu.Lock()
	p.routeCancel = nil
	p.routeDone = nil
	p.mu.Unlock()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("route request: wait for route loop: %w", ctx.Err())
	}
}

// closeRoutes is stopRoutes for Page.Close.
func (p *Page) closeRoutes(ctx context.Context) error {
	// A Route call stuck on Chrome must not keep Close from the target.
	lockCtx, lockCancel := context.WithTimeout(ctx, routeCleanupTimeout)
	defer lockCancel()

	unlock, err := p.lockRoutes(lockCtx)
	if err != nil {
		return fmt.Errorf("route request: %w", err)
	}
	defer unlock()

	stopCtx, stopCancel := teardownContext(ctx)
	defer stopCancel()

	return p.stopRoutes(stopCtx)
}

// teardownContext is for a call that must be made even if ctx is done.
func teardownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), routeCleanupTimeout)
}

func (p *Page) syncRoutes(ctx context.Context) error {
	p.mu.Lock()
	patterns := p.fetchPatternsLocked()
	p.mu.Unlock()

	if len(patterns) == 0 {
		if err := cdpfetch.Disable().Do(ctx, p.session); err != nil {
			return fmt.Errorf("route request: disable fetch domain: %w", err)
		}
		return nil
	}

	params := cdpfetch.Enable().WithPatterns(patterns)
	if err := params.Do(ctx, p.session); err != nil {
		return fmt.Errorf("route request: enable fetch routes: %w", err)
	}

	return nil
}

func (p *Page) fetchPatternsLocked() []cdpfetch.RequestPattern {
	if len(p.routes) == 0 {
		return nil
	}

	patterns := make([]cdpfetch.RequestPattern, 0, len(p.routes))
	for _, route := range p.routes {
		patterns = append(patterns, cdpfetch.RequestPattern{
			URLPattern:   route.pattern,
			RequestStage: fetchRequestStage(route.stage),
		})
	}

	return patterns
}

func (p *Page) routeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.routes)
}

func (p *Page) removeRoute(id int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	delete(p.routes, id)
}

func (p *Page) matchRoute(paused cdpfetch.RequestPaused) *routeEntry {
	stage := interceptedRequestStage(paused)

	p.mu.Lock()
	defer p.mu.Unlock()

	var (
		bestID int
		best   *routeEntry
	)
	for id, route := range p.routes {
		if route.stage != stage {
			continue
		}
		if !globMatch(route.pattern, paused.Request.URL) {
			continue
		}
		if best == nil || id < bestID {
			bestID = id
			best = route
		}
	}

	return best
}

func (p *Page) dispatchInterceptedRequest(parent context.Context, entry *routeEntry, paused cdpfetch.RequestPaused) {
	reqCtx, cancel := context.WithCancel(parent)
	req := newInterceptedRequest(p, paused)
	req.cancel = cancel

	go func() {
		defer cancel()
		defer func() {
			_ = req.continueUnresolved(parent)
		}()
		defer func() {
			_ = recover()
		}()

		entry.handler(reqCtx, req)
	}()
}

func newInterceptedRequest(page *Page, paused cdpfetch.RequestPaused) *InterceptedRequest {
	return &InterceptedRequest{
		page:    page,
		request: paused,
		stage:   interceptedRequestStage(paused),
	}
}

func (r *InterceptedRequest) URL() string {
	return r.request.Request.URL
}

func (r *InterceptedRequest) Method() string {
	return r.request.Request.Method
}

func (r *InterceptedRequest) ResourceType() string {
	return string(r.request.ResourceType)
}

func (r *InterceptedRequest) FrameID() string {
	return string(r.request.FrameID)
}

func (r *InterceptedRequest) NetworkRequestID() string {
	return string(r.request.NetworkID)
}

func (r *InterceptedRequest) Stage() InterceptStage {
	return r.stage
}

func (r *InterceptedRequest) Continue(ctx context.Context, opts ...ContinueOption) error {
	config := continueConfig{}
	for _, opt := range opts {
		opt(&config)
	}

	return r.resolve(ctx, func(callCtx context.Context) error {
		params := cdpfetch.ContinueRequest(r.request.RequestID)
		if config.url != "" {
			params = params.WithURL(config.url)
		}
		if config.method != "" {
			params = params.WithMethod(config.method)
		}
		if len(config.postData) > 0 {
			params = params.WithPostData(base64.StdEncoding.EncodeToString(config.postData))
		}
		if len(config.headers) > 0 {
			params = params.WithHeaders(fetchHeaders(config.headers))
		}
		if config.interceptResponse {
			params = params.WithInterceptResponse(true)
		}

		if err := params.Do(callCtx, r.page.session); err != nil {
			return fmt.Errorf("continue intercepted request: %w", err)
		}
		return nil
	})
}

func (r *InterceptedRequest) Abort(ctx context.Context, reason cdpfetch.ErrorReason) error {
	return r.resolve(ctx, func(callCtx context.Context) error {
		if err := cdpfetch.FailRequest(r.request.RequestID, reason).Do(callCtx, r.page.session); err != nil {
			return fmt.Errorf("abort intercepted request: %w", err)
		}
		return nil
	})
}

func (r *InterceptedRequest) Fulfill(ctx context.Context, status int, body []byte, opts ...FulfillOption) error {
	config := fulfillConfig{}
	for _, opt := range opts {
		opt(&config)
	}

	return r.resolve(ctx, func(callCtx context.Context) error {
		params := cdpfetch.FulfillRequest(r.request.RequestID, status)
		if len(config.headers) > 0 {
			params = params.WithResponseHeaders(fetchHeaders(config.headers))
		}
		if len(body) > 0 {
			params = params.WithBody(base64.StdEncoding.EncodeToString(body))
		}
		if config.responsePhrase != "" {
			params = params.WithResponsePhrase(config.responsePhrase)
		}
		if err := params.Do(callCtx, r.page.session); err != nil {
			return fmt.Errorf("fulfill intercepted request: %w", err)
		}
		return nil
	})
}

func (r *InterceptedRequest) ResponseBody(ctx context.Context) ([]byte, error) {
	if r.stage != InterceptStageResponse {
		return nil, errors.New("get intercepted response body: request is not paused at response stage")
	}

	result, err := cdpfetch.GetResponseBody(r.request.RequestID).Do(ctx, r.page.session)
	if err != nil {
		return nil, fmt.Errorf("get intercepted response body: %w", err)
	}
	if result.Base64Encoded {
		data, err := base64.StdEncoding.DecodeString(result.Body)
		if err != nil {
			return nil, fmt.Errorf("get intercepted response body: decode body: %w", err)
		}
		return data, nil
	}

	return []byte(result.Body), nil
}

func (r *InterceptedRequest) continueUnresolved(ctx context.Context) error {
	return r.tryResolve(ctx, func(callCtx context.Context) error {
		return cdpfetch.ContinueRequest(r.request.RequestID).Do(callCtx, r.page.session)
	})
}

func (r *InterceptedRequest) resolve(ctx context.Context, call func(context.Context) error) error {
	err := r.tryResolve(ctx, call)
	if errors.Is(err, errInterceptedRequestResolved) {
		return err
	}
	return err
}

func (r *InterceptedRequest) tryResolve(ctx context.Context, call func(context.Context) error) error {
	r.mu.Lock()
	if r.resolved {
		r.mu.Unlock()
		return errInterceptedRequestResolved
	}
	r.resolved = true
	cancel := r.cancel
	r.mu.Unlock()

	if err := call(ctx); err != nil {
		r.mu.Lock()
		r.resolved = false
		r.mu.Unlock()
		return err
	}
	if cancel != nil {
		cancel()
	}

	return nil
}

func fetchHeaders(headers []Header) []cdpfetch.HeaderEntry {
	result := make([]cdpfetch.HeaderEntry, 0, len(headers))
	for _, header := range headers {
		result = append(result, cdpfetch.HeaderEntry{Name: header.Name, Value: header.Value})
	}
	return result
}

func fetchRequestStage(stage InterceptStage) cdpfetch.RequestStage {
	if stage == InterceptStageResponse {
		return cdpfetch.RequestStageResponse
	}
	return cdpfetch.RequestStageRequest
}

func interceptedRequestStage(paused cdpfetch.RequestPaused) InterceptStage {
	if paused.ResponseStatusCode != 0 || paused.ResponseErrorReason != "" {
		return InterceptStageResponse
	}
	return InterceptStageRequest
}

// globMatch reports whether value matches pattern the way Chrome matches a CDP
// RequestPattern.urlPattern (base::MatchPattern): "*" is any run of characters,
// "?" is zero or one character, and "\" makes the next character literal.
//
// It must agree with Chrome both ways: a miss leaves a paused request without
// its handler, and an extra hit can hand it to another route's handler.
func globMatch(pattern, value string) bool {
	if pattern == "" {
		return true
	}

	p, v := []rune(pattern), []rune(value)
	for {
		// A run of wildcards allows the next literal run to start at most
		// maxSkip characters further on.
		maxSkip, unbounded := 0, false
		for len(p) > 0 && (p[0] == '*' || p[0] == '?') {
			if p[0] == '*' {
				unbounded = true
			} else {
				maxSkip++
			}
			p = p[1:]
		}
		if unbounded || maxSkip > len(v) {
			maxSkip = len(v)
		}

		// Like Chrome, take the first place it fits and never go back. Chrome
		// also carries a pattern's dangling "\" into the next attempt, so
		// escaped outlives each one.
		found, escaped := false, false
		for skip := 0; skip <= maxSkip && !found; skip++ {
			restPattern, restValue, ok := matchLiteralRun(p, v[skip:], &escaped)
			if ok {
				p, v, found = restPattern, restValue, true
			}
		}
		if !found {
			return false
		}
		if len(p) == 0 {
			return true
		}
	}
}

// matchLiteralRun matches pattern against the start of value up to the next
// unescaped wildcard. A run that ends the pattern must also end the value.
func matchLiteralRun(pattern, value []rune, escaped *bool) (restPattern, restValue []rune, ok bool) {
	for ; len(pattern) > 0; pattern = pattern[1:] {
		char := pattern[0]
		if !*escaped {
			switch char {
			case '*', '?':
				return pattern, value, true
			case '\\':
				*escaped = true
				continue
			}
		}
		*escaped = false

		if len(value) == 0 || value[0] != char {
			return nil, nil, false
		}
		value = value[1:]
	}

	return pattern, value, len(value) == 0
}
