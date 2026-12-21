package mcpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Current is the MCP version with no handshake: every request says its version in
// a header and in its _meta. The ones before it start with initialize.
const Current = "2026-07-28"

// Versions are the MCP versions t10's servers speak, newest first.
var Versions = []string{Current, "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// The JSON-RPC and MCP error codes t10's servers answer.
const (
	CodeParse              = -32700
	CodeInvalidRequest     = -32600
	CodeMethodNotFound     = -32601
	CodeInvalidParams      = -32602
	CodeInternal           = -32603
	CodeHeaderMismatch     = -32020
	CodeUnsupportedVersion = -32022
)

// The headers a Current request repeats its body in.
const (
	HeaderVersion     = "Mcp-Protocol-Version"
	HeaderMethod      = "Mcp-Method"
	HeaderName        = "Mcp-Name"
	HeaderParamPrefix = "Mcp-Param-"

	// MetaVersion is the _meta key a Current request says its version in.
	MetaVersion = "io.modelcontextprotocol/protocolVersion"
)

// Error is a JSON-RPC error.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// Message is one JSON-RPC request or notification, as every t10 server and the
// tool gateway read it.
type Message struct {
	// Body is the whole message, as it came.
	Body []byte
	// ID is empty for a notification.
	ID     json.RawMessage
	Method string
	Params json.RawMessage
	// Name is what the request is for: a tool's or a prompt's name, or a
	// resource's URI. Mcp-Name repeats it.
	Name string
	// Arguments are a tool call's, as they came.
	Arguments json.RawMessage
	// Meta is the params' _meta, by key.
	Meta map[string]json.RawMessage
	// Version is the version _meta names, empty when it names none.
	Version string
}

// Notification reports whether it wants no answer.
func (m *Message) Notification() bool { return len(m.ID) == 0 }

// The keys Parse reads, each only in its own case.
var (
	messageKeys = []string{"jsonrpc", "id", "method", "params", "result", "error"}
	paramKeys   = []string{"name", "uri", "arguments", "_meta"}
	metaKeys    = []string{MetaVersion}
)

// Parse reads one message. In the message, its params and its _meta it refuses a
// key given twice, or in two cases, and a key it reads in another case, such as
// Params: encoding/json takes those too, so one reader would check one tool and
// another run a different one.
func Parse(body []byte) (*Message, *Error) {
	if !json.Valid(body) {
		return nil, &Error{Code: CodeParse, Message: "the body isn't a JSON-RPC message"}
	}
	top, err := fields(body, messageKeys)
	if err != nil {
		return nil, &Error{Code: CodeInvalidRequest, Message: "the body isn't one JSON-RPC message: " + err.Error()}
	}
	m := &Message{Body: body, ID: top["id"], Params: top["params"]}
	var version string
	if json.Unmarshal(top["jsonrpc"], &version) != nil || version != "2.0" ||
		json.Unmarshal(top["method"], &m.Method) != nil || m.Method == "" || string(m.ID) == "null" {
		return nil, &Error{Code: CodeInvalidRequest, Message: "not a JSON-RPC 2.0 request"}
	}
	invalid := func(why string) (*Message, *Error) {
		return m, &Error{Code: CodeInvalidParams, Message: "params aren't valid: " + why}
	}
	if len(m.Params) == 0 || string(m.Params) == "null" {
		return m, nil
	}
	params, err := fields(m.Params, paramKeys)
	if err != nil {
		return invalid(err.Error())
	}
	if raw := params["_meta"]; len(raw) > 0 && string(raw) != "null" {
		if m.Meta, err = fields(raw, metaKeys); err != nil {
			return invalid("_meta: " + err.Error())
		}
		if v, ok := m.Meta[MetaVersion]; ok && json.Unmarshal(v, &m.Version) != nil {
			return invalid(MetaVersion + " isn't a string")
		}
	}
	m.Arguments = params["arguments"]
	if key := nameKey(m.Method); key != "" {
		if raw, ok := params[key]; ok && json.Unmarshal(raw, &m.Name) != nil {
			return invalid(key + " isn't a string")
		}
	}
	return m, nil
}

// nameKey is the param Mcp-Name repeats for a method, empty when it has none.
func nameKey(method string) string {
	switch method {
	case "tools/call", "prompts/get":
		return "name"
	case "resources/read":
		return "uri"
	}
	return ""
}

// fields are an object's members by their exact key. A member that's one of known
// but for its case is an error.
func fields(raw json.RawMessage, known []string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("not an object")
	}
	out := map[string]json.RawMessage{}
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("not valid JSON")
		}
		key := t.(string)
		fold := foldKey(key)
		if seen[fold] {
			return nil, fmt.Errorf("%q is given twice", key)
		}
		seen[fold] = true
		for _, k := range known {
			if key != k && fold == foldKey(k) {
				return nil, fmt.Errorf("%q must be written %q", key, k)
			}
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, fmt.Errorf("not valid JSON")
		}
		out[key] = v
	}
	return out, nil
}

// foldKey is the same for keys that strings.EqualFold matches, which is how
// encoding/json compares them: ſ and K (kelvin) match s and k.
func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case 'ſ':
			return 's'
		case 'K':
			return 'k'
		}
		return r
	}, strings.ToLower(key))
}

// IsCurrent reports whether a request says it speaks Current, or a version t10 has
// never heard of, in its header or its _meta.
func (m *Message) IsCurrent(h http.Header) bool {
	return current(h.Get(HeaderVersion)) || current(m.Version)
}

func current(version string) bool {
	return version == Current || version != "" && !slices.Contains(Versions, version)
}

// CheckHeaders holds a request to the version's rules: one t10 speaks, and for
// Current, headers that say what the body says. A non-nil error answers 400. A
// request from an older client needs no new header.
func (m *Message) CheckHeaders(h http.Header) *Error {
	version, given, ok := single(h, HeaderVersion)
	if !ok {
		return mismatch(HeaderVersion + " is given twice")
	}
	if !current(version) && !current(m.Version) {
		return nil
	}
	if m.Notification() {
		return nil
	}
	for _, v := range []string{version, m.Version} {
		if v != "" && !slices.Contains(Versions, v) {
			return &Error{Code: CodeUnsupportedVersion, Message: "unsupported protocol version",
				Data: map[string]any{"supported": Versions, "requested": v}}
		}
	}
	switch {
	case !given:
		return mismatch(HeaderVersion + " is missing")
	case m.Version == "":
		return &Error{Code: CodeInvalidParams, Message: "_meta doesn't name the protocol version (" + MetaVersion + ")"}
	case version != m.Version:
		return mismatch(HeaderVersion + " isn't the version in _meta")
	}
	method, given, ok := single(h, HeaderMethod)
	if !ok || !given || method != m.Method {
		return mismatch(HeaderMethod + " is missing or isn't the body's method")
	}
	if nameKey(m.Method) == "" {
		return nil
	}
	name, given, ok := single(h, HeaderName)
	if ok && given {
		name, ok = DecodeHeader(name)
	}
	if !ok || !given || name != m.Name {
		return mismatch(HeaderName + " is missing or isn't what the body names")
	}
	return nil
}

func mismatch(message string) *Error { return &Error{Code: CodeHeaderMismatch, Message: message} }

// single is a header that may be given once.
func single(h http.Header, name string) (value string, given, ok bool) {
	switch v := h.Values(name); len(v) {
	case 0:
		return "", false, true
	case 1:
		return v[0], true, true
	}
	return "", true, false
}

const (
	base64Prefix = "=?base64?"
	base64Suffix = "?="
)

// EncodeHeader writes a name for Mcp-Name: as it is when a header can hold it,
// else in the protocol's Base64 form.
func EncodeHeader(name string) string {
	safe := strings.TrimSpace(name) == name && !strings.HasPrefix(name, base64Prefix)
	for i := 0; i < len(name); i++ {
		safe = safe && name[i] >= 0x20 && name[i] < 0x7f
	}
	if safe {
		return name
	}
	return base64Prefix + base64.StdEncoding.EncodeToString([]byte(name)) + base64Suffix
}

// DecodeHeader reads what EncodeHeader wrote; false for a broken Base64 form.
func DecodeHeader(value string) (string, bool) {
	rest, ok := strings.CutPrefix(value, base64Prefix)
	if !ok {
		return value, true
	}
	if rest, ok = strings.CutSuffix(rest, base64Suffix); !ok {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(rest)
	return string(raw), err == nil
}
