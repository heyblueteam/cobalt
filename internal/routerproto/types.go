package routerproto

import "time"

const (
	APIVersion = "cobalt.router/v1"

	DataPlaneAuthHeader = "X-Cobalt-Router-Auth"
	DeploymentHeader    = "X-Cobalt-Deployment"
	RouteRevisionHeader = "X-Cobalt-Route-Revision"
)

type TargetKind string

const (
	TargetNone   TargetKind = "none"
	TargetHTTP   TargetKind = "http"
	TargetStatic TargetKind = "static"
)

// TargetV1 is an immutable, allowlisted routing destination. HTTP targets are
// generation-scoped Swarm service names; static targets are volume-relative
// keys. Neither form permits an arbitrary URL or filesystem path.
type TargetV1 struct {
	Kind             TargetKind `json:"kind"`
	ProjectID        int64      `json:"projectId,omitempty"`
	ProjectName      string     `json:"projectName,omitempty"`
	DeploymentID     int64      `json:"deploymentId,omitempty"`
	DeploymentNumber int        `json:"deploymentNumber,omitempty"`
	Host             string     `json:"host,omitempty"`
	Port             uint16     `json:"port,omitempty"`
	StaticKey        string     `json:"staticKey,omitempty"`
}

type DrainV1 struct {
	ID           string     `json:"id"`
	Target       TargetV1   `json:"target"`
	HardDeadline *time.Time `json:"hardDeadline,omitempty"`
}

// DesiredStateV1 is the daemon's complete desired view for one project. Data
// tokens are deliberately separate from CachedStateV1 so credentials are
// never written to the router state volume.
type DesiredStateV1 struct {
	Version    string    `json:"version"`
	ProjectID  int64     `json:"projectId"`
	Revision   uint64    `json:"revision"`
	Active     TargetV1  `json:"active"`
	Candidate  *TargetV1 `json:"candidate,omitempty"`
	Drains     []DrainV1 `json:"drains,omitempty"`
	DataTokens []string  `json:"dataTokens,omitempty"`
}

type CountsV1 struct {
	Ordinary   int64 `json:"ordinary"`
	Streams    int64 `json:"streams"`
	WebSockets int64 `json:"webSockets"`
}

type DrainObservationV1 struct {
	ID     string   `json:"id"`
	Target TargetV1 `json:"target"`
	Counts CountsV1 `json:"counts"`
	Forced bool     `json:"forced"`
}

type CountersV1 struct {
	RouteSwitches     uint64 `json:"routeSwitches"`
	UpstreamErrors    uint64 `json:"upstreamErrors"`
	ForcedDrains      uint64 `json:"forcedDrains"`
	ControlReconnects uint64 `json:"controlReconnects"`
}

type ObservationV1 struct {
	Version         string               `json:"version"`
	ProjectID       int64                `json:"projectId"`
	BootID          string               `json:"bootId"`
	AppliedRevision uint64               `json:"appliedRevision"`
	Active          TargetV1             `json:"active"`
	ActiveCounts    CountsV1             `json:"activeCounts"`
	Candidate       *TargetV1            `json:"candidate,omitempty"`
	CandidateReady  bool                 `json:"candidateReady"`
	Drains          []DrainObservationV1 `json:"drains,omitempty"`
	Counters        CountersV1           `json:"counters"`
	ObservedAt      time.Time            `json:"observedAt"`
}

// CachedStateV1 is intentionally limited to target identity and revision.
// Authentication credentials and transient drain state never belong here.
type CachedStateV1 struct {
	Version   string   `json:"version"`
	ProjectID int64    `json:"projectId"`
	Revision  uint64   `json:"revision"`
	Active    TargetV1 `json:"active"`
}
