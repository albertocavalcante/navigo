# navigo

Pure Go browser automation for CDP-first agentic workflows.

Current state:

- Design is in [DESIGN.md](./DESIGN.md)
- Core CDP transport/session foundation is in place
- Browser connection, page creation, navigation, lifecycle waiting, JS evaluation, and remote object handles are implemented
- Early DOM selector, node-resolution, and element helper APIs are implemented
- Seed CDP code generation exists in `tools/cdpgen` for `Accessibility`, `Browser`, `CSS`, `DOM`, `DOMSnapshot`, `Emulation`, `Fetch`, `IO`, `Input`, `Log`, `Network`, `Overlay`, `Page`, `Performance`, `Runtime`, `Security`, `Storage`, and `Target`

## Low-level header dictionaries

Generated `network.Headers` and `fetch.Headers` use `map[string]json.RawMessage`
for CDP's open header objects. Members survive decoding and can be set explicitly:

```go
headers := network.Headers{"Accept": json.RawMessage(`"application/json"`)}
err := network.SetExtraHTTPHeaders(headers).Do(ctx, session)
```

A zero-value dictionary encodes as `{}`. These low-level types can contain
sensitive headers; the high-level `NetworkEvent` observer continues to omit headers.

## Request guard

`Browser.Guard` asks a rule about the requests of every page, frame, popup and
worker, and stops those it does not allow. The browser has to be started for it:

```go
proc, err := (launcher.Local{}).Launch(ctx, launcher.Options{Guarded: true})
// ...
browser, err := navigo.Connect(ctx, proc.RemoteURL())
// ...
err = browser.Guard(ctx, rule, stopped) // before the first page
```

`Guarded` changes the profile for good, even if the browser then does not start:
it turns off speculative loading and removes all service workers, also those of
extensions.

Web traffic then goes only through your program, and only to servers (scheme, host
and port) to which the rule has allowed a request. That stops what
Chrome never asks about: WebSocket, WebTransport and WebRTC do not work at all,
and Chrome looks up no names, your program does. A guarded browser therefore has no network before
`Guard`, which must be called in the program that launched it, and does not use
the proxy of the system. The proxy asks for no password, so other programs on the
machine that find its port can reach the allowed servers through it.

### Decrypting the traffic

```go
launcher.Options{Guarded: true, DecryptTLS: true}
```

Your program then sees every http and https request on its way out, and `Guard`
asks the rule about those that Chrome does not report, with an empty `ResourceType`.

- The key is created for the one browser and stays in the memory of your program.
  Chrome is told to accept it, and refuses other bad certificates as before.
  Nothing is added to a trust store.
- Your program checks the certificates of the servers itself, and a connection to one
  with a bad certificate fails. Chrome's revocation lists and certificate
  transparency are not used.
- Servers see TLS and HTTP/1.1 as Go sends them, and some may refuse that.

### Limits

**It is not a sandbox.** It relies on Chrome to use that way, which the search for
Cast devices, for one, does not. Without `DecryptTLS`, only the server is known inside
TLS. So the passkey
`/.well-known/webauthn` lookup, the rest of an interrupted download, extensions
and Chrome's own traffic can still reach a server that the rule has allowed. Where
nothing at all may leave, also limit the network access of the browser process,
for example with a firewall: it needs only the loopback interface. The
documentation of `Guard` has the full list and what `Guarded` turns off.

## Observer reliability

A slow reader does not block other subscribers. After the observer's event
channel closes, use `Stats()` and `Err()` to check for incomplete results.
`RawDropped` counts missed session events of unknown kind. `Dropped` counts
decoded events that could not fit in the output queue. A delivery means an
event entered its queue, even if the reader has yet to consume it.

A malformed event ends the observer with `ErrNetworkEventDecode`. Its contents
stay out of the error. `Rejected` counts the offending event and `Abandoned`
counts buffered events discarded after it. `Ignored` covers unrelated events.
Explicit `Close()` reports `context.Canceled` unless a queued decode fails first
or the observer already finished. Ordinary source closure leaves `Err()` nil.
These counters only cover the lifetime of this subscription.

`ObserveLog`, `ObserveConsole` and `ObserveExceptions` have `Dropped()`, the
number of events lost so far because a slow reader left the output queue full.
`Close()` stops new events; drain `Events()` to get those already received.

### Verify a local Chrome run

With Chrome or Chromium installed, run the opt-in integration tests from
the repository root.

```sh
NAVIGO_TEST_CHROME=1 go test -race -count=1 -run '^TestNetwork(Observer|Outcomes|Restart)WithLocalChrome$' .
```

The first test launches a headless browser with a temporary profile. A loopback
server counts one GET for each of two local documents. One observer sees the
first document, another sees the second, and a third spans both. The test
checks the request, response status and completion for each document, drains
the closed observers and reconciles the counters. Unrelated browser events
count toward deliveries but cannot satisfy a document check.

The second test counts three server requests across two browser request
IDs. A local redirect leads to a successful page load. A separate fetch
receives HTTP 200, then the server closes the connection after five of ten
declared bytes. The page must detect the failed read, and the observer must
report a failed transfer. The observer exposes both request starts in the
redirect chain. Its high-level events omit the intermediate redirect status.

The restart test stops Chrome while the server holds a request open.
It checks that the server sees a disconnect and the first observer drains
within ten seconds. Chrome may report a transfer failure or simply close
the stream. Neither outcome establishes a successful response. The test
launches another browser and checks that the new observer sees only its
own fixture request and the old counters stay fixed.

Each launch uses a temporary profile. The restart test explicitly starts
a new process and opens a new connection. It makes no claim of automatic
reconnection or recovery of undelivered events. Explicit runs fail if
Chrome cannot start. The default suite and short mode skip these tests.

## Connecting over a pipe

By default `launcher.Local` starts the browser with a debugging port on
loopback, which any program on the machine can use. `Options.Pipe` uses
`--remote-debugging-pipe` instead: no port, only the launching process holds the
connection.

```go
process, err := launcher.Local{}.Launch(ctx, launcher.Options{Pipe: true})
if err != nil { /* ... */ }
defer process.Close()

browser, err := navigo.ConnectTransport(ctx, process.Transport())
if err != nil { /* ... */ }
defer browser.Close() // closing the pipe also ends the browser
```

The port stays the default, for named profiles too: `Process.RemoteURL` is
empty over a pipe, and no second process can attach or reconnect.

On Windows the browser inherits the two pipes as handles
(`--remote-debugging-io-pipes`). There a context that ends while a message is
blocked in the pipe always closes it, which ends the browser: Windows does not
report how much of a cancelled write was sent. A message has 1s to go through
first.

A reply or event above `Options.MaxMessageSize` (64 MiB by default) closes the
pipe and so ends the browser. Raise it for very large PDFs or screenshots.

## Downloads

Enable downloads once, trigger one, then wait. The browser writes GUID-named
files; `WaitForDownload` returns only after the browser reports completion and
the file checks out, then renames it atomically to a sanitised, collision-free
name. Canceled or partial downloads are errors, never successes. A stalled
download does not block a finished one; use `WaitForDownloadGUID` to target one
and `DiscardDownload` to drop one that stalled.

```go
dir := "/path/to/downloads" // must exist
if err := browser.EnableDownloads(ctx, dir); err != nil { /* ... */ }

// ... click a link or navigate to something that downloads ...

ctx, cancel := context.WithTimeout(ctx, time.Minute) // overall limit
defer cancel()
dl, err := browser.WaitForDownload(ctx, navigo.DownloadOptions{
	IdleTimeout:   15 * time.Second, // fail if no progress for this long
	ComputeSHA256: true,
})
switch {
case errors.Is(err, navigo.ErrDownloadCanceled), errors.Is(err, navigo.ErrDownloadIdle):
	// retry or report
case err != nil:
	// timeout, incomplete file, ...
}
fmt.Println(dl.Path, dl.Size, dl.SHA256)
```

## File fields

`Element.SetFiles` selects files in a file field, hidden or not. When only a
button is in reach, `Page.WaitForFileChooser` clicks it and returns the field
the dialog was for, without showing a native dialog.

```go
ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
defer cancel()
field, err := page.WaitForFileChooser(ctx, func() error { return button.Click(ctx) })
if err != nil { /* ... */ }
defer field.Release(ctx)
err = field.SetFiles(ctx, "report.pdf")
```

The browser reads the paths itself, so it must share this process's file system.

## Sign-in detection

`SignInDetector` classifies a URL (or title) as a sign-in page using whole path
segments, so `/login`, `/login.aspx` and `/login;jsessionid=1` match but
`/login-history` does not (`/docs/auth` does match; narrow the list if needed). Defaults are
`login`, `logon`, `signin`, `sign-in`, `signon`, `auth`, `sso`,
`session-timeout`, `logoff`; override them, add identity-provider hosts or title patterns:

```go
detector, err := navigo.NewSignInDetector(
	navigo.WithSignInHosts("idp.example.com"),
	navigo.WithSignInTitlePatterns(`(?i)^please sign in`),
)
if err != nil { /* invalid title pattern */ }

// Cancel waits as soon as the page lands on a sign-in page.
guarded, release, err := page.GuardSignIn(ctx, detector) // also checks the current page
if err != nil { /* ... */ }
defer release()
_, err := page.WaitForSelector(guarded, "#report")
if errors.Is(context.Cause(guarded), navigo.ErrSignInRequired) {
	// stop and ask for a fresh session instead of waiting forever
}

// Or check once, or react to every main-frame navigation:
err = page.CheckSignIn(ctx, detector) // errors.Is(err, navigo.ErrSignInRequired)
stop := page.OnNavigation(func(e navigo.NavigationEvent) { log.Println(e.URL) })
defer stop()
```

## Development

```bash
just setup
just check
just refresh-cdp-protocol
just print-cdp-domains tools/cdpgen/testdata/browser_protocol.json,tools/cdpgen/testdata/js_protocol.json
just gen-cdp-seed
```

`tools/cdpgen/testdata/` carries a checked-in CDP protocol snapshot for deterministic generation and tests. Refresh it explicitly when you want to pick up newer protocol changes.

## Scope

- High-level Go SDK for browser automation
- Accessibility-first agent API with stable refs
- Built-in MCP server
- Future WebDriver BiDi backend
