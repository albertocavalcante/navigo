package navigo

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpbrowser "github.com/albertocavalcante/navigo/cdp/proto/browser"
	cdpfetch "github.com/albertocavalcante/navigo/cdp/proto/fetch"
	cdpruntime "github.com/albertocavalcante/navigo/cdp/proto/runtime"
	cdptarget "github.com/albertocavalcante/navigo/cdp/proto/target"
	"github.com/albertocavalcante/navigo/internal/egress"
	"github.com/albertocavalcante/navigo/launcher"
)

const (
	// guardRuleTimeout is how long a rule may take. The script gives up later,
	// after guardHoldTimeout, when nobody has answered it at all.
	guardRuleTimeout = 10 * time.Second
	guardHoldTimeout = 20 * time.Second
	guardCallTimeout = 5 * time.Second
	// guardCloseTimeout covers the second the script waits after closing pages.
	guardCloseTimeout = 10 * time.Second

	// guardMaxBody is the most of a request body that is given to the rule. A
	// multiple of 3 is a whole number of base64 groups.
	guardMaxBody = 6 << 20
	// guardMaxEvent is the most characters Chrome may need to describe a request.
	// It cuts a connection that has 256 MiB waiting, and that would let go of
	// what the connection holds.
	guardMaxEvent      = 160 << 20
	guardMaxConnection = 256 << 20

	// With this many latches, one attempt in 17 has none in the right place.
	guardLatches  = 16
	guardAttempts = 5

	guardAskBinding = "navigoGuardAsk"
	guardCDPBinding = "navigoGuardCDP"
)

// ErrGuardLost is matched by errors.Is when [Browser.Guard] could not be set or
// has stopped working. The browser is closed then.
var ErrGuardLost = errors.New("request guard is not in place")

var (
	// errGuardOrder means that no latch came after the script.
	errGuardOrder         = errors.New("this browser pauses requests in the wrong order")
	errGuardRuleTimeout   = errors.New("the rule took too long")
	errGuardServiceWorker = errors.New("a guarded browser installs no service workers")
	errGuardTooLarge      = errors.New("the request is too large to be held")
	errGuardWebSocket     = errors.New("a guarded browser opens no WebSockets")
)

//go:embed guard.js
var guardScript string

// guardFindAddresses has WebRTC list the addresses that it could send from.
const guardFindAddresses = `new Promise((done, fail) => {
	if (!globalThis.RTCPeerConnection) return done("");
	const peer = new RTCPeerConnection();
	const found = [];
	peer.onicecandidate = ({ candidate }) => {
		if (candidate) return found.push(candidate.candidate);
		peer.close();
		done(found.join(""));
	};
	peer.createDataChannel("");
	peer.createOffer().then((offer) => peer.setLocalDescription(offer)).catch(fail);
})`

// GuardRule decides about one request: true lets it leave the browser. It must
// be safe for concurrent use.
type GuardRule func(context.Context, GuardedRequest) bool

// GuardedRequest is a request that the browser is about to send.
type GuardedRequest struct {
	URL    string
	Method string
	// ResourceType is empty for a request that Chrome did not report, see
	// [Browser.Guard].
	ResourceType string
	// Headers are the ones known so far. Chrome adds cookies later, so only a
	// request that Chrome did not report has them.
	Headers []Header
	Body    []byte
	// BodyIncomplete is set when Body is not known to be the whole body: it is
	// over 6 MiB, or Chrome did not hand it over, as with a stream.
	BodyIncomplete bool
}

type guard struct {
	browser *Browser
	rule    GuardRule
	stopped func(GuardedRequest, error)

	// conn is the guard's own, because closing a connection lets go of what it
	// holds: the browser's one ends with its context and when a page makes it
	// carry too large a message.
	conn  *cdp.Conn
	ended chan struct{} // closed when conn is

	gate      *egress.Gate
	gateCheck chan struct{} // gets a value when checkGate's WebSocket arrives
	checkHost string
	passes    passes

	contextID cdptarget.BrowserContextID
	targetID  cdptarget.TargetID
	canaryID  cdptarget.TargetID
	page      *cdp.Session // runs guardScript
	latch     *cdp.Session // see serveLatch; guarded by checkMu

	checkURL string
	checkMu  sync.Mutex
	latches  []*cdp.Session // the candidates for latch, until check has chosen
	seenBy   []*cdp.Session // who paused the test request, in that order

	lostMu sync.Mutex
	lost   error
	broke  bool // lost by itself, rather than ended on purpose
}

// Guard asks rule about the requests that pages, frames, popups and workers
// make, and stops each one unless rule returns true. That holds from their first
// request on, for requests that outlive their page (sendBeacon, keepalive,
// fetchLater) and for each redirect. URLs that stay inside the browser, such as
// blob:, may be asked about too.
//
// Other web traffic is held to the servers that rule has allowed. The browser is
// set to connect only through this program, which connects to a server, that is a
// scheme, host and port, once rule has allowed a request to it, and refuses all
// else. So WebSocket, WebTransport and WebRTC do not work, not even to
// an allowed server, and this program looks up all host names. Within TLS only the
// server is known, not the request, unless the browser was started with DecryptTLS;
// see below for what that leaves.
//
// The proxy asks for no password, so another program on this machine that finds
// its port can also reach the allowed servers through it. A connection to an
// allowed server that takes nothing of an upload for 5 to 10 minutes is ended,
// also if the browser is still waiting for it.
//
// It is not a sandbox: it relies on Chrome to follow its command line. Where
// nothing at all may leave, limit the network access of the browser process as
// well, for example with a firewall. It needs only the loopback interface.
//
// The browser must be started with [launcher.Options.Guarded], which turns off
// background fetch, FedCM, payment requests, speculative loading, HTTP/2 (for its
// early hints), the Reporting API and network error logging, because their
// requests cannot be stopped. For the same reason there are no service workers:
// Guarded removes those in the profile, and none can be installed. The guard
// opens a second connection to the browser, so it does not work with
// [ConnectTransport], and Guard must be called in the program that launched it.
//
// stopped, if not nil, is called with every request that was stopped. The error
// is nil if rule stopped it, and otherwise says why. Like rule, it may be called
// concurrently. A panic in it is ignored. Once the guard is lost, what it stops
// is no longer reported. Of a WebSocket only the server is known, so its URL has
// the form "//host:port". Other refused connections are not reported.
//
// Call Guard before opening the first page. It closes blank and new tab pages,
// and fails if a website is already open or has registered a service worker. If
// it fails, or ctx ends first, the browser is closed. It cannot be undone.
//
// The guard fails closed. A request is stopped if rule panics or takes over 10
// seconds, or if Chrome needs over 160 Mi characters to describe it, which it
// does for a body of about 22 MiB in the worst case and 68 MiB of plain text.
// Requests are held inside Chrome, by a script in a blank tab of its own, so
// they also stay there if this program ends or loses its connection. That script
// then stops everything, closes all pages and closes the browser.
// [Browser.Close] does the same, and so does the end of the context given to
// [Connect]; end the browser that way, because the shutdown of a process that is
// interrupted can let requests go. If the tab itself is lost, the browser is
// made to crash, and [Browser.Wait] and [Browser.NewPage] return [ErrGuardLost].
//
// With [launcher.Options.DecryptTLS] this program also sees each http and https
// request on its way out, and asks rule about those that Chrome did not report.
// The contract is then that no such request leaves that rule has not allowed:
//   - A request that Chrome reported is asked about once, before it leaves. What
//     rule allowed may leave once, within a minute, if its method and URL are the
//     same, and it has a body or asks for a part of a file only if it did then.
//   - Every other request is asked about when it arrives, with an empty
//     ResourceType and the headers that are sent, cookies included. That can be one
//     that rule has seen before: Chrome may send a request again, for example with
//     a password, and one can wait for over a minute.
//   - If Chrome answers a reported request from its cache, or drops it, an
//     unreported one that is the same in all that may leave in its place, within
//     that minute.
//
// Each request is judged by itself, also on a connection that others have used, and
// what is not a request as a browser sends it ends the connection. This program
// sends one without a body again if the server ends such a connection instead of
// answering, as browsers do. Another program that finds the port of the proxy
// cannot see the traffic of the browser. Its requests to allowed servers are asked
// about as well, unless it takes the place of one as described above.
//
// The browser gets the status 403 for an unreported request that is stopped. A
// server whose certificate is not valid is reported to stopped with its error, a
// URL without a path and no Method; its requests fail in the browser.
//
// Without DecryptTLS, known to reach a server that rule has allowed, without being
// asked about:
//   - The GET for /.well-known/webauthn, when a page names the host as the relying
//     party of a passkey.
//   - The rest of an interrupted download, from the URL that rule allowed.
//   - Extensions, and Chrome's own traffic.
//
// Either way a connection to such a server can be opened in advance.
//
// Not held to those servers is what does not go through a proxy: a search for
// Cast and other devices in the local network, and what the system does for the
// browser, such as checking a certificate or opening a link in another program.
// The limit can be undone by an extension that changes the proxy or WebRTC
// settings, and does not hold in a browser context that a CDP client creates with
// a proxy of its own. Chrome does not learn the address of a server, so
// it cannot tell one of the local network from others; rule has to.
//
// A request that rule allows leaves as it is, so data can still be in its URL.
func (b *Browser) Guard(ctx context.Context, rule GuardRule, stopped func(GuardedRequest, error)) error {
	b.guardMu.Lock()
	if b.guardReady != nil {
		b.guardMu.Unlock()
		return errors.New("guard requests: Guard was already called")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ready := make(chan struct{})
	b.guardReady, b.guardCancel = ready, cancel
	b.guardMu.Unlock()
	defer close(ready)

	g, err := b.startGuard(ctx, rule, stopped)

	b.guardMu.Lock()
	defer b.guardMu.Unlock()
	if err != nil {
		b.guardErr = fmt.Errorf("guard requests: %w: %w", ErrGuardLost, err)
		return b.guardErr
	}
	b.guard = g

	return nil
}

// startGuard closes the browser if it fails.
func (b *Browser) startGuard(ctx context.Context, rule GuardRule, stopped func(GuardedRequest, error)) (*guard, error) {
	for attempt := 1; ; attempt++ {
		checkHost := strings.ToLower(rand.Text()) + ".navigo-guard.invalid"
		g := &guard{
			browser:   b,
			rule:      rule,
			stopped:   stopped,
			ended:     make(chan struct{}),
			gateCheck: make(chan struct{}, 1),
			checkHost: checkHost,
			checkURL:  "http://" + checkHost + "/",
		}
		err := g.start(ctx)
		if err == nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		if err == nil {
			go g.followBrowser()
			return g, nil
		}
		if errors.Is(err, errGuardOrder) && attempt < guardAttempts {
			undoErr := g.undo(ctx)
			if undoErr == nil {
				continue
			}
			err = undoErr
		}

		return nil, errors.Join(err, g.end())
	}
}

// endGuard ends the browser if it has a guard, and reports an error if the
// browser may still be running. Its connections must stay open then.
func (b *Browser) endGuard() error {
	b.guardMu.Lock()
	ready, cancel := b.guardReady, b.guardCancel
	b.guardMu.Unlock()
	if ready == nil {
		return nil
	}

	// A Guard call that has not finished fails now, and closes the browser.
	cancel()
	<-ready
	if g := b.currentGuard(); g != nil {
		return g.end()
	}

	return nil
}

func (b *Browser) currentGuard() *guard {
	b.guardMu.Lock()
	defer b.guardMu.Unlock()

	return b.guard
}

// guardFailure reports why the browser must not be used, if it must not.
func (b *Browser) guardFailure() error {
	b.guardMu.Lock()
	g, err := b.guard, b.guardErr
	b.guardMu.Unlock()

	if g != nil {
		return g.failure()
	}

	return err
}

func (g *guard) start(ctx context.Context) error {
	if g.rule == nil {
		return errors.New("nil rule")
	}
	if err := g.connect(ctx); err != nil {
		return err
	}
	root := g.conn.RootSession()

	var info struct {
		CommandLine string `json:"commandLine"`
	}
	if err := root.Call(ctx, "SystemInfo.getInfo", nil, &info); err != nil {
		return fmt.Errorf("read browser options: %w", err)
	}
	if !launcher.StartedGuarded(info.CommandLine) {
		return errors.New("the browser was not started with launcher.Options.Guarded")
	}
	if g.gate = egress.Find(info.CommandLine); g.gate == nil {
		return errors.New("the browser was not launched by this program, or what was launched has ended")
	}
	g.gate.OnRefusedSocket(g.refuseSocket)
	g.gate.OnBadCertificate(func(server string, err error) {
		go g.report(GuardedRequest{URL: server, BodyIncomplete: true}, err)
	})
	g.gate.Handle(g.judgeSent)

	// A browser context of its own keeps websites out of the tab's renderer
	// process, where they could crash it. It must outlive this connection.
	created, err := cdptarget.CreateBrowserContext().WithDisposeOnDetach(false).Do(ctx, root)
	if err != nil {
		return fmt.Errorf("create guard context: %w", err)
	}
	g.contextID = created.BrowserContextID

	g.targetID, g.page, err = g.openBlank(ctx, g.contextID)
	if err != nil {
		return err
	}
	// Chrome closes a hidden target with the connection that made it, which
	// tells the script that the connection is gone.
	hidden, err := cdptarget.CreateTarget("about:blank").WithBrowserContextID(g.contextID).WithHidden(true).Do(ctx, root)
	if err != nil {
		return fmt.Errorf("create hidden guard target: %w", err)
	}
	g.canaryID = hidden.TargetID
	if err = g.startScript(ctx); err != nil {
		return err
	}

	for range guardLatches {
		if err = g.addLatch(ctx); err != nil {
			return err
		}
	}

	// Documents that loaded earlier keep a way around the guard.
	if err = g.closeEarlierPages(ctx); err != nil {
		return err
	}
	if err = g.refuseServiceWorkers(ctx); err != nil {
		return err
	}

	if err = g.check(ctx); err != nil {
		return err
	}

	return g.checkGate(ctx)
}

func (g *guard) connect(ctx context.Context) error {
	if g.browser.version.WebSocketDebuggerURL == "" {
		return errors.New("connect guard: the browser takes only one connection")
	}
	remote := g.browser.remote
	remote.MaxMessageSize = guardMaxConnection
	conn, _, err := remote.Connect(ctx, g.browser.version.WebSocketDebuggerURL)
	if err != nil {
		return fmt.Errorf("connect guard: %w", err)
	}
	g.conn = conn
	go func() {
		defer close(g.ended)
		_ = conn.Run(context.Background())
	}()

	return nil
}

func (g *guard) addLatch(ctx context.Context) error {
	attached, err := cdptarget.AttachToBrowserTarget().Do(ctx, g.conn.RootSession())
	if err != nil {
		return fmt.Errorf("attach to browser: %w", err)
	}
	latch := g.conn.Session(string(attached.SessionID))
	events, _ := latch.SubscribeLossless()
	go g.serveLatch(latch, events)

	g.checkMu.Lock()
	g.latches = append(g.latches, latch)
	g.checkMu.Unlock()
	if err = cdpfetch.Enable().WithPatterns([]cdpfetch.RequestPattern{{URLPattern: "*"}}).Do(ctx, latch); err != nil {
		return fmt.Errorf("pause requests: %w", err)
	}

	return nil
}

func (g *guard) openBlank(ctx context.Context, contextID cdptarget.BrowserContextID) (cdptarget.TargetID, *cdp.Session, error) {
	root := g.conn.RootSession()

	params := cdptarget.CreateTarget("about:blank").WithBackground(true)
	if contextID != "" {
		params = params.WithBrowserContextID(contextID)
	}
	created, err := params.Do(ctx, root)
	if err != nil {
		return "", nil, fmt.Errorf("create guard tab: %w", err)
	}
	attached, err := cdptarget.AttachToTarget(created.TargetID).WithFlatten(true).Do(ctx, root)
	if err != nil {
		return "", nil, fmt.Errorf("attach to guard tab: %w", err)
	}

	return created.TargetID, g.conn.Session(string(attached.SessionID)), nil
}

func (g *guard) startScript(ctx context.Context) error {
	expose := cdptarget.ExposeDevToolsProtocol(g.targetID).WithBindingName(guardCDPBinding).WithInheritPermissions(true)
	if err := expose.Do(ctx, g.conn.RootSession()); err != nil {
		return fmt.Errorf("give guard tab control of the browser: %w", err)
	}
	if err := cdpruntime.Enable().Do(ctx, g.page); err != nil {
		return fmt.Errorf("enable guard tab runtime: %w", err)
	}
	// For the event that reports a crash.
	if err := g.page.Call(ctx, "Inspector.enable", nil, nil); err != nil {
		return fmt.Errorf("watch guard tab: %w", err)
	}
	if err := cdpruntime.AddBinding(guardAskBinding).Do(ctx, g.page); err != nil {
		return fmt.Errorf("bind guard tab: %w", err)
	}

	events, _ := g.page.SubscribeLossless()
	go g.serveScript(events)

	script := fmt.Sprintf("(%s)(%s, %s, %q, %q, %d, %d, %d)", guardScript, guardCDPBinding, guardAskBinding,
		g.targetID, g.canaryID, guardHoldTimeout.Milliseconds(), base64.StdEncoding.EncodedLen(guardMaxBody), guardMaxEvent)
	started, err := g.evaluate(ctx, g.page, script)
	if err == nil && started != true {
		err = errors.New("unexpected answer")
	}
	if err != nil {
		return fmt.Errorf("start guard script: %w", err)
	}

	return nil
}

func (g *guard) evaluate(ctx context.Context, session *cdp.Session, expression string) (any, error) {
	result, err := cdpruntime.Evaluate(expression).WithAwaitPromise(true).WithReturnByValue(true).Do(ctx, session)
	if err != nil {
		return nil, err
	}
	if result.ExceptionDetails != nil {
		return nil, errors.New(exceptionText(result.ExceptionDetails))
	}

	return result.Result.Value, nil
}

// closeEarlierPages closes the blank pages that were open before requests were
// paused, and fails if anything of a website is running.
func (g *guard) closeEarlierPages(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, guardCallTimeout)
	defer cancel()
	root := g.conn.RootSession()

	for first := true; ; first = false {
		// The default filter leaves out some kinds of target.
		listed, err := cdptarget.GetTargets().WithFilter(cdptarget.TargetFilter{{}}).Do(ctx, root)
		if err != nil {
			return fmt.Errorf("list open pages: %w", err)
		}

		blanks := 0
		for _, info := range listed.TargetInfos {
			if info.BrowserContextID == g.contextID || isBrowserUI(info) {
				continue
			}
			if !isBlankPage(info) {
				return fmt.Errorf("%s %q is already open", info.Type, info.URL)
			}
			blanks++
			if !first {
				continue
			}
			if _, err := cdptarget.CloseTarget(info.TargetID).Do(ctx, root); err != nil {
				return fmt.Errorf("close earlier page: %w", err)
			}
		}
		if blanks == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("close earlier pages: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// refuseServiceWorkers fails if a website has a service worker, running or not.
// Chrome does not ask about its updates, static routes and navigation preloads.
func (g *guard) refuseServiceWorkers(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, guardCallTimeout)
	defer cancel()

	var open struct {
		IDs []cdptarget.BrowserContextID `json:"browserContextIds"`
	}
	if err := g.conn.RootSession().Call(ctx, "Target.getBrowserContexts", nil, &open); err != nil {
		return fmt.Errorf("list browser contexts: %w", err)
	}
	for _, id := range append(open.IDs, "") { // "" is the default one
		if id == g.contextID {
			continue
		}
		scopes, err := g.serviceWorkers(ctx, id)
		if err != nil {
			return fmt.Errorf("list service workers: %w", err)
		}
		for _, scope := range scopes {
			if !strings.HasPrefix(scope, "chrome-extension://") {
				return fmt.Errorf("a service worker is registered for %q", scope)
			}
		}
	}

	return nil
}

// serviceWorkers returns the scopes of all that are registered.
func (g *guard) serviceWorkers(ctx context.Context, contextID cdptarget.BrowserContextID) ([]string, error) {
	targetID, session, err := g.openBlank(ctx, contextID)
	if err != nil {
		return nil, err
	}
	events, unsubscribe := session.SubscribeLossless()
	defer unsubscribe()
	if err = session.Call(ctx, "ServiceWorker.enable", nil, nil); err != nil {
		return nil, err
	}

	// Chrome first sends the whole list, also when it is empty.
	var listed struct {
		Registrations []struct {
			ScopeURL string `json:"scopeURL"`
		} `json:"registrations"`
	}
	for found := false; !found; {
		select {
		case event, ok := <-events:
			if !ok {
				return nil, errors.New("the page is gone")
			}
			if event.Method != "ServiceWorker.workerRegistrationUpdated" {
				continue
			}
			if err = json.Unmarshal(event.Params, &listed); err != nil {
				return nil, err
			}
			found = true
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if _, err = cdptarget.CloseTarget(targetID).Do(ctx, g.conn.RootSession()); err != nil {
		return nil, err
	}

	scopes := make([]string, 0, len(listed.Registrations))
	for _, registration := range listed.Registrations {
		scopes = append(scopes, registration.ScopeURL)
	}

	return scopes, nil
}

// isBrowserUI reports targets that are not web content. A "tab" stands for a
// page that is listed as well.
func isBrowserUI(info cdptarget.TargetInfo) bool {
	switch info.Type {
	case "browser", "browser_ui", "tab":
		return true
	case "page":
		return false
	}

	return strings.HasPrefix(info.URL, "chrome-extension://") || strings.HasPrefix(info.URL, "chrome-untrusted://") ||
		strings.HasPrefix(info.URL, "chrome://")
}

func isBlankPage(info cdptarget.TargetInfo) bool {
	return info.Type == "page" && slices.Contains([]string{
		"", "about:blank", "chrome://newtab/", "chrome://new-tab-page/",
	}, info.URL)
}

// check sends a request from a new page, and fails unless the script and all
// latches pause it. The address does not exist, should the request get out.
//
// Each request is paused by one after the other, in an order that Chrome picks
// (by memory address) but then keeps. The latch has to come after the script: it
// then also stops what the script was holding when its tab is lost. So the last
// one becomes the latch and the others are removed.
func (g *guard) check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, guardCallTimeout)
	defer cancel()
	root := g.conn.RootSession()

	targetID, session, err := g.openBlank(ctx, "")
	if err != nil {
		return err
	}
	send := `fetch(` + strconv.Quote(g.checkURL) + `, {method: "POST", mode: "no-cors", body: "x"}).then(() => 0, () => 0)`
	if _, err = g.evaluate(ctx, session, send); err != nil {
		return fmt.Errorf("send test request: %w", err)
	}
	if _, err = cdptarget.CloseTarget(targetID).Do(ctx, root); err != nil {
		return fmt.Errorf("close test page: %w", err)
	}

	g.checkMu.Lock()
	seenBy, latches := g.seenBy, g.latches
	complete := len(seenBy) == len(latches)+1 && slices.Contains(seenBy, g.page)
	if complete && seenBy[len(seenBy)-1] != g.page {
		g.latch = seenBy[len(seenBy)-1]
		g.latches = []*cdp.Session{g.latch}
	}
	latch := g.latch
	g.checkMu.Unlock()

	if !complete {
		return errors.New("this browser did not pause a test request")
	}
	if latch == nil {
		return errGuardOrder
	}
	for _, other := range latches {
		if other == latch {
			continue
		}
		if err := cdptarget.DetachFromTarget().WithSessionID(cdptarget.SessionID(other.ID())).Do(ctx, root); err != nil {
			return fmt.Errorf("remove spare session: %w", err)
		}
	}

	return nil
}

// checkGate fails unless WebSockets come to the gate and WebRTC finds no address
// to send from. A policy of the machine or an extension can overrule what the
// browser was started with.
func (g *guard) checkGate(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, guardCallTimeout)
	defer cancel()

	targetID, session, err := g.openBlank(ctx, "")
	if err != nil {
		return err
	}
	connect := `new Promise((done) => {
		const socket = new WebSocket(` + strconv.Quote("ws://"+g.checkHost+"/") + `);
		socket.onopen = socket.onerror = () => done(true);
	})`
	if _, err = g.evaluate(ctx, session, connect); err != nil {
		return fmt.Errorf("open test WebSocket: %w", err)
	}
	select {
	case <-g.gateCheck:
	default:
		return errors.New("this browser does not use the guard's proxy")
	}

	found, err := g.evaluate(ctx, session, guardFindAddresses)
	if err != nil {
		return fmt.Errorf("try WebRTC: %w", err)
	}
	if found != "" {
		return errors.New("this browser does not keep WebRTC to the guard's proxy")
	}
	if _, err = cdptarget.CloseTarget(targetID).Do(ctx, g.conn.RootSession()); err != nil {
		return fmt.Errorf("close test page: %w", err)
	}

	return nil
}

func (g *guard) refuseSocket(address string) {
	if address == g.checkHost+":80" {
		select {
		case g.gateCheck <- struct{}{}:
		default:
		}
		return
	}
	go g.report(GuardedRequest{URL: "//" + address, Method: "GET", ResourceType: "WebSocket", BodyIncomplete: true}, errGuardWebSocket)
}

// passCheck answers a test request, and reports whether it was one. Each that
// sees it lets it on to the next, and the last stops it.
func (g *guard) passCheck(url string, by *cdp.Session) (allow, isCheck bool) {
	if url != g.checkURL {
		return false, false
	}

	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	g.seenBy = append(g.seenBy, by)

	return len(g.seenBy) <= len(g.latches), true
}

// undo takes the guard away again, for another attempt.
func (g *guard) undo(ctx context.Context) error {
	g.retire()

	// Otherwise the script would close the browser.
	if _, err := g.evaluate(ctx, g.page, "navigoGuard.disarm()"); err != nil {
		return fmt.Errorf("undo: %w", err)
	}
	if err := cdptarget.DisposeBrowserContext(g.contextID).Do(ctx, g.conn.RootSession()); err != nil {
		return fmt.Errorf("undo: %w", err)
	}
	if err := g.conn.Close(); err != nil {
		return fmt.Errorf("undo: %w", err)
	}
	<-g.ended

	return nil
}

// heldRequest is what the script asks about.
type heldRequest struct {
	ID         int             `json:"id"`
	URL        string          `json:"url"`
	Method     string          `json:"method"`
	Type       string          `json:"type"`
	Headers    json.RawMessage `json:"headers"`
	Body       []string        `json:"body"`
	Incomplete bool            `json:"incomplete"`
	TooLarge   bool            `json:"tooLarge"`
}

func (h heldRequest) guarded() (GuardedRequest, error) {
	req := GuardedRequest{URL: h.URL, Method: h.Method, ResourceType: h.Type, BodyIncomplete: h.Incomplete}

	var headers map[string]string
	if err := json.Unmarshal(h.Headers, &headers); err != nil {
		return req, fmt.Errorf("decode request headers: %w", err)
	}
	for name, value := range headers {
		req.Headers = append(req.Headers, Header{Name: name, Value: value})
	}
	slices.SortFunc(req.Headers, func(a, b Header) int { return strings.Compare(a.Name, b.Name) })

	for _, part := range h.Body {
		data, err := base64.StdEncoding.DecodeString(part)
		if err != nil {
			return req, fmt.Errorf("decode request body: %w", err)
		}
		req.Body = append(req.Body, data...)
	}

	return req, nil
}

// serveScript answers the script until the tab or the connection is gone.
func (g *guard) serveScript(events <-chan cdp.Event) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for event := range events {
		switch event.Method {
		case cdpruntime.EventExecutionContextsCleared, "Inspector.targetCrashed":
			go g.lose(errors.New("the guard's script is gone"))
			continue
		case cdpruntime.EventBindingCalled:
		default:
			continue
		}
		// A question that cannot be read is not answered, so the script stops
		// the request.
		called, err := cdpruntime.DecodeBindingCalled(event.Params)
		if err != nil || called.Name != guardAskBinding {
			continue
		}
		var held heldRequest
		if err := json.Unmarshal([]byte(called.Payload), &held); err != nil {
			continue
		}
		go g.judge(ctx, held)
	}

	g.lose(errors.New("the guard's tab is gone"))
}

func (g *guard) judge(ctx context.Context, held heldRequest) {
	allow, isCheck := g.passCheck(held.URL, g.page)
	if isCheck {
		_ = g.settle(ctx, held.ID, allow)
		return
	}

	req, reason := held.guarded()
	switch {
	case reason != nil:
	case held.TooLarge:
		reason = errGuardTooLarge
	case slices.ContainsFunc(req.Headers, isServiceWorkerScript):
		reason = errGuardServiceWorker
	default:
		allow, reason = g.ask(ctx, req)
	}
	if allow {
		if reason = g.gate.Allow(req.URL); reason != nil {
			allow = false
		} else if g.gate.Decrypts() {
			g.passes.add(req)
		}
	}
	err := g.settle(ctx, held.ID, allow)
	if allow && err == nil {
		return
	}
	if allow {
		reason = fmt.Errorf("let request go: %w", err)
	}
	g.report(req, reason)
}

func (g *guard) report(req GuardedRequest, reason error) {
	if g.stopped == nil {
		return
	}
	// A bug in the caller's code must not end the program while it browses.
	defer func() { _ = recover() }()

	g.stopped(req, reason)
}

// isServiceWorkerScript finds the header that browsers must send for the main
// script of a service worker. Navigation preload needs one, and is not paused.
func isServiceWorkerScript(header Header) bool {
	return strings.EqualFold(header.Name, "Service-Worker")
}

func (g *guard) settle(ctx context.Context, id int, allow bool) error {
	ctx, cancel := context.WithTimeout(ctx, guardCallTimeout)
	defer cancel()

	_, err := g.evaluate(ctx, g.page, fmt.Sprintf("navigoGuard.settle(%d, %t)", id, allow))

	return err
}

// ask runs the rule. Anything but a timely true is a no.
func (g *guard) ask(ctx context.Context, req GuardedRequest) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, guardRuleTimeout)
	defer cancel()

	type verdict struct {
		allow  bool
		reason error
	}
	done := make(chan verdict, 1)
	go func() {
		v := verdict{reason: errors.New("the rule did not return")}
		defer func() {
			if cause := recover(); cause != nil {
				v = verdict{reason: fmt.Errorf("the rule panicked: %v", cause)}
			}
			done <- v
		}()

		// A copy, so that the rule cannot change what is reported.
		mine := req
		mine.Headers, mine.Body = slices.Clone(req.Headers), bytes.Clone(req.Body)
		v = verdict{allow: g.rule(ctx, mine)}
	}()

	select {
	case v := <-done:
		return v.allow, v.reason
	case <-ctx.Done():
		return false, errGuardRuleTimeout
	}
}

// serveLatch pauses every request a second time, on this connection, and lets
// it on only while the script is alive to judge it. It is what stops requests
// when the guard's tab is lost, and the script is what stops them when this
// connection is. It comes after the script; see check.
func (g *guard) serveLatch(latch *cdp.Session, events <-chan cdp.Event) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for event := range events {
		if event.Method != cdpfetch.EventRequestPaused {
			continue
		}
		var paused struct {
			RequestID cdpfetch.RequestID `json:"requestId"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if err := json.Unmarshal(event.Params, &paused); err != nil {
			g.lose(fmt.Errorf("decode paused request: %w", err))
			continue
		}
		go g.latchRequest(ctx, latch, paused.RequestID, paused.Request.URL)
	}

	g.checkMu.Lock()
	inUse := g.latch == latch
	g.checkMu.Unlock()
	if inUse {
		g.lose(errors.New("the guard's session is gone"))
	}
}

func (g *guard) latchRequest(ctx context.Context, latch *cdp.Session, id cdpfetch.RequestID, url string) {
	allow, isCheck := g.passCheck(url, latch)
	if !isCheck {
		allow = g.scriptAlive(ctx)
	}

	ctx, cancel := context.WithTimeout(ctx, guardCallTimeout)
	defer cancel()

	// An error means that the request or the connection is gone.
	if allow {
		_ = cdpfetch.ContinueRequest(id).Do(ctx, latch)
	} else {
		_ = cdpfetch.FailRequest(id, cdpfetch.ErrorReasonBlockedByClient).Do(ctx, latch)
	}
}

func (g *guard) scriptAlive(ctx context.Context) bool {
	if g.failure() != nil {
		return false
	}

	ctx, cancel := context.WithTimeout(ctx, guardCallTimeout)
	defer cancel()

	alive, err := g.evaluate(ctx, g.page, "navigoGuard.alive")
	if err == nil && alive != true {
		err = fmt.Errorf("unexpected answer %v", alive)
	}
	if err != nil {
		g.lose(fmt.Errorf("the guard's tab does not answer: %w", err))
		return false
	}

	return true
}

func (g *guard) failure() error {
	g.lostMu.Lock()
	defer g.lostMu.Unlock()

	return g.lost
}

// lose records that the guard broke, which makes the latch stop all requests,
// and ends the browser at once. An orderly exit closes the connections before
// all pages have stopped sending.
func (g *guard) lose(cause error) {
	g.lostMu.Lock()
	if g.lost != nil {
		g.lostMu.Unlock()
		return
	}
	g.lost = fmt.Errorf("%w: %w", ErrGuardLost, cause)
	g.broke = true
	g.lostMu.Unlock()

	if g.gate != nil {
		g.gate.Close()
	}
	g.crash()
}

// retire is lose for when that is intended. It reports whether it was the first.
func (g *guard) retire() bool {
	g.lostMu.Lock()
	defer g.lostMu.Unlock()

	if g.lost != nil {
		return false
	}
	g.lost = fmt.Errorf("%w: it was ended", ErrGuardLost)

	return true
}

// brokeWith is the reason the guard ended the browser, if it did.
func (g *guard) brokeWith() error {
	g.lostMu.Lock()
	defer g.lostMu.Unlock()

	if !g.broke {
		return nil
	}

	return g.lost
}

// crash ends the browser process without a shutdown. Either connection will do.
func (g *guard) crash() {
	ctx, cancel := context.WithTimeout(context.Background(), guardCallTimeout)
	defer cancel()

	var sent sync.WaitGroup
	for _, conn := range []*cdp.Conn{g.conn, g.browser.conn} {
		if conn != nil {
			sent.Go(func() { _ = cdpbrowser.Crash().Do(ctx, conn.RootSession()) })
		}
	}
	sent.Wait()
}

// end closes the pages and the browser, and returns once the browser is gone. An
// error means that it may not be, and then the latch still stops everything.
func (g *guard) end() error {
	if g.retire() {
		g.closeOrderly()
	}
	if g.isGone(100 * time.Millisecond) {
		return nil
	}
	g.crash()
	if g.isGone(guardCallTimeout) {
		return nil
	}

	return errors.New("end guarded browser: it is still running")
}

// closeOrderly has the script close all pages and then the browser. Without a
// tab the guard was never set, so nothing is held that this could let go of.
func (g *guard) closeOrderly() {
	ctx, cancel := context.WithTimeout(context.Background(), guardCallTimeout)
	defer cancel()

	var err error
	switch {
	case g.page != nil:
		_, err = g.evaluate(ctx, g.page, "void navigoGuard.leave()")
	case g.conn != nil:
		err = cdpbrowser.Close().Do(ctx, g.conn.RootSession())
	default:
		err = cdpbrowser.Close().Do(ctx, g.browser.conn.RootSession())
	}
	if err == nil {
		g.isGone(guardCloseTimeout)
	}
}

// isGone waits for the browser to end the connection.
func (g *guard) isGone(wait time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()

	if g.conn == nil {
		return drain(ctx, g.browser.conn.RootSession())
	}
	select {
	case <-g.ended:
		return true
	case <-ctx.Done():
		return false
	}
}

// drain reports whether the session ends before ctx does.
func drain(ctx context.Context, session *cdp.Session) bool {
	events, cancel := session.SubscribeLossless()
	defer cancel()

	for {
		select {
		case _, open := <-events:
			if !open {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
}

// followBrowser ends the browser when the caller's connection to it is gone.
func (g *guard) followBrowser() {
	drain(context.Background(), g.browser.conn.RootSession())
	_ = g.end()
}
