//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

const (
	// RunEnvironment is deliberately opt-in. Merely compiling tagged tests must
	// never initialize or leave the machine-wide Docker Swarm.
	RunEnvironment = "COBALT_RUN_INTEGRATION"
	runLabelKey    = "cobalt.integration.run"
)

type Suite struct {
	RunID          string
	RunLabel       string
	RepoRoot       string
	DataDir        string
	ArtifactsDir   string
	ProjectPrefix  string
	DaemonBaseURL  string
	DaemonPort     int
	CaddyHTTPPort  int
	CaddyHTTPSPort int
	APIKey         string
	CobaltImage    string
	CaddyImage     string
	RqliteImage    string
	DaemonService  string
	CaddyService   string
	RqliteService  string
	StackNetwork   string
	ControlNetwork string
	Fixture        *GitFixture

	swarmOwned       bool
	volumes          []string
	secrets          []string
	baselineBuilders map[string]struct{}
	projectMu        sync.Mutex
	projects         map[string]struct{}
	projectIDs       map[int64]struct{}
	projectNames     map[int64]string
	timelineMu       sync.Mutex
	timeline         []string
}

var (
	currentMu    sync.RWMutex
	currentSuite *Suite
)

// Run starts one suite for the entire tagged test package. TestMain should
// return its result via os.Exit(integration.Run(m)).
func Run(m *testing.M) int {
	if os.Getenv(RunEnvironment) != "1" {
		return m.Run()
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	suite, err := Start(setupCtx)
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration suite setup failed: %v\n", err)
		return 1
	}

	currentMu.Lock()
	currentSuite = suite
	currentMu.Unlock()

	code := m.Run()
	if code != 0 {
		artifactCtx, artifactCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		if err := suite.CollectArtifacts(artifactCtx); err != nil {
			fmt.Fprintf(os.Stderr, "integration artifact collection failed: %v\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "integration failure artifacts: %s\n", suite.ArtifactsDir)
		}
		artifactCancel()
	}

	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Minute)
	if err := suite.Close(cleanupCtx); err != nil {
		fmt.Fprintf(os.Stderr, "integration suite cleanup failed: %v\n", err)
		code = 1
	}
	cleanupCancel()

	currentMu.Lock()
	currentSuite = nil
	currentMu.Unlock()
	return code
}

func Current(t testing.TB) *Suite {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test disabled by -short")
	}
	if os.Getenv(RunEnvironment) != "1" {
		t.Skipf("set %s=1 or run `make integration`", RunEnvironment)
	}
	currentMu.RLock()
	suite := currentSuite
	currentMu.RUnlock()
	if suite == nil {
		t.Fatal("integration suite is not running; package TestMain must call integration.Run")
	}
	return suite
}

// RecordTimeline appends a non-sensitive integration observation. Callers must
// never include API keys, router credentials, or unredacted Caddy documents.
func (s *Suite) RecordTimeline(format string, args ...any) {
	entry := time.Now().UTC().Format(time.RFC3339Nano) + " " + fmt.Sprintf(format, args...)
	s.timelineMu.Lock()
	s.timeline = append(s.timeline, entry)
	s.timelineMu.Unlock()
}

func (s *Suite) timelineSnapshot() []string {
	s.timelineMu.Lock()
	defer s.timelineMu.Unlock()
	return append([]string(nil), s.timeline...)
}
