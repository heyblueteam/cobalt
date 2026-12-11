package cobaltapi

// RouteTarget is a non-secret, immutable deployment destination.
type RouteTarget struct {
	Kind             string `json:"kind"`
	ProjectID        int64  `json:"projectId,omitempty"`
	ProjectName      string `json:"projectName,omitempty"`
	DeploymentID     int64  `json:"deploymentId,omitempty"`
	DeploymentNumber int    `json:"deploymentNumber,omitempty"`
	Host             string `json:"host,omitempty"`
	Port             uint16 `json:"port,omitempty"`
	StaticKey        string `json:"staticKey,omitempty"`
}

type RouteRouterService struct {
	Exists bool   `json:"exists"`
	ID     string `json:"id,omitempty"`
	VIP    string `json:"vip,omitempty"`
	Image  string `json:"image,omitempty"`
}

type RouteDrain struct {
	SwitchRevision   int64       `json:"switchRevision"`
	Target           RouteTarget `json:"target"`
	State            string      `json:"state"`
	OrdinaryInflight int64       `json:"ordinaryInflight"`
	StreamInflight   int64       `json:"streamInflight"`
	ObservedBootID   *string     `json:"observedBootId,omitempty"`
	StartedAt        int64       `json:"startedAt"`
	ForceAt          int64       `json:"forceAt"`
	ObservedAt       *int64      `json:"observedAt,omitempty"`
	CompletedAt      *int64      `json:"completedAt,omitempty"`
	ForcedAt         *int64      `json:"forcedAt,omitempty"`
}

// RouteStatus intentionally contains no control token, data token, or secret
// payload fields. It is safe to return from the authenticated operator API.
type RouteStatus struct {
	ProjectID                  int64              `json:"projectId"`
	Mode                       string             `json:"mode"`
	DesiredRevision            int64              `json:"desiredRevision"`
	ObservedRevision           int64              `json:"observedRevision"`
	Active                     RouteTarget        `json:"active"`
	Candidate                  *RouteTarget       `json:"candidate"`
	ObservedBootID             *string            `json:"observedBootId,omitempty"`
	ObservedCandidateReady     bool               `json:"observedCandidateReady"`
	ObservedActiveDeploymentID *int64             `json:"observedActiveDeploymentId,omitempty"`
	ObservedAt                 *int64             `json:"observedAt,omitempty"`
	RouterService              RouteRouterService `json:"routerService"`
	Upstream                   string             `json:"upstream"`
	Drains                     []RouteDrain       `json:"drains"`
}
