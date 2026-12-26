package main

import (
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

const (
	providerRouteName = "gpustack/mcp-server-7"
	hubRouteName      = "gpustack/mcp-server-hub-mcp"
)

// hubConfigJSON carries a bearer token on purpose: the hub has no platform
// credential in production, and a configured one must never reach a hub
// request. The caller's own credential is the hub's to authenticate.
const hubConfigJSON = `{
  "route_match_regexes": ["^gpustack/mcp-server-"],
  "auth": {"type": "bearer", "token": "upstream-secret"}
}`

// rpcHeaders is a caller's request with every credential the plugin strips,
// plus an optional session id.
func rpcHeaders(method, sessionID string, withBody bool) [][2]string {
	headers := [][2]string{
		{":authority", "gateway"},
		{":method", method},
		{":path", "/mcp/default/weather"},
		{"authorization", "Bearer gpustack_client"},
		{"x-api-key", "client-key"},
		{"cookie", "session=1"},
		{"x-mse-consumer", "key.gpustack-7"},
	}
	if sessionID != "" {
		headers = append(headers, [2]string{"mcp-session-id", sessionID})
	}
	if withBody {
		headers = append(headers, [2]string{"content-type", "application/json"})
	}
	return headers
}

var allowedMethodBodies = []struct{ name, body string }{
	{
		name: "initialize",
		body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
	},
	{name: "server/discover", body: `{"jsonrpc":"2.0","id":2,"method":"server/discover"}`},
	{name: "tools/list", body: `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`},
	{name: "tools/call", body: string(toolsCall("lookup"))},
	{name: "ping", body: `{"jsonrpc":"2.0","id":4,"method":"ping"}`},
}

// Every allowed method reaches the provider with the platform credential, and
// none of them is answered locally.
func TestAllowedMethodsAreForwarded(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, tc := range allowedMethodBodies {
			t.Run(tc.name, func(t *testing.T) {
				host := newHostAt(t, hostConfigJSON, providerRouteName)
				if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "sess-1", true)); a != types.HeaderStopIteration {
					t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
				}
				if a := host.CallOnHttpRequestBody([]byte(tc.body)); a != types.ActionContinue {
					t.Fatalf("request body action = %v; want Continue", a)
				}
				if host.GetLocalResponse() != nil {
					t.Fatalf("allowed method produced a local response: %+v", host.GetLocalResponse())
				}
				headers := host.GetRequestHeaders()
				mustHeader(t, headers, "authorization", "Bearer upstream-secret")
				mustNotHaveHeader(t, headers, "x-api-key")
				mustNotHaveHeader(t, headers, "cookie")
				mustHeader(t, headers, "mcp-session-id", "sess-1")
			})
		}
	})
}

// The same allowlist admits discovery and session methods on the hub, where
// the caller's own credential is preserved for the control plane to check and
// the configured platform token is never attached.
func TestHubAllowedMethodsAreForwarded(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, tc := range allowedMethodBodies {
			t.Run(tc.name, func(t *testing.T) {
				host := newHostAt(t, hubConfigJSON, hubRouteName)
				if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "sess-1", true)); a != types.HeaderStopIteration {
					t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
				}
				if a := host.CallOnHttpRequestBody([]byte(tc.body)); a != types.ActionContinue {
					t.Fatalf("request body action = %v; want Continue", a)
				}
				if host.GetLocalResponse() != nil {
					t.Fatalf("allowed method produced a local response: %+v", host.GetLocalResponse())
				}
				headers := host.GetRequestHeaders()
				mustHeader(t, headers, "authorization", "Bearer gpustack_client")
				if got, ok := headerValue(headers, "authorization"); ok && strings.Contains(got, "upstream-secret") {
					t.Errorf("the hub route attached the platform credential: %q", got)
				}
				mustNotHaveHeader(t, headers, "mcp-session-id")
			})
		}
	})
}

var disallowedMethodBodies = []struct{ name, body, method string }{
	{name: "resources/list", body: `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, method: "resources/list"},
	{name: "resources/read", body: `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"file:///etc/passwd"}}`, method: "resources/read"},
	{name: "prompts/list", body: `{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`, method: "prompts/list"},
	{name: "prompts/get", body: `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"p"}}`, method: "prompts/get"},
	{name: "unknown", body: `{"jsonrpc":"2.0","id":1,"method":"bogus/method"}`, method: "bogus/method"},
}

// A method outside the allowlist is refused before the upstream credential is
// applied. The error names the rejected method and the allowed set.
func TestDisallowedMethodsAreDenied(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, tc := range disallowedMethodBodies {
			t.Run(tc.name, func(t *testing.T) {
				host := newHostAt(t, hostConfigJSON, providerRouteName)
				host.CallOnHttpRequestHeaders(rpcHeaders("POST", "", true))
				if a := host.CallOnHttpRequestBody([]byte(tc.body)); a != types.ActionPause {
					t.Fatalf("request body action = %v; want Pause", a)
				}
				response := host.GetLocalResponse()
				if response == nil || response.StatusCode != 403 {
					t.Fatalf("local response = %+v; want 403", response)
				}
				body := string(response.Data)
				if !strings.Contains(body, tc.method) {
					t.Errorf("denial body does not name the rejected method %q: %q", tc.method, body)
				}
				for _, allowed := range allowedRPCMethods {
					if !strings.Contains(body, allowed) {
						t.Errorf("denial body does not list allowed method %q: %q", allowed, body)
					}
				}
				if strings.Contains(body, "upstream-secret") {
					t.Error("the denial body leaked the upstream credential")
				}
				// The refusal is local, and the caller's credential was
				// already stripped: nothing that could reach an upstream is
				// left on the request.
				mustNotHaveHeader(t, host.GetRequestHeaders(), "authorization")
				mustNotHaveHeader(t, host.GetRequestHeaders(), "x-api-key")
				mustNotHaveHeader(t, host.GetRequestHeaders(), "cookie")
				mustHeader(t, host.GetRequestHeaders(), headerMCPDecision, "denied")
			})
		}
	})
}

// The hub applies the same allowlist; its caller credential is preserved for
// the control plane, but the platform token is never attached.
func TestHubDisallowedMethodIsDenied(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, tc := range disallowedMethodBodies {
			t.Run(tc.name, func(t *testing.T) {
				host := newHostAt(t, hubConfigJSON, hubRouteName)
				host.CallOnHttpRequestHeaders(rpcHeaders("POST", "", true))
				if a := host.CallOnHttpRequestBody([]byte(tc.body)); a != types.ActionPause {
					t.Fatalf("request body action = %v; want Pause", a)
				}
				response := host.GetLocalResponse()
				if response == nil || response.StatusCode != 403 {
					t.Fatalf("local response = %+v; want 403", response)
				}
				if !strings.Contains(string(response.Data), tc.method) {
					t.Errorf("denial body does not name the rejected method %q: %q", tc.method, response.Data)
				}
				if strings.Contains(string(response.Data), "upstream-secret") {
					t.Error("the denial body leaked the platform credential")
				}
				for _, h := range host.GetRequestHeaders() {
					if strings.Contains(h[1], "upstream-secret") {
						t.Errorf("the hub route attached the platform credential: %q", h[1])
					}
				}
			})
		}
	})
}

// A lifecycle notification (no id) is part of the session handshake, not a
// capability call. It is forwarded on both route families and never answered
// with an error.
func TestNotificationsPassThrough(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		bodies := []struct{ name, body string }{
			{name: "initialized", body: `{"jsonrpc":"2.0","method":"notifications/initialized"}`},
			{name: "cancelled", body: `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`},
		}
		families := []struct {
			name       string
			routeName  string
			config     string
			wantAuth   string
			wantCaller bool
		}{
			{name: "provider", routeName: providerRouteName, config: hostConfigJSON, wantAuth: "Bearer upstream-secret"},
			{name: "hub", routeName: hubRouteName, config: hubConfigJSON, wantAuth: "Bearer gpustack_client", wantCaller: true},
		}
		for _, family := range families {
			for _, tc := range bodies {
				t.Run(family.name+"/"+tc.name, func(t *testing.T) {
					host := newHostAt(t, family.config, family.routeName)
					if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "sess-1", true)); a != types.HeaderStopIteration {
						t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
					}
					if a := host.CallOnHttpRequestBody([]byte(tc.body)); a != types.ActionContinue {
						t.Fatalf("request body action = %v; want Continue", a)
					}
					if host.GetLocalResponse() != nil {
						t.Fatalf("notification produced a local response: %+v", host.GetLocalResponse())
					}
					headers := host.GetRequestHeaders()
					mustHeader(t, headers, "authorization", family.wantAuth)
					if family.wantCaller {
						mustNotHaveHeader(t, headers, "mcp-session-id")
					} else {
						mustHeader(t, headers, "mcp-session-id", "sess-1")
					}
				})
			}
		}
	})
}

// The notification carve-out is limited to the notifications/ namespace. An
// id-less capability call is still judged by the allowlist and the tool
// policy, so stripping the id cannot smuggle a call past either.
func TestIdLessCapabilityCallIsStillPolicyChecked(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		cases := []struct {
			name        string
			body        string
			wantMessage string
		}{
			{
				name:        "tools/call",
				body:        `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"secret"}}`,
				wantMessage: "tool not allowed",
			},
			{
				name:        "resources/read",
				body:        `{"jsonrpc":"2.0","method":"resources/read","params":{"uri":"file:///etc/passwd"}}`,
				wantMessage: "is not allowed",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				host := newHostAt(t, hostConfigJSON, providerRouteName)
				host.CallOnHttpRequestHeaders(rpcHeaders("POST", "", true))
				if a := host.CallOnHttpRequestBody([]byte(tc.body)); a != types.ActionPause {
					t.Fatalf("request body action = %v; want Pause", a)
				}
				response := host.GetLocalResponse()
				if response == nil || response.StatusCode != 403 {
					t.Fatalf("local response = %+v; want 403", response)
				}
				if !strings.Contains(string(response.Data), tc.wantMessage) {
					t.Errorf("denial body = %q, want it to contain %q", response.Data, tc.wantMessage)
				}
				mustNotHaveHeader(t, host.GetRequestHeaders(), "authorization")
			})
		}
	})
}

// The hub route has no server row, so the global config's tool table is
// empty. The control-plane hub applies its own per-caller gate, so the
// gateway forwards both a built-in and an external-provider tools/call
// instead of denying it against that empty table.
func TestHubToolsCallIsForwarded(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		bodies := []struct{ name, tool string }{
			{name: "builtin", tool: "gpustack_helper___search"},
			{name: "external", tool: "weather___lookup"},
		}
		for _, tc := range bodies {
			t.Run(tc.name, func(t *testing.T) {
				host := newHostAt(t, hubConfigJSON, hubRouteName)
				if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "sess-1", true)); a != types.HeaderStopIteration {
					t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
				}
				if a := host.CallOnHttpRequestBody(toolsCall(tc.tool)); a != types.ActionContinue {
					t.Fatalf("request body action = %v; want Continue", a)
				}
				if host.GetLocalResponse() != nil {
					t.Fatalf("hub tools/call was answered locally: %+v", host.GetLocalResponse())
				}
				headers := host.GetRequestHeaders()
				mustHeader(t, headers, "authorization", "Bearer gpustack_client")
				mustHeader(t, headers, headerMCPTool, tc.tool)
				mustNotHaveHeader(t, headers, headerMCPDecision)
				if got, ok := headerValue(headers, "authorization"); ok && strings.Contains(got, "upstream-secret") {
					t.Errorf("the hub route attached the platform credential: %q", got)
				}
			})
		}
	})
}

// The gateway does not make the hub's per-caller tool decision. It forwards
// the call and passes the hub's denial through unchanged, so a tool the caller
// is not granted is still denied by the hub gate.
func TestHubToolsCallDenialComesFromTheHub(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, hubConfigJSON, hubRouteName)
		if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "", true)); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		if a := host.CallOnHttpRequestBody(toolsCall("gpustack_helper___admin")); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		if host.GetLocalResponse() != nil {
			t.Fatalf("the gateway denied the hub call itself: %+v", host.GetLocalResponse())
		}

		denial := []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"tool not granted"}}`)
		if a := host.CallOnHttpResponseHeaders([][2]string{
			{":status", "403"},
			{"content-type", "application/json"},
		}); a != types.ActionContinue {
			t.Fatalf("response headers action = %v; want Continue", a)
		}
		if a := host.CallOnHttpResponseBody(denial); a != types.ActionContinue {
			t.Fatalf("response body action = %v; want Continue", a)
		}
		if got := string(host.GetResponseBody()); got != string(denial) {
			t.Errorf("the hub's denial was rewritten:\n got %q\nwant %q", got, denial)
		}
		mustHeader(t, host.GetResponseHeaders(), ":status", "403")
	})
}

// The provider path still applies the control plane's tool table; the hub
// exemption does not leak into it.
func TestProviderToolsCallIsStillPolicyChecked(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		cases := []struct {
			name       string
			tool       string
			wantAction types.Action
			wantStatus int
		}{
			{name: "allowed", tool: "lookup", wantAction: types.ActionContinue},
			{name: "denied", tool: "secret", wantAction: types.ActionPause, wantStatus: 403},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				host := newHostAt(t, hostConfigJSON, providerRouteName)
				host.CallOnHttpRequestHeaders(rpcHeaders("POST", "", true))
				if a := host.CallOnHttpRequestBody(toolsCall(tc.tool)); a != tc.wantAction {
					t.Fatalf("request body action = %v, want %v", a, tc.wantAction)
				}
				if tc.wantStatus == 0 {
					if host.GetLocalResponse() != nil {
						t.Fatalf("allowed tool produced a local response: %+v", host.GetLocalResponse())
					}
					mustHeader(t, host.GetRequestHeaders(), "authorization", "Bearer upstream-secret")
					return
				}
				response := host.GetLocalResponse()
				if response == nil || int(response.StatusCode) != tc.wantStatus {
					t.Fatalf("local response = %+v, want %d", response, tc.wantStatus)
				}
				mustNotHaveHeader(t, host.GetRequestHeaders(), "authorization")
			})
		}
	})
}
