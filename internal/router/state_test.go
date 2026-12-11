package router

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

func TestStateStoreAtomicRoundTripAndNoCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	store := StateStore{Path: path}
	state := routerproto.CachedStateV1{
		Version:   routerproto.APIVersion,
		ProjectID: 7,
		Revision:  14,
		Active:    testTarget(14),
	}
	if err := store.Save(state); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded != state {
		t.Fatalf("loaded state = %+v, want %+v", loaded, state)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "token") || strings.Contains(string(body), testDataToken) {
		t.Fatalf("state file contains credential material: %s", body)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %o, want 600", info.Mode().Perm())
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".router-state-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary state files remain: %v, err=%v", matches, err)
	}
	if err := store.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := store.Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load after Remove = %v", err)
	}
	if err := store.Remove(); err != nil {
		t.Fatalf("idempotent Remove: %v", err)
	}
}

func TestStateStoreRejectsCorruptUnknownAndOversizedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := StateStore{Path: path}
	for name, body := range map[string]string{
		"corrupt":   `{`,
		"unknown":   `{"version":"cobalt.router/v1","unknown":true}`,
		"oversized": strings.Repeat(" ", maxStateBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Load(); err == nil {
				t.Fatal("Load unexpectedly accepted invalid state")
			}
		})
	}
}

func TestRouterLoadsLastKnownGoodStateAndRejectsCorruptCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := routerproto.CachedStateV1{
		Version:   routerproto.APIVersion,
		ProjectID: 7,
		Revision:  3,
		Active:    testTarget(3),
	}
	if err := (StateStore{Path: path}).Save(state); err != nil {
		t.Fatal(err)
	}
	upstream := staticRoundTripper("cached")
	r, err := New(Config{
		ProjectID:        7,
		StatePath:        path,
		DataTokens:       []string{testDataToken},
		TransportFactory: func(routerproto.TargetV1) http.RoundTripper { return upstream },
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !r.ready.Load() || r.Observation().AppliedRevision != 3 {
		t.Fatalf("cached observation = %+v", r.Observation())
	}
	response := httptestResponse(r)
	if response.Body.String() != "cached" || response.Header().Get(routerproto.DeploymentHeader) != "3" {
		t.Fatalf("cached response = %q %v", response.Body.String(), response.Header())
	}

	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{"version":"wrong"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt, err := New(Config{
		ProjectID:  7,
		StatePath:  corruptPath,
		DataTokens: []string{testDataToken},
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New with corrupt cache should keep running: %v", err)
	}
	defer corrupt.Close()
	if corrupt.ready.Load() || corrupt.Observation().AppliedRevision != 0 {
		t.Fatalf("corrupt cache became ready: %+v", corrupt.Observation())
	}
}

func TestRouterRestartAfterDeletionDoesNotResurrectCachedTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := routerproto.CachedStateV1{
		Version:   routerproto.APIVersion,
		ProjectID: 7,
		Revision:  9,
		Active:    testTarget(9),
	}
	if err := (StateStore{Path: path}).Save(state); err != nil {
		t.Fatal(err)
	}
	config := Config{
		ProjectID:        7,
		StatePath:        path,
		DataTokens:       []string{testDataToken},
		TransportFactory: func(routerproto.TargetV1) http.RoundTripper { return staticRoundTripper("cached-old-app") },
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	r, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	if response := httptestResponse(r); response.Code != http.StatusOK || response.Body.String() != "cached-old-app" {
		t.Fatalf("cached response before deletion = %d %q", response.Code, response.Body.String())
	}
	r.handleProjectDeleted(context.Background())
	r.Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted cache still exists: %v", err)
	}

	restarted, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	response := httptestResponse(restarted)
	if restarted.active.Load() != nil || response.Code != http.StatusServiceUnavailable || response.Body.String() == "cached-old-app" {
		t.Fatalf("restart resurrected deleted target: active=%v status=%d body=%q", restarted.active.Load(), response.Code, response.Body.String())
	}
}

func staticRoundTripper(body string) http.RoundTripper {
	return roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        make(http.Header),
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       request,
		}, nil
	})
}

func httptestResponse(r *Router) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	r.ServeHTTP(response, authorizedRequest(http.MethodGet, "http://public/", nil).WithContext(context.Background()))
	return response
}
