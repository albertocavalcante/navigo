package navigo

import (
	"context"
	"errors"
	"strings"
	"testing"

	cdpaccessibility "github.com/albertocavalcante/navigo/cdp/proto/accessibility"
	cdpdom "github.com/albertocavalcante/navigo/cdp/proto/dom"
	cdppage "github.com/albertocavalcante/navigo/cdp/proto/page"
)

func replyFrameTree(loaderID string) scriptedReply {
	return scriptedReply{
		method: cdppage.CommandGetFrameTree,
		result: `{"frameTree":{"frame":{"id":"frame-1","loaderId":"` + loaderID + `","url":"http://a.test/","securityOrigin":"http://a.test","mimeType":"text/html","domainAndRegistry":"","secureContextType":"Secure","crossOriginIsolatedContextType":"NotIsolated","gatedAPIFeatures":[]}}}`,
	}
}

// A new renderer process reuses backend node IDs, so after a navigation
// Chrome may resolve a ref to some other node. No input may follow.
func TestSnapshotRefIsRefusedAfterNavigation(t *testing.T) {
	t.Parallel()

	page, transport := newWaitTestPage(t)
	taken := make(chan *Snapshot, 1)
	go func() {
		snapshot, err := page.Snapshot(context.Background())
		if err != nil {
			t.Errorf("Snapshot() error = %v", err)
		}
		taken <- snapshot
	}()
	serveScript(t, transport, []scriptedReply{
		replyFrameTree("loader-a"),
		{method: cdpaccessibility.CommandGetFullAXTree, result: `{"nodes":[{"nodeId":"1","ignored":false,"role":{"type":"role","value":"button"},"backendDOMNodeId":22}]}`},
	})
	snapshot := <-taken

	clicked := make(chan error, 1)
	go func() { clicked <- snapshot.Click(context.Background(), "r22") }()
	serveScript(t, transport, []scriptedReply{
		{method: cdpdom.CommandDescribeNode, result: replyDescribe.result},
		replyResolve,
		replyFrameTree("loader-b"),
		replyRelease,
	})

	if err := <-clicked; !errors.Is(err, ErrStaleReference) || !strings.Contains(err.Error(), "navigated since the snapshot") {
		t.Fatalf("Click() error = %v", err)
	}
}
