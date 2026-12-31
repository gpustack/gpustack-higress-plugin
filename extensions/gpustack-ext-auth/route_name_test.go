// GPUStack-local tests (no upstream counterpart): forwarding the matched
// Envoy route_name on the authorization call to /token-auth.

package main

import (
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

func TestBuildAuthzRequestHeadersSendsTheRouteName(t *testing.T) {
	cases := []struct {
		name      string
		routeName string
	}{
		{
			name:      "namespaced model route",
			routeName: "gpustack/ai-route-route-42.internal",
		},
		{
			name:      "namespaced model fallback route",
			routeName: "gpustack/ai-route-route-42.fallback.internal",
		},
		{
			name:      "bare route without namespace prefix",
			routeName: "ai-route-route-42.internal",
		},
		{
			name:      "namespaced MCP provider route",
			routeName: "gpustack/mcp-server-7",
		},
		{
			name:      "namespaced MCP hub route",
			routeName: "gpustack/mcp-server-hub-mcp",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := testRequestInfo
			info.RouteName = tc.routeName

			got := buildAuthzRequestHeaders(testConfig(t), info, nil, identity{State: identityUnresolved}, testConn)

			values := got.Values(headerRouteName)
			if len(values) != 1 || values[0] != tc.routeName {
				t.Fatalf("%s = %v, want [%q]", headerRouteName, values, tc.routeName)
			}
		})
	}
}

func TestBuildAuthzRequestHeadersOmitsEmptyRouteName(t *testing.T) {
	config := testConfig(t)
	// Widen allowed_headers so a client-supplied copy would otherwise cross to
	// the server if empty routeName failed to clear it.
	config.Authz.AllowedHeaders = mustHeaderMatcher(t, `[{"prefix":"x-"}]`)

	info := testRequestInfo
	info.RouteName = ""

	got := buildAuthzRequestHeaders(config, info, [][2]string{
		{headerRouteName, "gpustack/ai-route-route-999.internal"},
	}, identity{State: identityUnresolved}, testConn)

	if values := got.Values(headerRouteName); len(values) != 0 {
		t.Fatalf("%s = %v, want omitted when route_name is empty", headerRouteName, values)
	}
}

func TestBuildAuthzRequestHeadersOverwritesClientSuppliedRouteName(t *testing.T) {
	config := testConfig(t)
	// Widen allowed_headers so the client copy would otherwise be carried through.
	config.Authz.AllowedHeaders = mustHeaderMatcher(t, `[{"prefix":"x-"}]`)

	info := testRequestInfo
	info.RouteName = "gpustack/mcp-server-7"

	got := buildAuthzRequestHeaders(config, info, [][2]string{
		{headerRouteName, "gpustack/ai-route-route-1.internal"},
		{"X-GPUStack-Route-Name", "gpustack/mcp-server-999"},
	}, identity{State: identityUnresolved}, testConn)

	if values := got.Values(headerRouteName); len(values) != 1 || values[0] != info.RouteName {
		t.Fatalf("a client-supplied route name reached the server: %v, want [%q]", values, info.RouteName)
	}
}

// Internal plugin-to-/token-auth headers live only on the authorization call
// and must never be relayed from an authorization response onto the upstream
// request, even when allowed_upstream_headers matches every header.
func TestRelayResponseHeaderExcludesInternalAuthzHeaders(t *testing.T) {
	config := testConfig(t)
	config.Authz.AllowedUpstreamHeaders = mustHeaderMatcher(t, `[{"regex":".*"}]`)

	for _, name := range []string{
		headerRouteName,
		"X-GPUStack-Route-Name",
		headerDownstreamConn,
		headerAccessKey,
		headerKeyRef,
	} {
		if relayResponseHeader(config, name) {
			t.Errorf("relayResponseHeader(%q) = true with wildcard allowed_upstream_headers, want false", name)
		}
	}

	for _, name := range []string{
		headerConsumer,
		headerRequestPriority,
		headerAPIKeyID,
	} {
		if !relayResponseHeader(config, name) {
			t.Errorf("relayResponseHeader(%q) = false, want true", name)
		}
	}
}

// End-to-end through onHttpRequestHeaders and CallOnHttpCall with a wildcard
// allowed_upstream_headers matcher: internal authz-only headers returned on the
// authorization response never reach the upstream request, while consumer,
// request priority, and api-key-id do.
func TestHostWildcardAllowedUpstreamHeadersExcludesInternalAuthzHeaders(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host, status := wasmtest.NewTestHost([]byte(`{
			"route_match_regexes": ["^gpustack/ai-route-route-"],
			"local_auth": {"enabled": true, "keys": {}, "refs": {}},
			"authz": {
				"endpoint": {"service_name": "gpustack", "service_port": 80, "path": "/token-auth"},
				"authorization_response": {
					"allowed_upstream_headers": [{"regex": ".*"}]
				}
			},
			"upstream_request": {"headers_to_remove": []}
		}`))
		if status != types.OnPluginStartStatusOK {
			t.Fatalf("plugin start: %v", status)
		}
		t.Cleanup(host.Reset)
		host.InitHttp()
		if err := host.SetRouteName("gpustack/ai-route-route-99.internal"); err != nil {
			t.Fatal(err)
		}

		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{"authorization", "Bearer gpustack_ffffffffffffffff_" + vectorSecret},
		})
		if action != types.HeaderStopAllIterationAndWatermark {
			t.Fatalf("request headers action = %v; want authorization wait", action)
		}

		host.CallOnHttpCall([][2]string{
			{":status", "200"},
			{headerRouteName, "gpustack/ai-route-route-99.internal"},
			{headerDownstreamConn, "10.42.0.1:64586"},
			{headerAccessKey, "3192253c1f4a9b7e"},
			{headerKeyRef, "58"},
			{headerConsumer, "key.gpustack-7"},
			{headerRequestPriority, "20"},
			{headerAPIKeyID, "58"},
		}, nil)

		upstream := host.GetRequestHeaders()
		for _, blocked := range []string{
			headerRouteName,
			headerDownstreamConn,
			headerAccessKey,
			headerKeyRef,
		} {
			if vals := headerValuesIgnoreCase(upstream, blocked); len(vals) != 0 {
				t.Errorf("upstream request leaked internal header %s = %v, want absent", blocked, vals)
			}
		}

		for name, want := range map[string]string{
			headerConsumer:        "key.gpustack-7",
			headerRequestPriority: "20",
			headerAPIKeyID:        "58",
		} {
			vals := headerValuesIgnoreCase(upstream, name)
			if len(vals) != 1 || vals[0] != want {
				t.Errorf("upstream request header %s = %v, want [%q]", name, vals, want)
			}
		}
	})
}

const routeNameHostCRJSON = `{
  "route_match_regexes": ["^gpustack/ai-route-route-", "^gpustack/mcp-server-"],
  "local_auth": {
    "enabled": true,
    "keys": {
      "3192253c1f4a9b7e": {"digest": "` + vectorDigest + `", "user_id": 7, "unrestricted": true, "mcp_unrestricted": true}
    },
    "refs": {}
  },
  "authz": {
    "endpoint": {"service_name": "gpustack", "service_port": 80, "path": "/token-auth"},
    "authorization_request": {
      "allowed_headers": [{"prefix": "x-"}],
      "headers_to_add": {"X-GPUStack-Auth-Token": "derived-token"}
    }
  },
  "upstream_request": {"headers_to_remove": ["cookie"]},
  "_rules_": [
    {
      "_match_route_prefix_": ["gpustack/ai-route-route-"],
      "authed_routes": ["42"]
    }
  ]
}`

func newRouteNameHost(t *testing.T, routeName string) wasmtest.TestHost {
	t.Helper()
	host, status := wasmtest.NewTestHost([]byte(routeNameHostCRJSON))
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	t.Cleanup(host.Reset)
	host.InitHttp()
	if routeName != "" {
		if err := host.SetRouteName(routeName); err != nil {
			t.Fatal(err)
		}
	}
	return host
}

func headerValuesIgnoreCase(headers [][2]string, name string) []string {
	var out []string
	for _, h := range headers {
		if strings.EqualFold(h[0], name) {
			out = append(out, h[1])
		}
	}
	return out
}

// End-to-end through onHttpRequestHeaders: a matched route sends the raw
// route_name on the /token-auth callout, never adds it to the downstream or
// upstream request headers, and leaves it off the downstream rejection headers.
func TestHostForwardsRouteNameOnlyOnAuthzCall(t *testing.T) {
	cases := []struct {
		name      string
		routeName string
		path      string
	}{
		{
			name:      "restricted model route",
			routeName: "gpustack/ai-route-route-99.internal",
			path:      "/v1/chat/completions",
		},
		{
			name:      "restricted MCP provider route",
			routeName: "gpustack/mcp-server-7",
			path:      "/mcp/default/weather",
		},
		{
			name:      "MCP hub route",
			routeName: "gpustack/mcp-server-hub-mcp",
			path:      "/mcp-hub",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wasmtest.RunGoTest(t, func(t *testing.T) {
				host := newRouteNameHost(t, tc.routeName)
				action := host.CallOnHttpRequestHeaders([][2]string{
					{":authority", "gateway"},
					{":method", "POST"},
					{":path", tc.path},
					{"authorization", "Bearer gpustack_ffffffffffffffff_" + vectorSecret},
				})
				if action != types.HeaderStopAllIterationAndWatermark {
					t.Fatalf("request headers action = %v; want authorization wait", action)
				}

				calls := host.GetHttpCalloutAttributes()
				if len(calls) != 1 {
					t.Fatalf("authorization callouts = %d, want 1", len(calls))
				}
				got := headerValuesIgnoreCase(calls[0].Headers, headerRouteName)
				if len(got) != 1 || got[0] != tc.routeName {
					t.Fatalf("authz callout %s = %v, want [%q]", headerRouteName, got, tc.routeName)
				}

				// Must be absent from the downstream request headers while paused.
				if vals := headerValuesIgnoreCase(host.GetRequestHeaders(), headerRouteName); len(vals) != 0 {
					t.Errorf("downstream request headers carried %s = %v, want absent", headerRouteName, vals)
				}

				// Authorize (even if the server echoes the header back) and verify it
				// stays absent from the upstream request headers.
				host.CallOnHttpCall([][2]string{
					{":status", "200"},
					{"x-mse-consumer", "key.gpustack-7"},
					{headerRouteName, tc.routeName},
				}, nil)
				if vals := headerValuesIgnoreCase(host.GetRequestHeaders(), headerRouteName); len(vals) != 0 {
					t.Errorf("upstream request headers carried %s = %v, want absent", headerRouteName, vals)
				}
			})
		})
	}
}

// A client-supplied x-gpustack-route-name on the inbound request must be
// overwritten on the /token-auth callout, even when allowed_headers matches x-*.
func TestHostOverwritesClientSuppliedRouteNameOnAuthzCall(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		const matchedRoute = "gpustack/mcp-server-7"
		host := newRouteNameHost(t, matchedRoute)

		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"authorization", "Bearer gpustack_ffffffffffffffff_" + vectorSecret},
			{headerRouteName, "gpustack/ai-route-route-42.internal"},
		})
		if action != types.HeaderStopAllIterationAndWatermark {
			t.Fatalf("request headers action = %v; want authorization wait", action)
		}

		calls := host.GetHttpCalloutAttributes()
		if len(calls) != 1 {
			t.Fatalf("authorization callouts = %d, want 1", len(calls))
		}
		got := headerValuesIgnoreCase(calls[0].Headers, headerRouteName)
		if len(got) != 1 || got[0] != matchedRoute {
			t.Fatalf("authz callout %s = %v, want [%q]", headerRouteName, got, matchedRoute)
		}
	})
}

// Requests with no route name do not match route_match_regexes, make no
// authorization call, and never receive the header.
func TestHostNoRouteNameSkipsAndAddsNoHeader(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newRouteNameHost(t, "")

		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{"authorization", "Bearer gpustack_ffffffffffffffff_" + vectorSecret},
		})
		if action != types.ActionContinue {
			t.Fatalf("request headers action = %v; want ActionContinue", action)
		}
		if calls := host.GetHttpCalloutAttributes(); len(calls) != 0 {
			t.Fatalf("authorization callouts = %d, want 0", len(calls))
		}
		if vals := headerValuesIgnoreCase(host.GetRequestHeaders(), headerRouteName); len(vals) != 0 {
			t.Errorf("request headers carried %s = %v, want absent", headerRouteName, vals)
		}
	})
}

// Requests served by the local skip make no authorization call and never add
// x-gpustack-route-name to the upstream request headers.
func TestHostLocalSkipAddsNoRouteNameHeader(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newRouteNameHost(t, "gpustack/ai-route-route-42.internal")

		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/v1/chat/completions"},
			{"authorization", "Bearer gpustack_3192253c1f4a9b7e_" + vectorSecret},
			{"x-higress-llm-model", "my-org/qwen3-8b"},
		})
		if action != types.ActionContinue {
			t.Fatalf("request headers action = %v; want ActionContinue (local skip)", action)
		}
		if calls := host.GetHttpCalloutAttributes(); len(calls) != 0 {
			t.Fatalf("authorization callouts = %d, want 0", len(calls))
		}
		if vals := headerValuesIgnoreCase(host.GetRequestHeaders(), headerRouteName); len(vals) != 0 {
			t.Errorf("upstream request headers carried %s = %v, want absent", headerRouteName, vals)
		}
	})
}
