package main

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// The hub namespace splits on the first separator: a provider slug is a DNS
// label and cannot contain it, while an upstream tool name can.
func TestSplitMcpToolName(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantSlug string
		wantTool string
		wantOK   bool
	}{
		{"namespaced", "weather___lookup", "weather", "lookup", true},
		{"separator inside the tool", "weather___lookup___by___city", "weather", "lookup___by___city", true},
		{"no separator", "lookup", "", "", false},
		{"empty slug", "___lookup", "", "", false},
		{"empty tool", "weather___", "", "", false},
		{"empty name", "", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slug, tool, ok := splitMcpToolName(tc.in)
			if slug != tc.wantSlug || tool != tc.wantTool || ok != tc.wantOK {
				t.Errorf("splitMcpToolName(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.in, slug, tool, ok, tc.wantSlug, tc.wantTool, tc.wantOK)
			}
		})
	}
}

// Only tools/call leaves the hub, and only when its name carries a provider.
// Discovery methods keep their route, as does anything this build cannot read.
func TestParseMcpHubCall(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantSlug string
		wantTool string
		wantOK   bool
	}{
		{
			name:     "tools/call",
			body:     `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather___lookup","arguments":{"city":"Sz"}}}`,
			wantSlug: "weather",
			wantTool: "lookup",
			wantOK:   true,
		},
		{name: "server/discover", body: `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, wantOK: false},
		{name: "initialize", body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, wantOK: false},
		{name: "tools/list", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, wantOK: false},
		{name: "ping", body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`, wantOK: false},
		{name: "unnamespaced call", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`, wantOK: false},
		{name: "path traversal in the slug", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"../../v1/chat/completions___x"}}`, wantOK: false},
		{name: "query in the slug", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather?x=1___lookup"}}`, wantOK: false},
		{name: "fragment in the slug", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather#x___lookup"}}`, wantOK: false},
		{name: "uppercase slug", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"Weather___lookup"}}`, wantOK: false},
		{name: "slug starting with a digit", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"7weather___lookup"}}`, wantOK: false},
		{name: "name missing", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, wantOK: false},
		{name: "method missing", body: `{"jsonrpc":"2.0","id":1,"params":{"name":"weather___lookup"}}`, wantOK: false},
		{name: "batch array", body: `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather___lookup"}}]`, wantOK: false},
		{name: "invalid json", body: `{not json}`, wantOK: false},
		{name: "empty body", body: ``, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call, ok := parseMcpHubCall([]byte(tc.body))
			if ok != tc.wantOK || call.slug != tc.wantSlug || call.tool != tc.wantTool {
				t.Errorf("parseMcpHubCall = (%+v, %v), want (%q, %q, %v)",
					call, ok, tc.wantSlug, tc.wantTool, tc.wantOK)
			}
		})
	}
}

// The slug is client-supplied and lands in :path, so only the DNS-label
// grammar GPUStack enforces on write is accepted.
func TestValidMcpSlug(t *testing.T) {
	cases := []struct {
		slug string
		want bool
	}{
		{"weather", true},
		{"a", true},
		{"a-b-c", true},
		{"a1b2", true},
		{"Weather", false},
		{"7weather", false},
		{"-weather", false},
		{"weather_", false},
		// The built-in assistant's catalog slug is deliberately outside the
		// public server grammar, so its hub calls stay on the hub.
		{"gpustack_helper", false},
		{"../weather", false},
		{"", false},
		{strings.Repeat("a", 63), true},
		{strings.Repeat("a", 64), false},
	}
	for _, tc := range cases {
		t.Run(tc.slug, func(t *testing.T) {
			if got := validMcpSlug(tc.slug); got != tc.want {
				t.Errorf("validMcpSlug(%q) = %v, want %v", tc.slug, got, tc.want)
			}
		})
	}
}

// The hub is one exact path. A trailing slash still names it; a provider path,
// a longer prefix or a different route does not.
func TestMcpHubPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/mcp-hub", true},
		{"/mcp-hub/", true},
		{"/mcp/default/weather", false},
		{"/mcp/default", false},
		{"/mcpp", false},
		{"/mcp-hubx", false},
		{"/v1/chat/completions", false},
		{"", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			config := mcpConfig{enabled: true, hubPath: defaultMcpHubPath}
			if got := config.isHubPath(tc.path); got != tc.want {
				t.Errorf("isHubPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}

	t.Run("disabled", func(t *testing.T) {
		config := mcpConfig{enabled: false, hubPath: defaultMcpHubPath}
		if config.isHubPath("/mcp-hub") {
			t.Error("a disabled MCP block must not claim the hub path")
		}
	})
}

// Defaults are the paths GPUStack renders, so the router routes MCP without a
// CR key; the block is an override surface, not an opt-in.
func TestParseMcpConfig(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		var config PluginConfig
		if err := parseConfig(gjson.Parse(`{}`), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if !config.mcp.enabled || config.mcp.hubPath != "/mcp-hub" || config.mcp.providerPathPrefix != "/mcp/default/" {
			t.Errorf("mcp defaults = %+v", config.mcp)
		}
	})

	t.Run("overridden", func(t *testing.T) {
		var config PluginConfig
		raw := `{"mcp":{"hubPath":"/hub","providerPathPrefix":"/providers"}}`
		if err := parseConfig(gjson.Parse(raw), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if config.mcp.hubPath != "/hub" || config.mcp.providerPathPrefix != "/providers/" {
			t.Errorf("mcp overrides = %+v", config.mcp)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		var config PluginConfig
		if err := parseConfig(gjson.Parse(`{"mcp":{"enabled":false}}`), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if config.mcp.enabled {
			t.Error("mcp.enabled=false did not switch the hub router off")
		}
	})
}

// The rewrite edits one value and leaves the arguments untouched.
func TestRewriteMcpToolName(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"weather___lookup","arguments":{"city":"Sz"}}}`)
	out, err := rewriteMcpToolName(body, "lookup")
	if err != nil {
		t.Fatalf("rewriteMcpToolName: %v", err)
	}
	if got := gjson.GetBytes(out, "params.name").String(); got != "lookup" {
		t.Errorf("params.name = %q, want lookup", got)
	}
	if got := gjson.GetBytes(out, "params.arguments.city").String(); got != "Sz" {
		t.Errorf("arguments were not preserved: %q", got)
	}
	if got := gjson.GetBytes(out, "id").Int(); got != 7 {
		t.Errorf("id = %d, want 7", got)
	}
	if strings.Contains(string(out), "weather___") {
		t.Error("the provider namespace survived the rewrite")
	}
}

// The provider path keeps the hub request's query string.
func TestMcpProviderPath(t *testing.T) {
	var config PluginConfig
	if err := parseConfig(gjson.Parse(`{}`), &config); err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	cases := []struct{ hubPath, want string }{
		{"/mcp-hub", "/mcp/default/weather"},
		{"/mcp-hub?protocol=2025-03-26", "/mcp/default/weather?protocol=2025-03-26"},
	}
	for _, tc := range cases {
		if got := mcpProviderPath(config, "weather", tc.hubPath); got != tc.want {
			t.Errorf("mcpProviderPath(%q) = %q, want %q", tc.hubPath, got, tc.want)
		}
	}
}
