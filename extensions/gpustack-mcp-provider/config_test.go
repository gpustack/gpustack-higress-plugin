package main

import (
	"testing"

	"github.com/tidwall/gjson"
)

const testConfigJSON = `{
  "route_match_regexes": ["^gpustack/mcp-server-"],
  "auth": {
    "type": "bearer",
    "token": "upstream-secret"
  },
  "tools": [
    {"name": "lookup", "enabled": true, "policy": "authed"},
    {"name": "admin", "enabled": true, "policy": "allowed_principals", "users": [7, "9"]},
    {"name": "public", "enabled": true, "policy": "public"},
    {"name": "disabled", "enabled": false, "policy": "public"}
  ]
}`

func mustConfig(t *testing.T) PluginConfig {
	t.Helper()
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(testConfigJSON), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	return config
}

func TestParseGlobalConfig(t *testing.T) {
	config := mustConfig(t)

	if len(config.RouteMatchRegexes) != 1 {
		t.Fatalf("route_match_regexes = %d, want 1", len(config.RouteMatchRegexes))
	}
	if !config.RouteMatchRegexes[0].MatchString("gpustack/mcp-server-7") {
		t.Error("the route gate does not match an MCP server route")
	}
	if config.Auth.Type != "bearer" || config.Auth.Token != "upstream-secret" {
		t.Errorf("auth = %+v", config.Auth)
	}
	if len(config.Tools) != 4 {
		t.Fatalf("tools = %d, want 4", len(config.Tools))
	}
	if _, ok := config.toolsByName["lookup"]; !ok {
		t.Error("toolsByName was not built")
	}
	if config.MaxBodyBytes != defaultMaxBodyBytes {
		t.Errorf("MaxBodyBytes = %d, want the default %d", config.MaxBodyBytes, defaultMaxBodyBytes)
	}
}

// A rule inherits the global route gate and replaces the server's own auth
// and tool table.
func TestParseOverrideRuleConfig(t *testing.T) {
	global := mustConfig(t)
	var rule PluginConfig
	raw := gjson.Parse(`{
		"auth": {"type": "basic", "username": "u", "password": "p"},
		"tools": [{"name": "other", "enabled": true, "policy": "public"}],
		"maxBodyBytes": 1024,
		"upstream_path": "/api/mcp"
	}`)
	if err := parseOverrideRuleConfig(raw, global, &rule); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if len(rule.RouteMatchRegexes) != 1 {
		t.Error("the rule did not inherit the global route gate")
	}
	if rule.Auth.Type != "basic" || !rule.Auth.HasUsername || rule.Auth.Password != "p" {
		t.Errorf("rule auth = %+v", rule.Auth)
	}
	if len(rule.Tools) != 1 || rule.Tools[0].Name != "other" {
		t.Errorf("rule tools = %+v", rule.Tools)
	}
	if rule.MaxBodyBytes != 1024 {
		t.Errorf("MaxBodyBytes = %d, want 1024", rule.MaxBodyBytes)
	}
	if rule.UpstreamPath != "/api/mcp" {
		t.Errorf("UpstreamPath = %q, want /api/mcp", rule.UpstreamPath)
	}
}

// Only an absolute path is an upstream path. A full URL, a bare name or a
// query would misroute the request, so the control plane's mistake degrades
// to no rewrite rather than a wrong one.
func TestParseUpstreamPath(t *testing.T) {
	cases := []struct{ raw, want string }{
		{`{"upstream_path": "/mcp"}`, "/mcp"},
		{`{"upstream_path": "/"}`, "/"},
		{`{"upstream_path": ""}`, ""},
		{`{"upstream_path": "https://mcp.example.com/mcp"}`, ""},
		{`{"upstream_path": "mcp"}`, ""},
		{`{"upstream_path": "?x=1"}`, ""},
		{`{"upstream_path": "/mcp?x=1"}`, ""},
		{`{"upstream_path": "/mcp#frag"}`, ""},
		{`{"upstream_path": 7}`, ""},
		{`{}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			var config PluginConfig
			if err := parseInto(gjson.Parse(tc.raw), &config); err != nil {
				t.Fatalf("parseInto: %v", err)
			}
			if config.UpstreamPath != tc.want {
				t.Errorf("UpstreamPath = %q, want %q", config.UpstreamPath, tc.want)
			}
		})
	}
}

// The auth block maps one-to-one onto the server's column. An unknown type is
// carried through as-is: the caller's credential is stripped regardless, and
// no upstream credential is injected for a type this build cannot name.
func TestParseUpstreamAuth(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want UpstreamAuth
	}{
		{
			name: "absent defaults to none",
			raw:  `{}`,
			want: UpstreamAuth{Type: "none"},
		},
		{
			name: "bearer",
			raw:  `{"type":"bearer","token":"t"}`,
			want: UpstreamAuth{Type: "bearer", Token: "t"},
		},
		{
			name: "basic with an empty username is still basic",
			raw:  `{"type":"basic","username":"","password":"p"}`,
			want: UpstreamAuth{Type: "basic", HasUsername: true, Password: "p"},
		},
		{
			name: "headers",
			raw:  `{"type":"headers","headers":{"x-upstream":"v"}}`,
			want: UpstreamAuth{Type: "headers", Headers: map[string]string{"x-upstream": "v"}},
		},
		{
			name: "unknown type",
			raw:  `{"type":"mtls"}`,
			want: UpstreamAuth{Type: "mtls"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseUpstreamAuth(gjson.Parse(tc.raw))
			if got.Type != tc.want.Type || got.Token != tc.want.Token ||
				got.Username != tc.want.Username || got.Password != tc.want.Password ||
				got.HasUsername != tc.want.HasUsername || len(got.Headers) != len(tc.want.Headers) {
				t.Errorf("parseUpstreamAuth = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseToolRules(t *testing.T) {
	tools, err := parseToolRules(gjson.Parse(`[
		{"name":"a","enabled":true,"policy":"PUBLIC","users":[7,"9",0,"x"]},
		{"name":"b"}
	]`))
	if err != nil {
		t.Fatalf("parseToolRules: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("tools = %d, want 2", len(tools))
	}
	if tools[0].Policy != "public" {
		t.Errorf("policy = %q, want lower-cased public", tools[0].Policy)
	}
	if len(tools[0].Users) != 2 {
		t.Errorf("users = %v, want 7 and 9 (0 and non-numeric dropped)", tools[0].Users)
	}
	if tools[1].Enabled || tools[1].Policy != "" {
		t.Errorf("absent enabled/policy = %+v, want false and empty", tools[1])
	}

	for _, bad := range []string{
		`[{"name":""}]`,
		`[{"name":"a"},{"name":"a"}]`,
	} {
		if _, err := parseToolRules(gjson.Parse(bad)); err == nil {
			t.Errorf("parseToolRules(%s) accepted an invalid table", bad)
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

// An unconfigured gate leaves the plugin inert, never wide open.
func TestEmptyRouteGateMatchesNothing(t *testing.T) {
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(`{}`), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	if matchesRoute(config.RouteMatchRegexes, "gpustack/mcp-server-7") {
		t.Fatal("an absent route_match_regexes matched a route")
	}
}
