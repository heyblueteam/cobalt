package router

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

func Run(ctx context.Context, config Config) error {
	router, err := New(config)
	if err != nil {
		return err
	}
	defer router.Close()
	return router.Run(ctx)
}

func (r *Router) Run(ctx context.Context) error {
	publicListener, err := net.Listen("tcp", r.config.PublicAddr)
	if err != nil {
		return fmt.Errorf("listen on router public address: %w", err)
	}
	defer publicListener.Close()
	healthListener, err := net.Listen("tcp", r.config.HealthAddr)
	if err != nil {
		return fmt.Errorf("listen on router health address: %w", err)
	}
	defer healthListener.Close()

	publicServer := newHTTPServer(r.PublicHandler())
	healthServer := newHTTPServer(r.HealthHandler())
	backgroundCtx, stopBackground := context.WithCancel(ctx)
	defer stopBackground()
	stopOnClose := context.AfterFunc(r.lifecycleCtx, stopBackground)
	defer stopOnClose()
	if err := r.startRunLoops(backgroundCtx); err != nil {
		return err
	}

	errCh := make(chan error, 2)
	go serveHTTP(publicServer, publicListener, errCh)
	go serveHTTP(healthServer, healthListener, errCh)

	select {
	case <-ctx.Done():
		stopBackground()
		return r.shutdownServers(publicServer, healthServer)
	case <-r.lifecycleCtx.Done():
		stopBackground()
		return r.shutdownServers(publicServer, healthServer)
	case err := <-errCh:
		stopBackground()
		shutdownErr := r.shutdownServers(publicServer, healthServer)
		return errors.Join(err, shutdownErr)
	}
}

func (r *Router) startRunLoops(ctx context.Context) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if r.closed {
		return ErrRouterClosed
	}
	r.backgroundWG.Add(2)
	go func() {
		defer r.backgroundWG.Done()
		r.desiredLoop(ctx)
	}()
	go func() {
		defer r.backgroundWG.Done()
		r.observationLoop(ctx)
	}()
	return nil
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
}

func serveHTTP(server *http.Server, listener net.Listener, errCh chan<- error) {
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		errCh <- err
	}
}

func (r *Router) shutdownServers(servers ...*http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), r.config.ShutdownTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	r.beginGracefulShutdown(deadline)
	errorsByServer := make([]error, len(servers))
	var wait sync.WaitGroup
	for i, server := range servers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			errorsByServer[i] = server.Shutdown(ctx)
		}()
	}
	wait.Wait()
	r.waitForLeases(ctx)
	r.Close()
	return errors.Join(errorsByServer...)
}

func (r *Router) beginGracefulShutdown(deadline time.Time) {
	r.applyMu.Lock()
	r.closed = true
	r.ready.Store(false)
	r.cancelLife()
	r.applyMu.Unlock()
	for _, target := range r.runtimeTargets() {
		target.beginDrain(r.config.OrdinaryDrainTimeout, r.config.StreamDrainTimeout, &deadline)
	}
}

func (r *Router) waitForLeases(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !r.hasLeases() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Router) hasLeases() bool {
	for _, target := range r.runtimeTargets() {
		counts := target.counts()
		if counts.Ordinary+counts.Streams+counts.WebSockets != 0 {
			return true
		}
	}
	return false
}

func (r *Router) runtimeTargets() []*runtimeTarget {
	seen := make(map[*runtimeTarget]struct{})
	if target := r.active.Load(); target != nil {
		seen[target] = struct{}{}
	}
	r.drainsMu.RLock()
	for _, drain := range r.drains {
		if drain.run != nil {
			seen[drain.run] = struct{}{}
		}
	}
	r.drainsMu.RUnlock()
	r.retiredMu.Lock()
	for target := range r.retired {
		seen[target] = struct{}{}
	}
	r.retiredMu.Unlock()
	targets := make([]*runtimeTarget, 0, len(seen))
	for target := range seen {
		targets = append(targets, target)
	}
	return targets
}
