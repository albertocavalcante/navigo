package navigo

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPassesAreForOneRequest(t *testing.T) {
	t.Parallel()

	get := GuardedRequest{Method: "GET", URL: "https://user:word@A.test/x?y#z"}
	post := GuardedRequest{Method: "POST", URL: "https://a.test/x", Body: []byte("b")}
	for name, tt := range map[string]struct {
		allowed, sent GuardedRequest
		passes        bool
	}{
		"same":            {get, GuardedRequest{Method: "GET", URL: "https://a.test/x?y"}, true},
		"other method":    {get, GuardedRequest{Method: "HEAD", URL: "https://a.test/x?y"}, false},
		"other path":      {get, GuardedRequest{Method: "GET", URL: "https://a.test/x?Y"}, false},
		"other scheme":    {get, GuardedRequest{Method: "GET", URL: "http://a.test/x?y"}, false},
		"other port":      {get, GuardedRequest{Method: "GET", URL: "https://a.test:80/x?y"}, false},
		"a part":          {get, GuardedRequest{Method: "GET", URL: "https://a.test/x?y", Headers: []Header{{Name: "Range", Value: "bytes=5-"}}}, false},
		"body":            {post, GuardedRequest{Method: "POST", URL: "https://a.test:443/x", BodyIncomplete: true}, true},
		"body that isn't": {post, GuardedRequest{Method: "POST", URL: "https://a.test/x"}, false},
	} {
		var p passes
		p.add(tt.allowed)
		if got := p.use(tt.sent); got != tt.passes {
			t.Errorf("%s: use() = %t", name, got)
		}
		if p.use(tt.sent) {
			t.Errorf("%s: it was good twice", name)
		}
	}
}

func TestPassesEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var p passes
		first, second := GuardedRequest{Method: "GET", URL: "https://a.test/1"}, GuardedRequest{Method: "GET", URL: "https://a.test/2"}
		p.add(first)
		time.Sleep(guardPassTime / 2)
		p.add(second)
		time.Sleep(guardPassTime / 2)
		if p.use(first) || !p.use(second) {
			t.Error("the first is still good, or the second is not")
		}
	})
}

// No request leaves unless the rule says so in time, whatever else happens.
func TestUnreportedRequestsFailClosed(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		rule   GuardRule
		header string
		lost   error
		leaves bool
		reason string
	}{
		"allowed": {rule: func(_ context.Context, req GuardedRequest) bool {
			return req.ResourceType == "" && string(req.Body) == "body" && !req.BodyIncomplete
		}, leaves: true},
		"stopped":        {rule: func(context.Context, GuardedRequest) bool { return false }},
		"panic":          {rule: func(context.Context, GuardedRequest) bool { panic("bug") }, reason: "the rule panicked: bug"},
		"too slow":       {rule: func(ctx context.Context, _ GuardedRequest) bool { <-ctx.Done(); return true }, reason: errGuardRuleTimeout.Error()},
		"guard lost":     {rule: func(context.Context, GuardedRequest) bool { return true }, lost: errors.New("lost")},
		"service worker": {rule: func(context.Context, GuardedRequest) bool { return true }, header: "Service-Worker", reason: errGuardServiceWorker.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				reported := ""
				g := &guard{rule: tt.rule, lost: tt.lost, stopped: func(_ GuardedRequest, err error) {
					if err != nil {
						reported = err.Error()
					}
				}}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://a.test/", strings.NewReader("body"))
				if err != nil {
					t.Fatal(err)
				}
				if tt.header != "" {
					req.Header.Set(tt.header, "script")
				}
				sent := ""
				resp, err := g.judgeSent("https://a.test/", req, func(req *http.Request) (*http.Response, error) {
					body, readErr := io.ReadAll(req.Body)
					sent = string(body)
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, readErr
				})
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if left := sent == "body"; left != tt.leaves || (resp.StatusCode == http.StatusOK) != tt.leaves {
					t.Errorf("sent %q, status = %d", sent, resp.StatusCode)
				}
				// Nobody may be waiting for a rule that went on for too long.
				synctest.Wait()
				if reported != tt.reason {
					t.Errorf("reported %q, want %q", reported, tt.reason)
				}
			})
		})
	}
}
