package router

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

var ErrDrainDeadline = errors.New("router target drain deadline reached")

type requestKind uint32

const (
	requestOrdinary requestKind = iota + 1
	requestStream
	requestWebSocket
	requestDone
)

type requestLease struct {
	target   *runtimeTarget
	revision uint64
	kind     atomic.Uint32
	cancel   context.CancelCauseFunc
}

func (t *runtimeTarget) startRequest(parent context.Context) (context.Context, *requestLease) {
	ctx, cancel := context.WithCancelCause(parent)
	lease := &requestLease{target: t, cancel: cancel}
	lease.kind.Store(uint32(requestOrdinary))

	t.leasesMu.Lock()
	if t.draining.Load() || t.closed.Load() {
		t.leasesMu.Unlock()
		cancel(ErrDrainDeadline)
		return ctx, nil
	}
	lease.revision = t.revision.Load()
	t.leases[lease] = struct{}{}
	t.ordinary.Add(1)
	t.leasesMu.Unlock()
	return ctx, lease
}

func (l *requestLease) classify(kind requestKind) {
	if kind != requestStream && kind != requestWebSocket {
		return
	}
	if !l.kind.CompareAndSwap(uint32(requestOrdinary), uint32(kind)) {
		return
	}
	// Increment the new class before decrementing ordinary so observers may
	// briefly over-count but can never see a live request as an all-zero drain.
	if kind == requestStream {
		l.target.streams.Add(1)
	} else {
		l.target.webSockets.Add(1)
	}
	l.target.ordinary.Add(-1)
	if l.target.draining.Load() {
		l.target.changed()
	}
}

func (l *requestLease) finish() {
	for {
		kind := requestKind(l.kind.Load())
		if kind == requestDone || !l.kind.CompareAndSwap(uint32(kind), uint32(requestDone)) {
			if kind == requestDone {
				return
			}
			continue
		}
		switch kind {
		case requestOrdinary:
			l.target.ordinary.Add(-1)
		case requestStream:
			l.target.streams.Add(-1)
		case requestWebSocket:
			l.target.webSockets.Add(-1)
		}
		l.target.leasesMu.Lock()
		delete(l.target.leases, l)
		l.target.leasesMu.Unlock()
		l.cancel(nil)
		if l.target.draining.Load() {
			l.target.changed()
		}
		return
	}
}

func (t *runtimeTarget) counts() routerproto.CountsV1 {
	return routerproto.CountsV1{
		Ordinary:   t.ordinary.Load(),
		Streams:    t.streams.Load(),
		WebSockets: t.webSockets.Load(),
	}
}

func (t *runtimeTarget) beginDrain(ordinaryTimeout, hardTimeout time.Duration, hardDeadline *time.Time) {
	newlyDraining := t.stopAccepting()

	now := time.Now()
	ordinaryAt := now.Add(ordinaryTimeout)
	hardAt := now.Add(hardTimeout)
	if hardDeadline != nil && hardDeadline.Before(hardAt) {
		hardAt = *hardDeadline
	}
	if ordinaryAt.After(hardAt) {
		ordinaryAt = hardAt
	}
	t.timerMu.Lock()
	if t.closed.Load() {
		t.timerMu.Unlock()
		t.cancelRequests(true)
		return
	}
	if t.ordinaryTimer == nil {
		t.ordinaryTimer = time.AfterFunc(time.Until(ordinaryAt), func() {
			t.cancelRequests(false)
		})
	}
	if t.hardTimer == nil {
		t.hardTimer = time.AfterFunc(time.Until(hardAt), func() {
			t.cancelRequests(true)
		})
	}
	t.timerMu.Unlock()
	if newlyDraining {
		t.changed()
	}
}

func (t *runtimeTarget) stopAccepting() bool {
	return t.stopAcceptingAnd(nil)
}

func (t *runtimeTarget) stopAcceptingAnd(afterStop func()) bool {
	t.leasesMu.Lock()
	newlyDraining := !t.draining.Load()
	if newlyDraining {
		t.draining.Store(true)
	}
	if afterStop != nil {
		afterStop()
	}
	t.leasesMu.Unlock()
	if newlyDraining {
		t.closeIdleConnections()
	}
	return newlyDraining
}

func (t *runtimeTarget) cancelRequests(all bool) {
	t.leasesMu.Lock()
	cancels := make([]context.CancelCauseFunc, 0, len(t.leases))
	for lease := range t.leases {
		kind := requestKind(lease.kind.Load())
		if all || kind == requestOrdinary {
			cancels = append(cancels, lease.cancel)
		}
	}
	t.leasesMu.Unlock()
	if len(cancels) == 0 {
		return
	}
	if all && t.forced.CompareAndSwap(false, true) && t.forcedDrains != nil {
		t.forcedDrains.Add(1)
	}
	for _, cancel := range cancels {
		cancel(ErrDrainDeadline)
	}
	t.changed()
}

func (t *runtimeTarget) close() {
	t.closed.Store(true)
	t.stopAccepting()
	t.timerMu.Lock()
	if t.ordinaryTimer != nil {
		t.ordinaryTimer.Stop()
	}
	if t.hardTimer != nil {
		t.hardTimer.Stop()
	}
	t.timerMu.Unlock()
	t.cancelRequests(true)
	t.closeIdleConnections()
}

func (t *runtimeTarget) changed() {
	if t.onChange != nil {
		t.onChange()
	}
}

type drainEntry struct {
	id     string
	target routerproto.TargetV1
	run    *runtimeTarget
	forced atomic.Bool
}

func (d *drainEntry) observation() routerproto.DrainObservationV1 {
	observation := routerproto.DrainObservationV1{ID: d.id, Target: d.target, Forced: d.forced.Load()}
	if d.run != nil {
		observation.Counts = d.run.counts()
		observation.Forced = observation.Forced || d.run.forced.Load()
	}
	return observation
}
