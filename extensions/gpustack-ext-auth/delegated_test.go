package main

import (
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// delegatedCRJSON is the CR the reconciler renders for a deployment with one
// authed and one public MCP server and one delegated one (gateway/ext_auth.py,
// route_policy_lists): the policy entry first, the delegated entry after it,
// both under the MCP route prefix. The base strips the client credential from
// every route the delegated entry does not exempt.
const delegatedCRJSON = `{
  "route_match_regexes": ["^gpustack/ai-route-route-", "^gpustack/mcp-server-"],
  "local_auth": {"enabled": false},
  "upstream_request": {"headers_to_remove": ["cookie", "x-api-key"]},
  "authz": {
    "endpoint": {"service_name": "gpustack", "service_port": 80, "path": "/token-auth"},
    "authorization_request": {"allowed_headers": [{"exact": "cookie"}, {"exact": "x-api-key"}]}
  },
  "_rules_": [
    {
      "_match_route_prefix_": ["gpustack/ai-route-route-"],
      "public_routes": ["42"]
    },
    {
      "_match_route_prefix_": ["gpustack/mcp-server-"],
      "authed_mcp_servers": ["7"],
      "public_mcp_servers": ["8"]
    },
    {
      "_match_route_prefix_": ["gpustack/mcp-server-"],
      "delegated_mcp_servers": ["9"],
      "upstream_request": {"headers_to_remove": []}
    }
  ]
}`

var inheritedRemovals = []string{"cookie", "x-api-key"}

func mustParseDelegatedCR(t *testing.T) PluginConfig {
	t.Helper()
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(delegatedCRJSON), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	return config
}

func TestMcpServerIDFromRouteName(t *testing.T) {
	cases := []struct {
		routeName string
		wantID    string
		wantOK    bool
	}{
		{"gpustack/mcp-server-7", "7", true},
		{"mcp-server-7", "7", true},
		// The hub's pseudo id, which the reconciler lists like a server's.
		{"gpustack/mcp-server-hub-mcp", "hub-mcp", true},
		{"gpustack/mcp-server-", "", false},
		{"gpustack/ai-route-route-7.internal", "", false},
		{"gpustack/some-other-tenant-route", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.routeName, func(t *testing.T) {
			id, ok := mcpServerIDFromRouteName(tc.routeName)
			if id != tc.wantID || ok != tc.wantOK {
				t.Errorf("mcpServerIDFromRouteName(%q) = (%q, %v), want (%q, %v)",
					tc.routeName, id, ok, tc.wantID, tc.wantOK)
			}
		})
	}
}

// `delegated_mcp_servers` parses like the four policy lists: ids as strings
// or numbers, absent leaves nil, and an empty id is refused.
func TestParseDelegatedMcpServers(t *testing.T) {
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(`{"delegated_mcp_servers": ["9", 12]}`), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	if len(config.DelegatedMcpServers) != 2 {
		t.Fatalf("DelegatedMcpServers = %v, want 9 and 12", config.DelegatedMcpServers)
	}
	for _, id := range []string{"9", "12"} {
		if _, ok := config.DelegatedMcpServers[id]; !ok {
			t.Errorf("id %q missing from %v", id, config.DelegatedMcpServers)
		}
	}

	var absent PluginConfig
	if err := parseGlobalConfig(gjson.Parse(`{}`), &absent); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	if absent.DelegatedMcpServers != nil {
		t.Errorf("absent DelegatedMcpServers = %v, want nil", absent.DelegatedMcpServers)
	}

	var bad PluginConfig
	if err := parseGlobalConfig(gjson.Parse(`{"delegated_mcp_servers": [""]}`), &bad); err == nil {
		t.Error("an empty id was accepted")
	}
}

// The delegated entry lives in `_rules_`, under the same prefix as the policy
// entry before it, so the SDK never hands a request that entry's config. The
// global parse lifts its ids into the block every rule inherits, and lifts
// nothing else from `_rules_`.
func TestParseGlobalConfigLiftsDelegatedServersFromRules(t *testing.T) {
	config := mustParseDelegatedCR(t)
	if len(config.DelegatedMcpServers) != 1 {
		t.Fatalf("DelegatedMcpServers = %v, want the entry's id 9", config.DelegatedMcpServers)
	}
	if _, ok := config.DelegatedMcpServers["9"]; !ok {
		t.Errorf("DelegatedMcpServers = %v, want 9", config.DelegatedMcpServers)
	}
	if got := config.UpstreamRequest.HeadersToRemove; len(got) != len(inheritedRemovals) {
		t.Errorf("global headers_to_remove = %v, want the base list %v untouched by the entry's []", got, inheritedRemovals)
	}
	// Only the delegated list is lifted; the policy lists stay in their entry.
	if config.AuthedMcpServers != nil || config.PublicRoutes != nil {
		t.Errorf("a policy list was lifted out of _rules_: authed=%v public=%v",
			config.AuthedMcpServers, config.PublicRoutes)
	}
}

// Each `_rules_` entry parses against the lifted global: the policy entry
// inherits the delegated ids, and the delegated entry's own `[]` is restored
// to the inherited list so the routes it matches beyond its ids are
// unaffected. The global is never mutated.
func TestDelegatedRuleKeepsInheritedListForOtherRoutes(t *testing.T) {
	global := mustParseDelegatedCR(t)
	rules := gjson.Parse(delegatedCRJSON).Get("_rules_").Array()
	if len(rules) != 3 {
		t.Fatalf("_rules_ entries = %d, want 3", len(rules))
	}

	var policy PluginConfig
	if err := parseOverrideRuleConfig(rules[1], global, &policy); err != nil {
		t.Fatalf("parseOverrideRuleConfig(policy entry): %v", err)
	}
	if _, ok := policy.DelegatedMcpServers["9"]; !ok {
		t.Errorf("the policy entry did not inherit the delegated ids: %v", policy.DelegatedMcpServers)
	}

	var delegated PluginConfig
	if err := parseOverrideRuleConfig(rules[2], global, &delegated); err != nil {
		t.Fatalf("parseOverrideRuleConfig(delegated entry): %v", err)
	}
	if got := delegated.UpstreamRequest.HeadersToRemove; len(got) != len(inheritedRemovals) {
		t.Errorf("delegated entry headers_to_remove = %v, want the inherited %v (its [] is scoped to its ids)",
			got, inheritedRemovals)
	}
	if _, ok := delegated.DelegatedMcpServers["9"]; !ok {
		t.Errorf("delegated entry ids = %v, want 9", delegated.DelegatedMcpServers)
	}
	if len(global.UpstreamRequest.HeadersToRemove) != len(inheritedRemovals) {
		t.Errorf("global list was mutated to %v", global.UpstreamRequest.HeadersToRemove)
	}
}

// The empty list is scoped to the delegated ids: a delegated route removes
// nothing, every other route keeps the configured list, whichever entry the
// SDK matched it under.
func TestResolveHeadersToRemove(t *testing.T) {
	global := mustParseDelegatedCR(t)
	rules := gjson.Parse(delegatedCRJSON).Get("_rules_").Array()
	var delegatedRule PluginConfig
	if err := parseOverrideRuleConfig(rules[2], global, &delegatedRule); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}

	cases := []struct {
		routeName string
		want      []string
	}{
		{"gpustack/mcp-server-9", nil},
		{"mcp-server-9", nil},
		{"gpustack/mcp-server-7", inheritedRemovals},
		{"gpustack/mcp-server-8", inheritedRemovals},
		{"gpustack/mcp-server-99", inheritedRemovals},
		// Ids match whole: 9 does not answer for 90 or 19.
		{"gpustack/mcp-server-90", inheritedRemovals},
		{"gpustack/mcp-server-19", inheritedRemovals},
		{"gpustack/mcp-server-hub-mcp", inheritedRemovals},
		{"gpustack/ai-route-route-42.internal", inheritedRemovals},
		{"gpustack/ai-route-route-42.fallback.internal", inheritedRemovals},
		{"gpustack/some-other-tenant-route", inheritedRemovals},
		{"", inheritedRemovals},
	}
	configs := []struct {
		name   string
		config PluginConfig
	}{
		{"policy entry", mustPolicyEntry(t, global, rules[1])},
		{"delegated entry", delegatedRule},
	}
	for _, c := range configs {
		t.Run(c.name, func(t *testing.T) {
			for _, tc := range cases {
				got := resolveHeadersToRemove(c.config, tc.routeName)
				if tc.want == nil {
					if got != nil {
						t.Errorf("%s: removals = %v, want none", tc.routeName, got)
					}
					continue
				}
				if strings.Join(got, ",") != strings.Join(tc.want, ",") {
					t.Errorf("%s: removals = %v, want %v", tc.routeName, got, tc.want)
				}
			}
		})
	}
}

func mustPolicyEntry(t *testing.T, global PluginConfig, raw gjson.Result) PluginConfig {
	t.Helper()
	var config PluginConfig
	if err := parseOverrideRuleConfig(raw, global, &config); err != nil {
		t.Fatalf("parseOverrideRuleConfig(policy entry): %v", err)
	}
	return config
}

// A deployment with no delegated server never resolves to an empty list.
func TestResolveHeadersToRemoveWithoutDelegatedServers(t *testing.T) {
	var config PluginConfig
	if err := parseGlobalConfig(gjson.Parse(
		`{"upstream_request": {"headers_to_remove": ["cookie"]}}`), &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	for _, routeName := range []string{"gpustack/mcp-server-9", "gpustack/mcp-server-7", "gpustack/ai-route-route-1.internal"} {
		if got := resolveHeadersToRemove(config, routeName); len(got) != 1 || got[0] != "cookie" {
			t.Errorf("%s: removals = %v, want [cookie]", routeName, got)
		}
	}
}

// End to end through the authorization call: on a delegated server's route the
// caller's cookie and x-api-key survive the rewrite and the consumer is still
// stamped; on a non-delegated MCP route both are stripped as before.
func TestDelegatedRouteKeepsCallerCredentialThroughAuthz(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		cases := []struct {
			routeName  string
			wantCookie bool
			wantKey    bool
		}{
			{"gpustack/mcp-server-9", true, true},
			{"gpustack/mcp-server-7", false, false},
			{"gpustack/mcp-server-99", false, false},
		}
		for _, tc := range cases {
			t.Run(tc.routeName, func(t *testing.T) {
				host, status := wasmtest.NewTestHost([]byte(delegatedCRJSON))
				if status != types.OnPluginStartStatusOK {
					t.Fatalf("plugin start: %v", status)
				}
				t.Cleanup(host.Reset)
				if err := host.SetRouteName(tc.routeName); err != nil {
					t.Fatal(err)
				}
				host.InitHttp()

				action := host.CallOnHttpRequestHeaders([][2]string{
					{":authority", "gateway"},
					{":method", "POST"},
					{":path", "/mcp/default/weather"},
					{"authorization", "Bearer gpustack_client"},
					{"x-api-key", "client-key"},
					{"cookie", "session=1"},
				})
				if action != types.HeaderStopAllIterationAndWatermark {
					t.Fatalf("request headers action = %v; want the authorization wait", action)
				}
				if calls := host.GetHttpCalloutAttributes(); len(calls) != 1 {
					t.Fatalf("authorization callouts = %d, want 1", len(calls))
				}
				host.CallOnHttpCall([][2]string{
					{":status", "200"},
					{"x-mse-consumer", "key.gpustack-7"},
				}, nil)

				headers := host.GetRequestHeaders()
				if _, ok := wasmtest.GetHeaderValue(headers, headerConsumer); !ok {
					t.Error("the consumer was not stamped")
				}
				_, hasCookie := wasmtest.GetHeaderValue(headers, headerCookie)
				_, hasKey := wasmtest.GetHeaderValue(headers, headerXAPIKey)
				if hasCookie != tc.wantCookie || hasKey != tc.wantKey {
					t.Errorf("cookie present %v, x-api-key present %v; want %v, %v",
						hasCookie, hasKey, tc.wantCookie, tc.wantKey)
				}
			})
		}
	})
}
