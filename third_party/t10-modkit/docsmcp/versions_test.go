package docsmcp

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tactenai/t10-modkit/mcpserver"
)

// The docs answer a client of MCP 2026-07-28 with the same lists, marked as anyone's to
// cache, and an unknown resource is a bad parameter in every version.
func TestDocsInTheCurrentVersion(t *testing.T) {
	h := handler(t)
	for method, key := range map[string]string{"tools/list": "tools", "resources/list": "resources"} {
		r := httptest.NewRequest("POST", Route, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+
			`","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
		r.Header.Set(mcpserver.HeaderVersion, mcpserver.Current)
		r.Header.Set(mcpserver.HeaderMethod, method)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out struct{ Result map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Result["cacheScope"] != "public" {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
		was, _ := json.Marshal(rpc(t, h, method, nil)["result"].(map[string]any)[key])
		is, _ := json.Marshal(out.Result[key])
		if string(was) != string(is) || len(is) < 10 {
			t.Errorf("%s differs:\n%s\n%s", method, was, is)
		}
	}
	out := rpc(t, h, "resources/read", map[string]any{"uri": "t10://t10-widgets/none"})
	if e, _ := out["error"].(map[string]any); e["code"] != float64(mcpserver.CodeInvalidParams) {
		t.Errorf("an unknown resource: %v", out)
	}
}
