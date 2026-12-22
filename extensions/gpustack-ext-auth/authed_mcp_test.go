package main

import (
	"regexp"
	"testing"

	"github.com/tidwall/gjson"
)

// authedMcpConfig is an authed_mcp route whose one key carries the
// unrestricted flag, i.e. the shape the reconciler renders for a default
// MCP server: one match rule declaring the policy, like any model route.
func authedMcpConfig() PluginConfig {
	config := markerTestConfig()
	config.RouteMatchRegexes = []*regexp.Regexp{regexp.MustCompile(`^gpustack/mcp-server-`)}
	config.AccessPolicy = accessPolicyAuthedMcp
	config.LocalAuth.Keys = map[string]keyEntry{
		"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, Unrestricted: true},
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
			why: "an unflagged key may name allowed_model_names or lack inference scope",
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
					"3192253c1f4a9b7e": {Digest: vectorDigest, UserID: 7, Unrestricted: true, Exp: &expired},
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
