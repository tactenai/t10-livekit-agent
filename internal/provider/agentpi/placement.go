package agentpi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"t10-livekit-agent/internal/provider"
)

// Placement without ai-gateway-agent: the worker reads the same routing document
// the router does (t10-agent-control's snapshot, a routes file, or AGENT_URLS)
// and places a new call's session the way the router places a text client's,
// with one more need: the pool must take calls. The router's own rules are in
// ai-gateway's internal/agentroute/table.go; this copy keeps the parts a call
// uses, and doesn't know which replicas are ready.

const (
	capabilityVoice       = "voice"
	capabilitySharedStore = "shared_store"
	poolActive            = "active"
)

// snapshot is the routing document, as t10-agent-control serves it.
type snapshot struct {
	Pools          map[string]poolConfig    `json:"pools"`
	Agents         map[string]agentConfig   `json:"agents"`
	DefaultAgent   string                   `json:"default_agent"`
	TenantSettings map[string]tenantSetting `json:"tenant_settings"`
}

type poolConfig struct {
	State        string            `json:"state"`
	Capabilities []string          `json:"capabilities"`
	Replicas     map[string]string `json:"replicas"`
}

type agentConfig struct {
	Open      bool        `json:"open"`
	Tenants   []string    `json:"tenants"`
	ListPools []string    `json:"list_pools"`
	Routes    []routeRule `json:"routes"`
}

type routeRule struct {
	Tenant   string   `json:"tenant"`
	Pool     string   `json:"pool"`
	Weight   int      `json:"weight"`
	Requires []string `json:"requires"`
}

type tenantSetting struct {
	DefaultAgent   string    `json:"default_agent"`
	DisabledAgents []string  `json:"disabled_agents"`
	Pools          *[]string `json:"pools"`
}

// table is one routing document with its replicas' endpoints.
type table struct {
	doc snapshot
	// replicas maps a session ID's prefix, <pool>.<replica>, to its endpoint.
	replicas map[string]string
	// listed is a table built from AGENT_URLS, whose pools claim no
	// capabilities, so a call takes whatever the list names.
	listed bool
}

// parseTable checks a routing document and builds its table.
func parseTable(raw []byte) (*table, error) {
	var doc snapshot
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("agentpi: routes: %w", err)
	}
	t := &table{doc: doc, replicas: map[string]string{}}
	for pool, config := range doc.Pools {
		for name, base := range config.Replicas {
			target, err := url.JoinPath(base, "agent")
			if err != nil || !strings.Contains(base, "://") {
				return nil, fmt.Errorf("agentpi: routes: %s.%s has no valid url", pool, name)
			}
			t.replicas[pool+"."+name] = target
		}
	}
	if len(t.replicas) == 0 {
		return nil, fmt.Errorf("agentpi: routes: no pool has a replica")
	}
	for agent, config := range doc.Agents {
		for _, rule := range config.Routes {
			if _, ok := doc.Pools[rule.Pool]; !ok {
				return nil, fmt.Errorf("agentpi: routes: agent %q routes to unknown pool %q", agent, rule.Pool)
			}
		}
	}
	return t, nil
}

// tableOfReplicas gives AGENT_URLS the router's reading of it: each pool is an
// agent open to every tenant, routing to itself. With several, defaultAgent
// says which one a new call goes to.
func tableOfReplicas(replicas map[string]string, defaultAgent string) (*table, error) {
	t := &table{replicas: replicas, listed: true, doc: snapshot{
		Pools: map[string]poolConfig{}, Agents: map[string]agentConfig{}, DefaultAgent: defaultAgent,
	}}
	for prefix := range replicas {
		pool, _, _ := strings.Cut(prefix, ".")
		t.doc.Pools[pool] = poolConfig{State: poolActive}
		t.doc.Agents[pool] = agentConfig{Open: true, Routes: []routeRule{{Pool: pool}}}
	}
	if len(replicas) == 0 {
		return nil, fmt.Errorf("agentpi: set AGENT_URL (ai-gateway-agent), AGENT_CONTROL_URL, AGENT_ROUTES_FILE or AGENT_URLS")
	}
	if defaultAgent != "" {
		if _, ok := t.doc.Agents[defaultAgent]; !ok {
			return nil, fmt.Errorf("agentpi: AGENT_DEFAULT %q isn't a pool in AGENT_URLS", defaultAgent)
		}
	} else if len(t.doc.Agents) > 1 {
		return nil, fmt.Errorf("agentpi: AGENT_URLS names %d pools: set AGENT_DEFAULT to the one new calls go to", len(t.doc.Agents))
	}
	return t, nil
}

// agentFor is the agent a new call is for: the tenant's default, the
// platform's, or the only one.
func (t *table) agentFor(tenant string) (string, bool) {
	if own := t.doc.TenantSettings[tenant].DefaultAgent; own != "" {
		return own, true
	}
	if t.doc.DefaultAgent != "" {
		return t.doc.DefaultAgent, true
	}
	if len(t.doc.Agents) == 1 {
		return slices.Collect(maps.Keys(t.doc.Agents))[0], true
	}
	return "", false
}

func (t *table) governedOut(tenant, pool string) bool {
	pools := t.doc.TenantSettings[tenant].Pools
	return pools != nil && !slices.Contains(*pools, pool)
}

func (t *table) allowed(agent, tenant string) bool {
	config, ok := t.doc.Agents[agent]
	if !ok || slices.Contains(t.doc.TenantSettings[tenant].DisabledAgents, agent) {
		return false
	}
	return config.Open || slices.Contains(config.Tenants, tenant)
}

// usable reports whether a rule's pool can take a new call.
func (t *table) usable(rule routeRule) bool {
	config := t.doc.Pools[rule.Pool]
	if config.State != poolActive {
		return false
	}
	needs := rule.Requires
	if !t.listed {
		needs = append(slices.Clone(needs), capabilityVoice)
	}
	for _, capability := range needs {
		if !slices.Contains(config.Capabilities, capability) {
			return false
		}
	}
	return true
}

// choosePool picks the pool for a new call as the router would: the tenant's
// rules, then the default, sharing people out by weight.
func (t *table) choosePool(agent, tenant, user string) string {
	for _, level := range []string{tenant, ""} {
		var rules []routeRule
		total := 0
		for _, rule := range t.doc.Agents[agent].Routes {
			if rule.Tenant == level && t.usable(rule) && !t.governedOut(tenant, rule.Pool) {
				rules = append(rules, rule)
				total += max(rule.Weight, 0)
			}
		}
		if len(rules) == 0 {
			continue
		}
		if total == 0 {
			return rules[0].Pool
		}
		sum := sha256.Sum256([]byte(tenant + "\x00" + user + "\x00" + agent))
		bucket := int(binary.BigEndian.Uint64(sum[:8]) % uint64(total))
		for _, rule := range rules {
			if bucket -= max(rule.Weight, 0); bucket < 0 {
				return rule.Pool
			}
		}
	}
	return ""
}

// rendezvous picks a pool's replica for key, as the router does.
func (t *table) rendezvous(pool, key string) string {
	var best string
	var bestScore uint64
	for _, prefix := range slices.Sorted(maps.Keys(t.replicas)) {
		if p, _, _ := strings.Cut(prefix, "."); p != pool {
			continue
		}
		sum := sha256.Sum256([]byte(key + "\x00" + prefix))
		if score := binary.BigEndian.Uint64(sum[:8]); best == "" || score > bestScore {
			best, bestScore = t.replicas[prefix], score
		}
	}
	return best
}

// place is the endpoint a caller's new session is created on. It fails with
// provider.ErrNoAgent when no agent the caller may use has a pool that takes
// calls: the session is then created nowhere.
func (t *table) place(tenant, user string) (string, error) {
	agent, ok := t.agentFor(tenant)
	if !ok || !t.allowed(agent, tenant) {
		return "", fmt.Errorf("%w: tenant %q has no agent", provider.ErrNoAgent, tenant)
	}
	pool := t.choosePool(agent, tenant, user)
	if pool == "" {
		return "", fmt.Errorf("%w: no pool of agent %q takes calls", provider.ErrNoAgent, agent)
	}
	target := t.rendezvous(pool, tenant+"\x00"+user)
	if target == "" {
		return "", fmt.Errorf("%w: pool %q has no replica", provider.ErrNoAgent, pool)
	}
	return target, nil
}

// listTargets are the endpoints that may hold a caller's sessions: one replica
// of a shared_store pool, which sees the whole pool, and every replica of any
// other, in the pools the caller's agent lists.
func (t *table) listTargets(tenant, user string) []string {
	agent, ok := t.agentFor(tenant)
	if !ok || !t.allowed(agent, tenant) {
		return nil
	}
	config := t.doc.Agents[agent]
	pools := config.ListPools
	if len(pools) == 0 {
		for _, rule := range config.Routes {
			if !slices.Contains(pools, rule.Pool) {
				pools = append(pools, rule.Pool)
			}
		}
	}
	var out []string
	for _, pool := range pools {
		if slices.Contains(t.doc.Pools[pool].Capabilities, capabilitySharedStore) {
			if one := t.rendezvous(pool, tenant+"\x00"+user); one != "" {
				out = append(out, one)
			}
			continue
		}
		for _, prefix := range slices.Sorted(maps.Keys(t.replicas)) {
			if p, _, _ := strings.Cut(prefix, "."); p == pool {
				out = append(out, t.replicas[prefix])
			}
		}
	}
	return out
}

// caller reads the tenant and person from a caller's delegated token, for
// placement only: the harness verifies the token, and a wrong claim here could
// only place the call somewhere the harness then refuses.
func caller(token string) (tenant, user string) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims struct {
		Subject string `json:"sub"`
		Tenant  string `json:"tid"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return "", ""
	}
	return claims.Tenant, claims.Subject
}
