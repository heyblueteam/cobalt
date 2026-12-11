// Package routing owns the durable project routing state machine and the
// permanent per-project router resources.
package routing

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/caddy"
	"github.com/heyblueteam/cobalt/internal/server/docker"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

const (
	DefaultPollInterval   = 250 * time.Millisecond
	DefaultCutoverTimeout = 30 * time.Second
	DefaultDrainTimeout   = 5 * time.Minute
	routerSecretVersion   = int64(1)
)

// CandidateDisposition tells deployment cleanup whether the candidate is
// active, positively proven unused, or must be retained because route state is
// ambiguous.
type CandidateDisposition string

const (
	Active       CandidateDisposition = "active"
	SafeToRemove CandidateDisposition = "safe-to-remove"
	MustRetain   CandidateDisposition = "must-retain"
)

type CutoverRequest struct {
	Project    store.Project
	Deployment store.Deployment
	Target     routerproto.TargetV1
	Domains    []string
}

type CutoverResult struct {
	Revision             int64
	CandidateDisposition CandidateDisposition
}

// RecoveryDisposition tells boot recovery whether a swapping deployment had
// no durable router transition, was proven live, or was safely compensated.
type RecoveryDisposition string

const (
	RecoveryNoTransition RecoveryDisposition = "no-transition"
	RecoverySucceeded    RecoveryDisposition = "succeeded"
	RecoveryFailed       RecoveryDisposition = "failed"
)

// ProbeResult is one observation through the public Host/SNI data path. The
// deployment value is the exact X-Cobalt-Deployment header (a decimal
// deployment number or "none").
type ProbeResult struct {
	Deployment    string
	RouteRevision int64
	StatusCode    int
}

// Prober observes the running public data plane, rather than Caddy's admin
// configuration. Implementations must not follow redirects to another host.
type Prober interface {
	Probe(ctx context.Context, domain string) (ProbeResult, error)
}

// RouteStore is the durable routing subset used by Manager.
type RouteStore interface {
	EnsureProjectRoute(context.Context, store.EnsureProjectRouteParams) (*store.ProjectRoute, error)
	GetProjectRoute(context.Context, int64) (*store.ProjectRoute, error)
	GetProjectRouteSecrets(context.Context, int64) (store.ProjectRouteSecrets, error)
	ListProjectRoutes(context.Context) ([]store.ProjectRoute, error)
	PrepareProjectRouteCandidate(context.Context, int64, int64, int64, store.RouteTarget) (*store.ProjectRouteTransition, error)
	CommitProjectRoute(context.Context, int64, int64, int64, int64) (*store.ProjectRoute, error)
	CompensateProjectRoute(context.Context, int64, int64, int64, int64) (*store.ProjectRoute, error)
	GetProjectRouteTransition(context.Context, int64) (*store.ProjectRouteTransition, error)
	ListProjectRouteDrains(context.Context, int64) ([]store.ProjectRouteDrain, error)
	FinalizeProjectRouteDrainCleanup(context.Context, int64, int64, int64, string) (*store.ProjectRoute, error)
	SetProjectRouteMode(context.Context, int64, int64, store.ProjectRouteMode) (*store.ProjectRoute, error)
	UpdateDirectProjectRouteTarget(context.Context, int64, int64, store.RouteTarget) (*store.ProjectRoute, error)
	MarkProjectRouteDeleting(context.Context, int64, int64) (*store.ProjectRoute, error)
	DeleteProjectRoute(context.Context, int64) error
	GetProjectByID(context.Context, int64) (*store.Project, error)
	GetLastSuccessfulDeployment(context.Context, int64) (*store.Deployment, error)
	ListPrimaryDomainsForProject(context.Context, int64) ([]string, error)
}

// DockerClient is the Docker surface used for permanent router resources and
// positively acknowledged generation cleanup.
type DockerClient interface {
	EnsureSecureMainNetwork(context.Context) error
	EnsureControlNetwork(context.Context) error
	EnsureRouterControlSecret(context.Context, int64, int64, []byte) (string, error)
	EnsureRouterDataSecret(context.Context, int64, int64, []byte) (string, error)
	EnsureRouterVolumes(context.Context, int64) error
	EnsureRouterService(context.Context, docker.RouterServiceOpts) error
	UpdateRouterService(context.Context, docker.RouterServiceOpts) error
	InspectRouterService(context.Context, int64) (docker.RouterServiceInfo, bool, error)
	RemoveRouterService(context.Context, int64) error
	RemoveRouterSecret(context.Context, int64, docker.RouterSecretKind, int64) error
	RemoveRouterVolumes(context.Context, int64) error
	RemoveRouterStaticKey(context.Context, int64, int64, string) error
	ListServicesForProject(context.Context, int64) ([]docker.ServiceInfo, error)
	RemoveService(context.Context, string) error
	ListNetworksForProject(context.Context, int64, string) ([]docker.NetworkInfo, error)
	RemoveNetwork(context.Context, string) error
}

// CaddyClient contains both the migration-only direct adapter and stable
// handler reconciliation.
type CaddyClient interface {
	SetDomainsForProject(context.Context, int64, []string) error
	VerifyServeService(context.Context, int64, string, int, int) error
	ServeStaticSite(context.Context, int64, string, int) error
	AddProjectRoute(context.Context, int64, []string) error
	RemoveProjectRoute(context.Context, int64) error
	ProjectRouteExists(context.Context, int64) (bool, error)
	AddStableProjectRoute(context.Context, int64, []string, string) error
	UpdateProjectDomains(context.Context, int64, []string) error
	CurrentDomains(context.Context, int64) ([]string, error)
	ReadProjectHandler(context.Context, int64) (caddy.ProjectHandlerSnapshot, bool, error)
	RestoreProjectHandler(context.Context, int64, caddy.ProjectHandlerSnapshot) error
	CurrentStableRouterUpstream(context.Context, int64) (string, error)
	InstallStableRouterHandler(context.Context, int64, string) error
	EnsureStableRouterHandler(context.Context, int64, string) error
	VerifyStableRouterHandler(context.Context, int64, string) error
}

var (
	_ RouteStore   = (*store.DB)(nil)
	_ DockerClient = (*docker.Client)(nil)
	_ CaddyClient  = (*caddy.Client)(nil)
)

type TokenGenerator func() (string, error)
type Clock func() time.Time

type Config struct {
	DB     RouteStore
	Docker DockerClient
	Caddy  CaddyClient
	Prober Prober

	RouterImage      string
	RouterControlURL string
	Log              *slog.Logger

	PollInterval   time.Duration
	CutoverTimeout time.Duration
	DrainTimeout   time.Duration

	TokenGenerator TokenGenerator
	Clock          Clock
}

type Manager struct {
	db     RouteStore
	docker DockerClient
	caddy  CaddyClient
	prober Prober

	routerImage      string
	routerControlURL string
	log              *slog.Logger
	pollInterval     time.Duration
	cutoverTimeout   time.Duration
	drainTimeout     time.Duration
	generateToken    TokenGenerator
	now              Clock

	locks sync.Map
}

func New(config Config) (*Manager, error) {
	if config.DB == nil || config.Docker == nil || config.Caddy == nil {
		return nil, errors.New("routing: DB, Docker, and Caddy are required")
	}
	if strings.TrimSpace(config.RouterImage) == "" {
		return nil, errors.New("routing: router image is required")
	}
	if strings.TrimSpace(config.RouterControlURL) == "" {
		return nil, errors.New("routing: router control URL is required")
	}
	if config.Log == nil {
		config.Log = slog.Default()
	}
	if config.PollInterval <= 0 {
		config.PollInterval = DefaultPollInterval
	}
	if config.CutoverTimeout <= 0 {
		config.CutoverTimeout = DefaultCutoverTimeout
	}
	if config.DrainTimeout <= 0 {
		config.DrainTimeout = DefaultDrainTimeout
	}
	if config.TokenGenerator == nil {
		config.TokenGenerator = randomToken
	}
	if config.Clock == nil {
		config.Clock = time.Now
	}
	return &Manager{
		db: config.DB, docker: config.Docker, caddy: config.Caddy, prober: config.Prober,
		routerImage: config.RouterImage, routerControlURL: config.RouterControlURL,
		log: config.Log, pollInterval: config.PollInterval,
		cutoverTimeout: config.CutoverTimeout, drainTimeout: config.DrainTimeout,
		generateToken: config.TokenGenerator, now: config.Clock,
	}, nil
}

// NewManager is an explicit alias for callers that prefer the type in the
// constructor name.
func NewManager(config Config) (*Manager, error) { return New(config) }

func randomToken() (string, error) {
	var value [32]byte
	if _, err := cryptorand.Read(value[:]); err != nil {
		return "", fmt.Errorf("routing: generate token: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func (m *Manager) lockProject(projectID int64) func() {
	value, _ := m.locks.LoadOrStore(projectID, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

func (m *Manager) routerServiceOpts(projectID int64) docker.RouterServiceOpts {
	return docker.RouterServiceOpts{
		ProjectID:         projectID,
		Image:             m.routerImage,
		ControlSecretName: docker.RouterControlSecretName(projectID, routerSecretVersion),
		DataSecretName:    docker.RouterDataSecretName(projectID, routerSecretVersion),
		Args:              []string{"--control-url", m.routerControlURL},
	}
}

func (m *Manager) ensureRouterResources(ctx context.Context, projectID int64, update bool) error {
	secrets, err := m.db.GetProjectRouteSecrets(ctx, projectID)
	if err != nil {
		return fmt.Errorf("routing: read project %d router secrets: %w", projectID, err)
	}
	if err := m.docker.EnsureSecureMainNetwork(ctx); err != nil {
		return fmt.Errorf("routing: ensure encrypted main network: %w", err)
	}
	if err := m.docker.EnsureControlNetwork(ctx); err != nil {
		return fmt.Errorf("routing: ensure control network: %w", err)
	}
	if _, err := m.docker.EnsureRouterControlSecret(ctx, projectID, routerSecretVersion, []byte(secrets.ControlToken)); err != nil {
		return fmt.Errorf("routing: ensure project %d control secret: %w", projectID, err)
	}
	if _, err := m.docker.EnsureRouterDataSecret(ctx, projectID, routerSecretVersion, []byte(secrets.DataToken)); err != nil {
		return fmt.Errorf("routing: ensure project %d data secret: %w", projectID, err)
	}
	if err := m.docker.EnsureRouterVolumes(ctx, projectID); err != nil {
		return fmt.Errorf("routing: ensure project %d router volumes: %w", projectID, err)
	}
	opts := m.routerServiceOpts(projectID)
	if err := m.docker.EnsureRouterService(ctx, opts); err != nil {
		return fmt.Errorf("routing: ensure project %d router service: %w", projectID, err)
	}
	if update {
		if err := m.docker.UpdateRouterService(ctx, opts); err != nil {
			return fmt.Errorf("routing: update project %d router service: %w", projectID, err)
		}
	}
	return nil
}

func sameTarget(a, b routerproto.TargetV1) bool { return a == b }

func validateProjectTarget(project store.Project, deployment store.Deployment, target routerproto.TargetV1) error {
	if project.ID <= 0 || deployment.ID <= 0 || deployment.ProjectID != project.ID {
		return errors.New("routing: project and deployment identity do not match")
	}
	if err := routerproto.ValidateTarget(target); err != nil {
		return fmt.Errorf("routing: invalid target: %w", err)
	}
	if target.Kind == routerproto.TargetNone {
		return nil
	}
	if target.ProjectID != project.ID || target.DeploymentID != deployment.ID || target.DeploymentNumber != deployment.Number {
		return errors.New("routing: target and deployment identity do not match")
	}
	return nil
}

func validToken(token string) bool {
	return token != "" && strings.TrimSpace(token) == token && !strings.ContainsAny(token, "\r\n\x00")
}
