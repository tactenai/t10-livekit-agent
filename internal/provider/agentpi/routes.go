package agentpi

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tactenai/t10-modkit/feed"
	"github.com/tactenai/t10-modkit/svcauth"
)

const (
	// routesRefresh is how often a routes file is read again, and
	// t10-agent-control asked.
	routesRefresh  = 10 * time.Second
	controlTimeout = 5 * time.Second
	// instanceHeader names this process on the console's Fleet page.
	instanceHeader = "T10-Router-Instance"
)

// routeSource answers with the current routing table, or nil before the first.
type routeSource interface {
	current() *table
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
	reader *feed.Reader[*table]
}

func newRouteControl(base, cache string, tokens ServiceTokens) *routeControl {
	instance, err := os.Hostname()
	if err != nil {
		instance = "unknown"
	}
	c := &routeControl{reader: &feed.Reader[*table]{
		Name: "routes", URL: strings.TrimRight(base, "/") + "/v1/routes", Cache: cache, Interval: routesRefresh,
		Tokens: svcauth.Func(tokens.ServiceToken), HTTP: &http.Client{Timeout: controlTimeout},
		Header: http.Header{instanceHeader: {instance}}, Decode: parseTable,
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

func (c *routeControl) current() *table {
	t, _ := c.reader.Get()
	return t
}

// routeFile follows a routing document, the file ai-gateway-agent also reads, so a
// new pool is one edit.
type routeFile struct {
	path string
	now  func() time.Time

	mu    sync.Mutex
	table *table
	raw   []byte
	read  time.Time
}

func openRouteFile(path string, now func() time.Time) (*routeFile, error) {
	f := &routeFile{path: path, now: now}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agentpi: routes: %w", err)
	}
	if f.table, err = parseTable(raw); err != nil {
		return nil, err
	}
	f.raw, f.read = raw, now()
	return f, nil
}

// current answers from memory, and rereads at most once per routesRefresh. A bad
// or missing file changes nothing, so a typo can't stop live calls.
func (f *routeFile) current() *table {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.now().Sub(f.read) < routesRefresh {
		return f.table
	}
	f.read = f.now()
	raw, err := os.ReadFile(f.path)
	if err != nil {
		slog.Warn("routes file unreadable, keeping the last good routes", "error", err)
		return f.table
	}
	if bytes.Equal(raw, f.raw) {
		return f.table
	}
	t, err := parseTable(raw)
	if err != nil {
		slog.Warn("routes file invalid, keeping the last good routes", "error", err)
		return f.table
	}
	f.table, f.raw = t, raw
	return f.table
}
