package caddy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"time"
)

// ProjectHandlerSnapshot is an opaque copy of the exact live project handler.
// Only non-sensitive routing facts are exported; the complete document stays
// private so callers cannot accidentally serialize header credentials.
type ProjectHandlerSnapshot struct {
	Handler               string
	Dial                  string
	UpstreamCount         int
	Deployment            string
	DeploymentHeaderCount int

	raw json.RawMessage
}

func (s ProjectHandlerSnapshot) String() string {
	return fmt.Sprintf(
		"ProjectHandlerSnapshot{handler:%q dial:%q upstreams:%d deployment:%q deployment_headers:%d}",
		s.Handler, s.Dial, s.UpstreamCount, s.Deployment, s.DeploymentHeaderCount,
	)
}

func (s ProjectHandlerSnapshot) GoString() string { return s.String() }

// ReadProjectHandler reads the exact live handler addressed by the project's
// stable Caddy ID. A missing handler returns exists=false.
func (c *Client) ReadProjectHandler(ctx context.Context, projectID int64) (snapshot ProjectHandlerSnapshot, exists bool, err error) {
	var raw json.RawMessage
	err = c.do(ctx, http.MethodGet, "/id/"+ProjectHandlerID(projectID), nil, &raw)
	if err != nil {
		if IsNotFound(err) {
			return ProjectHandlerSnapshot{}, false, nil
		}
		return ProjectHandlerSnapshot{}, false, fmt.Errorf("caddy: read project handler: %w", err)
	}
	var handler struct {
		Handler string `json:"handler"`
		Headers struct {
			Response struct {
				Set map[string][]string `json:"set"`
			} `json:"response"`
		} `json:"headers"`
		Upstreams []struct {
			Dial string `json:"dial"`
		} `json:"upstreams"`
	}
	if err := json.Unmarshal(raw, &handler); err != nil {
		return ProjectHandlerSnapshot{}, false, fmt.Errorf("caddy: decode project handler: %w", err)
	}
	snapshot = ProjectHandlerSnapshot{
		Handler:       handler.Handler,
		UpstreamCount: len(handler.Upstreams),
		raw:           append(json.RawMessage(nil), raw...),
	}
	if len(handler.Upstreams) == 1 {
		snapshot.Dial = handler.Upstreams[0].Dial
	}
	deploymentValues := headerValues(handler.Headers.Response.Set, DeploymentHeader)
	snapshot.DeploymentHeaderCount = len(deploymentValues)
	if len(deploymentValues) == 1 {
		snapshot.Deployment = deploymentValues[0]
	}
	return snapshot, true, nil
}

// RestoreProjectHandler restores and verifies the exact handler document read
// by ReadProjectHandler. It is a no-op when the handler is already identical.
func (c *Client) RestoreProjectHandler(ctx context.Context, projectID int64, snapshot ProjectHandlerSnapshot) error {
	if len(snapshot.raw) == 0 {
		return fmt.Errorf("caddy: project handler snapshot is empty")
	}
	current, exists, err := c.ReadProjectHandler(ctx, projectID)
	if err == nil && exists && sameHandlerDocument(current.raw, snapshot.raw) {
		return nil
	}
	if err := c.do(ctx, http.MethodPatch, "/id/"+ProjectHandlerID(projectID), snapshot.raw, nil); err != nil {
		return fmt.Errorf("caddy: restore project handler: %w", err)
	}

	backoff := c.PatchVerifyBackoff
	if backoff == nil {
		backoff = defaultVerifyBackoff
	}
	for _, wait := range backoff {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		current, exists, err := c.ReadProjectHandler(ctx, projectID)
		if err == nil && exists && sameHandlerDocument(current.raw, snapshot.raw) {
			return nil
		}
	}
	return fmt.Errorf(
		"caddy: restored project handler did not verify: project=%d handler=%q dial=%q",
		projectID, snapshot.Handler, snapshot.Dial,
	)
}

func sameHandlerDocument(a, b json.RawMessage) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}
