package main

import (
	"regexp"
	"testing"

	"github.com/tidwall/gjson"
)

// authedMcpConfig is an authed_mcp route whose one key carries the
// mcp_unrestricted flag, i.e. the shape the reconciler renders for a default
// MCP server: one match rule declaring the policy, like any model route.
func authedMcpConfig() PluginConfig {
	config := markerTestConfig()
	config.RouteMatchRegexes = []*regexp.Regexp{regexp.MustCompile(`^gpustack/mcp-server-`)}
	config.AccessPolicy = accessPolicyAuthedMcp
	config.LocalAuth.Keys = map[string]keyEntry{
		"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, McpUnrestricted: true},
	}
	return config
}

// The MCP request carries no x-higress-llm-model, which is exactly what makes
// plain `authed` decline to skip. authed_mcp drops that one requirement.
func TestAuthedMcpSkipsWithoutAModelHeader(t *testing.T) {
	consumer, ok := localSkipConsumer(authedMcpConfig(), unrestrictedTier1(), "", markerNow())
	if !ok {
		t.Fatal("an unrestricted key on an authed_mcp route must skip without a model header")
	}
	if want := "3192253c1f4a9b7e.gpustack-7"; consumer != want {
		t.Errorf("consumer = %q, want %q", consumer, want)
	}
}

func TestAuthedMcpDeclines(t *testing.T) {
	expired := int64(vectorMarkerExp - 3600)

	cases := []struct {
		name   string
		config func() PluginConfig
		id     identity
		why    string
	}{
		{
			name: "key is not flagged",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.LocalAuth.Keys = map[string]keyEntry{
					"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7},
				}
				return c
			},
			id:  unrestrictedTier1(),
			why: "an unflagged key may name allowed_model_names or lack the mcp scope",
		},
		{
			name: "key carries only the inference bit",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.LocalAuth.Keys = map[string]keyEntry{
					"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, Unrestricted: true},
				}
				return c
			},
			id:  unrestrictedTier1(),
			why: "unrestricted is the inference scope; an inference-only key must not bypass the mcp scope",
		},
		{
			name: "key is gone from the table",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.LocalAuth.Keys = map[string]keyEntry{}
				return c
			},
			id:  unrestrictedTier1(),
			why: "revocation travels as absence",
		},
		{
			name: "entry has expired",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.LocalAuth.Keys = map[string]keyEntry{
					"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, McpUnrestricted: true, Exp: &expired},
				}
				return c
			},
			id:  unrestrictedTier1(),
			why: "a flag on a dead entry is still a dead entry",
		},
		{
			name:   "identity unresolved",
			config: authedMcpConfig,
			id:     identity{State: identityUnresolved},
			why:    "there is no key to read the flag from",
		},
		{
			name:   "identity names nobody",
			config: authedMcpConfig,
			id:     identity{State: identityResolved, Anonymous: true},
			why:    "an authed route has no anonymous callers",
		},
		{
			name: "no rule declares a policy",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.AccessPolicy = ""
				return c
			},
			id:  unrestrictedTier1(),
			why: "a route with no rule -- or one dropped by the CR budget -- authorizes at the server",
		},
		{
			name: "policy is allowed_principals",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.AccessPolicy = "allowed_principals"
				return c
			},
			id:  unrestrictedTier1(),
			why: "the grants live on the server; the gateway holds no copy",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if consumer, ok := localSkipConsumer(tc.config(), tc.id, "", markerNow()); ok {
				t.Errorf("skipped with consumer %q, but should have called the server. %s", consumer, tc.why)
			}
		})
	}
}

// The two route families read two different bits on the same entry. An
// inference-only key keeps its model-route skip and pays a round trip on MCP;
// an mcp-only key is the mirror image. Reading one bit for both families would
// let whichever scope a key lacks ride the skip granted for the other.
func TestAuthedMcpAndModelRoutesReadDifferentBits(t *testing.T) {
	// One key entry carrying only the mcp bit, seen under each family's policy.
	mcpBit := authedMcpConfig()
	mcpBitOnAModelRoute := authedMcpConfig()
	mcpBitOnAModelRoute.AccessPolicy = accessPolicyAuthed

	// One key entry carrying only the inference bit, likewise.
	modelBit := authedMcpConfig()
	modelBit.LocalAuth.Keys = map[string]keyEntry{
		"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, Unrestricted: true},
	}
	modelBitOnAnMcpRoute := modelBit
	modelBit.AccessPolicy = accessPolicyAuthed

	if _, ok := localSkipConsumer(mcpBit, unrestrictedTier1(), "", markerNow()); !ok {
		t.Error("an mcp_unrestricted key did not skip on an authed_mcp route")
	}
	if _, ok := localSkipConsumer(mcpBitOnAModelRoute, unrestrictedTier1(), "my-org/qwen3-8b", markerNow()); ok {
		t.Error("an mcp_unrestricted key skipped a model route on the strength of the mcp bit")
	}
	if _, ok := localSkipConsumer(modelBit, unrestrictedTier1(), "my-org/qwen3-8b", markerNow()); !ok {
		t.Error("an unrestricted key did not skip on an authed model route")
	}
	if _, ok := localSkipConsumer(modelBitOnAnMcpRoute, unrestrictedTier1(), "", markerNow()); ok {
		t.Error("an inference-only key skipped an authed_mcp route on the strength of the model bit")
	}
}

// A refs identity is named by a marker or a cache hit, both of which can land
// on an MCP route's skip decision. The mcp bit therefore has to be readable
// from refs as well, or a deployment with GATEWAY_AUTH_ALLOW_CUSTOM_KEYS off
// would lose the skip entirely.
func TestAuthedMcpReadsTheFlagFromRefs(t *testing.T) {
	config := authedMcpConfig()
	config.LocalAuth.Refs = map[string]refEntry{"58": {McpUnrestricted: true}}
	id := identity{State: identityResolved, Source: sourceCache,
		Ref: "58", Consumer: "custom-consumer.gpustack-9"}

	consumer, ok := localSkipConsumer(config, id, "", markerNow())
	if !ok || consumer != "custom-consumer.gpustack-9" {
		t.Errorf("ok=%v consumer=%q; an mcp_unrestricted refs identity must skip and replay its consumer", ok, consumer)
	}

	config.LocalAuth.Refs = map[string]refEntry{"58": {Unrestricted: true}}
	if _, ok := localSkipConsumer(config, id, "", markerNow()); ok {
		t.Error("an inference-only refs entry skipped an authed_mcp route")
	}
}

// The policy arrives the way every route policy does: on a rule. The global
// block still drops a bare access_policy, and a rule declaring authed_mcp
// parses to the constant the skip switch reads.
func TestAuthedMcpPolicyFromRule(t *testing.T) {
	var global PluginConfig
	raw := gjson.Parse(`{
		"route_match_regexes": ["^gpustack/mcp-server-"],
		"access_policy": "authed_mcp"
	}`)
	if err := parseGlobalConfig(raw, &global); err != nil {
		t.Fatalf("parseGlobalConfig: %v", err)
	}
	if global.AccessPolicy != "" || !global.AccessPolicyInGlobalBlock {
		t.Fatal("a global access_policy must be dropped and reported")
	}

	var rule PluginConfig
	if err := parseOverrideRuleConfig(gjson.Parse(`{"access_policy": "authed_mcp"}`), global, &rule); err != nil {
		t.Fatalf("parseOverrideRuleConfig: %v", err)
	}
	if rule.AccessPolicy != accessPolicyAuthedMcp {
		t.Fatalf("rule policy = %q, want %q", rule.AccessPolicy, accessPolicyAuthedMcp)
	}
}

// hubAuthedConfig lists the hub under the pseudo id its ingress implies. The
// reconciler renders the id the same way it renders a provider's, so the
// plugin has no path special case to exercise.
func hubAuthedConfig() PluginConfig {
	config := authedMcpConfig()
	config.AccessPolicy = ""
	config.AuthedMcpServers = map[string]struct{}{"hub-mcp": {}}
	return config
}

// The hub has no server row, so the reconciler carries it in the flattened
// list under the id its route name yields. An explicit rule or the other list
// still wins, exactly as on a provider route.
func TestHubPathResolvesToAuthedMcp(t *testing.T) {
	cases := []struct {
		name      string
		config    func() PluginConfig
		routeName string
		want      string
	}{
		{
			name:      "the hub pseudo id is listed",
			config:    hubAuthedConfig,
			routeName: "gpustack/mcp-server-hub-mcp",
			want:      accessPolicyAuthedMcp,
		},
		{
			name:      "the bare route name resolves too",
			config:    hubAuthedConfig,
			routeName: "mcp-server-hub-mcp",
			want:      accessPolicyAuthedMcp,
		},
		{
			name: "an unlisted hub asks the server",
			config: func() PluginConfig {
				config := authedMcpConfig()
				config.AccessPolicy = ""
				return config
			},
			routeName: "gpustack/mcp-server-hub-mcp",
			want:      "",
		},
		{
			name: "a provider id is unaffected",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.AccessPolicy = ""
				return c
			},
			routeName: "gpustack/mcp-server-99",
			want:      "",
		},
		{
			name: "an explicit rule policy wins",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.AccessPolicy = accessPolicyPublic
				return c
			},
			routeName: "gpustack/mcp-server-hub-mcp",
			want:      accessPolicyPublic,
		},
		{
			name: "a flattened list policy wins",
			config: func() PluginConfig {
				c := authedMcpConfig()
				c.AccessPolicy = ""
				c.PublicMcpServers = map[string]struct{}{"hub-mcp": {}}
				return c
			},
			routeName: "gpustack/mcp-server-hub-mcp",
			want:      accessPolicyPublic,
		},
		{
			name: "a conflicting membership asks the server",
			config: func() PluginConfig {
				config := hubAuthedConfig()
				config.PublicMcpServers = map[string]struct{}{"hub-mcp": {}}
				return config
			},
			routeName: "gpustack/mcp-server-hub-mcp",
			want:      "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveAccessPolicy(tc.config(), tc.routeName); got != tc.want {
				t.Errorf("resolveAccessPolicy(%q) = %q, want %q", tc.routeName, got, tc.want)
			}
		})
	}
}

// The hub's local skip reads the mcp bit, never the inference bit: the hub
// authorizes the caller's scope alone, and an inference-only key must still
// reach /token-auth.
func TestHubSkipUsesTheMcpBit(t *testing.T) {
	hub := authedMcpConfig()
	hub.AccessPolicy = ""
	hub.AuthedMcpServers = map[string]struct{}{"hub-mcp": {}}
	hub.AccessPolicy = resolveAccessPolicy(hub, "gpustack/mcp-server-hub-mcp")
	if hub.AccessPolicy != accessPolicyAuthedMcp {
		t.Fatalf("hub policy = %q, want %q", hub.AccessPolicy, accessPolicyAuthedMcp)
	}
	if _, ok := localSkipConsumer(hub, unrestrictedTier1(), "", markerNow()); !ok {
		t.Error("an mcp_unrestricted key did not skip the hub's authorization call")
	}

	hub.LocalAuth.Keys = map[string]keyEntry{
		"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, Unrestricted: true},
	}
	if _, ok := localSkipConsumer(hub, unrestrictedTier1(), "", markerNow()); ok {
		t.Error("an inference-only key skipped the hub's authorization call")
	}
}
