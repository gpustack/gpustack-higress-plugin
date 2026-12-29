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
// The namespace is reported as sent: whether it names a provider is for the
// provider Ingresses to decide, so a segment outside the slug grammar still
// parses here and simply matches no route.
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
		{
			name:     "owner-qualified namespace",
			body:     `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"org-a_weather___lookup"}}`,
			wantSlug: "org-a_weather",
			wantTool: "lookup",
			wantOK:   true,
		},
		{name: "server/discover", body: `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, wantOK: false},
		{name: "initialize", body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, wantOK: false},
		{name: "tools/list", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, wantOK: false},
		{name: "ping", body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`, wantOK: false},
		{name: "unnamespaced call", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`, wantOK: false},
		{
			name:     "path traversal in the namespace is no route's to match",
			body:     `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"../../v1/chat/completions___x"}}`,
			wantSlug: "../../v1/chat/completions",
			wantTool: "x",
			wantOK:   true,
		},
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
				t.Errorf("parseMcpHubCall = (%+v, %v), want (%q, %q, %v)", call, ok, tc.wantSlug, tc.wantTool, tc.wantOK)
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

// Defaults are the values GPUStack renders, so the block is an override
// surface rather than an opt-in: absent, every key takes the shipped value.
func TestParseMcpConfig(t *testing.T) {
	t.Run("absent block takes the rendered defaults", func(t *testing.T) {
		var config PluginConfig
		if err := parseConfig(gjson.Parse(`{}`), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if !config.mcp.enabled || config.mcp.hubPath != "/mcp-hub" {
			t.Errorf("mcp defaults = %+v", config.mcp)
		}
		if config.mcp.serverHeader != defaultMcpServerHeader || config.mcp.publicPathPrefix != "/mcp/" || config.mcp.defaultOwner != "default" {
			t.Errorf("mcp header-dispatch defaults = %+v", config.mcp)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		var config PluginConfig
		raw := `{"mcp":{"hubPath":"/hub","serverHeader":"x-mcp-target","publicPathPrefix":"/servers","defaultOwner":"platform"}}`
		if err := parseConfig(gjson.Parse(raw), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if config.mcp.hubPath != "/hub" || config.mcp.serverHeader != "x-mcp-target" {
			t.Errorf("mcp overrides = %+v", config.mcp)
		}
		if config.mcp.publicPathPrefix != "/servers/" || config.mcp.defaultOwner != "platform" {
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

// The namespace is the hub's spelling of a server, and the control plane
// advertises exactly this in tools/list: the bare slug inside the default
// Org, the owner name and the slug joined by an underscore everywhere else.
// The default Org is the CR's to name.
func TestMcpNamespace(t *testing.T) {
	config := mcpConfig{enabled: true, defaultOwner: defaultMcpDefaultOwner}
	if got := config.mcpNamespace("default", "docs"); got != "docs" {
		t.Errorf("default org namespace = %q, want docs", got)
	}
	if got := config.mcpNamespace("org-a", "docs"); got != "org-a_docs" {
		t.Errorf("org-a namespace = %q, want org-a_docs", got)
	}
	// An owner name may itself contain the separator; the slug may not, which
	// is what keeps the split back unambiguous.
	if got := config.mcpNamespace("team_a", "docs"); got != "team_a_docs" {
		t.Errorf("team_a namespace = %q, want team_a_docs", got)
	}
	custom := mcpConfig{enabled: true, defaultOwner: "platform"}
	if got := custom.mcpNamespace("platform", "docs"); got != "docs" {
		t.Errorf("custom default org namespace = %q, want docs", got)
	}
	if got := custom.mcpNamespace("default", "docs"); got != "default_docs" {
		t.Errorf("default under a custom default org = %q, want default_docs", got)
	}
}

// A direct request is dispatched by its exact public path, spelled the hub's
// way: both slash spellings of /mcp/{owner}/{slug} resolve; a request below
// the path, beside it, outside the prefix, or missing a segment does not.
func TestMcpNamespaceForPath(t *testing.T) {
	var config PluginConfig
	if err := parseConfig(gjson.Parse(`{"mcp":{"enabled":true}}`), &config); err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	cases := []struct {
		path string
		want string
		ok   bool
	}{
		{"/mcp/default/docs", "docs", true},
		{"/mcp/default/docs/", "docs", true},
		{"/mcp/org-a/docs", "org-a_docs", true},
		{"/mcp/team_a/docs", "team_a_docs", true},
		{"/mcp/default/docs/tools", "", false},
		{"/mcp/default/docs//", "", false},
		{"/mcp/default", "", false},
		{"/mcp/default/", "", false},
		{"/mcp//docs", "", false},
		{"/mcp/default/../default/docs", "", false},
		{"/mcp-hub", "", false},
		{"/v1/chat/completions", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			got, ok := config.mcp.mcpNamespaceForPath(tc.path)
			if ok != tc.ok || got != tc.want {
				t.Errorf("mcpNamespaceForPath(%q) = (%q, %v), want (%q, %v)", tc.path, got, ok, tc.want, tc.ok)
			}
		})
	}

	t.Run("disabled", func(t *testing.T) {
		var config PluginConfig
		if err := parseConfig(gjson.Parse(`{"mcp":{"enabled":false}}`), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if _, ok := config.mcp.mcpNamespaceForPath("/mcp/default/docs"); ok {
			t.Error("a disabled MCP block must not assert a routing header")
		}
	})

	t.Run("prefix override", func(t *testing.T) {
		var config PluginConfig
		if err := parseConfig(gjson.Parse(`{"mcp":{"publicPathPrefix":"/servers"}}`), &config); err != nil {
			t.Fatalf("parseConfig: %v", err)
		}
		if config.mcp.publicPathPrefix != "/servers/" {
			t.Errorf("publicPathPrefix = %q, want /servers/", config.mcp.publicPathPrefix)
		}
		if got, ok := config.mcp.mcpNamespaceForPath("/servers/default/docs"); !ok || got != "docs" {
			t.Errorf("mcpNamespaceForPath under the override = (%q, %v), want (docs, true)", got, ok)
		}
		if _, ok := config.mcp.mcpNamespaceForPath("/mcp/default/docs"); ok {
			t.Error("the default prefix must not resolve once overridden")
		}
	})
}
