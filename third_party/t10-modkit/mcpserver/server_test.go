package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

type who struct{}

// testServer lists zebra before ant, to show the order is kept, and calls need a token.
func testServer(change func(*Options)) *Server {
	o := Options{
		Name: "t10-test", Version: "7", Instructions: "Be kind.",
		Tools: func(context.Context) ([]map[string]any, error) {
			schema := map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer", "maximum": json.Number("9007199254740993")}}}
			return []map[string]any{
				{"name": "zebra", "description": "Z", "inputSchema": schema, "annotations": map[string]any{"readOnlyHint": true}, "_meta": map[string]any{"t10/ontology": map[string]any{"module": "z"}}},
				{"name": "查询", "description": "Q", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"readOnlyHint": false}},
			}, nil
		},
		Admit: func(w http.ResponseWriter, r *http.Request, m *Message) (context.Context, bool) {
			if m.Method == "tools/call" && r.Header.Get("Authorization") != "Bearer good" {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return nil, false
			}
			return context.WithValue(r.Context(), who{}, "ada"), true
		},
		Call: func(ctx context.Context, name string, args json.RawMessage) (any, error) {
			switch name {
			case "zebra", "查询":
				return map[string]any{"content": []any{map[string]any{"type": "text", "text": name + " " + string(args) + " for " + ctx.Value(who{}).(string)}},
					"structuredContent": map[string]any{"big": json.Number("9007199254740993")}}, nil
			case "panics":
				panic("boom")
			case "fails":
				return nil, errors.New("secret detail")
			case "waits":
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, UnknownTool
		},
	}
	if change != nil {
		change(&o)
	}
	return New(o)
}

type reply struct {
	status int
	header http.Header
	text   string
	Result map[string]json.RawMessage
	Error  *struct {
		Code    int
		Message string
		Data    struct{ Supported []string }
	}
}

func send(t *testing.T, s http.Handler, body string, header ...string) reply {
	t.Helper()
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer good")
	for i := 0; i+1 < len(header); i += 2 {
		if header[i+1] == "" {
			r.Header.Del(header[i])
			continue
		}
		r.Header.Add(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	out := reply{status: w.Code, header: w.Header(), text: strings.TrimSpace(w.Body.String())}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Header().Get("Mcp-Session-Id") != "" {
		t.Errorf("a session header on %s", body)
	}
	return out
}

func (r reply) want(t *testing.T, name string, status, code int) {
	t.Helper()
	got := 0
	if r.Error != nil {
		got = r.Error.Code
	}
	if r.status != status || got != code {
		t.Errorf("%s: %d with %d, want %d with %d: %s", name, r.status, got, status, code, r.text)
	}
}

func oldBody(method, params string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params + `}`
}

const metaFor = `"_meta":{"io.modelcontextprotocol/protocolVersion":"%V","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`

func newBody(version, method, params string) string {
	meta := strings.Replace(metaFor, "%V", version, 1)
	if params != "" {
		meta = params + "," + meta
	}
	return oldBody(method, "{"+meta+"}")
}

func sendNew(t *testing.T, s http.Handler, method, params, name string, header ...string) reply {
	t.Helper()
	h := []string{HeaderVersion, Current, HeaderMethod, method}
	if name != "" {
		h = append(h, HeaderName, name)
	}
	return send(t, s, newBody(Current, method, params), append(h, header...)...)
}

func TestVersions(t *testing.T) {
	s := testServer(nil)
	for asked, want := range map[string]string{"2025-06-18": "2025-06-18", "2024-11-05": "2024-11-05", "2025-11-25": "2025-11-25", "2025-03-26": "2025-03-26",
		"2030-01-01": "2025-11-25", Current: "2025-11-25"} {
		out := send(t, s, oldBody("initialize", `{"protocolVersion":"`+asked+`","capabilities":{},"clientInfo":{"name":"c","version":"1"}}`))
		if got := string(out.Result["protocolVersion"]); got != `"`+want+`"` {
			t.Errorf("initialize %s: %s", asked, out.text)
		}
	}
	out := send(t, s, newBody("2030-01-01", "tools/list", ""), HeaderVersion, "2030-01-01", HeaderMethod, "tools/list")
	out.want(t, "a version from the future", 400, CodeUnsupportedVersion)
	if out.Error == nil || !reflect.DeepEqual(out.Error.Data.Supported, Versions) {
		t.Errorf("supported: %s", out.text)
	}
	send(t, s, oldBody("tools/list", "{}"), HeaderVersion, "2020-01-01").want(t, "an old version t10 doesn't speak", 400, CodeUnsupportedVersion)

	found := sendNew(t, s, "server/discover", "", "")
	var versions []string
	var caps map[string]any
	_ = json.Unmarshal(found.Result["supportedVersions"], &versions)
	_ = json.Unmarshal(found.Result["capabilities"], &caps)
	if !reflect.DeepEqual(versions, Versions) || caps["tools"] == nil || len(caps) != 1 || string(found.Result["cacheScope"]) != `"private"` || !strings.Contains(found.text, "Be kind.") {
		t.Errorf("discover: %s", found.text)
	}
}

func TestSameListInEveryVersion(t *testing.T) {
	s := testServer(nil)
	old, cur := send(t, s, oldBody("tools/list", "{}")), sendNew(t, s, "tools/list", "", "")
	if len(old.Result["tools"]) == 0 || string(old.Result["tools"]) != string(cur.Result["tools"]) {
		t.Errorf("old %s\nnew %s", old.text, cur.text)
	}
	if !strings.HasPrefix(string(old.Result["tools"]), `[{"_meta":{"t10/ontology":{"module":"z"}},"annotations":{"readOnlyHint":true}`) || !strings.Contains(old.text, "9007199254740993") {
		t.Errorf("the list changed on its way: %s", old.text)
	}
	if string(cur.Result["resultType"]) != `"complete"` || string(cur.Result["cacheScope"]) != `"private"` || string(cur.Result["ttlMs"]) != "0" {
		t.Errorf("new list: %s", cur.text)
	}
	if old.Result["resultType"] != nil || old.Result["cacheScope"] != nil {
		t.Errorf("old list says more than before: %s", old.text)
	}
	public := testServer(func(o *Options) { o.Public = true })
	for _, method := range []string{"tools/list", "server/discover"} {
		if out := sendNew(t, public, method, "", ""); string(out.Result["cacheScope"]) != `"public"` {
			t.Errorf("public %s: %s", method, out.text)
		}
	}
}

func TestHeaders(t *testing.T) {
	s := testServer(nil)
	call := `"name":"zebra","arguments":{"n":9007199254740993}`
	ok := sendNew(t, s, "tools/call", call, "zebra")
	ok.want(t, "a call", 200, 0)
	if !strings.Contains(ok.text, `9007199254740993} for ada`) || !strings.Contains(ok.text, `"big":9007199254740993`) {
		t.Errorf("call: %s", ok.text)
	}
	sendNew(t, s, "tools/call", `"name":"查询"`, EncodeHeader("查询")).want(t, "a Base64 name", 200, 0)
	body := newBody(Current, "tools/call", call)
	for name, h := range map[string][]string{
		"another tool":    {HeaderVersion, Current, HeaderMethod, "tools/call", HeaderName, "ant"},
		"no name":         {HeaderVersion, Current, HeaderMethod, "tools/call"},
		"two names":       {HeaderVersion, Current, HeaderMethod, "tools/call", HeaderName, "zebra", HeaderName, "ant"},
		"broken Base64":   {HeaderVersion, Current, HeaderMethod, "tools/call", HeaderName, "=?base64?!!?="},
		"another method":  {HeaderVersion, Current, HeaderMethod, "tools/list", HeaderName, "zebra"},
		"no method":       {HeaderVersion, Current, HeaderName, "zebra"},
		"no version":      {HeaderMethod, "tools/call", HeaderName, "zebra"},
		"an old version":  {HeaderVersion, "2025-11-25", HeaderMethod, "tools/call", HeaderName, "zebra"},
		"no headers":      {},
		"another version": {HeaderVersion, Current, HeaderVersion, Current, HeaderMethod, "tools/call", HeaderName, "zebra"},
	} {
		send(t, s, body, h...).want(t, name, 400, CodeHeaderMismatch)
	}
	send(t, s, oldBody("tools/list", "{}"), HeaderVersion, Current, HeaderMethod, "tools/list").want(t, "a header with no _meta", 400, CodeInvalidParams)
	send(t, s, oldBody("tools/call", "{"+call+"}")).want(t, "an old call", 200, 0)
}

func TestRefusals(t *testing.T) {
	s := testServer(nil)
	for name, body := range map[string]string{"old": oldBody("tools/call", `{"name":"nothing"}`), "new": newBody(Current, "tools/call", `"name":"nothing"`)} {
		h := []string{"Authorization", ""}
		if name == "new" {
			h = append(h, HeaderVersion, Current, HeaderMethod, "tools/call", HeaderName, "nothing")
		}
		out := send(t, s, body, h...)
		if out.status != 401 || out.header.Get("WWW-Authenticate") == "" || strings.Contains(out.text, "unknown") {
			t.Errorf("%s with no token: %d %s", name, out.status, out.text)
		}
	}
	send(t, s, oldBody("tools/call", `{"name":"nothing"}`)).want(t, "an unknown tool", 200, CodeInvalidParams)
	send(t, s, oldBody("tools/call", `{}`)).want(t, "no tool name", 200, CodeInvalidParams)
	for _, tool := range []string{"panics", "fails"} {
		out := send(t, s, oldBody("tools/call", `{"name":"`+tool+`"}`))
		out.want(t, tool, 200, CodeInternal)
		if strings.Contains(out.text, "secret") || strings.Contains(out.text, "boom") {
			t.Errorf("%s says too much: %s", tool, out.text)
		}
	}
}

func TestTransport(t *testing.T) {
	s := testServer(nil)
	send(t, s, "{").want(t, "not JSON", 400, CodeParse)
	send(t, s, `{"jsonrpc":"2.0","id":1,"method":"ping"} {}`).want(t, "two messages", 400, CodeParse)
	send(t, s, "["+oldBody("tools/list", "{}")+"]").want(t, "a batch", 400, CodeInvalidRequest)
	send(t, s, `{"id":1,"method":"ping"}`).want(t, "no jsonrpc", 400, CodeInvalidRequest)
	send(t, s, oldBody("tools/list", `{"x":"`+strings.Repeat("x", DefaultMaxBody)+`"}`)).want(t, "too large", 400, CodeParse)
	send(t, s, oldBody("ping", "{}")).want(t, "ping", 200, 0)
	for _, method := range []string{"nope", "prompts/list", "server/discover", "resources/list", "logging/setLevel"} {
		send(t, s, oldBody(method, "{}")).want(t, "old "+method, 200, CodeMethodNotFound)
	}
	for _, method := range []string{"nope", "ping", "initialize", "skills/list", "subscriptions/listen", "resources/list"} {
		sendNew(t, s, method, "", "").want(t, "new "+method, 404, CodeMethodNotFound)
	}
	if out := send(t, s, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); out.status != 202 || out.text != "" {
		t.Errorf("notification: %d %s", out.status, out.text)
	}
	if out := send(t, s, oldBody("ping", "{}"), "Origin", "https://example.com"); out.status != 403 {
		t.Errorf("a browser: %d", out.status)
	}
	for _, method := range []string{"GET", "DELETE", "PUT"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(method, "/mcp", nil))
		if w.Code != 405 || w.Header().Get("Allow") != "POST" {
			t.Errorf("%s: %d", method, w.Code)
		}
	}
	for _, accept := range []string{"application/json", ""} {
		out := send(t, s, oldBody("tools/list", "{}"), "Accept", accept)
		if out.status != 200 || !strings.HasPrefix(out.header.Get("Content-Type"), "application/json") || out.header.Get("Cache-Control") != "no-store" {
			t.Errorf("Accept %q: %d %v", accept, out.status, out.header)
		}
	}
}

// Two readers that pick a different one of these would check one tool and run another.
func TestAmbiguousBodies(t *testing.T) {
	s := testServer(nil)
	for _, params := range []string{`{"name":"zebra","Name":"ant"}`, `{"Name":"ant","name":"zebra"}`, `{"name":"zebra","name":"ant"}`, `{"name":"zebra","_meta":{"a":1,"A":2}}`} {
		send(t, s, oldBody("tools/call", params)).want(t, params, 200, CodeInvalidParams)
	}
	send(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list","Method":"tools/call"}`).want(t, "two methods", 400, CodeInvalidRequest)
	send(t, s, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\",\"params\":{},\"param\u017f\":{}}").want(t, "a folded key", 400, CodeInvalidRequest)
	// A reader that ignores case would take these, and the kit's would call them missing.
	for _, params := range []string{`{"NAME":"zebra"}`, `{"name":"zebra","Arguments":{"a":1}}`, `{"name":"zebra","_Meta":{}}`} {
		send(t, s, oldBody("tools/call", params)).want(t, params, 200, CodeInvalidParams)
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","Params":{"name":"zebra"}}`,
		`{"jsonrpc":"2.0","ID":1,"method":"tools/call","params":{"name":"zebra"}}`,
		`{"jsonrpc":"2.0","id":1,"Method":"tools/call","params":{"name":"zebra"}}`,
	} {
		if _, refused := Parse([]byte(body)); refused == nil || refused.Code != CodeInvalidRequest {
			t.Errorf("%s: %v", body, refused)
		}
	}
}

func TestResources(t *testing.T) {
	s := testServer(func(o *Options) {
		o.Public = true
		o.Resources = func(context.Context) ([]map[string]any, error) {
			return []map[string]any{{"uri": "t10://x/a", "name": "a"}}, nil
		}
		o.Read = func(_ context.Context, uri string) (any, error) {
			if uri != "t10://x/a" {
				return nil, UnknownResource
			}
			return map[string]any{"contents": []any{map[string]any{"uri": uri, "text": "A"}}}, nil
		}
	})
	if out := sendNew(t, s, "resources/list", "", ""); string(out.Result["resources"]) != `[{"name":"a","uri":"t10://x/a"}]` || string(out.Result["cacheScope"]) != `"public"` {
		t.Errorf("list: %s", out.text)
	}
	sendNew(t, s, "resources/read", `"uri":"t10://x/a"`, "t10://x/a").want(t, "read", 200, 0)
	sendNew(t, s, "resources/read", `"uri":"t10://x/a"`, "t10://x/b").want(t, "another uri", 400, CodeHeaderMismatch)
	send(t, s, oldBody("resources/read", `{"uri":"t10://x/b"}`)).want(t, "unknown", 200, CodeInvalidParams)
	send(t, s, oldBody("resources/templates/list", `{}`)).want(t, "templates", 200, 0)
}

// A caller that leaves ends the call, in both versions.
func TestCallerLeaves(t *testing.T) {
	s := testServer(nil)
	for _, body := range []string{oldBody("tools/call", `{"name":"waits"}`), newBody(Current, "tools/call", `"name":"waits"`)} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer good")
		if strings.Contains(body, Current) {
			for k, v := range map[string]string{HeaderVersion: Current, HeaderMethod: "tools/call", HeaderName: "waits"} {
				r.Header.Set(k, v)
			}
		}
		done := make(chan struct{})
		go func() { s.ServeHTTP(httptest.NewRecorder(), r); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the call outlived its caller")
		}
		cancel()
	}
}

func TestStdio(t *testing.T) {
	var out strings.Builder
	in := oldBody("ping", "{}") + "\n\n" + `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + newBody(Current, "tools/list", "") + "\nnope\n"
	if err := testServer(nil).ServeStdio(t.Context(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "zebra") || !strings.Contains(lines[2], "-32700") {
		t.Errorf("stdio:\n%s", out.String())
	}
}

func TestHeaderForm(t *testing.T) {
	for _, name := range []string{"work_get", "查询", " padded", "=?base64?x?=", "line\nbreak", ""} {
		if got, ok := DecodeHeader(EncodeHeader(name)); !ok || got != name {
			t.Errorf("%q came back as %q", name, got)
		}
	}
	if EncodeHeader("work_get") != "work_get" || EncodeHeader("查询") != "=?base64?5p+l6K+i?=" {
		t.Error("not the protocol's form")
	}
}

// Nothing else in t10 should have to import the SDK.
func TestNoSDKTypeIsExported(t *testing.T) {
	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.PackageExports(pkgs["mcpserver"])
	ast.Inspect(pkgs["mcpserver"], func(n ast.Node) bool {
		if _, ok := n.(*ast.BlockStmt); ok {
			return false
		}
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && (x.Name == "mcp" || x.Name == "jsonrpc") {
				t.Errorf("%s.%s is exported", x.Name, sel.Sel.Name)
			}
		}
		return true
	})
}
