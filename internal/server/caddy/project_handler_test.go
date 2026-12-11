package caddy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestProjectHandlerSnapshotReadsAndRestoresExactDirectHandler(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	original := json.RawMessage(`{"@id":"cobalt-project-handler-7","handler":"reverse_proxy","headers":{"response":{"set":{"X-Cobalt-Deployment":["9"],"X-Kept":["exact"]}}},"upstreams":[{"dial":"old-name-9-web:3000"}]}`)
	f.byID[ProjectHandlerID(7)] = original
	c := f.client()
	c.PatchVerifyBackoff = []time.Duration{0}

	snapshot, exists, err := c.ReadProjectHandler(context.Background(), 7)
	if err != nil || !exists {
		t.Fatalf("ReadProjectHandler: exists=%v err=%v", exists, err)
	}
	if snapshot.Handler != "reverse_proxy" || snapshot.Dial != "old-name-9-web:3000" ||
		snapshot.UpstreamCount != 1 || snapshot.Deployment != "9" || snapshot.DeploymentHeaderCount != 1 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	if err := c.InstallStableRouterHandler(context.Background(), 7, testRouterDataToken); err != nil {
		t.Fatal(err)
	}
	if err := c.RestoreProjectHandler(context.Background(), 7, snapshot); err != nil {
		t.Fatal(err)
	}
	if got := f.byID[ProjectHandlerID(7)]; !sameHandlerDocument(got, original) {
		t.Fatalf("restored handler=%s, want %s", got, original)
	}
}

func TestProjectHandlerSnapshotFormattingDoesNotExposeHeaders(t *testing.T) {
	t.Parallel()
	f := newFakeCaddy(t)
	raw, err := json.Marshal(stableRouterHandlerBody(7, testRouterDataToken))
	if err != nil {
		t.Fatal(err)
	}
	f.byID[ProjectHandlerID(7)] = raw
	snapshot, _, err := f.client().ReadProjectHandler(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{fmt.Sprintf("%v", snapshot), fmt.Sprintf("%+v", snapshot), fmt.Sprintf("%#v", snapshot)} {
		if strings.Contains(rendered, testRouterDataToken) || strings.Contains(rendered, RouterAuthHeader) {
			t.Fatalf("snapshot formatting exposed headers: %s", rendered)
		}
	}
}
