//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

const httpStatusOK = http.StatusOK

type HTTPResult struct {
	Status int
	Header http.Header
	Body   []byte
	Proto  string
}

func (s *Suite) API(ctx context.Context, method, path string, body any) (HTTPResult, error) {
	return s.api(ctx, method, path, body, true)
}

func (s *Suite) APIUnauthenticated(ctx context.Context, method, path string, body any) (HTTPResult, error) {
	return s.api(ctx, method, path, body, false)
}

func (s *Suite) api(ctx context.Context, method, path string, body any, authenticated bool) (HTTPResult, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return HTTPResult{}, fmt.Errorf("marshal API body: %w", err)
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.DaemonBaseURL+path, payload)
	if err != nil {
		return HTTPResult{}, fmt.Errorf("create API request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authenticated {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return HTTPResult{}, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return HTTPResult{}, fmt.Errorf("read %s %s response: %w", method, path, err)
	}
	return HTTPResult{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: raw, Proto: resp.Proto}, nil
}

func (s *Suite) MustAPI(t testing.TB, method, path string, body any, wantStatus int, out any) HTTPResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := s.API(ctx, method, path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if result.Status != wantStatus {
		t.Fatalf("%s %s: status %d, want %d; body=%s", method, path, result.Status, wantStatus, result.Body)
	}
	if out != nil && len(result.Body) > 0 {
		if err := json.Unmarshal(result.Body, out); err != nil {
			t.Fatalf("decode %s %s response: %v; body=%s", method, path, err, result.Body)
		}
	}
	return result
}

func (s *Suite) CreateProject(t testing.TB, name, domain string) cobaltapi.Project {
	t.Helper()
	var project cobaltapi.Project
	s.MustAPI(t, http.MethodPost, "/api/projects", cobaltapi.ProjectCreateRequest{
		Name:       name,
		GithubRepo: "fixture/router-app",
		Branch:     "main",
		Domain:     domain,
	}, http.StatusCreated, &project)
	s.registerProject(t, project, name)
	return project
}

func (s *Suite) CreateProjectWithoutDomain(t testing.TB, name string) cobaltapi.Project {
	t.Helper()
	var project cobaltapi.Project
	s.MustAPI(t, http.MethodPost, "/api/projects", cobaltapi.ProjectCreateRequest{
		Name:       name,
		GithubRepo: "fixture/router-app",
		Branch:     "main",
	}, http.StatusCreated, &project)
	s.registerProject(t, project, name)
	return project
}

func (s *Suite) registerProject(t testing.TB, project cobaltapi.Project, name string) {
	t.Helper()
	if project.ID == 0 || project.Name != name || project.GithubRepo != "fixture/router-app" {
		t.Fatalf("created project does not match fixture request: %+v", project)
	}
	s.projectMu.Lock()
	s.projectIDs[project.ID] = struct{}{}
	s.projectNames[project.ID] = project.Name
	s.projectMu.Unlock()
}

func (s *Suite) AddDomain(t testing.TB, project, domain string) cobaltapi.Domain {
	t.Helper()
	var created cobaltapi.Domain
	s.MustAPI(t, http.MethodPost, "/api/projects/"+project+"/domains", cobaltapi.DomainAddRequest{
		Name: domain,
	}, http.StatusCreated, &created)
	if created.Name != domain || created.Type != cobaltapi.DomainTypePrimary || created.RedirectTo != "" {
		t.Fatalf("created primary domain does not match request: %+v", created)
	}
	return created
}

func (s *Suite) RemoveDomain(t testing.TB, project, domain string) {
	t.Helper()
	s.MustAPI(t, http.MethodDelete, "/api/projects/"+project+"/domains/"+domain, nil, http.StatusNoContent, nil)
}

func (s *Suite) RenameProject(t testing.TB, oldName, newName string, projectID int64) cobaltapi.Project {
	t.Helper()
	var renamed cobaltapi.Project
	s.MustAPI(t, http.MethodPatch, "/api/projects/"+oldName, cobaltapi.ProjectRenameRequest{Name: newName}, http.StatusOK, &renamed)
	if renamed.ID != projectID || renamed.Name != newName {
		t.Fatalf("renamed project = %+v, want id=%d name=%s", renamed, projectID, newName)
	}
	s.projectMu.Lock()
	s.projectNames[projectID] = newName
	s.projectMu.Unlock()
	return renamed
}

func (s *Suite) DeleteProject(t testing.TB, name string, projectID int64) {
	t.Helper()
	s.MustAPI(t, http.MethodDelete, "/api/projects/"+name, nil, http.StatusNoContent, nil)
	s.projectMu.Lock()
	delete(s.projectNames, projectID)
	delete(s.projectIDs, projectID)
	s.projectMu.Unlock()
}

func (s *Suite) GetRoute(ctx context.Context, project string) (cobaltapi.RouteStatus, error) {
	result, err := s.API(ctx, http.MethodGet, "/api/projects/"+project+"/route", nil)
	if err != nil {
		return cobaltapi.RouteStatus{}, err
	}
	if result.Status != http.StatusOK {
		return cobaltapi.RouteStatus{}, fmt.Errorf("GET project route: status %d: %s", result.Status, result.Body)
	}
	var status cobaltapi.RouteStatus
	if err := json.Unmarshal(result.Body, &status); err != nil {
		return cobaltapi.RouteStatus{}, fmt.Errorf("decode project route: %w", err)
	}
	if raw, err := json.Marshal(status); err == nil {
		s.RecordTimeline("route project=%s status=%s", project, raw)
	}
	return status, nil
}

func (s *Suite) MustRoute(t testing.TB, project string) cobaltapi.RouteStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, err := s.GetRoute(ctx, project)
	if err != nil {
		t.Fatalf("route status for %s: %v", project, err)
	}
	return status
}

func (s *Suite) MigrateRoute(t testing.TB, project string) cobaltapi.RouteStatus {
	t.Helper()
	var status cobaltapi.RouteStatus
	s.MustAPI(t, http.MethodPost, "/api/projects/"+project+"/route/migrate", nil, http.StatusOK, &status)
	if raw, err := json.Marshal(status); err == nil {
		s.RecordTimeline("route migration project=%s status=%s", project, raw)
	}
	return status
}

func (s *Suite) WaitRoute(t testing.TB, project string, timeout time.Duration, ready func(cobaltapi.RouteStatus) bool) cobaltapi.RouteStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last cobaltapi.RouteStatus
	var lastErr error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		last, lastErr = s.GetRoute(ctx, project)
		cancel()
		if lastErr == nil && ready(last) {
			return last
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("route %s did not satisfy predicate within %s; last=%+v error=%v", project, timeout, last, lastErr)
	return cobaltapi.RouteStatus{}
}

func (s *Suite) Deploy(t testing.TB, project, commit string) cobaltapi.Deployment {
	t.Helper()
	var response cobaltapi.DeploymentCreateResponse
	s.MustAPI(t, http.MethodPost, "/api/projects/"+project+"/deployments", cobaltapi.DeploymentCreateRequest{
		Commit: commit,
	}, http.StatusAccepted, &response)
	if response.ID == 0 || response.CommitSHA != commit || response.Status != cobaltapi.StateQueued {
		t.Fatalf("deployment enqueue response is incomplete: %+v", response)
	}
	return response.Deployment
}

func (s *Suite) Rollback(t testing.TB, project string, to int) cobaltapi.Deployment {
	t.Helper()
	var deployment cobaltapi.Deployment
	s.MustAPI(t, http.MethodPost, "/api/projects/"+project+"/rollback", cobaltapi.RollbackRequest{
		To: to,
	}, http.StatusAccepted, &deployment)
	if deployment.ID == 0 || deployment.Status != cobaltapi.StateQueued || deployment.RollbackOf == 0 {
		t.Fatalf("rollback enqueue response is incomplete: %+v", deployment)
	}
	return deployment
}

func (s *Suite) Deployment(t testing.TB, id int64) cobaltapi.Deployment {
	t.Helper()
	var deployment cobaltapi.Deployment
	s.MustAPI(t, http.MethodGet, fmt.Sprintf("/api/deployments/%d", id), nil, http.StatusOK, &deployment)
	return deployment
}

func (s *Suite) WaitDeploymentStatus(t testing.TB, id int64, want cobaltapi.State, timeout time.Duration) cobaltapi.Deployment {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last cobaltapi.Deployment
	for time.Now().Before(deadline) {
		last = s.Deployment(t, id)
		if last.Status == want {
			return last
		}
		if last.Status.IsTerminal() {
			t.Fatalf("deployment %d reached terminal state %q while waiting for %q", id, last.Status, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("deployment %d did not reach %q within %s; last state=%q", id, want, timeout, last.Status)
	return cobaltapi.Deployment{}
}

func (s *Suite) DeploymentOutput(t testing.TB, id int64) string {
	t.Helper()
	result := s.MustAPI(t, http.MethodGet, fmt.Sprintf("/api/deployments/%d/output", id), nil, http.StatusOK, nil)
	return decodeSSEData(result.Body)
}

func decodeSSEData(raw []byte) string {
	var decoded strings.Builder
	for _, event := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n\n") {
		var data []string
		for _, line := range strings.Split(event, "\n") {
			switch {
			case strings.HasPrefix(line, "data: "):
				data = append(data, strings.TrimPrefix(line, "data: "))
			case line == "data:":
				data = append(data, "")
			}
		}
		if len(data) > 0 {
			decoded.WriteString(strings.Join(data, "\n"))
		}
	}
	return decoded.String()
}

func (s *Suite) Public(ctx context.Context, domain, path string) (HTTPResult, error) {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			ServerName:         domain,
			InsecureSkipVerify: true, //nolint:gosec // The production dev Caddyfile intentionally uses its local CA.
		},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("https://127.0.0.1:%d%s", s.CaddyHTTPSPort, path), nil)
	if err != nil {
		return HTTPResult{}, err
	}
	req.Host = domain
	resp, err := client.Do(req)
	if err != nil {
		return HTTPResult{}, fmt.Errorf("public request %s%s: %w", domain, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return HTTPResult{}, err
	}
	return HTTPResult{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: body, Proto: resp.Proto}, nil
}

func (s *Suite) MustPublic(t testing.TB, domain, path string, wantStatus int) HTTPResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := s.Public(ctx, domain, path)
	if err != nil {
		t.Fatalf("GET https://%s%s: %v", domain, path, err)
	}
	if result.Status != wantStatus {
		t.Fatalf("GET https://%s%s: status %d, want %d; body=%s", domain, path, result.Status, wantStatus, result.Body)
	}
	return result
}

func waitHTTPStatus(ctx context.Context, url string, status int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			last = resp.Status
			if resp.StatusCode == status {
				return nil
			}
		} else {
			last = err.Error()
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("%s did not return %d within %s; last result: %s", url, status, timeout, last)
}
