// Package mcpserver is the server side of MCP over Streamable HTTP for every t10
// server written in Go: one POST per message, no session and no stream, for clients
// of the current version (2026-07-28) and of the four before it, at one address.
//
// It wraps the official Go SDK, which knows the versions and their rules, and adds
// t10's own: a caller with no token gets an HTTP answer, a browser is refused, and
// every refusal is a JSON-RPC error. No type of the SDK shows here, so nothing else
// in t10 imports it. The rules, for a server in any language, are in the
// workspace's contracts/mcp.
package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tactenai/t10-modkit/httpjson"
)

// DefaultMaxBody is the largest body a server reads when Options.MaxBody is 0.
const DefaultMaxBody = 64 << 10

// Options says what a server offers.
type Options struct {
	// Name, Title and Version are how it introduces itself. Title may be empty.
	Name, Title, Version string
	// Instructions tell a client's model how to use the server. May be empty.
	Instructions string
	// Public says what the server lists is the same for everyone and needs no
	// token, so anyone may cache it. Leave it false when unsure.
	Public bool
	// MaxBody is the largest request body, DefaultMaxBody when 0.
	MaxBody int64
	// Admit, if set, decides whether to serve a request, before anything about
	// what it asks for is said. To refuse, it writes the HTTP answer and returns
	// false; a proxy that answers the request itself does the same. The context
	// it returns reaches Tools, Call and the resources.
	Admit func(w http.ResponseWriter, r *http.Request, m *Message) (context.Context, bool)
	// Tools lists the tools, each as MCP lists it: name, description,
	// inputSchema, annotations and _meta. Clients get them in this order. A
	// schema may not mark parameters with x-mcp-header: this server doesn't
	// check those headers.
	Tools func(ctx context.Context) ([]map[string]any, error)
	// Call runs a tool and answers its result, as MCP writes one. An *Error
	// answers a JSON-RPC error; UnknownTool is the one for a tool it doesn't have.
	Call func(ctx context.Context, name string, args json.RawMessage) (any, error)
	// Resources lists the resources as MCP lists them, and Read reads one. Set
	// both or neither. UnknownResource is Read's error for one it doesn't have.
	Resources func(ctx context.Context) ([]map[string]any, error)
	Read      func(ctx context.Context, uri string) (any, error)
}

// UnknownTool and UnknownResource are the errors for a name the server doesn't have.
var (
	UnknownTool     = &Error{Code: CodeInvalidParams, Message: "unknown tool"}
	UnknownResource = &Error{Code: CodeInvalidParams, Message: "unknown resource"}
)

// Server answers MCP. It's an http.Handler for the one path it's mounted at.
type Server struct {
	opts Options
	sdk  http.Handler
}

// New makes a server. It panics on options no server can run with.
func New(o Options) *Server {
	if o.Name == "" || o.Tools == nil || o.Call == nil || (o.Resources == nil) != (o.Read == nil) {
		panic("mcpserver: Name, Tools and Call are required, and Resources and Read go together")
	}
	if o.MaxBody == 0 {
		o.MaxBody = DefaultMaxBody
	}
	s := &Server{opts: o}
	capabilities := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
	if o.Resources != nil {
		capabilities.Resources = &mcp.ResourceCapabilities{}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: o.Name, Title: o.Title, Version: o.Version}, &mcp.ServerOptions{
		Instructions: o.Instructions,
		Capabilities: capabilities,
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.CacheScope = s.scope() },
	})
	server.AddReceivingMiddleware(s.middleware)
	s.sdk = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: o.MaxBody,
		// Port-forwards and dev proxies reach t10 on 127.0.0.1 under other names.
		// Refusing every Origin guards against DNS rebinding instead.
		DisableLocalhostProtection: true,
	})
	return s
}

func (s *Server) scope() string {
	if s.opts.Public {
		return "public"
	}
	return "private"
}

// serves reports whether the server has a method, for a client of either kind.
func (s *Server) serves(method string, current bool) bool {
	switch method {
	case "initialize", "ping":
		return !current
	case "server/discover":
		return current
	case "tools/list", "tools/call":
		return true
	case "resources/list", "resources/read", "resources/templates/list":
		return s.opts.Resources != nil
	}
	return false
}

// request is what ServeHTTP found out, for the middleware.
type request struct {
	ctx     context.Context
	message *Message
	current bool
}

type requestKey struct{}

// ServeHTTP answers one message.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		httpjson.Error(w, http.StatusMethodNotAllowed, "method_not_allowed", "MCP here is one POST per message")
		return
	}
	if r.Header.Get("Origin") != "" {
		httpjson.Error(w, http.StatusForbidden, "forbidden", "this route doesn't serve browsers")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opts.MaxBody))
	if err != nil {
		WriteError(w, http.StatusBadRequest, nil, &Error{Code: CodeParse, Message: fmt.Sprintf("the body couldn't be read, or is over %d bytes", s.opts.MaxBody)})
		return
	}
	m, refused := Parse(body)
	if m == nil {
		WriteError(w, http.StatusBadRequest, nil, refused)
		return
	}
	if m.Notification() {
		// Nothing here waits for one: a call is too short to be worth cancelling.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	isCurrent := m.IsCurrent(r.Header)
	if refused != nil {
		status := http.StatusOK
		if isCurrent {
			status = http.StatusBadRequest
		}
		WriteError(w, status, m.ID, refused)
		return
	}
	if refused := m.CheckHeaders(r.Header); refused != nil {
		WriteError(w, http.StatusBadRequest, m.ID, refused)
		return
	}
	ctx := r.Context()
	if s.opts.Admit != nil {
		var ok bool
		if ctx, ok = s.opts.Admit(w, r, m); !ok {
			return
		}
	}
	if !s.serves(m.Method, isCurrent) {
		WriteUnknownMethod(w, m, isCurrent)
		return
	}
	// The SDK refuses a request that doesn't say it takes both kinds of answer.
	// Older clients of t10 don't always, and only ever get JSON.
	next := r.Clone(context.WithValue(r.Context(), requestKey{}, &request{ctx: ctx, message: m, current: isCurrent}))
	next.Header.Set("Content-Type", "application/json")
	next.Header.Set("Accept", "application/json, text/event-stream")
	next.Body, next.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	s.sdk.ServeHTTP(&noStore{ResponseWriter: w}, next)
}

// noStore keeps an answer that may hold a tenant's data out of HTTP caches, over
// the header the SDK sets.
type noStore struct {
	http.ResponseWriter
	wrote bool
}

func (w *noStore) WriteHeader(status int) {
	if !w.wrote {
		w.wrote = true
		w.Header().Set("Cache-Control", "no-store")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *noStore) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *noStore) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// middleware answers lists, calls and reads with the server's own values, as it
// gave them; the SDK answers the rest.
func (s *Server) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (_ mcp.Result, err error) {
		q, _ := ctx.Value(requestKey{}).(*request)
		if q == nil {
			return nil, wire(&Error{Code: CodeInternal, Message: "something went wrong"})
		}
		// The SDK runs this outside the HTTP server's own recover.
		defer func() {
			if p := recover(); p != nil {
				slog.ErrorContext(q.ctx, "MCP request panicked", "method", method, "name", q.message.Name, "panic", p, "stack", string(debug.Stack()))
				err = wire(&Error{Code: CodeInternal, Message: "something went wrong"})
			}
		}()
		var out any
		listed := false
		switch method {
		case "tools/list":
			listed = true
			var tools []map[string]any
			tools, err = s.opts.Tools(q.ctx)
			out = map[string]any{"tools": orEmpty(tools)}
		case "tools/call":
			if q.message.Name == "" {
				err = &Error{Code: CodeInvalidParams, Message: "params need a tool name"}
				break
			}
			out, err = s.opts.Call(q.ctx, q.message.Name, q.message.Arguments)
		case "resources/list":
			listed = true
			var resources []map[string]any
			resources, err = s.opts.Resources(q.ctx)
			out = map[string]any{"resources": orEmpty(resources)}
		case "resources/templates/list":
			listed = true
			out = map[string]any{"resourceTemplates": []any{}}
		case "resources/read":
			listed = true
			if q.message.Name == "" {
				err = &Error{Code: CodeInvalidParams, Message: "params need a uri"}
				break
			}
			out, err = s.opts.Read(q.ctx, q.message.Name)
		default:
			return next(ctx, method, req)
		}
		if err != nil {
			return nil, wire(err)
		}
		return s.result(q, out, listed)
	}
}

func orEmpty(v []map[string]any) []map[string]any {
	if v == nil {
		return []map[string]any{}
	}
	return v
}

// result is the server's own value, with what Current adds to it.
func (s *Server) result(q *request, out any, cacheable bool) (mcp.Result, error) {
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, wire(err)
	}
	r := &rawResult{}
	if json.Unmarshal(raw, &r.fields) != nil || r.fields == nil {
		return nil, wire(errors.New("a result must be an object"))
	}
	if !q.current {
		return r, nil
	}
	if r.fields["resultType"] == nil {
		r.fields["resultType"] = json.RawMessage(`"complete"`)
	}
	if cacheable {
		r.fields["ttlMs"] = json.RawMessage("0")
		r.fields["cacheScope"] = json.RawMessage(`"` + s.scope() + `"`)
	}
	return r, nil
}

// rawResult is a result the SDK sends as it is.
type rawResult struct {
	mcp.ResultBase
	fields map[string]json.RawMessage
}

func (r *rawResult) MarshalJSON() ([]byte, error) {
	if len(r.Meta) == 0 {
		return json.Marshal(r.fields)
	}
	meta := map[string]json.RawMessage{}
	for k, v := range r.Meta {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		meta[k] = raw
	}
	// What the server said itself wins over what the SDK added.
	if own := r.fields["_meta"]; len(own) > 0 && json.Unmarshal(own, &meta) != nil {
		return nil, errors.New("a result's _meta must be an object")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{"_meta": raw}
	for k, v := range r.fields {
		if k != "_meta" {
			out[k] = v
		}
	}
	return json.Marshal(out)
}

// wire is an error as the SDK sends it. Only an *Error's own words reach the client.
func wire(err error) error {
	var e *Error
	if !errors.As(err, &e) {
		slog.Error("MCP request failed", "error", err)
		e = &Error{Code: CodeInternal, Message: "something went wrong"}
	}
	out := &jsonrpc.Error{Code: int64(e.Code), Message: e.Message}
	if e.Data != nil {
		out.Data, _ = json.Marshal(e.Data)
	}
	return out
}

// WriteUnknownMethod answers a method the server doesn't have: 404 to a client of
// Current, as the protocol says, and 200 to an older one, as t10 always has.
func WriteUnknownMethod(w http.ResponseWriter, m *Message, current bool) {
	status := http.StatusOK
	if current {
		status = http.StatusNotFound
	}
	WriteError(w, status, m.ID, &Error{Code: CodeMethodNotFound, Message: "unknown method"})
}

// WriteError answers a JSON-RPC error. A nil id is null, for a message with none to read.
func WriteError(w http.ResponseWriter, status int, id json.RawMessage, e *Error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
}

// ServeStdio answers the same messages over stdio, one per line, for a
// command-line tool with no server. A message over stdio has no headers, so none
// are checked, and Admit isn't asked: whoever runs the command is the caller.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	local := *s
	local.opts.Admit = nil
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64<<10), int(s.opts.MaxBody)+1)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://stdio/", bytes.NewReader(line))
		if err != nil {
			return err
		}
		if m, _ := Parse(line); m != nil && m.Version != "" {
			r.Header.Set(HeaderVersion, m.Version)
			r.Header.Set(HeaderMethod, m.Method)
			r.Header.Set(HeaderName, EncodeHeader(m.Name))
		}
		w := &buffer{header: http.Header{}}
		local.ServeHTTP(w, r)
		if answer := bytes.TrimSpace(w.body.Bytes()); len(answer) > 0 {
			if _, err := out.Write(append(answer, '\n')); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

// buffer is an answer kept in memory.
type buffer struct {
	header http.Header
	body   bytes.Buffer
}

func (b *buffer) Header() http.Header         { return b.header }
func (b *buffer) WriteHeader(int)             {}
func (b *buffer) Write(p []byte) (int, error) { return b.body.Write(p) }
