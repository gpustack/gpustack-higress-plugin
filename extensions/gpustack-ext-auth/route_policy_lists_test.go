package main

import (
	"regexp"
	"testing"

	"github.com/tidwall/gjson"
)

// flattenedConfig carries all four id lists, the shape the reconciler renders
// inside `_rules_` entries selected by `_match_route_prefix_`. One key with
// both scope bits, so either family's resolved policy can be exercised through
// the skip.
func flattenedConfig() PluginConfig {
	config := markerTestConfig()
	config.RouteMatchRegexes = []*regexp.Regexp{
		regexp.MustCompile(`^gpustack/ai-route-route-`),
		regexp.MustCompile(`^gpustack/mcp-server-`),
	}
	config.PublicRoutes = map[string]struct{}{"42": {}}
	config.AuthedRoutes = map[string]struct{}{"43": {}}
	config.AuthedMcpServers = map[string]struct{}{"7": {}}
	config.PublicMcpServers = map[string]struct{}{"8": {}}
	config.LocalAuth.Keys = map[string]keyEntry{
		"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, Unrestricted: true, McpUnrestricted: true},
	}
	return config
}

func TestRoutePolicyFromLists(t *testing.T) {
	config := flattenedConfig()
	cases := []struct {
		routeName string
		want      string
	}{
		{"gpustack/ai-route-route-42.internal", accessPolicyPublic},
		{"gpustack/ai-route-route-42.fallback.internal", accessPolicyPublic},
		{"gpustack/ai-route-route-43.internal", accessPolicyAuthed},
		{"gpustack/ai-route-route-43.fallback.internal", accessPolicyAuthed},
		{"gpustack/mcp-server-7", accessPolicyAuthedMcp},
		{"gpustack/mcp-server-8", accessPolicyPublic},
		// Unlisted ids and foreign names yield no policy: the server decides.
		{"gpustack/ai-route-route-99.internal", ""},
		{"gpustack/mcp-server-99", ""},
		{"gpustack/some-other-tenant-route", ""},
		// Ids match exactly, not by prefix: 7 must not answer for 77.
		{"gpustack/mcp-server-77", ""},
		// Bare names (no namespace) resolve too.
		{"ai-route-route-42.internal", accessPolicyPublic},
		{"mcp-server-7", accessPolicyAuthedMcp},
		// An empty id names nothing.
		{"gpustack/ai-route-route-.internal", ""},
		{"gpustack/mcp-server-", ""},
	}
	for _, tc := range cases {
		t.Run(tc.routeName, func(t *testing.T) {
			if got := effectiveAccessPolicy(config, tc.routeName); got != tc.want {
				t.Errorf("effectiveAccessPolicy(%q) = %q, want %q", tc.routeName, got, tc.want)
			}
		})
	}
}

// An explicit rule access_policy beats the lists, which is what keeps the
// per-route matchRules mode working unchanged when both are present.
func TestRulePolicyWinsOverFlattenedLists(t *testing.T) {
	config := flattenedConfig()
	config.AccessPolicy = "allowed_principals"
	if got := effectiveAccessPolicy(config, "gpustack/mcp-server-7"); got != "allowed_principals" {
		t.Fatalf("rule policy = %q, want allowed_principals", got)
	}
	if _, ok := localSkipConsumer(config, unrestrictedTier1(), "", markerNow()); ok {
		t.Error("allowed_principals skipped the authorization call")
	}
}

// The old mode is untouched: a config with only a rule access_policy and no
// lists resolves to it regardless of the route name.
func TestMatchRulesModeUnchangedWithoutLists(t *testing.T) {
	config := markerTestConfig()
	config.AccessPolicy = accessPolicyAuthed
	if got := effectiveAccessPolicy(config, "gpustack/ai-route-route-43.internal"); got != accessPolicyAuthed {
		t.Errorf("effectiveAccessPolicy = %q, want %q", got, accessPolicyAuthed)
	}
}

// A listed id grants the skip; an unlisted one -- like a CR-budget drop --
// declines, so truncation costs a round trip, never a bypass.
func TestFlattenedTruncationSafety(t *testing.T) {
	config := flattenedConfig()
	// Resolve both from the pristine config: effectiveAccessPolicy returns an
	// explicit AccessPolicy first, so assigning before the second resolve would
	// short-circuit it. Each real request starts from a fresh matched config.
	listed := effectiveAccessPolicy(config, "gpustack/mcp-server-7")
	unlisted := effectiveAccessPolicy(config, "gpustack/mcp-server-99")

	config.AccessPolicy = listed
	if _, ok := localSkipConsumer(config, unrestrictedTier1(), "", markerNow()); !ok {
		t.Fatal("a listed MCP server with an unrestricted key must skip")
	}
	config.AccessPolicy = unlisted
	if _, ok := localSkipConsumer(config, unrestrictedTier1(), "", markerNow()); ok {
		t.Error("an unlisted MCP server skipped the authorization call")
	}
}

func TestParseFlattenedLists(t *testing.T) {
	var config PluginConfig
	raw := gjson.Parse(`{
		"route_match_regexes": ["^gpustack/ai-route-route-", "^gpustack/mcp-server-"],
		"public_routes": ["42"],
		"authed_routes": [43],
		"authed_mcp_servers": ["7"],
		"public_mcp_servers": [8]
	}`)
	if err := parseGlobalConfig(raw, &config); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	for _, tc := range []struct {
		routeName string
		want      string
	}{
		{"gpustack/ai-route-route-42.internal", accessPolicyPublic},
		{"gpustack/ai-route-route-43.internal", accessPolicyAuthed},
		{"gpustack/mcp-server-7", accessPolicyAuthedMcp},
		{"gpustack/mcp-server-8", accessPolicyPublic},
	} {
		if got := effectiveAccessPolicy(config, tc.routeName); got != tc.want {
			t.Errorf("effectiveAccessPolicy(%q) = %q, want %q", tc.routeName, got, tc.want)
		}
	}
}

func TestParseFlattenedListsRejectsEmptyEntries(t *testing.T) {
	for _, field := range []string{"public_routes", "authed_routes", "authed_mcp_servers", "public_mcp_servers"} {
		for _, bad := range []string{`[""]`, `[null]`} {
			var config PluginConfig
			json := `{"` + field + `": ` + bad + `}`
			if err := parseGlobalConfig(gjson.Parse(json), &config); err == nil {
				t.Errorf("parseGlobalConfig accepted %s = %s", field, bad)
			}
		}
	}
}

// A rule redeclaring a list replaces it rather than extending it, and the
// replacement must not reach back into the global set.
func TestFlattenedListsRuleReplacement(t *testing.T) {
	var global PluginConfig
	raw := gjson.Parse(`{
		"route_match_regexes": ["^gpustack/mcp-server-"],
		"authed_mcp_servers": ["7"]
	}`)
	if err := parseGlobalConfig(raw, &global); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}

	var narrowed PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"authed_mcp_servers": []}`), global, &narrowed); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if len(narrowed.AuthedMcpServers) != 0 {
		t.Fatalf("narrowed list = %d entries, want 0", len(narrowed.AuthedMcpServers))
	}
	if got := effectiveAccessPolicy(narrowed, "gpustack/mcp-server-7"); got != "" {
		t.Errorf("effectiveAccessPolicy after narrowing = %q, want none", got)
	}
	if len(global.AuthedMcpServers) != 1 {
		t.Fatal("the rule's replacement mutated the global list")
	}

	var inherited PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{}`), global, &inherited); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if got := effectiveAccessPolicy(inherited, "gpustack/mcp-server-7"); got != accessPolicyAuthedMcp {
		t.Errorf("effectiveAccessPolicy on an inheriting rule = %q, want %q", got, accessPolicyAuthedMcp)
	}
}

// An id in both of a family's lists is a conflict: it yields no policy, so the
// server decides, rather than granting the less restrictive (public) member
// and locally allowing an anonymous request on a route also declared authed.
func TestFlattenedConflictingMembershipAsksServer(t *testing.T) {
	config := flattenedConfig()
	config.PublicRoutes["43"] = struct{}{}    // 43 is already in AuthedRoutes
	config.PublicMcpServers["7"] = struct{}{} // 7 is already in AuthedMcpServers

	if got := effectiveAccessPolicy(config, "gpustack/ai-route-route-43.internal"); got != "" {
		t.Errorf("conflicting model id resolved to %q, want none", got)
	}
	if got := effectiveAccessPolicy(config, "gpustack/mcp-server-7"); got != "" {
		t.Errorf("conflicting MCP id resolved to %q, want none", got)
	}
	// The conflict must not grant the public skip to an anonymous caller.
	config.AccessPolicy = effectiveAccessPolicy(config, "gpustack/ai-route-route-43.internal")
	anon := identity{State: identityResolved, Source: sourceAnonymous, Anonymous: true}
	if _, ok := localSkipConsumer(config, anon, "my-org/qwen3-8b", markerNow()); ok {
		t.Error("a conflicting model id granted the public skip to an anonymous caller")
	}
}

// The conflict can arise from a merge: a global list inherited alongside a
// rule that redeclares the other list with the same id.
func TestFlattenedConflictFromGlobalRuleMerge(t *testing.T) {
	var global PluginConfig
	raw := gjson.Parse(`{
		"route_match_regexes": ["^gpustack/ai-route-route-"],
		"public_routes": ["42"]
	}`)
	if err := parseGlobalConfig(raw, &global); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	var merged PluginConfig
	rule := gjson.Parse(`{"authed_routes": ["42"]}`)
	if err := parseOverrideRuleConfig(rule, global, &merged); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if got := effectiveAccessPolicy(merged, "gpustack/ai-route-route-42.internal"); got != "" {
		t.Errorf("merged conflict resolved to %q, want none", got)
	}
}
