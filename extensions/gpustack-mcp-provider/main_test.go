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
