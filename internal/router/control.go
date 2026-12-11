package router

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

const maxControlBodyBytes = 1 << 20

var ErrProjectDeleted = errors.New("router project is deleting")

type HTTPControlClientConfig struct {
	BaseURL    string
	ProjectID  int64
	Token      string
	PollWait   time.Duration
	HTTPClient *http.Client
}

type HTTPControlClient struct {
	baseURL   *url.URL
	projectID int64
	token     string
	pollWait  time.Duration
	http      *http.Client
}

func NewHTTPControlClient(config HTTPControlClientConfig) (*HTTPControlClient, error) {
	baseURL, err := url.Parse(config.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse router control URL: %w", err)
	}
	if (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" || baseURL.User != nil || baseURL.RawQuery != "" || baseURL.Fragment != "" {
		return nil, errors.New("router control URL must be an http(s) origin without credentials, query, or fragment")
	}
	if config.ProjectID <= 0 {
		return nil, errors.New("router control project id must be positive")
	}
	if config.Token == "" || strings.ContainsAny(config.Token, "\r\n\x00") {
		return nil, errors.New("router control token is invalid")
	}
	if config.PollWait <= 0 {
		config.PollWait = 25 * time.Second
	}
	if config.HTTPClient == nil {
		config.HTTPClient = &http.Client{Timeout: config.PollWait + 10*time.Second}
	}
	httpClient := *config.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &HTTPControlClient{
		baseURL:   baseURL,
		projectID: config.ProjectID,
		token:     config.Token,
		pollWait:  config.PollWait,
		http:      &httpClient,
	}, nil
}

func (c *HTTPControlClient) LongPoll(ctx context.Context, afterRevision uint64) (*routerproto.DesiredStateV1, error) {
	endpoint := c.endpoint("desired")
	query := endpoint.Query()
	query.Set("after", strconv.FormatUint(afterRevision, 10))
	query.Set("wait", c.pollWait.String())
	endpoint.RawQuery = query.Encode()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	c.authorize(request)
	request.Header.Set("Accept", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusGone:
		return nil, ErrProjectDeleted
	case http.StatusOK:
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, fmt.Errorf("router control desired returned HTTP %d", response.StatusCode)
	}

	var desired routerproto.DesiredStateV1
	if err := decodeBoundedJSON(response.Body, maxControlBodyBytes, &desired); err != nil {
		return nil, fmt.Errorf("decode desired state: %w", err)
	}
	if err := routerproto.ValidateDesiredState(desired); err != nil {
		return nil, fmt.Errorf("validate desired state: %w", err)
	}
	if desired.ProjectID != c.projectID {
		return nil, fmt.Errorf("desired project %d does not match client project %d", desired.ProjectID, c.projectID)
	}
	return &desired, nil
}

func (c *HTTPControlClient) Observe(ctx context.Context, observation routerproto.ObservationV1) error {
	if observation.Version != routerproto.APIVersion || observation.ProjectID != c.projectID || observation.BootID == "" {
		return errors.New("invalid router observation")
	}
	body, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	if len(body) > maxControlBodyBytes {
		return errors.New("router observation exceeds body limit")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("observations").String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	c.authorize(request)
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode == http.StatusGone {
		return ErrProjectDeleted
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("router control observation returned HTTP %d", response.StatusCode)
	}
	return nil
}

func (c *HTTPControlClient) endpoint(action string) *url.URL {
	copy := *c.baseURL
	copy.Path = strings.TrimRight(copy.Path, "/") + "/v1/router/projects/" + strconv.FormatInt(c.projectID, 10) + "/" + action
	return &copy
}

func (c *HTTPControlClient) authorize(request *http.Request) {
	request.Header.Set("Authorization", "Bearer "+c.token)
}

func (r *Router) desiredLoop(ctx context.Context) {
	if r.config.DesiredState == nil {
		return
	}
	backoff := r.config.ControlRetryMin
	firstPoll := true
	for {
		if r.projectDeleted.Load() {
			return
		}
		afterRevision := r.appliedRevision.Load()
		if firstPoll {
			afterRevision = 0
		}
		desired, err := r.config.DesiredState.LongPoll(ctx, afterRevision)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, ErrProjectDeleted) {
				r.log.Info("router project deleted")
				r.handleProjectDeleted(ctx)
				return
			}
			r.controlReconnects.Add(1)
			r.log.Warn("router control poll failed", "error", err)
			if !sleepContext(ctx, jitter(backoff)) {
				return
			}
			backoff = min(backoff*2, r.config.ControlRetryMax)
			continue
		}
		firstPoll = false
		backoff = r.config.ControlRetryMin
		if desired != nil {
			if err := r.ApplyDesired(ctx, *desired); errors.Is(err, ErrRouterClosed) || errors.Is(err, ErrProjectDeleted) {
				return
			} else if err != nil && !errors.Is(err, ErrStaleRevision) {
				r.controlReconnects.Add(1)
				r.log.Warn("router rejected desired state", "revision", desired.Revision, "error", err)
				if !sleepContext(ctx, jitter(backoff)) {
					return
				}
				continue
			}
		}
		r.notifyObservation()
	}
}

func (r *Router) handleProjectDeleted(ctx context.Context) {
	r.deletionOnce.Do(func() {
		r.failClosedForDeletion()
		backoff := r.config.ControlRetryMin
		tombstoned := false
		for {
			if err := r.store.Remove(); err == nil {
				r.log.Info("router removed deleted project cache")
				return
			} else {
				r.log.Warn("router could not remove deleted project cache", "error", err)
			}
			// If unlinking is temporarily unavailable, replace any cached target
			// with a durable none target so a concurrent restart still fails closed.
			if revision := r.appliedRevision.Load(); !tombstoned && revision > 0 {
				tombstone := routerproto.CachedStateV1{
					Version:   routerproto.APIVersion,
					ProjectID: r.config.ProjectID,
					Revision:  revision,
					Active:    routerproto.TargetV1{Kind: routerproto.TargetNone},
				}
				if err := r.store.Save(tombstone); err != nil {
					r.log.Warn("router could not replace deleted project cache", "error", err)
				} else {
					tombstoned = true
				}
			}
			if !sleepContext(ctx, jitter(backoff)) {
				return
			}
			backoff = min(backoff*2, r.config.ControlRetryMax)
		}
	})
}

func (r *Router) observationLoop(ctx context.Context) {
	if r.config.Observe == nil && r.config.OnObservation == nil {
		return
	}
	ticker := time.NewTicker(r.config.ObservationInterval)
	defer ticker.Stop()
	r.notifyObservation()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.observationCh:
		}
		if r.projectDeleted.Load() {
			return
		}
		observation := r.Observation()
		if r.config.OnObservation != nil {
			r.config.OnObservation(observation)
		}
		if r.config.Observe != nil && observation.AppliedRevision > 0 {
			if err := r.config.Observe(ctx, observation); errors.Is(err, ErrProjectDeleted) && ctx.Err() == nil {
				r.log.Info("router project deleted")
				r.handleProjectDeleted(ctx)
				return
			} else if err != nil && ctx.Err() == nil {
				r.controlReconnects.Add(1)
				r.log.Warn("router observation failed", "error", err)
			} else if err == nil {
				r.acknowledgeObservation(observation)
			}
		}
	}
}

func jitter(duration time.Duration) time.Duration {
	if duration <= 1 {
		return duration
	}
	// A 75%..125% window avoids synchronized router reconnects.
	quarter := duration / 4
	window := int64(quarter*2) + 1
	random, err := cryptorand.Int(cryptorand.Reader, big.NewInt(window))
	if err != nil {
		return duration
	}
	return duration - quarter + time.Duration(random.Int64())
}

func sleepContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
