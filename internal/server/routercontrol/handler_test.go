package routercontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/store"
	"github.com/heyblueteam/cobalt/internal/storetest"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

type fakeRouteStore struct {
	mu           sync.Mutex
	state        *store.ProjectRouteControlState
	err          error
	ackErr       error
	observations []store.ProjectRouteObservation
}

func (f *fakeRouteStore) GetProjectRouteControlState(context.Context, int64) (*store.ProjectRouteControlState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	copy := *f.state
	copy.Drains = append([]store.ProjectRouteDrain(nil), f.state.Drains...)
	return &copy, nil
}

func (f *fakeRouteStore) AcknowledgeProjectRouteObservation(_ context.Context, _ int64, observation store.ProjectRouteObservation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observations = append(f.observations, observation)
	return f.ackErr
}

func (f *fakeRouteStore) setRevision(revision int64, candidate *store.RouteTarget) {
	f.mu.Lock()
	f.state.Route.DesiredRevision = revision
	f.state.Route.CandidateTarget = candidate
	f.mu.Unlock()
}

func TestDesiredAuthenticationStatusAndBoundedState(t *testing.T) {
	state := testControlState(t)
	fake := &fakeRouteStore{state: state}
	handler := New(fake, Options{PollInterval: time.Millisecond, MaxPollWait: 20 * time.Millisecond})
	mux := http.NewServeMux()
	handler.Register(mux)

	t.Run("desired", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/v1/router/projects/7/desired?after=0&wait=0s", nil)
		request.Header.Set("Authorization", "Bearer control-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
		}
		var desired routerproto.DesiredStateV1
		if err := json.Unmarshal(response.Body.Bytes(), &desired); err != nil {
			t.Fatal(err)
		}
		if err := routerproto.ValidateDesiredState(desired); err != nil {
			t.Fatalf("invalid desired state: %v", err)
		}
		if desired.Revision != 3 || desired.Active.DeploymentID != 12 || len(desired.Drains) != 1 ||
			len(desired.DataTokens) != 1 || desired.DataTokens[0] != "data-token" {
			t.Fatalf("desired = %+v", desired)
		}
		if strings.Contains(response.Body.String(), "control-token") {
			t.Fatal("desired response leaked control token")
		}
	})

	t.Run("unchanged", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/v1/router/projects/7/desired?after=3&wait=0s", nil)
		request.Header.Set("Authorization", "Bearer control-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
			t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
		}
	})

	t.Run("bad token", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/v1/router/projects/7/desired?wait=0s", nil)
		request.Header.Set("Authorization", "Bearer wrong-token-of-another-length")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d", response.Code)
		}
	})

	t.Run("future revision", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/v1/router/projects/7/desired?after=4&wait=0s", nil)
		request.Header.Set("Authorization", "Bearer control-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusConflict {
			t.Fatalf("status = %d", response.Code)
		}
	})

	t.Run("deleting", func(t *testing.T) {
		fake.mu.Lock()
		fake.state.Route.Mode = store.ProjectRouteModeDeleting
		fake.mu.Unlock()
		t.Cleanup(func() {
			fake.mu.Lock()
			fake.state.Route.Mode = store.ProjectRouteModeRouter
			fake.mu.Unlock()
		})
		request := httptest.NewRequest(http.MethodGet, "/v1/router/projects/7/desired?wait=0s", nil)
		request.Header.Set("Authorization", "Bearer control-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusGone {
			t.Fatalf("status = %d", response.Code)
		}
	})
}

func TestDesiredLongPollReturnsNewRevision(t *testing.T) {
	state := testControlState(t)
	state.Route.DesiredRevision = 3
	fake := &fakeRouteStore{state: state}
	handler := New(fake, Options{PollInterval: 2 * time.Millisecond, MaxPollWait: 100 * time.Millisecond})
	mux := http.NewServeMux()
	handler.Register(mux)

	go func() {
		time.Sleep(10 * time.Millisecond)
		fake.setRevision(4, nil)
	}()
	request := httptest.NewRequest(http.MethodGet, "/v1/router/projects/7/desired?after=3&wait=80ms", nil)
	request.Header.Set("Authorization", "Bearer control-token")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
	var desired routerproto.DesiredStateV1
	if err := json.Unmarshal(response.Body.Bytes(), &desired); err != nil {
		t.Fatal(err)
	}
	if desired.Revision != 4 {
		t.Fatalf("revision = %d", desired.Revision)
	}
}

func TestObservePUTIsValidatedAndIdempotent(t *testing.T) {
	state := testControlState(t)
	fake := &fakeRouteStore{state: state}
	handler := New(fake, Options{MaxBodyBytes: 1 << 10})
	mux := http.NewServeMux()
	handler.Register(mux)

	drain := state.Drains[0]
	observation := routerproto.ObservationV1{
		Version: routerproto.APIVersion, ProjectID: 7, BootID: "boot-1", AppliedRevision: 3,
		Active: state.Route.ActiveTarget.Target,
		Drains: []routerproto.DrainObservationV1{{
			ID: drainID(drain), Target: drain.Target.Target,
			Counts: routerproto.CountsV1{},
		}},
		ObservedAt: time.Now().UTC(),
	}
	body, err := json.Marshal(observation)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPut, http.MethodPut, http.MethodPost} {
		request := httptest.NewRequest(method, "/v1/router/projects/7/observations", bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer control-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("%s status = %d body=%s", method, response.Code, response.Body.String())
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.observations) != 3 {
		t.Fatalf("observations = %d", len(fake.observations))
	}
	got := fake.observations[0]
	if got.AppliedRevision != 3 || got.ActiveDeploymentID == nil || *got.ActiveDeploymentID != 12 ||
		len(got.Drains) != 1 || !got.Drains[0].Complete || got.Drains[0].TargetIdentity != drain.Target.Identity {
		t.Fatalf("stored observation = %+v", got)
	}
}

func TestObserveRejectsStaleMalformedAndOversizedMessages(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*routerproto.ObservationV1)
		body       []byte
		maxBody    int64
		wantStatus int
	}{
		{
			name: "stale revision", mutate: func(o *routerproto.ObservationV1) { o.AppliedRevision = 2 },
			wantStatus: http.StatusConflict,
		},
		{
			name: "wrong active", mutate: func(o *routerproto.ObservationV1) {
				o.Active.DeploymentID = 99
			}, wantStatus: http.StatusConflict,
		},
		{
			name: "unknown field", body: []byte(`{"version":"cobalt.router/v1","unknown":true}`),
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "oversized", body: []byte(`{"padding":"` + strings.Repeat("x", 256) + `"}`), maxBody: 64,
			wantStatus: http.StatusBadRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := testControlState(t)
			fake := &fakeRouteStore{state: state}
			maxBody := test.maxBody
			if maxBody == 0 {
				maxBody = 1 << 10
			}
			handler := New(fake, Options{MaxBodyBytes: maxBody})
			mux := http.NewServeMux()
			handler.Register(mux)

			body := test.body
			if body == nil {
				observation := routerproto.ObservationV1{
					Version: routerproto.APIVersion, ProjectID: 7, BootID: "boot-1", AppliedRevision: 3,
					Active: state.Route.ActiveTarget.Target,
				}
				test.mutate(&observation)
				body, _ = json.Marshal(observation)
			}
			request := httptest.NewRequest(http.MethodPut, "/v1/router/projects/7/observations", bytes.NewReader(body))
			request.Header.Set("Authorization", "Bearer control-token")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if len(fake.observations) != 0 {
				t.Fatalf("invalid observation reached store: %+v", fake.observations)
			}
		})
	}
}

func TestObserveMapsStoreRevisionErrorsToConflict(t *testing.T) {
	fake := &fakeRouteStore{state: testControlState(t), ackErr: store.ErrStaleRouteRevision}
	handler := New(fake, Options{})
	mux := http.NewServeMux()
	handler.Register(mux)
	observation := routerproto.ObservationV1{
		Version: routerproto.APIVersion, ProjectID: 7, BootID: "boot", AppliedRevision: 3,
		Active: fake.state.Route.ActiveTarget.Target,
	}
	body, _ := json.Marshal(observation)
	request := httptest.NewRequest(http.MethodPut, "/v1/router/projects/7/observations", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer control-token")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d", response.Code)
	}
}

func TestAuthorizedUsesBearerToken(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Authorization", "Bearer exact-token")
	if !authorized(request, "exact-token") {
		t.Fatal("exact token rejected")
	}
	for _, header := range []string{"", "Basic exact-token", "Bearer", "Bearer wrong", "Bearer exact-token extra"} {
		request.Header.Set("Authorization", header)
		if authorized(request, "exact-token") {
			t.Fatalf("accepted %q", header)
		}
	}
}

func TestTargetNoneTransitionsProduceValidDesiredState(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	forceAt := time.Now().Add(time.Minute).Unix()

	t.Run("none to static commit and compensation", func(t *testing.T) {
		projectID, deploymentID := seedControlProject(t, db, "none-static")
		none := mustControlTarget(t, routerproto.TargetV1{Kind: routerproto.TargetNone})
		static := mustControlTarget(t, routerproto.TargetV1{
			Kind: routerproto.TargetStatic, ProjectID: projectID, ProjectName: "none-static",
			DeploymentID: deploymentID, DeploymentNumber: 1,
			StaticKey: routerproto.CanonicalStaticKey(projectID, deploymentID),
		})
		if _, err := db.EnsureProjectRoute(ctx, store.EnsureProjectRouteParams{
			ProjectID: projectID, Mode: store.ProjectRouteModeRouter, ActiveTarget: none,
			ControlToken: "control", DataToken: "data",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.PrepareProjectRouteCandidate(ctx, projectID, deploymentID, 1, static); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CommitProjectRoute(ctx, projectID, deploymentID, 2, forceAt); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CommitProjectRoute(ctx, projectID, deploymentID, 2, forceAt); err != nil {
			t.Fatalf("idempotent commit: %v", err)
		}
		desired := assertStoredDesiredStateValid(t, db, projectID)
		if desired.Active.Kind != routerproto.TargetStatic || len(desired.Drains) != 0 {
			t.Fatalf("desired after commit = %+v", desired)
		}

		if _, err := db.CompensateProjectRoute(ctx, projectID, deploymentID, 3, forceAt); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CompensateProjectRoute(ctx, projectID, deploymentID, 3, forceAt); err != nil {
			t.Fatalf("idempotent compensation: %v", err)
		}
		desired = assertStoredDesiredStateValid(t, db, projectID)
		if desired.Active.Kind != routerproto.TargetNone || len(desired.Drains) != 1 ||
			desired.Drains[0].Target.Kind != routerproto.TargetStatic {
			t.Fatalf("desired after compensation = %+v", desired)
		}
	})

	t.Run("static to none commit and compensation", func(t *testing.T) {
		projectID, deploymentID := seedControlProject(t, db, "static-none")
		static := mustControlTarget(t, routerproto.TargetV1{
			Kind: routerproto.TargetStatic, ProjectID: projectID, ProjectName: "static-none",
			DeploymentID: deploymentID, DeploymentNumber: 1,
			StaticKey: routerproto.CanonicalStaticKey(projectID, deploymentID),
		})
		none := mustControlTarget(t, routerproto.TargetV1{Kind: routerproto.TargetNone})
		if _, err := db.EnsureProjectRoute(ctx, store.EnsureProjectRouteParams{
			ProjectID: projectID, Mode: store.ProjectRouteModeRouter, ActiveTarget: static,
			ControlToken: "control", DataToken: "data",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.PrepareProjectRouteCandidate(ctx, projectID, deploymentID, 1, none); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CommitProjectRoute(ctx, projectID, deploymentID, 2, forceAt); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CommitProjectRoute(ctx, projectID, deploymentID, 2, forceAt); err != nil {
			t.Fatalf("idempotent commit: %v", err)
		}
		desired := assertStoredDesiredStateValid(t, db, projectID)
		if desired.Active.Kind != routerproto.TargetNone || len(desired.Drains) != 1 ||
			desired.Drains[0].Target.Kind != routerproto.TargetStatic {
			t.Fatalf("desired after commit = %+v", desired)
		}

		if _, err := db.CompensateProjectRoute(ctx, projectID, deploymentID, 3, forceAt); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CompensateProjectRoute(ctx, projectID, deploymentID, 3, forceAt); err != nil {
			t.Fatalf("idempotent compensation: %v", err)
		}
		desired = assertStoredDesiredStateValid(t, db, projectID)
		if desired.Active.Kind != routerproto.TargetStatic || len(desired.Drains) != 0 {
			t.Fatalf("desired after compensation = %+v", desired)
		}
	})
}

func seedControlProject(t *testing.T, db *store.DB, name string) (int64, int64) {
	t.Helper()
	projectID, err := db.CreateProject(context.Background(), store.Project{
		Name: name, GithubRepo: "example/" + name, Branch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	deploymentID, err := db.CreateDeployment(context.Background(), store.Deployment{
		ProjectID: projectID, Number: 1, Status: cobaltapi.StateSuccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	return projectID, deploymentID
}

func assertStoredDesiredStateValid(t *testing.T, db *store.DB, projectID int64) routerproto.DesiredStateV1 {
	t.Helper()
	snapshot, err := db.GetProjectRouteControlState(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, drain := range snapshot.Drains {
		if drain.Target.Target.Kind == routerproto.TargetNone {
			t.Fatalf("none drain persisted: %+v", drain)
		}
	}
	desired, err := desiredState(snapshot)
	if err != nil {
		t.Fatalf("desired state did not validate: %v", err)
	}
	if err := routerproto.ValidateDesiredState(desired); err != nil {
		t.Fatalf("desired state did not validate: %v", err)
	}
	return desired
}

func testControlState(t *testing.T) *store.ProjectRouteControlState {
	t.Helper()
	active := mustControlTarget(t, routerproto.TargetV1{
		Kind: routerproto.TargetHTTP, ProjectID: 7, ProjectName: "api", DeploymentID: 12,
		DeploymentNumber: 2, Host: "api-2-web", Port: 8080,
	})
	draining := mustControlTarget(t, routerproto.TargetV1{
		Kind: routerproto.TargetHTTP, ProjectID: 7, ProjectName: "api", DeploymentID: 11,
		DeploymentNumber: 1, Host: "api-1-web", Port: 8080,
	})
	return &store.ProjectRouteControlState{
		Route: store.ProjectRoute{
			ProjectID: 7, Mode: store.ProjectRouteModeRouter, DesiredRevision: 3,
			ObservedRevision: 2, ActiveTarget: active,
		},
		Drains: []store.ProjectRouteDrain{{
			ProjectID: 7, SwitchRevision: 3, Target: draining,
			State: store.ProjectRouteDrainDraining, ForceAt: time.Now().Add(time.Minute).Unix(),
		}},
		Secrets: store.ProjectRouteSecrets{ControlToken: "control-token", DataToken: "data-token"},
	}
}

func mustControlTarget(t *testing.T, target routerproto.TargetV1) store.RouteTarget {
	t.Helper()
	stored, err := store.NewRouteTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

var _ RouteStore = (*fakeRouteStore)(nil)
