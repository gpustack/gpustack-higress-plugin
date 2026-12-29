package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// hostConfigJSON is the plugin-side global config: the route gate, the
// server's credential and its tool table.
const hostConfigJSON = `{
  "route_match_regexes": ["^gpustack/mcp-server-"],
  "auth": {"type": "bearer", "token": "upstream-secret"},
  "tools": [
    {"name": "lookup", "enabled": true, "policy": "authed"},
    {"name": "secret", "enabled": true, "policy": "allowed_principals", "users": [9]}
  ]
}`

func newHost(t *testing.T, config string) wasmtest.TestHost {
	return newHostAt(t, config, "gpustack/mcp-server-7")
}

// newHostAt is newHost for a specific route name. The hub has its own ingress
// (`mcp-server-hub-mcp`), and the plugin's behavior depends on which family
// the route belongs to.
func newHostAt(t *testing.T, config, routeName string) wasmtest.TestHost {
	t.Helper()
	host, status := wasmtest.NewTestHost([]byte(config))
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	t.Cleanup(host.Reset)
	if err := host.SetRouteName(routeName); err != nil {
		t.Fatal(err)
	}
	host.InitHttp()
	return host
}

func headerValue(headers [][2]string, name string) (string, bool) {
	for _, h := range headers {
		if strings.EqualFold(h[0], name) {
			return h[1], true
		}
	}
	return "", false
}

func mustHeader(t *testing.T, headers [][2]string, name, want string) {
	t.Helper()
	got, ok := headerValue(headers, name)
	if !ok || got != want {
		t.Errorf("%s = %q (present %v), want %q", name, got, ok, want)
	}
}

func mustNotHaveHeader(t *testing.T, headers [][2]string, name string) {
	t.Helper()
	if got, ok := headerValue(headers, name); ok {
		t.Errorf("%s = %q, want absent", name, got)
	}
}

func toolsCall(name string) []byte {
	return []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `"}}`)
}

// A tools/call is admitted only after the tool verdict, and the request that
// leaves carries the upstream credential instead of the caller's.
func TestInjectsCredentialAndAllowsTool(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, hostConfigJSON)
		if a := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"content-type", "application/json"},
			{"authorization", "Bearer gpustack_client"},
			{"x-api-key", "client-key"},
			{"cookie", "session=1"},
			{"x-mse-consumer", "key.gpustack-7"},
			{"x-gpustack-mcp-server", "999"},
		}); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		if a := host.CallOnHttpRequestBody(toolsCall("lookup")); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}

		headers := host.GetRequestHeaders()
		mustHeader(t, headers, "authorization", "Bearer upstream-secret")
		mustNotHaveHeader(t, headers, "x-api-key")
		mustNotHaveHeader(t, headers, "cookie")
		mustHeader(t, headers, headerMCPServer, "7")
		mustHeader(t, headers, headerMCPTool, "lookup")
		mustHeader(t, headers, headerMCPDecision, "allowed")
	})
}

// upstreamPathConfig is a provider rule whose server lives at /api/mcp.
const upstreamPathConfig = `{
	"route_match_regexes": ["^gpustack/mcp-server-"],
	"auth": {"type": "none"},
	"tools": [{"name": "lookup", "enabled": true, "policy": "public"}],
	"upstream_path": "/api/mcp"
}`

// The provider's endpoint path is the plugin's to apply: the Ingress carries
// no rewrite-target, so the public path the client sent reaches this plugin
// and the upstream receives the server's own path, with the query kept. The
// body phase injects the credential and must not touch the path again.
func TestUpstreamPathIsRewrittenWithQuery(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, upstreamPathConfig)
		headers := [][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather?protocol=2025-03-26"},
			{"content-type", "application/json"},
			{"x-mse-consumer", "key.gpustack-7"},
		}
		if a := host.CallOnHttpRequestHeaders(headers); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		mustHeader(t, host.GetRequestHeaders(), ":path", "/api/mcp?protocol=2025-03-26")
		if a := host.CallOnHttpRequestBody(toolsCall("lookup")); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		mustHeader(t, host.GetRequestHeaders(), ":path", "/api/mcp?protocol=2025-03-26")
		mustHeader(t, host.GetRequestHeaders(), headerMCPServer, "7")
	})
}

// A GET event stream carries no body and is rewritten in the header phase.
func TestUpstreamPathRewritesABodylessVerb(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, upstreamPathConfig)
		if a := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "GET"},
			{":path", "/mcp/default/weather"},
			{"accept", "text/event-stream"},
		}, wasmtest.WithEndOfStream(true)); a != types.ActionContinue {
			t.Fatalf("GET headers action = %v; want Continue", a)
		}
		mustHeader(t, host.GetRequestHeaders(), ":path", "/api/mcp")
	})
}

// mustProperty reports the value a plugin set on the stream property path.
func mustProperty(t *testing.T, host wasmtest.TestHost, path []string, want string) {
	t.Helper()
	got, err := host.GetProperty(path)
	if err != nil || string(got) != want {
		t.Errorf("property %v = %q (err %v), want %q", path, got, err, want)
	}
}

// The route is pinned before :path is rewritten. Envoy re-matches the route
// after a filter changes headers, and the upstream path -- plus the server id
// the header then carries -- matches no Ingress, so an unpinned rewrite would
// drop the request onto the mirror ingress.
func TestUpstreamPathRewritePinsTheRoute(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, upstreamPathConfig)
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "GET"},
			{":path", "/mcp/default/weather"},
			{"accept", "text/event-stream"},
		}, wasmtest.WithEndOfStream(true))
		mustProperty(t, host, []string{"clear_route_cache"}, "off")
	})
}

// The pin covers every header rewrite on an owned route, not only the path:
// the metrics headers are replaced here too, and the hub branch rewrites them
// while leaving :path alone.
func TestHubRouteIsPinnedToo(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, upstreamPathConfig, "gpustack/mcp-server-hub-mcp")
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp-hub"},
			{"content-type", "application/json"},
		})
		mustProperty(t, host, []string{"clear_route_cache"}, "off")
	})
}

// A route the plugin does not own is left alone, pin included: the filters
// that own it may still rely on a re-match.
func TestForeignRouteIsNotPinned(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, upstreamPathConfig, "gpustack/gpustack")
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"content-type", "application/json"},
		})
		if got, err := host.GetProperty([]string{"clear_route_cache"}); err == nil && len(got) > 0 {
			t.Errorf("clear_route_cache = %q on a foreign route, want unset", got)
		}
	})
}

// A rule without an upstream path (a root endpoint) leaves :path alone.
func TestNoUpstreamPathLeavesThePathAlone(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, hostConfigJSON)
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "GET"},
			{":path", "/mcp/default/weather"},
		}, wasmtest.WithEndOfStream(true))
		mustHeader(t, host.GetRequestHeaders(), ":path", "/mcp/default/weather")
	})
}

// The hub is the control plane; a global upstream_path would be a control-
// plane mistake and must not move the hub request.
func TestHubRouteIsNotRewritten(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		config := `{"route_match_regexes": ["^gpustack/mcp-server-"], "upstream_path": "/api/mcp"}`
		host := newHostAt(t, config, "gpustack/mcp-server-hub-mcp")
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp-hub"},
			{"content-type", "application/json"},
		})
		mustHeader(t, host.GetRequestHeaders(), ":path", "/mcp-hub")
	})
}

// The query string is re-attached to the endpoint path; nothing else of the
// public path survives.
func TestUpstreamRequestPath(t *testing.T) {
	cases := []struct{ upstream, current, want string }{
		{"/api/mcp", "/mcp/default/weather?protocol=2025-03-26", "/api/mcp?protocol=2025-03-26"},
		{"/api/mcp", "/mcp/default/weather", "/api/mcp"},
		{"/api/mcp", "", "/api/mcp"},
		{"/", "/mcp/default/weather?x=1", "/?x=1"},
		{"/api/mcp?fixed=1", "/mcp/default/weather?x=1", "/api/mcp?fixed=1"},
	}
	for _, tc := range cases {
		if got := upstreamRequestPath(tc.upstream, tc.current); got != tc.want {
			t.Errorf("upstreamRequestPath(%q, %q) = %q, want %q", tc.upstream, tc.current, got, tc.want)
		}
	}
}

// A denied tool gets a local JSON-RPC error and no upstream credential. The
// request never reaches the provider.
func TestDeniedToolGetsNoCredential(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		config := `{
			"route_match_regexes": ["^gpustack/mcp-server-"],
			"auth": {"type": "bearer", "token": "upstream-secret"},
			"tools": [{"name": "lookup", "enabled": false, "policy": "authed"}]
		}`
		host := newHost(t, config)
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"content-type", "application/json"},
			{"authorization", "Bearer gpustack_client"},
			{"x-mse-consumer", "key.gpustack-7"},
		})
		if a := host.CallOnHttpRequestBody(toolsCall("lookup")); a != types.ActionPause {
			t.Fatalf("request body action = %v; want Pause", a)
		}

		response := host.GetLocalResponse()
		if response == nil {
			t.Fatal("no local response was sent for a denied tool")
		}
		if response.StatusCode != 403 {
			t.Errorf("status = %d, want 403", response.StatusCode)
		}
		body := string(response.Data)
		if !strings.Contains(body, `"id":1`) || !strings.Contains(body, "tool not allowed") {
			t.Errorf("denial body = %q", body)
		}
		if strings.Contains(body, "upstream-secret") {
			t.Error("the denial body leaked the upstream credential")
		}
		for _, h := range host.GetRequestHeaders() {
			if h[1] == "Bearer upstream-secret" {
				t.Error("a denied request carried the upstream credential")
			}
		}
	})
}

// tools/list is answered by the provider, then filtered to the tools this
// caller may use.
func TestToolsListResponseIsFiltered(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, hostConfigJSON)
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"content-type", "application/json"},
			{"x-mse-consumer", "key.gpustack-7"},
		})
		if a := host.CallOnHttpRequestBody([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		if a := host.CallOnHttpResponseHeaders([][2]string{
			{":status", "200"},
			{"content-type", "application/json"},
		}); a != types.HeaderStopIteration {
			t.Fatalf("response headers action = %v; want HeaderStopIteration", a)
		}
		if a := host.CallOnHttpResponseBody([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"lookup"},{"name":"secret"}]}}`)); a != types.ActionContinue {
			t.Fatalf("response body action = %v; want Continue", a)
		}

		body := string(host.GetResponseBody())
		if strings.Contains(body, "secret") {
			t.Errorf("a tool the caller may not use survived: %q", body)
		}
		if got := gjson.Get(body, "result.tools.0.name").String(); got != "lookup" {
			t.Errorf("tools.0.name = %q, want lookup (%s)", got, body)
		}
		if got := gjson.Get(body, "result.tools.#").Int(); got != 1 {
			t.Errorf("tool count = %d, want 1 (%s)", got, body)
		}
	})
}

// A JSON-RPC batch is denied: no single tool can be attributed, and a batch
// could carry a tools/call past an unevaluated policy.
func TestBatchRequestIsDenied(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, hostConfigJSON)
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"content-type", "application/json"},
			{"authorization", "Bearer gpustack_client"},
			{"x-mse-consumer", "key.gpustack-7"},
		})
		if a := host.CallOnHttpRequestBody([]byte(`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}]`)); a != types.ActionPause {
			t.Fatalf("request body action = %v; want Pause", a)
		}
		response := host.GetLocalResponse()
		if response == nil || response.StatusCode != 400 {
			t.Fatalf("local response = %+v; want 400", response)
		}
		mustNotHaveHeader(t, host.GetRequestHeaders(), "authorization")
	})
}

// A duplicate object key is a parser differential: gjson would read the first
// value while the provider reads the last, so the body is refused before any
// tool policy is evaluated.
func TestDuplicateKeysAreDenied(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		bodies := []string{
			`{"jsonrpc":"2.0","id":1,"method":"ping","method":"tools/call","params":{"name":"secret"}}`,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup","name":"secret"}}`,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"},"params":{"name":"secret"}}`,
		}
		for i, body := range bodies {
			t.Run(fmt.Sprintf("body %d", i), func(t *testing.T) {
				host := newHost(t, hostConfigJSON)
				host.CallOnHttpRequestHeaders([][2]string{
					{":authority", "gateway"},
					{":method", "POST"},
					{":path", "/mcp/default/weather"},
					{"content-type", "application/json"},
					{"authorization", "Bearer gpustack_client"},
					{"x-mse-consumer", "key.gpustack-7"},
				})
				if a := host.CallOnHttpRequestBody([]byte(body)); a != types.ActionPause {
					t.Fatalf("request body action = %v; want Pause", a)
				}
				response := host.GetLocalResponse()
				if response == nil || response.StatusCode != 400 {
					t.Fatalf("local response = %+v; want 400", response)
				}
				if !strings.Contains(string(response.Data), "duplicate object keys") {
					t.Errorf("denial body = %q", response.Data)
				}
				mustNotHaveHeader(t, host.GetRequestHeaders(), "authorization")
			})
		}
	})
}

func TestHasDuplicateKeys(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"no duplicates", `{"a":1,"b":{"c":2,"d":3}}`, false},
		{"duplicate top level", `{"a":1,"a":2}`, true},
		{"duplicate nested", `{"a":{"b":1,"b":2}}`, true},
		{"duplicate in array element", `[{"a":1,"a":2}]`, true},
		{"same key in sibling objects", `{"a":{"x":1},"b":{"x":2}}`, false},
		{"array of objects with the same key", `[{"a":1},{"a":2}]`, false},
		{"string value equals a key", `{"a":"a","b":"b"}`, false},
		{"escaped duplicate", `{"a":1,"\u0061":2}`, true},
		{"duplicate method", `{"method":"ping","method":"tools/call"}`, true},
		{"invalid json", `{not json}`, false},
		{"empty", ``, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasDuplicateKeys([]byte(tc.body)); got != tc.want {
				t.Errorf("hasDuplicateKeys(%q) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

// A compressed body never reaches the body callback: the wrapper disables
// body reading for it. The header phase strips the caller's credential and
// denies the request instead of forwarding it unevaluated.
func TestCompressedRequestIsDenied(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, hostConfigJSON)
		if a := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"content-type", "application/json"},
			{"content-encoding", "gzip"},
			{"authorization", "Bearer gpustack_client"},
			{"x-api-key", "client-key"},
			{"x-mse-consumer", "key.gpustack-7"},
		}); a != types.ActionPause {
			t.Fatalf("request headers action = %v; want Pause", a)
		}
		response := host.GetLocalResponse()
		if response == nil || response.StatusCode != 415 {
			t.Fatalf("local response = %+v; want 415", response)
		}
		mustNotHaveHeader(t, host.GetRequestHeaders(), "authorization")
		mustNotHaveHeader(t, host.GetRequestHeaders(), "x-api-key")
	})
}

// A non-JSON body cannot be evaluated against the tool policy either; it is
// denied rather than forwarded with the upstream credential.
func TestNonJSONBodyIsDenied(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, hostConfigJSON)
		if a := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "POST"},
			{":path", "/mcp/default/weather"},
			{"content-type", "text/plain"},
			{"authorization", "Bearer gpustack_client"},
			{"x-mse-consumer", "key.gpustack-7"},
		}); a != types.ActionPause {
			t.Fatalf("request headers action = %v; want Pause", a)
		}
		response := host.GetLocalResponse()
		if response == nil || response.StatusCode != 415 {
			t.Fatalf("local response = %+v; want 415", response)
		}
		mustNotHaveHeader(t, host.GetRequestHeaders(), "authorization")
	})
}

// A bodyless request (a GET event stream) still gets the upstream credential,
// in the header phase.
func TestBodylessRequestGetsCredential(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, hostConfigJSON)
		if a := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"},
			{":method", "GET"},
			{":path", "/mcp/default/weather"},
			{"authorization", "Bearer gpustack_client"},
			{"x-mse-consumer", "key.gpustack-7"},
		}, wasmtest.WithEndOfStream(true)); a != types.ActionContinue {
			t.Fatalf("request headers action = %v; want Continue", a)
		}
		headers := host.GetRequestHeaders()
		mustHeader(t, headers, "authorization", "Bearer upstream-secret")
		mustHeader(t, headers, headerMCPServer, "7")
	})
}

// Every auth mode is injected from the CR; `none` strips the caller's
// credential and adds nothing.
func TestAuthModes(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		cases := []struct {
			name         string
			auth         string
			wantAuth     string
			wantExtraKey string
			wantExtra    string
		}{
			{
				name:     "bearer",
				auth:     `{"type":"bearer","token":"t"}`,
				wantAuth: "Bearer t",
			},
			{
				name:     "basic",
				auth:     `{"type":"basic","username":"u","password":"p"}`,
				wantAuth: "Basic dTpw",
			},
			{
				name:         "headers",
				auth:         `{"type":"headers","headers":{"x-upstream":"v"}}`,
				wantExtraKey: "x-upstream",
				wantExtra:    "v",
			},
			{
				name: "none",
				auth: `{"type":"none"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				config := `{
					"route_match_regexes": ["^gpustack/mcp-server-"],
					"auth": ` + tc.auth + `,
					"tools": [{"name": "lookup", "enabled": true, "policy": "public"}]
				}`
				host := newHost(t, config)
				host.CallOnHttpRequestHeaders([][2]string{
					{":authority", "gateway"},
					{":method", "POST"},
					{":path", "/mcp/default/weather"},
					{"content-type", "application/json"},
					{"authorization", "Bearer gpustack_client"},
					{"x-api-key", "client-key"},
				})
				if a := host.CallOnHttpRequestBody(toolsCall("lookup")); a != types.ActionContinue {
					t.Fatalf("request body action = %v; want Continue", a)
				}
				headers := host.GetRequestHeaders()
				mustNotHaveHeader(t, headers, "x-api-key")
				if tc.wantAuth == "" {
					mustNotHaveHeader(t, headers, "authorization")
				} else {
					mustHeader(t, headers, "authorization", tc.wantAuth)
				}
				if tc.wantExtraKey != "" {
					mustHeader(t, headers, tc.wantExtraKey, tc.wantExtra)
				}
			})
		}
	})
}

// delegatedConfigJSON is the rule the control plane renders for a delegated
// server (gateway/__init__.py, delegated_mcp_provider_rule): no credential of
// its own, nothing stripped, and no tool table because the server behind the
// route lists and authorizes its own tools per caller.
const delegatedConfigJSON = `{
  "route_match_regexes": ["^gpustack/mcp-server-"],
  "auth": {"type": "none"},
  "headers_to_remove": [],
  "delegate_authorization": true
}`

// callerCredentials is a request carrying every credential the plugin can
// strip, one header no rule names, and a forged decision header.
func callerCredentials(method string) [][2]string {
	return [][2]string{
		{":authority", "gateway"},
		{":method", method},
		{":path", "/mcp/default/weather"},
		{"content-type", "application/json"},
		{"authorization", "Bearer gpustack_client"},
		{"x-api-key", "client-key"},
		{"cookie", "session=1"},
		{"x-debug", "keep-me"},
		{"accept-encoding", "gzip"},
		{"x-mse-consumer", "key.gpustack-7"},
		{headerMCPDecision, "allowed"},
	}
}

// The caller's authorization, as the forged request above carries it.
const callerAuthorization = "Bearer gpustack_client"

// The rule's `headers_to_remove` decides what is stripped, in every auth
// mode: absent keeps the default three, `[]` keeps everything, and a custom
// list removes only itself. Bearer and header injection still replace
// `authorization` whatever the list says, so a kept caller value never
// coexists with the upstream one.
func TestHeaderRemovalFollowsConfiguredList(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		cases := []struct {
			name       string
			list       string // the JSON value of headers_to_remove; "" omits the key
			auth       string
			wantAuth   string // expected authorization; "" means absent
			wantKey    bool   // x-api-key must survive
			wantCookie bool   // cookie must survive
		}{
			{
				name:     "absent strips all three",
				auth:     `{"type": "none"}`,
				wantAuth: "",
			},
			{
				name:       "empty list keeps everything",
				list:       `[]`,
				auth:       `{"type": "none"}`,
				wantAuth:   callerAuthorization,
				wantKey:    true,
				wantCookie: true,
			},
			{
				name:       "custom list removes only itself",
				list:       `["X-Api-Key"]`,
				auth:       `{"type": "none"}`,
				wantAuth:   callerAuthorization,
				wantCookie: true,
			},
			{
				name:       "bearer replaces a kept authorization",
				list:       `[]`,
				auth:       `{"type": "bearer", "token": "t"}`,
				wantAuth:   "Bearer t",
				wantKey:    true,
				wantCookie: true,
			},
			{
				name:       "basic replaces a kept authorization",
				list:       `[]`,
				auth:       `{"type": "basic", "username": "u", "password": "p"}`,
				wantAuth:   "Basic dTpw",
				wantKey:    true,
				wantCookie: true,
			},
			{
				name:     "headers auth replaces a kept authorization",
				list:     `["cookie"]`,
				auth:     `{"type": "headers", "headers": {"authorization": "X-Upstream"}}`,
				wantAuth: "X-Upstream",
				wantKey:  true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				config := `{
					"route_match_regexes": ["^gpustack/mcp-server-"],
					"auth": ` + tc.auth + `,
					` + listKey(tc.list) + `
					"tools": [{"name": "lookup", "enabled": true, "policy": "public"}]
				}`
				host := newHost(t, config)
				if a := host.CallOnHttpRequestHeaders(callerCredentials("POST")); a != types.HeaderStopIteration {
					t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
				}
				if a := host.CallOnHttpRequestBody(toolsCall("lookup")); a != types.ActionContinue {
					t.Fatalf("request body action = %v; want Continue", a)
				}
				headers := host.GetRequestHeaders()
				if tc.wantAuth == "" {
					mustNotHaveHeader(t, headers, "authorization")
				} else {
					mustHeader(t, headers, "authorization", tc.wantAuth)
				}
				if tc.wantKey {
					mustHeader(t, headers, "x-api-key", "client-key")
				} else {
					mustNotHaveHeader(t, headers, "x-api-key")
				}
				if tc.wantCookie {
					mustHeader(t, headers, "cookie", "session=1")
				} else {
					mustNotHaveHeader(t, headers, "cookie")
				}
				// No rule names it, so it is never this plugin that drops it.
				mustHeader(t, headers, "x-debug", "keep-me")
			})
		}
	})
}

// listKey renders the headers_to_remove member of a rule's JSON, or nothing
// when the key is to be absent.
func listKey(list string) string {
	if list == "" {
		return ""
	}
	return `"headers_to_remove": ` + list + `,`
}

// A delegated server has no tool table and authorizes its callers itself:
// the tool verdict is skipped, nothing is answered locally, no decision
// header is written, and the caller's credential travels on to the server.
func TestDelegatedToolsCallSkipsToolVerdict(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, delegatedConfigJSON)
		if a := host.CallOnHttpRequestHeaders(callerCredentials("POST")); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		// On a governed route a tool missing from the table is denied; here
		// there is no table at all, and the call must still go through.
		if a := host.CallOnHttpRequestBody(toolsCall("gpustack_helper___search")); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		if response := host.GetLocalResponse(); response != nil {
			t.Fatalf("a delegated tools/call was answered locally with %d: %s", response.StatusCode, response.Data)
		}
		headers := host.GetRequestHeaders()
		mustHeader(t, headers, "authorization", callerAuthorization)
		mustHeader(t, headers, "x-api-key", "client-key")
		mustHeader(t, headers, "cookie", "session=1")
		mustNotHaveHeader(t, headers, headerMCPDecision)
		mustHeader(t, headers, headerMCPTool, "gpustack_helper___search")
		mustHeader(t, headers, headerMCPServer, "7")
	})
}

// The delegated server lists its own tools per caller, so its tools/list
// response is neither buffered nor rewritten, exactly like the hub's.
func TestDelegatedToolsListIsNotFiltered(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, delegatedConfigJSON)
		if a := host.CallOnHttpRequestHeaders(callerCredentials("POST")); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		if a := host.CallOnHttpRequestBody([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		mustHeader(t, host.GetRequestHeaders(), "accept-encoding", "gzip")
		if a := host.CallOnHttpResponseHeaders([][2]string{
			{":status", "200"},
			{"content-type", "application/json"},
		}); a != types.ActionContinue {
			t.Fatalf("response headers action = %v; want Continue (no buffering)", a)
		}
		body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"gpustack_helper___search"}]}}`)
		if a := host.CallOnHttpResponseBody(body); a != types.ActionContinue {
			t.Fatalf("response body action = %v; want Continue", a)
		}
		if got := string(host.GetResponseBody()); got != string(body) {
			t.Errorf("delegated tools/list was filtered:\n got %q\nwant %q", got, body)
		}
	})
}

// Delegation skips the tool verdict only. The header list still applies: a
// server that names `cookie` keeps the caller's key and loses the session.
func TestDelegatedStillAppliesHeaderList(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, `{
			"route_match_regexes": ["^gpustack/mcp-server-"],
			"auth": {"type": "none"},
			"headers_to_remove": ["cookie"],
			"delegate_authorization": true
		}`)
		host.CallOnHttpRequestHeaders(callerCredentials("POST"))
		if a := host.CallOnHttpRequestBody(toolsCall("anything")); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		headers := host.GetRequestHeaders()
		mustHeader(t, headers, "authorization", callerAuthorization)
		mustHeader(t, headers, "x-api-key", "client-key")
		mustNotHaveHeader(t, headers, "cookie")
		mustNotHaveHeader(t, headers, headerMCPDecision)
	})
}

// Delegation does not widen the method surface: a capability outside the
// allowlist is still refused locally. The refusal is the plugin's own, so
// the caller's credential it kept in the header phase travels nowhere.
func TestDelegatedMethodAllowlistStillApplies(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, delegatedConfigJSON)
		host.CallOnHttpRequestHeaders(callerCredentials("POST"))
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"gpustack_helper___search"}}`)
		if a := host.CallOnHttpRequestBody(body); a != types.ActionPause {
			t.Fatalf("request body action = %v; want Pause", a)
		}
		response := host.GetLocalResponse()
		if response == nil || response.StatusCode != 403 {
			t.Fatalf("local response = %+v, want 403", response)
		}
		mustHeader(t, host.GetRequestHeaders(), headerMCPDecision, "denied")
	})
}

// A bodyless request on a delegated route (the GET event stream, a session
// DELETE) keeps the caller's credential too: the header phase is where the
// list is applied when no body follows.
func TestDelegatedBodylessRequestKeepsCredential(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHost(t, delegatedConfigJSON)
		if a := host.CallOnHttpRequestHeaders(callerCredentials("GET"),
			wasmtest.WithEndOfStream(true)); a != types.ActionContinue {
			t.Fatalf("request headers action = %v; want Continue", a)
		}
		headers := host.GetRequestHeaders()
		mustHeader(t, headers, "authorization", callerAuthorization)
		mustHeader(t, headers, "x-api-key", "client-key")
		mustHeader(t, headers, "cookie", "session=1")
		mustNotHaveHeader(t, headers, headerMCPDecision)
	})
}

// A delegated route is a provider route: the server's endpoint path is
// applied in the same header phase that leaves the caller's credential in
// place, and the two do not interfere.
func TestDelegatedRouteIsRewrittenAndKeepsCredential(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		config := `{
  "route_match_regexes": ["^gpustack/mcp-server-"],
  "auth": {"type": "none"},
  "headers_to_remove": [],
  "delegate_authorization": true,
  "upstream_path": "/helper/mcp"
}`
		host := newHost(t, config)
		if a := host.CallOnHttpRequestHeaders(callerCredentials("GET"),
			wasmtest.WithEndOfStream(true)); a != types.ActionContinue {
			t.Fatalf("request headers action = %v; want Continue", a)
		}
		headers := host.GetRequestHeaders()
		mustHeader(t, headers, ":path", "/helper/mcp")
		mustHeader(t, headers, "authorization", callerAuthorization)
		mustHeader(t, headers, "x-api-key", "client-key")
		mustHeader(t, headers, "cookie", "session=1")
		mustNotHaveHeader(t, headers, headerMCPDecision)
	})
}
