package docsmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/tactenai/t10-modkit/mcpserver"
)

// Route is where every image serves its docs.
const Route = "/docs/mcp"

// Options says what to serve.
type Options struct {
	// Component is the image's name, such as t10-collab.
	Component string
	// Summary is one sentence on what it offers someone building on t10.
	Summary string
	// Version is the commit the image was built from. Empty reads as "unknown".
	Version string
	// Docs is the repo's docs/ folder. Its openapi.yaml, if there is one, backs docs_api.
	Docs fs.FS
	// AgentTools, if set, backs docs_agent_tools: the tools the component serves agents.
	AgentTools func() []Tool
}

// Tool is one agent tool, as docs_agent_tools lists it.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Action      string         `json:"action,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Handler answers MCP over Streamable HTTP at Route.
type Handler struct {
	opts Options
	docs map[string]*Doc
	ids  []string
	spec *spec
	mcp  *mcpserver.Server
}

// New reads the docs once. A doc with broken front matter is an error, so a
// test that calls New keeps the image's docs servable.
func New(o Options) (*Handler, error) {
	if o.Component == "" || o.Docs == nil {
		return nil, errors.New("docsmcp: Component and Docs are required")
	}
	if o.Version == "" {
		o.Version = "unknown"
	}
	docs, err := load(o.Docs)
	if err != nil {
		return nil, err
	}
	h := &Handler{opts: o, docs: docs}
	for id := range docs {
		h.ids = append(h.ids, id)
	}
	sort.Slice(h.ids, func(i, j int) bool {
		return order(docs[h.ids[i]]) < order(docs[h.ids[j]]) || order(docs[h.ids[i]]) == order(docs[h.ids[j]]) && h.ids[i] < h.ids[j]
	})
	if raw, err := fs.ReadFile(o.Docs, "openapi.yaml"); err == nil {
		if h.spec, err = loadSpec(raw); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	h.mcp = mcpserver.New(mcpserver.Options{
		Name: o.Component, Title: o.Component + " docs", Version: o.Version,
		Instructions: fmt.Sprintf("The docs of %s for people building on t10. Start with docs_overview, then docs_search or docs_read.", o.Component),
		// The docs are public and the same for everyone.
		Public: true,
		Tools:  func(context.Context) ([]map[string]any, error) { return h.tools(), nil },
		Call: func(_ context.Context, name string, args json.RawMessage) (any, error) {
			return outcome(h.call(name, args))
		},
		Resources: func(context.Context) ([]map[string]any, error) { return h.resources(), nil },
		Read:      func(_ context.Context, uri string) (any, error) { return outcome(h.read(uri)) },
	})
	return h, nil
}

// outcome is a result or a JSON-RPC error as mcpserver takes them.
func outcome(result any, code int, message string) (any, error) {
	if code != 0 {
		return nil, &mcpserver.Error{Code: code, Message: message}
	}
	return result, nil
}

// order puts guides first, then references, then designs.
func order(d *Doc) int {
	return map[string]int{"guide": 0, "reference": 1, "design": 2}[d.Kind]
}

// Docs lists what's served, in overview order.
func (h *Handler) Docs() []Doc {
	out := make([]Doc, len(h.ids))
	for i, id := range h.ids {
		out[i] = *h.docs[id]
	}
	return out
}

const (
	methodNotFound = mcpserver.CodeMethodNotFound
	invalidParams  = mcpserver.CodeInvalidParams
)

// ServeHTTP answers MCP as every t10 server does (mcpserver). It needs no token
// and ignores one.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mcp.ServeHTTP(w, r) }

func object(required []string, properties map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

func str(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

var readOnly = map[string]any{"readOnlyHint": true, "openWorldHint": false}

func (h *Handler) tools() []map[string]any {
	c := h.opts.Component
	tools := []map[string]any{
		{"name": "docs_overview", "description": "What " + c + " offers someone building on t10, its version, and every doc it serves with a one-line summary. Start here.",
			"inputSchema": object([]string{}, map[string]any{})},
		{"name": "docs_search", "description": "Search " + c + "'s docs. Answers matching sections, best first, each with the id and section to pass to docs_read.",
			"inputSchema": object([]string{"query"}, map[string]any{
				"query": str("Words to look for. Every word must appear in a doc for it to match."),
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": "At most this many results. Default 10."},
			})},
		{"name": "docs_read", "description": "Read one of " + c + "'s docs, whole or one section of it.",
			"inputSchema": object([]string{"id"}, map[string]any{
				"id":      str("The doc's id, as docs_overview or docs_search gives it, such as \"api\"."),
				"section": str("Optional. A heading, or its anchor such as \"work-items\". The section comes with its subsections."),
			})},
	}
	if h.spec != nil {
		tools = append(tools, map[string]any{"name": "docs_api", "description": "The HTTP routes " + c + " serves, from its OpenAPI spec. With no operation, every route; with one, its parameters, body and responses, with schemas resolved.",
			"inputSchema": object([]string{}, map[string]any{
				"operation": str("Optional. An operationId, or a method and path such as \"GET /v1/work-items\"."),
			})})
	}
	if h.opts.AgentTools != nil {
		tools = append(tools, map[string]any{"name": "docs_agent_tools", "description": "The MCP tools " + c + " serves agents running in t10: names, descriptions, inputs and the action each needs on a delegated token.",
			"inputSchema": object([]string{}, map[string]any{})})
	}
	for _, t := range tools {
		t["annotations"] = readOnly
	}
	return tools
}

func (h *Handler) call(name string, raw json.RawMessage) (any, int, string) {
	var args map[string]any
	if len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &args) != nil {
		return nil, invalidParams, "arguments must be an object"
	}
	text := func(k string) (string, error) {
		v, ok := args[k]
		if !ok || v == nil {
			return "", nil
		}
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("%s must be a string", k)
		}
		return s, nil
	}
	switch name {
	case "docs_overview":
		return h.overview(), 0, ""
	case "docs_search":
		q, err := text("query")
		if err != nil {
			return failure(err.Error()), 0, ""
		}
		limit := 10
		if v, ok := args["limit"].(float64); ok {
			limit = min(max(int(v), 1), 50)
		}
		if len(terms(q)) == 0 {
			return failure("query needs at least one word"), 0, ""
		}
		hits := search(h.docs, q, limit)
		if hits == nil {
			hits = []Hit{}
		}
		var b strings.Builder
		if len(hits) == 0 {
			b.WriteString("No section matches. Try fewer or other words, or docs_overview for the list of docs.")
		}
		for _, hit := range hits {
			fmt.Fprintf(&b, "- %s, section %q: %s\n  %s\n", hit.ID, hit.Section, hit.Title, hit.Snippet)
		}
		return result(b.String(), map[string]any{"results": hits}), 0, ""
	case "docs_read":
		id, err := text("id")
		if err != nil {
			return failure(err.Error()), 0, ""
		}
		sec, err := text("section")
		if err != nil {
			return failure(err.Error()), 0, ""
		}
		d, ok := h.docs[strings.TrimSuffix(strings.TrimPrefix(id, "/"), ".md")]
		if !ok {
			return failure(fmt.Sprintf("no doc %q. docs_overview lists them.", id)), 0, ""
		}
		meta := map[string]any{"id": d.ID, "title": d.Title, "kind": d.Kind, "status": d.Status, "summary": d.Summary, "sections": d.headings()}
		body := d.body
		if sec != "" {
			s, ok := d.find(sec)
			if !ok {
				return failure(fmt.Sprintf("%s has no section %q. Its sections: %s", d.ID, sec, strings.Join(d.headings(), "; "))), 0, ""
			}
			body = d.body[s.start:s.end]
			meta["section"] = s.slug
		}
		return result(fmt.Sprintf("<!-- %s/%s · %s · %s -->\n\n%s", h.opts.Component, d.ID, d.Kind, d.Status, body), meta), 0, ""
	case "docs_api":
		if h.spec == nil {
			return nil, invalidParams, "unknown tool"
		}
		op, err := text("operation")
		if err != nil {
			return failure(err.Error()), 0, ""
		}
		if op == "" {
			var b strings.Builder
			for _, o := range h.spec.ops {
				fmt.Fprintf(&b, "%s %s  %s  %s\n", o.Method, o.Path, o.OperationID, o.Summary)
			}
			return result(b.String(), map[string]any{"operations": h.spec.ops}), 0, ""
		}
		found, ok := h.spec.operation(op)
		if !ok {
			return failure(fmt.Sprintf("no operation %q. Call docs_api with no operation for the list.", op)), 0, ""
		}
		raw, _ := json.MarshalIndent(found, "", "  ")
		return result(string(raw), found), 0, ""
	case "docs_agent_tools":
		if h.opts.AgentTools == nil {
			return nil, invalidParams, "unknown tool"
		}
		tools := h.opts.AgentTools()
		raw, _ := json.MarshalIndent(tools, "", "  ")
		return result(string(raw), map[string]any{"tools": tools}), 0, ""
	default:
		return nil, invalidParams, "unknown tool"
	}
}

func (h *Handler) overview() map[string]any {
	docs := h.Docs()
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s\n\nVersion %s. Read a doc with docs_read and its id.\n", h.opts.Component, h.opts.Summary, h.opts.Version)
	heads := map[string]string{"guide": "Guides", "reference": "Reference", "design": "Design"}
	last := ""
	for _, d := range docs {
		if d.Kind != last {
			fmt.Fprintf(&b, "\n## %s\n\n", heads[d.Kind])
			last = d.Kind
		}
		note := ""
		if d.Status == "proposed" {
			note = " (proposed, not built)"
		}
		fmt.Fprintf(&b, "- %s: %s%s. %s\n", d.ID, d.Title, note, d.Summary)
	}
	ops := 0
	if h.spec != nil {
		ops = len(h.spec.ops)
		fmt.Fprintf(&b, "\ndocs_api lists the %d HTTP routes in its OpenAPI spec.\n", ops)
	}
	if h.opts.AgentTools != nil {
		fmt.Fprintf(&b, "docs_agent_tools lists the tools it serves agents.\n")
	}
	return result(b.String(), map[string]any{
		"component": h.opts.Component, "summary": h.opts.Summary, "version": h.opts.Version,
		"docs": docs, "api_operations": ops, "agent_tools": h.opts.AgentTools != nil,
	})
}

func (h *Handler) uri(id string) string { return "t10://" + h.opts.Component + "/" + id }

func (h *Handler) resources() []map[string]any {
	out := []map[string]any{}
	for _, id := range h.ids {
		d := h.docs[id]
		out = append(out, map[string]any{"uri": h.uri(id), "name": id, "title": d.Title, "description": d.Summary, "mimeType": "text/markdown"})
	}
	return out
}

func (h *Handler) read(uri string) (any, int, string) {
	id, ok := strings.CutPrefix(uri, "t10://"+h.opts.Component+"/")
	d, found := h.docs[id]
	if !ok || !found {
		return nil, invalidParams, "unknown resource"
	}
	return map[string]any{"contents": []map[string]any{{"uri": uri, "mimeType": "text/markdown", "text": d.body}}}, 0, ""
}

func result(text string, structured map[string]any) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "structuredContent": structured}
}

func failure(text string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": true}
}

// Wrap answers Route with the docs and passes every other request to next, so an
// image mounts its docs in front of its own handler.
func (h *Handler) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == Route {
			h.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// DocsOnly serves only Route when the command runs as "<command> docs <addr>",
// with no database or other service, for the docs contract's suite. It answers
// whether it did; when it did, the error is why it stopped.
func DocsOnly(args []string, h *Handler) (bool, error) {
	if len(args) != 3 || args[1] != "docs" {
		return false, nil
	}
	srv := &http.Server{Addr: args[2], Handler: h.Wrap(http.NotFoundHandler()), ReadHeaderTimeout: 5 * time.Second}
	return true, srv.ListenAndServe()
}

// ServeStdio answers the same messages over stdio, one JSON object per line, for
// a command-line tool that has no server.
func (h *Handler) ServeStdio(in io.Reader, out io.Writer) error {
	return h.mcp.ServeStdio(context.Background(), in, out)
}

// Answer handles one tools or resources request in process: its result, or a
// JSON-RPC error code and message. A server that combines several components'
// docs uses it for the ones it carries itself.
func (h *Handler) Answer(method string, params json.RawMessage) (result any, code int, msg string) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		URI       string          `json:"uri"`
	}
	if len(params) > 0 && json.Unmarshal(params, &p) != nil {
		return nil, invalidParams, "params aren't valid"
	}
	switch method {
	case "tools/list":
		return map[string]any{"tools": h.tools()}, 0, ""
	case "tools/call":
		return h.call(p.Name, p.Arguments)
	case "resources/list":
		return map[string]any{"resources": h.resources()}, 0, ""
	case "resources/read":
		return h.read(p.URI)
	}
	return nil, methodNotFound, "unknown method"
}

// Component is the name this handler serves as.
func (h *Handler) Component() string { return h.opts.Component }
