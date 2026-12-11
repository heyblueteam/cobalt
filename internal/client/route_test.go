package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/heyblueteam/cobalt/internal/cliconfig"
	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

func TestProjectRouteClientMethods(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		requests = append(requests, r.Method+" "+r.URL.Path)
		_ = json.NewEncoder(w).Encode(cobaltapi.RouteStatus{
			ProjectID: 4, Mode: "router", DesiredRevision: 2,
			Active: cobaltapi.RouteTarget{Kind: "none"},
			Drains: []cobaltapi.RouteDrain{},
		})
	}))
	defer server.Close()
	client := New(cliconfig.Server{Host: server.URL, APIKey: "test-key"})

	status, err := client.GetProjectRoute(context.Background(), "api")
	if err != nil || status.Mode != "router" {
		t.Fatalf("GetProjectRoute: status=%+v err=%v", status, err)
	}
	status, err = client.MigrateProjectRouting(context.Background(), "api")
	if err != nil || status.DesiredRevision != 2 {
		t.Fatalf("MigrateProjectRouting: status=%+v err=%v", status, err)
	}
	want := []string{
		"GET /api/projects/api/route",
		"POST /api/projects/api/route/migrate",
	}
	if len(requests) != len(want) {
		t.Fatalf("requests = %v", requests)
	}
	for i := range want {
		if requests[i] != want[i] {
			t.Errorf("request %d = %q, want %q", i, requests[i], want[i])
		}
	}
}
