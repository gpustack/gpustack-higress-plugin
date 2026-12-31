package main

import (
	"testing"

	"github.com/tidwall/gjson"
)

// The hub is /mcp and a provider is /mcp/default/<slug>; both are metered,
// while a lookalike prefix and a non-MCP route are not.
func TestMcpUsagePath(t *testing.T) {
	var config PluginConfig
	if err := parseConfig(gjson.Parse(`{}`), &config); err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	cases := []struct {
		path string
		want bool
	}{
		{"/mcp", true},
		{"/mcp/", true},
		{"/mcp/default/weather", true},
		{"/mcp/default/weather/", true},
		{"/mcpp", false},
		{"/v1/chat/completions", false},
		{"", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := config.Mcp.matchesPath(tc.path); got != tc.want {
				t.Errorf("matchesPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestParseMcpUsage(t *testing.T) {
	t.Run("absent defaults", func(t *testing.T) {
		var config PluginConfig
		if err := parseConfig(gjson.Parse(`{}`), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if !config.Mcp.Enabled || len(config.Mcp.PathPrefixes) != 1 || config.Mcp.PathPrefixes[0] != "/mcp" {
			t.Errorf("mcp defaults = %+v", config.Mcp)
		}
		if config.Mcp.MaxResponseBodyBytes != defaultMcpResponseBodyBytes {
			t.Errorf("MaxResponseBodyBytes = %d, want %d", config.Mcp.MaxResponseBodyBytes, defaultMcpResponseBodyBytes)
		}
	})

	t.Run("overridden", func(t *testing.T) {
		var config PluginConfig
		raw := `{"mcp":{"pathPrefixes":["/hub"],"maxResponseBodyBytes":2048}}`
		if err := parseConfig(gjson.Parse(raw), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if len(config.Mcp.PathPrefixes) != 1 || config.Mcp.PathPrefixes[0] != "/hub" {
			t.Errorf("pathPrefixes = %v", config.Mcp.PathPrefixes)
		}
		if config.Mcp.MaxResponseBodyBytes != 2048 {
			t.Errorf("MaxResponseBodyBytes = %d, want 2048", config.Mcp.MaxResponseBodyBytes)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		var config PluginConfig
		if err := parseConfig(gjson.Parse(`{"mcp":{"enabled":false}}`), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if config.Mcp.Enabled || config.Mcp.matchesPath("/mcp") {
			t.Error("mcp.enabled=false did not switch reporting off")
		}
	})
}

// Only tools/call is metered. Discovery methods are not calls, and a batch is
// not a call either.
func TestReadMcpToolCall(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantTool string
		wantOK   bool
	}{
		{"call", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`, "lookup", true},
		{"call without a name", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, "", true},
		{"tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "", false},
		{"initialize", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, "", false},
		{"server/discover", `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, "", false},
		{"ping", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "", false},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}]`, "", false},
		{"invalid", `{not json}`, "", false},
		{"empty", ``, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool, ok := readMcpToolCall([]byte(tc.body))
			if tool != tc.wantTool || ok != tc.wantOK {
				t.Errorf("readMcpToolCall = (%q, %v), want (%q, %v)", tool, ok, tc.wantTool, tc.wantOK)
			}
		})
	}
}

// The report names the tool the way the hub does, so a hub call and a direct
// provider call share one row shape. An already-namespaced name is kept.
func TestMcpToolName(t *testing.T) {
	cases := []struct{ slug, tool, want string }{
		{"weather", "lookup", "weather___lookup"},
		{"weather", "weather___lookup", "weather___lookup"},
		{"", "lookup", "lookup"},
		{"weather", "", ""},
	}
	for _, tc := range cases {
		if got := mcpToolName(tc.slug, tc.tool); got != tc.want {
			t.Errorf("mcpToolName(%q, %q) = %q, want %q", tc.slug, tc.tool, got, tc.want)
		}
	}
}

func TestMcpServerSlugFromPath(t *testing.T) {
	cases := []struct{ path, want string }{
		{"/mcp/default/weather", "weather"},
		{"/mcp/acme/weather", "weather"},
		{"/mcp/default/weather/", "weather"},
		{"/mcp", ""},
		{"/mcp/", ""},
		{"/mcp/default", ""},
		{"/v1/chat/completions", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := mcpServerSlugFromPath(tc.path); got != tc.want {
			t.Errorf("mcpServerSlugFromPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestMcpServerIDFromRouteName(t *testing.T) {
	cases := []struct {
		routeName string
		wantID    int64
		wantOK    bool
	}{
		{"gpustack/mcp-server-7", 7, true},
		{"mcp-server-7", 7, true},
		{"gpustack/mcp-server-70", 70, true},
		{"gpustack/mcp-server-", 0, false},
		{"gpustack/mcp-server-abc", 0, false},
		{"gpustack/ai-route-route-7.internal", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.routeName, func(t *testing.T) {
			id, ok := mcpServerIDFromRouteName(tc.routeName)
			if id != tc.wantID || ok != tc.wantOK {
				t.Errorf("mcpServerIDFromRouteName(%q) = (%d, %v), want (%d, %v)",
					tc.routeName, id, ok, tc.wantID, tc.wantOK)
			}
		})
	}
}

func TestMcpOutcomeStatus(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		hasStatus bool
		rpcError  bool
		want      *int
	}{
		{"2xx", 200, true, false, intPtr(200)},
		{"other 2xx", 201, true, false, intPtr(201)},
		{"4xx", 403, true, false, intPtr(403)},
		{"5xx", 503, true, false, intPtr(503)},
		{"rpc error on 200", 200, true, true, intPtr(500)},
		{"rpc error on 201", 201, true, true, intPtr(500)},
		{"rpc error on 404", 404, true, true, intPtr(404)},
		{"rpc error on 503", 503, true, true, intPtr(503)},
		{"rpc error without a status", 0, false, true, nil},
		{"no status", 0, false, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mcpOutcomeStatus(tc.status, tc.hasStatus, tc.rpcError)
			switch {
			case tc.want == nil && got != nil:
				t.Errorf("status = %d, want absent", *got)
			case tc.want != nil && got == nil:
				t.Error("status absent, want a value")
			case tc.want != nil && *got != *tc.want:
				t.Errorf("status = %d, want %d", *got, *tc.want)
			}
		})
	}
}

func intPtr(v int) *int { return &v }

// A JSON-RPC error is the failure signal on an HTTP 200, for both transports.
func TestMcpResponseHasError(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		contentType string
		want        bool
	}{
		{"json success", `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`, "application/json", false},
		{"json error", `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"bad"}}`, "application/json", true},
		{"json null error", `{"jsonrpc":"2.0","id":1,"result":{},"error":null}`, "application/json", false},
		{"json invalid", `{not json}`, "application/json", false},
		{"json empty", ``, "application/json", false},
		{"json batch", `[{"jsonrpc":"2.0","id":1,"result":{}},{"jsonrpc":"2.0","id":2,"error":{"code":1}}]`, "application/json", true},
		{"sse success", "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n", "text/event-stream", false},
		{"sse error", "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"error\":{\"code\":1}}\n\n", "text/event-stream", true},
		{"sse two events", "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"error\":{\"code\":1}}\n\n", "text/event-stream", true},
		{"sse multi-line data", "data: {\"jsonrpc\":\"2.0\",\"id\":1,\ndata: \"error\":{\"code\":1}}\n\n", "text/event-stream", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mcpResponseHasError([]byte(tc.body), tc.contentType); got != tc.want {
				t.Errorf("mcpResponseHasError = %v, want %v", got, tc.want)
			}
		})
	}
}
