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

// `headers_to_remove` is absent by default and keeps the plugin's own list; an
// explicit `[]` is a present, empty list and removes nothing. The two must
// stay distinguishable, because the delegated form of a rule relies on `[]`.
func TestParseHeadersToRemove(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantNil bool
		want    []string
	}{
		{name: "absent", raw: `{}`, wantNil: true},
		{name: "empty", raw: `{"headers_to_remove": []}`},
		{
			name: "custom, normalized",
			raw:  `{"headers_to_remove": ["Cookie", "  X-Debug  ", "", "x-api-key"]}`,
			want: []string{"cookie", "x-debug", "x-api-key"},
		},
		{name: "not an array", raw: `{"headers_to_remove": "cookie"}`, wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var config PluginConfig
			if err := parseGlobalConfig(gjson.Parse(tc.raw), &config); err != nil {
				t.Fatalf("parseGlobalConfig: %v", err)
			}
			got := config.HeadersToRemove
			if tc.wantNil {
				if got != nil {
					t.Fatalf("HeadersToRemove = %v, want nil (absent)", got)
				}
				return
			}
			if got == nil {
				t.Fatal("HeadersToRemove = nil, want a present list")
			}
			if len(got) != len(tc.want) {
				t.Fatalf("HeadersToRemove = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("HeadersToRemove[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// The default applies only to an absent key; a present list, empty or not,
// is what the rule removes.
func TestHeadersToRemoveDefault(t *testing.T) {
	var absent PluginConfig
	if got := absent.headersToRemove(); len(got) != len(defaultHeadersToRemove) {
		t.Fatalf("absent headersToRemove = %v, want the default %v", got, defaultHeadersToRemove)
	}
	empty := PluginConfig{HeadersToRemove: []string{}}
	if got := empty.headersToRemove(); got == nil || len(got) != 0 {
		t.Errorf("explicit [] headersToRemove = %v, want an empty list", got)
	}
	custom := PluginConfig{HeadersToRemove: []string{"cookie"}}
	if got := custom.headersToRemove(); len(got) != 1 || got[0] != "cookie" {
		t.Errorf("custom headersToRemove = %v, want [cookie]", got)
	}
}

// A rule inherits the global list, replaces it with its own when it declares
// one, and never mutates the global slice it inherited.
func TestParseOverrideRuleConfigHeadersToRemove(t *testing.T) {
	var global PluginConfig
	if err := parseGlobalConfig(gjson.Parse(
		`{"headers_to_remove": ["cookie", "x-api-key"]}`), &global); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}

	var inheritor PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"auth": {"type": "none"}}`), global, &inheritor); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if len(inheritor.HeadersToRemove) != 2 {
		t.Errorf("a rule without the key did not inherit the global list: %v", inheritor.HeadersToRemove)
	}

	var delegated PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(
		`{"auth": {"type": "none"}, "headers_to_remove": []}`), global, &delegated); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if delegated.HeadersToRemove == nil || len(delegated.HeadersToRemove) != 0 {
		t.Errorf("rule list = %v, want a present empty list", delegated.HeadersToRemove)
	}
	if got := delegated.headersToRemove(); len(got) != 0 {
		t.Errorf("delegated rule resolves to %v, want nothing removed", got)
	}
	if len(global.HeadersToRemove) != 2 {
		t.Errorf("global list was mutated to %v", global.HeadersToRemove)
	}
}

// `delegate_authorization` is off unless the rule says otherwise, and a rule
// inherits the global value when it declares none of its own.
func TestParseDelegateAuthorization(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{}`, false},
		{`{"delegate_authorization": true}`, true},
		{`{"delegate_authorization": false}`, false},
	} {
		var config PluginConfig
		if err := parseGlobalConfig(gjson.Parse(tc.raw), &config); err != nil {
			t.Fatalf("parseGlobalConfig(%s): %v", tc.raw, err)
		}
		if config.DelegateAuthorization != tc.want {
			t.Errorf("%s: DelegateAuthorization = %v, want %v", tc.raw, config.DelegateAuthorization, tc.want)
		}
	}

	global := PluginConfig{DelegateAuthorization: true}
	var rule PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"auth": {"type": "none"}}`), global, &rule); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if !rule.DelegateAuthorization {
		t.Error("the rule did not inherit delegate_authorization from the global block")
	}
	var explicit PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"delegate_authorization": false}`), global, &explicit); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if explicit.DelegateAuthorization {
		t.Error("an explicit delegate_authorization: false did not override the inherited value")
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
