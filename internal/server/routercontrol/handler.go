// Package routercontrol implements the private daemon-side HTTP protocol used
// by per-project stable routers. It provides handlers only; listener and
// network wiring intentionally live elsewhere.
package routercontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

const (
	DefaultPollInterval = 250 * time.Millisecond
	DefaultPollWait     = 30 * time.Second
	DefaultMaxBodyBytes = int64(1 << 20)
)

type RouteStore interface {
	GetProjectRouteControlState(context.Context, int64) (*store.ProjectRouteControlState, error)
	AcknowledgeProjectRouteObservation(context.Context, int64, store.ProjectRouteObservation) error
}

type Handler struct {
	store        RouteStore
	pollInterval time.Duration
	maxPollWait  time.Duration
	maxBodyBytes int64
}

type Options struct {
	PollInterval time.Duration
	MaxPollWait  time.Duration
	MaxBodyBytes int64
}

func New(routeStore RouteStore, options Options) *Handler {
	if options.PollInterval <= 0 {
		options.PollInterval = DefaultPollInterval
	}
	if options.MaxPollWait <= 0 {
		options.MaxPollWait = DefaultPollWait
	}
	if options.MaxBodyBytes <= 0 {
		options.MaxBodyBytes = DefaultMaxBodyBytes
	}
	return &Handler{
		store:        routeStore,
		pollInterval: options.PollInterval,
		maxPollWait:  options.MaxPollWait,
		maxBodyBytes: options.MaxBodyBytes,
	}
}

// Register attaches private control routes. The caller must mount this mux only
// on the cobalt-control listener; these handlers are not public API routes.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/router/projects/{projectID}/desired", h.Desired)
	mux.HandleFunc("PUT /v1/router/projects/{projectID}/observations", h.Observe)
	// Existing router clients use POST. Keep the operation idempotent and
	// accept it without weakening the canonical PUT contract.
	mux.HandleFunc("POST /v1/router/projects/{projectID}/observations", h.Observe)
}

func (h *Handler) Desired(w http.ResponseWriter, r *http.Request) {
	projectID, ok := projectIDFromRequest(w, r)
	if !ok {
		return
	}
	after, err := parseUintQuery(r, "after")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	wait, err := h.pollWait(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	snapshot, err := h.store.GetProjectRouteControlState(r.Context(), projectID)
	if errors.Is(err, store.ErrNotFound) {
		unauthorized(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "route state unavailable")
		return
	}
	if !authorized(r, snapshot.Secrets.ControlToken) {
		unauthorized(w)
		return
	}

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	ticker := time.NewTicker(h.pollInterval)
	defer ticker.Stop()
	for {
		if snapshot.Route.Mode == store.ProjectRouteModeDeleting {
			w.WriteHeader(http.StatusGone)
			return
		}
		if after > uint64(snapshot.Route.DesiredRevision) {
			writeError(w, http.StatusConflict, "revision is ahead of desired state")
			return
		}
		if uint64(snapshot.Route.DesiredRevision) > after {
			desired, err := desiredState(snapshot)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "invalid durable route state")
				return
			}
			h.writeBoundedJSON(w, desired)
			return
		}
		if wait == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-ticker.C:
		}
		snapshot, err = h.store.GetProjectRouteControlState(r.Context(), projectID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "route state unavailable")
			return
		}
	}
}

func (h *Handler) Observe(w http.ResponseWriter, r *http.Request) {
	projectID, ok := projectIDFromRequest(w, r)
	if !ok {
		return
	}
	snapshot, err := h.store.GetProjectRouteControlState(r.Context(), projectID)
	if errors.Is(err, store.ErrNotFound) {
		unauthorized(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "route state unavailable")
		return
	}
	if !authorized(r, snapshot.Secrets.ControlToken) {
		unauthorized(w)
		return
	}
	if snapshot.Route.Mode == store.ProjectRouteModeDeleting {
		w.WriteHeader(http.StatusGone)
		return
	}

	var observation routerproto.ObservationV1
	if err := h.readBoundedJSON(w, r, &observation); err != nil {
		return
	}
	if observation.AppliedRevision != uint64(snapshot.Route.DesiredRevision) || observation.Active != snapshot.Route.ActiveTarget.Target {
		writeError(w, http.StatusConflict, "stale or conflicting observation")
		return
	}
	if (observation.Candidate == nil) != (snapshot.Route.CandidateTarget == nil) ||
		(observation.Candidate != nil && *observation.Candidate != snapshot.Route.CandidateTarget.Target) {
		writeError(w, http.StatusConflict, "stale or conflicting observation")
		return
	}
	storedObservation, err := observationForStore(projectID, snapshot, observation)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.store.AcknowledgeProjectRouteObservation(r.Context(), projectID, storedObservation); err != nil {
		switch {
		case errors.Is(err, store.ErrStaleRouteRevision), errors.Is(err, store.ErrFutureRouteRevision), errors.Is(err, store.ErrRouteConflict):
			writeError(w, http.StatusConflict, "stale or conflicting observation")
		case errors.Is(err, store.ErrNotFound):
			w.WriteHeader(http.StatusGone)
		default:
			writeError(w, http.StatusInternalServerError, "could not persist observation")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func desiredState(snapshot *store.ProjectRouteControlState) (routerproto.DesiredStateV1, error) {
	route := snapshot.Route
	desired := routerproto.DesiredStateV1{
		Version:    routerproto.APIVersion,
		ProjectID:  route.ProjectID,
		Revision:   uint64(route.DesiredRevision),
		Active:     route.ActiveTarget.Target,
		DataTokens: []string{snapshot.Secrets.DataToken},
	}
	if route.CandidateTarget != nil {
		candidate := route.CandidateTarget.Target
		desired.Candidate = &candidate
	}
	for _, drain := range snapshot.Drains {
		if drain.State != store.ProjectRouteDrainDraining {
			continue
		}
		deadline := time.Unix(drain.ForceAt, 0).UTC()
		desired.Drains = append(desired.Drains, routerproto.DrainV1{
			ID:           drainID(drain),
			Target:       drain.Target.Target,
			HardDeadline: &deadline,
		})
	}
	if err := routerproto.ValidateDesiredState(desired); err != nil {
		return routerproto.DesiredStateV1{}, err
	}
	return desired, nil
}

func observationForStore(projectID int64, snapshot *store.ProjectRouteControlState, observation routerproto.ObservationV1) (store.ProjectRouteObservation, error) {
	if observation.Version != routerproto.APIVersion {
		return store.ProjectRouteObservation{}, errors.New("unsupported observation version")
	}
	if observation.ProjectID != projectID || observation.BootID == "" || len(observation.BootID) > 256 || observation.AppliedRevision == 0 {
		return store.ProjectRouteObservation{}, errors.New("invalid observation identity")
	}
	if observation.AppliedRevision > uint64(^uint64(0)>>1) {
		return store.ProjectRouteObservation{}, errors.New("observation revision is out of range")
	}
	if err := validateProjectTarget(projectID, observation.Active); err != nil {
		return store.ProjectRouteObservation{}, fmt.Errorf("active target: %w", err)
	}
	if observation.ActiveCounts.Ordinary < 0 || observation.ActiveCounts.Streams < 0 || observation.ActiveCounts.WebSockets < 0 {
		return store.ProjectRouteObservation{}, errors.New("active target has negative counts")
	}
	if observation.Candidate != nil {
		if err := validateProjectTarget(projectID, *observation.Candidate); err != nil {
			return store.ProjectRouteObservation{}, fmt.Errorf("candidate target: %w", err)
		}
	}
	if observation.Candidate == nil && observation.CandidateReady {
		return store.ProjectRouteObservation{}, errors.New("candidate cannot be ready when absent")
	}

	result := store.ProjectRouteObservation{
		BootID:          observation.BootID,
		AppliedRevision: int64(observation.AppliedRevision),
		CandidateReady:  observation.CandidateReady,
	}
	if observation.Active.Kind != routerproto.TargetNone {
		activeDeploymentID := observation.Active.DeploymentID
		result.ActiveDeploymentID = &activeDeploymentID
	}
	drainsByID := make(map[string]store.ProjectRouteDrain, len(snapshot.Drains))
	for _, drain := range snapshot.Drains {
		drainsByID[drainID(drain)] = drain
	}
	seen := make(map[string]struct{}, len(observation.Drains))
	for _, reported := range observation.Drains {
		if _, duplicate := seen[reported.ID]; duplicate {
			return store.ProjectRouteObservation{}, fmt.Errorf("duplicate drain %q", reported.ID)
		}
		seen[reported.ID] = struct{}{}
		drain, exists := drainsByID[reported.ID]
		if !exists || reported.Target != drain.Target.Target {
			return store.ProjectRouteObservation{}, fmt.Errorf("unknown drain %q", reported.ID)
		}
		if reported.Counts.Ordinary < 0 || reported.Counts.Streams < 0 || reported.Counts.WebSockets < 0 {
			return store.ProjectRouteObservation{}, fmt.Errorf("drain %q has negative counts", reported.ID)
		}
		streamInflight := reported.Counts.Streams + reported.Counts.WebSockets
		if streamInflight < reported.Counts.Streams {
			return store.ProjectRouteObservation{}, fmt.Errorf("drain %q count overflow", reported.ID)
		}
		complete := !reported.Forced && reported.Counts.Ordinary == 0 && streamInflight == 0
		result.Drains = append(result.Drains, store.ProjectRouteDrainObservation{
			SwitchRevision:   drain.SwitchRevision,
			TargetIdentity:   drain.Target.Identity,
			OrdinaryInflight: reported.Counts.Ordinary,
			StreamInflight:   streamInflight,
			Complete:         complete,
			Forced:           reported.Forced,
		})
	}
	return result, nil
}

func validateProjectTarget(projectID int64, target routerproto.TargetV1) error {
	if err := routerproto.ValidateTarget(target); err != nil {
		return err
	}
	if target.Kind != routerproto.TargetNone && target.ProjectID != projectID {
		return errors.New("target project does not match request project")
	}
	return nil
}

func drainID(drain store.ProjectRouteDrain) string {
	return strconv.FormatInt(drain.SwitchRevision, 10) + ":" + drain.Target.Identity
}

func projectIDFromRequest(w http.ResponseWriter, r *http.Request) (int64, bool) {
	projectID, err := strconv.ParseInt(r.PathValue("projectID"), 10, 64)
	if err != nil || projectID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid project id")
		return 0, false
	}
	return projectID, true
}

func parseUintQuery(r *http.Request, key string) (uint64, error) {
	value := r.URL.Query().Get(key)
	if value == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return parsed, nil
}

func (h *Handler) pollWait(r *http.Request) (time.Duration, error) {
	value := r.URL.Query().Get("wait")
	if value == "" {
		return h.maxPollWait, nil
	}
	wait, err := time.ParseDuration(value)
	if err != nil || wait < 0 {
		return 0, errors.New("invalid wait")
	}
	if wait > h.maxPollWait {
		wait = h.maxPollWait
	}
	return wait, nil
}

func (h *Handler) readBoundedJSON(w http.ResponseWriter, r *http.Request, value any) error {
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid json")
		if err == nil {
			return errors.New("multiple json values")
		}
		return err
	}
	return nil
}

func (h *Handler) writeBoundedJSON(w http.ResponseWriter, value any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(value); err != nil || int64(body.Len()) > h.maxBodyBytes {
		writeError(w, http.StatusInternalServerError, "response exceeds control protocol limit")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body.Bytes())
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: strings.TrimSpace(message)})
}
