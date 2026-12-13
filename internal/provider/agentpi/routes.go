package agentpi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/xiant10/t10-modkit/feed"
	"github.com/xiant10/t10-modkit/svcauth"
)

const (
	// routesRefresh is how often a routes file is read again, and
	// t10-agent-control asked.
	routesRefresh  = 10 * time.Second
	controlTimeout = 5 * time.Second
	// instanceHeader names this process on the console's Fleet page.
	instanceHeader = "T10-Router-Instance"
)

// routeSource answers which replica each session ID prefix means.
type routeSource interface {
	current() map[string]string
}

// ServiceTokens gets this service's own token. *authclient.Client is the real one.
type ServiceTokens interface {
	ServiceToken(ctx context.Context) (string, error)
}

// routeControl follows t10-agent-control's route table through t10-modkit's
// feed: in the background, answering from the last good copy, kept on disk so
// a worker that restarts while control is down still routes. Past 15 minutes
// without an answer it logs "control feed stale".
type routeControl struct {
	reader *feed.Reader[map[string]string]
}

func newRouteControl(base, cache string, tokens ServiceTokens) *routeControl {
	instance, err := os.Hostname()
	if err != nil {
		instance = "unknown"
	}
	c := &routeControl{reader: &feed.Reader[map[string]string]{
		Name: "routes", URL: strings.TrimRight(base, "/") + "/v1/routes", Cache: cache, Interval: routesRefresh,
		Tokens: svcauth.Func(tokens.ServiceToken), HTTP: &http.Client{Timeout: controlTimeout},
		Header: http.Header{instanceHeader: {instance}}, Decode: replicasOfRoutes,
	}}
	c.reader.LoadCopy()
	return c
}

// follow keeps the copy current until ctx ends.
func (c *routeControl) follow(ctx context.Context) {
	ticker := time.NewTicker(routesRefresh)
	defer ticker.Stop()
	for {
		c.reader.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *routeControl) fetch(ctx context.Context) error { return c.reader.Fetch(ctx) }

func (c *routeControl) current() map[string]string {
	replicas, _ := c.reader.Get()
	if replicas == nil {
		return map[string]string{}
	}
	return replicas
}

// routeFile follows a routing document, the file ai-gateway-agent also reads, so a
// new pool is one edit. Only the replicas matter here: a client creates a
// conversation before calling, so voice only finds sessions and places nothing.
type routeFile struct {
	path string
	now  func() time.Time

	mu       sync.Mutex
	replicas map[string]string
	raw      []byte
	read     time.Time
}

func openRouteFile(path string, now func() time.Time) (*routeFile, error) {
	f := &routeFile{path: path, now: now}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agentpi: routes: %w", err)
	}
	if f.replicas, err = replicasOfRoutes(raw); err != nil {
		return nil, err
	}
	f.raw, f.read = raw, now()
	return f, nil
}

// current answers from memory, and rereads at most once per routesRefresh. A bad
// or missing file changes nothing, so a typo can't stop live calls.
func (f *routeFile) current() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.now().Sub(f.read) < routesRefresh {
		return f.replicas
	}
	f.read = f.now()
	raw, err := os.ReadFile(f.path)
	if err != nil {
		slog.Warn("routes file unreadable, keeping the last good routes", "error", err)
		return f.replicas
	}
	if bytes.Equal(raw, f.raw) {
		return f.replicas
	}
	replicas, err := replicasOfRoutes(raw)
	if err != nil {
		slog.Warn("routes file invalid, keeping the last good routes", "error", err)
		return f.replicas
	}
	f.replicas, f.raw = replicas, raw
	return f.replicas
}

// replicasOfRoutes maps each session ID prefix, <pool>.<replica>, to its endpoint.
func replicasOfRoutes(raw []byte) (map[string]string, error) {
	var doc struct {
		Pools map[string]struct {
			Replicas map[string]string `json:"replicas"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("agentpi: routes: %w", err)
	}
	replicas := map[string]string{}
	for pool, config := range doc.Pools {
		for name, base := range config.Replicas {
			target, err := url.JoinPath(base, "agent")
			if err != nil || !strings.Contains(base, "://") {
				return nil, fmt.Errorf("agentpi: routes: %s.%s has no valid url", pool, name)
			}
			replicas[pool+"."+name] = target
		}
	}
	if len(replicas) == 0 {
		return nil, fmt.Errorf("agentpi: routes: no pool has a replica")
	}
	return replicas, nil
}
