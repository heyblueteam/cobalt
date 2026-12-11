// Package router implements the standalone, per-project Cobalt data plane.
package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

const (
	DefaultOrdinaryDrainTimeout  = 30 * time.Second
	DefaultStreamDrainTimeout    = 5 * time.Minute
	DefaultObservationInterval   = 15 * time.Second
	DefaultResponseHeaderTimeout = 5 * time.Minute
)

var (
	ErrStaleRevision    = errors.New("router desired revision is stale")
	ErrRevisionConflict = errors.New("router desired revision conflicts with applied state")
	ErrMissingDrain     = errors.New("router target change is missing a drain for the old target")
	ErrRouterClosed     = errors.New("router is closed")
)

type DesiredStateClient interface {
	LongPoll(ctx context.Context, afterRevision uint64) (*routerproto.DesiredStateV1, error)
}

type ObservationCallback func(context.Context, routerproto.ObservationV1) error

type WarmTargetFunc func(context.Context, routerproto.TargetV1) error

type Config struct {
	ProjectID int64

	PublicAddr string
	HealthAddr string
	StatePath  string
	StaticRoot string
	DataTokens []string

	OrdinaryDrainTimeout  time.Duration
	StreamDrainTimeout    time.Duration
	ObservationInterval   time.Duration
	ShutdownTimeout       time.Duration
	ControlRetryMin       time.Duration
	ControlRetryMax       time.Duration
	ResponseHeaderTimeout time.Duration

	DesiredState  DesiredStateClient
	Observe       ObservationCallback
	OnObservation func(routerproto.ObservationV1)

	TransportFactory TransportFactory
	WarmTarget       WarmTargetFunc
	Log              *slog.Logger
}

type Router struct {
	config Config
	store  stateStore
	bootID string
	log    *slog.Logger

	active          atomic.Pointer[runtimeTarget]
	appliedRevision atomic.Uint64
	ready           atomic.Bool
	projectDeleted  atomic.Bool
	tokens          atomic.Pointer[tokenSet]

	applyMu         sync.Mutex
	closed          bool
	desiredMu       sync.RWMutex
	lastDesired     *routerproto.DesiredStateV1
	candidate       *routerproto.TargetV1
	candidateOK     bool
	candidateID     uint64
	candidateCancel context.CancelFunc

	drainsMu  sync.RWMutex
	drains    map[string]*drainEntry
	retiredMu sync.Mutex
	retired   map[*runtimeTarget]struct{}

	routeSwitches     atomic.Uint64
	upstreamErrors    atomic.Uint64
	forcedDrains      atomic.Uint64
	controlReconnects atomic.Uint64

	observationCh chan struct{}
	lifecycleCtx  context.Context
	cancelLife    context.CancelFunc
	backgroundWG  sync.WaitGroup
	closeOnce     sync.Once
	deletionOnce  sync.Once
}

func New(config Config) (*Router, error) {
	if config.ProjectID <= 0 {
		return nil, errors.New("router project id must be positive")
	}
	if config.StatePath == "" {
		return nil, errors.New("router state path is required")
	}
	tokens, err := newTokenSet(config.DataTokens)
	if err != nil {
		return nil, err
	}
	applyConfigDefaults(&config)
	if err := validateHealthAddr(config.HealthAddr); err != nil {
		return nil, err
	}

	lifecycleCtx, cancelLife := context.WithCancel(context.Background())
	r := &Router{
		config:        config,
		store:         StateStore{Path: config.StatePath},
		bootID:        newBootID(),
		log:           config.Log,
		drains:        make(map[string]*drainEntry),
		retired:       make(map[*runtimeTarget]struct{}),
		observationCh: make(chan struct{}, 1),
		lifecycleCtx:  lifecycleCtx,
		cancelLife:    cancelLife,
	}
	r.tokens.Store(tokens)
	r.loadCachedState()
	return r, nil
}

func applyConfigDefaults(config *Config) {
	if config.PublicAddr == "" {
		config.PublicAddr = ":8080"
	}
	if config.HealthAddr == "" {
		config.HealthAddr = "127.0.0.1:8081"
	}
	if config.StaticRoot == "" {
		config.StaticRoot = "/cobalt/router-static"
	}
	if config.OrdinaryDrainTimeout <= 0 {
		config.OrdinaryDrainTimeout = DefaultOrdinaryDrainTimeout
	}
	if config.StreamDrainTimeout <= 0 {
		config.StreamDrainTimeout = DefaultStreamDrainTimeout
	}
	if config.StreamDrainTimeout < config.OrdinaryDrainTimeout {
		config.OrdinaryDrainTimeout = config.StreamDrainTimeout
	}
	if config.ObservationInterval <= 0 {
		config.ObservationInterval = DefaultObservationInterval
	}
	if config.ShutdownTimeout <= 0 {
		config.ShutdownTimeout = 10 * time.Second
	}
	if config.ControlRetryMin <= 0 {
		config.ControlRetryMin = 250 * time.Millisecond
	}
	if config.ControlRetryMax <= 0 {
		config.ControlRetryMax = 15 * time.Second
	}
	if config.ControlRetryMax < config.ControlRetryMin {
		config.ControlRetryMax = config.ControlRetryMin
	}
	if config.ResponseHeaderTimeout <= 0 {
		config.ResponseHeaderTimeout = DefaultResponseHeaderTimeout
	}
	if config.TransportFactory == nil {
		responseHeaderTimeout := config.ResponseHeaderTimeout
		config.TransportFactory = func(target routerproto.TargetV1) http.RoundTripper {
			return defaultTransportWithResponseHeaderTimeout(target, responseHeaderTimeout)
		}
	}
	if config.WarmTarget == nil {
		config.WarmTarget = func(ctx context.Context, target routerproto.TargetV1) error {
			switch target.Kind {
			case routerproto.TargetHTTP:
				connection, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(
					ctx, "tcp", net.JoinHostPort(target.Host, fmt.Sprintf("%d", target.Port)),
				)
				if err != nil {
					return err
				}
				return connection.Close()
			case routerproto.TargetStatic:
				_, err := os.Stat(filepath.Join(config.StaticRoot, filepath.FromSlash(target.StaticKey)))
				return err
			default:
				return nil
			}
		}
	}
	if config.Log == nil {
		config.Log = slog.Default()
	}
}

func defaultTransport(target routerproto.TargetV1) http.RoundTripper {
	return defaultTransportWithResponseHeaderTimeout(target, DefaultResponseHeaderTimeout)
}

func defaultTransportWithResponseHeaderTimeout(_ routerproto.TargetV1, timeout time.Duration) http.RoundTripper {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 64
	transport.IdleConnTimeout = 90 * time.Second
	transport.ResponseHeaderTimeout = timeout
	return transport
}

func (r *Router) loadCachedState() {
	state, err := r.store.Load()
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		r.log.Warn("router rejected cached state", "error", err)
		return
	}
	if state.ProjectID != r.config.ProjectID {
		r.log.Warn("router rejected cached state for another project")
		return
	}
	target, err := r.buildTarget(state.Active, state.Revision)
	if err != nil {
		r.log.Warn("router rejected cached target", "error", err)
		return
	}
	r.active.Store(target)
	r.appliedRevision.Store(state.Revision)
	r.ready.Store(true)
}

func (r *Router) ApplyDesired(ctx context.Context, desired routerproto.DesiredStateV1) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if r.closed {
		return ErrRouterClosed
	}
	if r.projectDeleted.Load() {
		return ErrProjectDeleted
	}
	if err := routerproto.ValidateDesiredState(desired); err != nil {
		return err
	}
	if desired.ProjectID != r.config.ProjectID {
		return fmt.Errorf("desired project %d does not match router project %d", desired.ProjectID, r.config.ProjectID)
	}

	currentRevision := r.appliedRevision.Load()
	if desired.Revision < currentRevision {
		return ErrStaleRevision
	}
	if desired.Revision == currentRevision {
		if !r.sameAppliedDesired(desired) {
			return ErrRevisionConflict
		}
		if err := r.applyCredentials(desired.DataTokens); err != nil {
			return err
		}
		r.updateCandidate(desired.Candidate)
		r.setLastDesired(desired)
		r.reconcileDrains(nil, desired)
		r.notifyObservation()
		return nil
	}

	oldBeforeSwap := r.active.Load()
	activeUnchanged := oldBeforeSwap == nil && desired.Active.Kind == routerproto.TargetNone ||
		oldBeforeSwap != nil && oldBeforeSwap.identity == desired.Active
	var newTarget *runtimeTarget
	if !activeUnchanged {
		var err error
		newTarget, err = r.buildTarget(desired.Active, desired.Revision)
		if err != nil {
			return fmt.Errorf("build active target: %w", err)
		}
	}
	newTokens, err := desiredTokenSet(desired.DataTokens)
	if err != nil {
		if newTarget != nil {
			newTarget.close()
		}
		return err
	}
	if !activeUnchanged && oldBeforeSwap != nil && !desiredDrainsTarget(desired, oldBeforeSwap.identity) {
		if newTarget != nil {
			newTarget.close()
		}
		return ErrMissingDrain
	}
	cache := routerproto.CachedStateV1{
		Version:   routerproto.APIVersion,
		ProjectID: desired.ProjectID,
		Revision:  desired.Revision,
		Active:    desired.Active,
	}
	if err := r.store.Save(cache); err != nil {
		if newTarget != nil {
			newTarget.close()
		}
		return err
	}

	if newTokens != nil {
		r.tokens.Store(newTokens)
	}
	var oldTarget *runtimeTarget
	if activeUnchanged {
		if oldBeforeSwap != nil {
			oldBeforeSwap.revision.Store(desired.Revision)
		}
	} else {
		oldTarget = r.active.Swap(newTarget)
		r.routeSwitches.Add(1)
	}
	r.appliedRevision.Store(desired.Revision)
	r.ready.Store(true)
	r.updateCandidate(desired.Candidate)
	r.setLastDesired(desired)
	r.reconcileDrains(oldTarget, desired)
	r.notifyObservation()
	return nil
}

func (r *Router) failClosedForDeletion() {
	r.applyMu.Lock()
	if r.closed || r.projectDeleted.Load() {
		r.applyMu.Unlock()
		return
	}
	r.projectDeleted.Store(true)
	// Readiness is the container healthcheck. Keep the terminal fail-closed
	// router alive so the scheduler does not restart it from stale state.
	r.ready.Store(true)
	r.updateCandidate(nil)
	r.desiredMu.Lock()
	r.lastDesired = nil
	r.desiredMu.Unlock()

	oldTarget := r.active.Load()
	if oldTarget != nil {
		oldTarget.stopAcceptingAnd(func() {
			r.active.Store(nil)
		})
		r.retiredMu.Lock()
		r.retired[oldTarget] = struct{}{}
		r.retiredMu.Unlock()
		r.routeSwitches.Add(1)
	}
	r.applyMu.Unlock()

	for _, target := range r.runtimeTargets() {
		target.beginDrain(r.config.OrdinaryDrainTimeout, r.config.StreamDrainTimeout, nil)
	}
	r.cleanupRetired()
	r.notifyObservation()
}

func (r *Router) sameAppliedDesired(desired routerproto.DesiredStateV1) bool {
	r.desiredMu.RLock()
	last := r.lastDesired
	r.desiredMu.RUnlock()
	if last != nil {
		lastCopy := *last
		desiredCopy := desired
		lastCopy.DataTokens = nil
		desiredCopy.DataTokens = nil
		return reflect.DeepEqual(lastCopy, desiredCopy)
	}
	current := r.active.Load()
	if current == nil {
		return desired.Active.Kind == routerproto.TargetNone
	}
	return current.identity == desired.Active
}

func (r *Router) applyCredentials(tokens []string) error {
	set, err := desiredTokenSet(tokens)
	if err != nil {
		return err
	}
	if set != nil {
		r.tokens.Store(set)
	}
	return nil
}

func desiredTokenSet(tokens []string) (*tokenSet, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	return newTokenSet(tokens)
}

func (r *Router) updateCandidate(candidate *routerproto.TargetV1) {
	r.desiredMu.Lock()
	if equalTargetPointers(r.candidate, candidate) {
		r.desiredMu.Unlock()
		return
	}
	if r.candidateCancel != nil {
		r.candidateCancel()
	}
	r.candidateID++
	candidateID := r.candidateID
	r.candidate = cloneTarget(candidate)
	r.candidateOK = false
	r.candidateCancel = nil
	if candidate == nil {
		r.desiredMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(r.lifecycleCtx)
	r.candidateCancel = cancel
	r.backgroundWG.Add(1)
	r.desiredMu.Unlock()
	go r.warmCandidate(ctx, cancel, candidateID, *candidate)
}

func (r *Router) warmCandidate(ctx context.Context, cancel context.CancelFunc, candidateID uint64, candidate routerproto.TargetV1) {
	defer r.backgroundWG.Done()
	defer cancel()
	backoff := r.config.ControlRetryMin
	for {
		if err := r.config.WarmTarget(ctx, candidate); err == nil {
			r.desiredMu.Lock()
			if ctx.Err() == nil && r.candidateID == candidateID {
				r.candidateOK = true
				r.candidateCancel = nil
			}
			r.desiredMu.Unlock()
			r.notifyObservation()
			return
		}
		if !sleepContext(ctx, backoff) {
			return
		}
		if backoff >= r.config.ControlRetryMax-backoff {
			backoff = r.config.ControlRetryMax
		} else {
			backoff *= 2
		}
	}
}

func equalTargetPointers(a, b *routerproto.TargetV1) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (r *Router) setLastDesired(desired routerproto.DesiredStateV1) {
	copy := desired
	copy.Drains = append([]routerproto.DrainV1(nil), desired.Drains...)
	copy.DataTokens = append([]string(nil), desired.DataTokens...)
	copy.Candidate = cloneTarget(desired.Candidate)
	r.desiredMu.Lock()
	r.lastDesired = &copy
	r.desiredMu.Unlock()
}

func cloneTarget(target *routerproto.TargetV1) *routerproto.TargetV1 {
	if target == nil {
		return nil
	}
	copy := *target
	return &copy
}

func (r *Router) buildTarget(target routerproto.TargetV1, revision uint64) (*runtimeTarget, error) {
	return newRuntimeTarget(
		target,
		revision,
		r.config.StaticRoot,
		r.config.TransportFactory,
		r.targetChanged,
		&r.upstreamErrors,
		&r.forcedDrains,
	)
}

func desiredDrainsTarget(desired routerproto.DesiredStateV1, target routerproto.TargetV1) bool {
	for _, drain := range desired.Drains {
		if drain.Target == target {
			return true
		}
	}
	return false
}

func (r *Router) targetChanged() {
	r.cleanupRetired()
	r.notifyObservation()
}

func (r *Router) cleanupRetired() {
	var closed []*runtimeTarget
	r.retiredMu.Lock()
	for target := range r.retired {
		counts := target.counts()
		if counts.Ordinary+counts.Streams+counts.WebSockets == 0 {
			delete(r.retired, target)
			closed = append(closed, target)
		}
	}
	r.retiredMu.Unlock()
	for _, target := range closed {
		target.close()
	}
}

func (r *Router) reconcileDrains(old *runtimeTarget, desired routerproto.DesiredStateV1) {
	r.drainsMu.Lock()
	defer r.drainsMu.Unlock()

	wanted := make(map[string]struct{}, len(desired.Drains))
	for _, spec := range desired.Drains {
		wanted[spec.ID] = struct{}{}
		entry := r.drains[spec.ID]
		if entry == nil {
			entry = &drainEntry{id: spec.ID, target: spec.Target}
			r.drains[spec.ID] = entry
		}
		if old != nil && old.identity == spec.Target {
			entry.run = old
			old.beginDrain(r.config.OrdinaryDrainTimeout, r.config.StreamDrainTimeout, spec.HardDeadline)
		}
	}
	for id, entry := range r.drains {
		if _, keep := wanted[id]; keep {
			continue
		}
		if entry.run != nil {
			counts := entry.run.counts()
			if counts.Ordinary+counts.Streams+counts.WebSockets != 0 {
				// Compensation can reactivate a target by creating a fresh
				// runtime while requests still drain from its previous runtime.
				// The durable drain is gone, so retain the old runtime locally
				// without continuing to report an unknown drain to the daemon.
				r.retiredMu.Lock()
				r.retired[entry.run] = struct{}{}
				r.retiredMu.Unlock()
				delete(r.drains, id)
				continue
			}
			entry.run.close()
		}
		delete(r.drains, id)
	}
}

func (r *Router) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	tokens := r.tokens.Load()
	if tokens == nil || !tokens.accepts(request.Header.Get(routerproto.DataPlaneAuthHeader)) {
		http.NotFound(w, request)
		return
	}

	// Synchronize the request's only active-pointer read and lease acquisition
	// with ApplyDesired. A request that sees the old pointer must acquire its
	// lease before that target starts draining; requests after the swap see the
	// new pointer instead of receiving a synthetic cutover 503.
	r.applyMu.Lock()
	target := r.active.Load()
	if target == nil {
		r.applyMu.Unlock()
		stampHeaders(w.Header(), routerproto.TargetV1{Kind: routerproto.TargetNone}, r.appliedRevision.Load())
		w.Header().Set("Retry-After", "1")
		http.Error(w, "no active target", http.StatusServiceUnavailable)
		return
	}
	ctx, lease := target.startRequest(request.Context())
	r.applyMu.Unlock()
	if lease == nil {
		stampHeaders(w.Header(), target.identity, target.revision.Load())
		w.Header().Set("Retry-After", "1")
		http.Error(w, "target unavailable", http.StatusServiceUnavailable)
		return
	}
	target.serveHTTP(w, request, ctx, lease)
}

func (r *Router) PublicHandler() http.Handler { return r }

func (r *Router) HealthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !r.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"not-ready"}` + "\n"))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ready"}` + "\n"))
	})
	return mux
}

func (r *Router) Observation() routerproto.ObservationV1 {
	active := routerproto.TargetV1{Kind: routerproto.TargetNone}
	var activeCounts routerproto.CountsV1
	if target := r.active.Load(); target != nil {
		active = target.identity
		activeCounts = target.counts()
		r.retiredMu.Lock()
		for retired := range r.retired {
			if retired.identity != active {
				continue
			}
			counts := retired.counts()
			activeCounts.Ordinary += counts.Ordinary
			activeCounts.Streams += counts.Streams
			activeCounts.WebSockets += counts.WebSockets
		}
		r.retiredMu.Unlock()
	}

	r.desiredMu.RLock()
	candidate := cloneTarget(r.candidate)
	candidateReady := r.candidateOK
	r.desiredMu.RUnlock()

	r.drainsMu.RLock()
	drains := make([]routerproto.DrainObservationV1, 0, len(r.drains))
	for _, drain := range r.drains {
		drains = append(drains, drain.observation())
	}
	r.drainsMu.RUnlock()
	sort.Slice(drains, func(i, j int) bool { return drains[i].ID < drains[j].ID })

	return routerproto.ObservationV1{
		Version:         routerproto.APIVersion,
		ProjectID:       r.config.ProjectID,
		BootID:          r.bootID,
		AppliedRevision: r.appliedRevision.Load(),
		Active:          active,
		ActiveCounts:    activeCounts,
		Candidate:       candidate,
		CandidateReady:  candidateReady,
		Drains:          drains,
		Counters: routerproto.CountersV1{
			RouteSwitches:     r.routeSwitches.Load(),
			UpstreamErrors:    r.upstreamErrors.Load(),
			ForcedDrains:      r.forcedDrains.Load(),
			ControlReconnects: r.controlReconnects.Load(),
		},
		ObservedAt: time.Now().UTC(),
	}
}

func (r *Router) acknowledgeObservation(observation routerproto.ObservationV1) {
	terminal := make(map[string]struct{})
	for _, drain := range observation.Drains {
		counts := drain.Counts
		if drain.Forced || counts.Ordinary+counts.Streams+counts.WebSockets == 0 {
			terminal[drain.ID] = struct{}{}
		}
	}
	if len(terminal) == 0 {
		return
	}

	r.drainsMu.Lock()
	defer r.drainsMu.Unlock()
	for id := range terminal {
		entry := r.drains[id]
		if entry == nil {
			continue
		}
		if entry.run != nil {
			counts := entry.run.counts()
			if counts.Ordinary+counts.Streams+counts.WebSockets != 0 {
				r.retiredMu.Lock()
				r.retired[entry.run] = struct{}{}
				r.retiredMu.Unlock()
			} else {
				entry.run.close()
			}
		}
		delete(r.drains, id)
	}
}

func (r *Router) notifyObservation() {
	select {
	case r.observationCh <- struct{}{}:
	default:
	}
}

func (r *Router) Close() {
	r.closeOnce.Do(func() {
		r.applyMu.Lock()
		r.closed = true
		r.ready.Store(false)
		r.cancelLife()
		r.applyMu.Unlock()
		r.backgroundWG.Wait()

		closed := make(map[*runtimeTarget]struct{})
		if target := r.active.Load(); target != nil {
			target.close()
			closed[target] = struct{}{}
		}
		r.drainsMu.Lock()
		for _, drain := range r.drains {
			if drain.run == nil {
				continue
			}
			if _, exists := closed[drain.run]; !exists {
				drain.run.close()
				closed[drain.run] = struct{}{}
			}
		}
		r.drainsMu.Unlock()
		var retired []*runtimeTarget
		r.retiredMu.Lock()
		for target := range r.retired {
			retired = append(retired, target)
			delete(r.retired, target)
		}
		r.retiredMu.Unlock()
		for _, target := range retired {
			if _, exists := closed[target]; !exists {
				target.close()
				closed[target] = struct{}{}
			}
		}
	})
}

func validateHealthAddr(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid router health address: %w", err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("router health address must bind to a loopback host")
	}
	return nil
}

func newBootID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return fmt.Sprintf("boot-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(value[:])
}
