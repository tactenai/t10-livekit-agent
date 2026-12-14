package agentpi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"t10-livekit-agent/internal/provider"
)

// harness is one pool's replica: it lists no sessions and creates them under
// its own prefix, recording what it was asked.
type harness struct {
	prefix string
	srv    *httptest.Server
	mu     sync.Mutex
	asked  []string // method, and the Agent-Method header when it differs
}

func newHarness(t *testing.T, prefix string) *harness {
	h := &harness{prefix: prefix}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		asked := req.Method
		if got := r.Header.Get(methodHeader); got != req.Method {
			asked += " header=" + got
		}
		h.asked = append(h.asked, asked)
		h.mu.Unlock()
		switch req.Method {
		case "session.list":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"sessions":[]}}`)
		case "session.create":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"sessionId":%q}}`, h.prefix+".1")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) calls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.asked...)
}

// tokenFor is a delegated token for a person of a tenant. Placement reads its
// claims; the harness would verify it.
func tokenFor(tenant, user string) fixedToken {
	claims, _ := json.Marshal(map[string]string{"sub": user, "tid": tenant, "trg": "voice"})
	return fixedToken("e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig")
}

// routes sends acme's new conversations to pool ti, and everyone else's to
// assistant. tiCapabilities says what pool ti can do.
func routes(t *testing.T, assistant, ti *harness, tiCapabilities string) string {
	doc := fmt.Sprintf(`{
	  "pools": {
	    "assistant": {"state": "active", "capabilities": ["voice"], "replicas": {"r0": %q}},
	    "ti": {"state": "active", "capabilities": %s, "replicas": {"r0": %q}}
	  },
	  "agents": {"pi": {"open": true, "routes": [{"pool": "assistant"}, {"tenant": "acme", "pool": "ti"}]}},
	  "default_agent": "pi"
	}`, assistant.srv.URL, tiCapabilities, ti.srv.URL)
	path := filepath.Join(t.TempDir(), "agents.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func callCtx() context.Context {
	return provider.WithSessionName(provider.WithGrant(context.Background(), "grt_1"), "room-1")
}

// gateway-paths: "A call that starts a new conversation".
func TestANewCallIsCreatedWhereItsRoutesSendIt(t *testing.T) {
	assistant, ti := newHarness(t, "assistant.r0"), newHarness(t, "ti.r0")
	l, err := New(Options{RoutesFile: routes(t, assistant, ti, `["voice"]`), Tokens: tokenFor("acme", "usr_1"), Profile: "voice", WhenBusy: WhenBusyAuto})
	if err != nil {
		t.Fatal(err)
	}
	s := &session{}
	if err := l.openSession(callCtx(), s); err != nil {
		t.Fatal(err)
	}
	if s.id != "ti.r0.1" {
		t.Fatalf("session %q, want one on pool ti", s.id)
	}
	if got := strings.Join(ti.calls(), ","); got != "session.list,session.create" {
		t.Errorf("ti was asked %s", got)
	}
	// assistant isn't in acme's routes' pools to create on, but its agent lists it.
	if got := strings.Join(assistant.calls(), ","); got != "session.list" {
		t.Errorf("assistant was asked %s", got)
	}
	// The session's later calls go where it lives.
	if got, _ := l.urlFor(s.id); got != ti.srv.URL+"/agent" {
		t.Errorf("urlFor = %q", got)
	}

	// Another tenant's call goes to the default route.
	other, err := New(Options{RoutesFile: routes(t, assistant, ti, `["voice"]`), Tokens: tokenFor("globex", "usr_2"), Profile: "voice", WhenBusy: WhenBusyAuto})
	if err != nil {
		t.Fatal(err)
	}
	s = &session{}
	if err := other.openSession(callCtx(), s); err != nil || s.id != "assistant.r0.1" {
		t.Fatalf("globex: %q, %v", s.id, err)
	}
}

// gateway-paths: "A pool without voice".
func TestAPoolWithoutVoiceTakesNoCall(t *testing.T) {
	assistant, ti := newHarness(t, "assistant.r0"), newHarness(t, "ti.r0")
	path := routes(t, assistant, ti, `[]`)
	// acme's only route is ti: drop the default so nothing else is routed.
	raw, _ := os.ReadFile(path)
	doc := strings.Replace(string(raw), `{"pool": "assistant"}, `, "", 1)
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := New(Options{RoutesFile: path, Tokens: tokenFor("acme", "usr_1"), Profile: "voice", WhenBusy: WhenBusyAuto})
	if err != nil {
		t.Fatal(err)
	}
	err = l.openSession(callCtx(), &session{})
	if !errors.Is(err, provider.ErrNoAgent) {
		t.Fatalf("err = %v, want ErrNoAgent", err)
	}
	for _, h := range []*harness{assistant, ti} {
		for _, call := range h.calls() {
			if call == "session.create" {
				t.Errorf("%s created a session", h.prefix)
			}
		}
	}
}

// Through ai-gateway-agent, the router lists and places; it refuses a call no
// pool takes, which the caller hears as no agent.
func TestThroughTheRouter(t *testing.T) {
	router := newHarness(t, "ti.r0")
	l, err := New(Options{Router: router.srv.URL, Tokens: tokenFor("acme", "usr_1"), Profile: "voice", WhenBusy: WhenBusyAuto})
	if err != nil {
		t.Fatal(err)
	}
	s := &session{}
	if err := l.openSession(callCtx(), s); err != nil || s.id != "ti.r0.1" {
		t.Fatalf("%q, %v", s.id, err)
	}
	if got := strings.Join(router.calls(), ","); got != "session.list,session.create" {
		t.Errorf("router was asked %s (each with its Agent-Method)", got)
	}

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(methodHeader) == "session.list" {
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"sessions":[]}}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"no pool of that agent takes calls"}}`)
	}))
	defer refusing.Close()
	l, err = New(Options{Router: refusing.URL, Tokens: tokenFor("acme", "usr_1"), Profile: "voice", WhenBusy: WhenBusyAuto})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.openSession(callCtx(), &session{}); !errors.Is(err, provider.ErrNoAgent) {
		t.Fatalf("err = %v, want ErrNoAgent", err)
	}
}

func TestAgentURLsNeedADefaultForSeveralPools(t *testing.T) {
	replicas, err := parseReplicas("assistant.r0=http://a:9800,ti.r0=http://b:9800")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Replicas: replicas, Tokens: fixedToken("t"), WhenBusy: WhenBusyAuto}); err == nil || !strings.Contains(err.Error(), "AGENT_DEFAULT") {
		t.Fatalf("err = %v", err)
	}
	if _, err := New(Options{Tokens: fixedToken("t"), WhenBusy: WhenBusyAuto}); err == nil || !strings.Contains(err.Error(), "AGENT_URL") {
		t.Fatalf("nothing configured: %v", err)
	}
	l, err := New(Options{Replicas: replicas, DefaultAgent: "ti", Tokens: tokenFor("acme", "usr_1"), WhenBusy: WhenBusyAuto})
	if err != nil {
		t.Fatal(err)
	}
	// A list makes no capability claims, so its pools take calls.
	if target, err := l.static.place("acme", "usr_1"); err != nil || target != "http://b:9800/agent" {
		t.Fatalf("place = %q, %v", target, err)
	}
}
