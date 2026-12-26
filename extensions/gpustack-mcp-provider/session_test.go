package main

import (
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

// The provider route is the stateful path: the client's Mcp-Session-Id
// travels upstream and the upstream's response session id travels back. The
// plugin adds, removes and rewrites neither.
func TestProviderSessionIDPassthrough(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, hostConfigJSON, providerRouteName)
		if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "sess-1", true)); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		if a := host.CallOnHttpRequestBody([]byte(initializeBody)); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		headers := host.GetRequestHeaders()
		mustHeader(t, headers, "mcp-session-id", "sess-1")
		mustHeader(t, headers, "authorization", "Bearer upstream-secret")

		if a := host.CallOnHttpResponseHeaders([][2]string{
			{":status", "200"},
			{"content-type", "application/json"},
			{"mcp-session-id", "sess-2"},
		}); a != types.ActionContinue {
			t.Fatalf("response headers action = %v; want Continue", a)
		}
		mustHeader(t, host.GetResponseHeaders(), "mcp-session-id", "sess-2")
	})
}

// A provider GET is the standalone SSE notification stream. The plugin must
// attach the same credential as POST, forward the session id, and leave the
// streaming response unbuffered and unmodified.
func TestProviderGetStreamPassesUnbuffered(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, hostConfigJSON, providerRouteName)
		if a := host.CallOnHttpRequestHeaders(rpcHeaders("GET", "sess-1", false),
			wasmtest.WithEndOfStream(true)); a != types.ActionContinue {
			t.Fatalf("request headers action = %v; want Continue", a)
		}
		headers := host.GetRequestHeaders()
		mustHeader(t, headers, "authorization", "Bearer upstream-secret")
		mustHeader(t, headers, "mcp-session-id", "sess-1")
		// The plugin does not shorten the stream: no per-request timeout
		// override is written on the provider path.
		for _, name := range []string{
			"x-envoy-upstream-rq-timeout-ms",
			"x-envoy-upstream-rq-per-try-timeout-ms",
			"x-envoy-response-timeout-ms",
		} {
			mustNotHaveHeader(t, headers, name)
		}

		if a := host.CallOnHttpResponseHeaders([][2]string{
			{":status", "200"},
			{"content-type", "text/event-stream"},
			{"mcp-session-id", "sess-2"},
		}); a != types.ActionContinue {
			t.Fatalf("response headers action = %v; want Continue (no buffering)", a)
		}
		mustHeader(t, host.GetResponseHeaders(), "mcp-session-id", "sess-2")

		chunk := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n")
		if a := host.CallOnHttpResponseBody(chunk); a != types.ActionContinue {
			t.Fatalf("response body action = %v; want Continue", a)
		}
		if got := string(host.GetResponseBody()); got != string(chunk) {
			t.Errorf("SSE chunk was modified:\n got %q\nwant %q", got, chunk)
		}
	})
}

// DELETE terminates a session. The provider route forwards it and preserves
// the upstream's status, including 404 for an unknown or terminated session
// and 405 when the upstream does not offer termination.
func TestProviderDeletePassesThrough(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, status := range []string{"200", "404", "405"} {
			t.Run(status, func(t *testing.T) {
				host := newHostAt(t, hostConfigJSON, providerRouteName)
				if a := host.CallOnHttpRequestHeaders(rpcHeaders("DELETE", "sess-1", false),
					wasmtest.WithEndOfStream(true)); a != types.ActionContinue {
					t.Fatalf("request headers action = %v; want Continue", a)
				}
				mustHeader(t, host.GetRequestHeaders(), "authorization", "Bearer upstream-secret")
				mustHeader(t, host.GetRequestHeaders(), "mcp-session-id", "sess-1")

				if a := host.CallOnHttpResponseHeaders([][2]string{
					{":status", status},
					{"content-type", "application/json"},
				}); a != types.ActionContinue {
					t.Fatalf("response headers action = %v; want Continue", a)
				}
				if host.GetLocalResponse() != nil {
					t.Fatalf("DELETE was answered locally: %+v", host.GetLocalResponse())
				}
				mustHeader(t, host.GetResponseHeaders(), ":status", status)
			})
		}
	})
}

// The hub is stateless: GET, HEAD, PUT, PATCH and DELETE are answered with 405
// and Allow: POST. Nothing reaches an upstream, and no credential survives on
// the refused request.
func TestHubNonPostIsRejected(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, method := range []string{"GET", "HEAD", "PUT", "PATCH", "DELETE"} {
			t.Run(method, func(t *testing.T) {
				host := newHostAt(t, hubConfigJSON, hubRouteName)
				if a := host.CallOnHttpRequestHeaders(rpcHeaders(method, "sess-1", false),
					wasmtest.WithEndOfStream(true)); a != types.ActionPause {
					t.Fatalf("request headers action = %v; want Pause", a)
				}
				response := host.GetLocalResponse()
				if response == nil || response.StatusCode != 405 {
					t.Fatalf("local response = %+v; want 405", response)
				}
				if got, ok := headerValue(response.Headers, "allow"); !ok || got != "POST" {
					t.Errorf("Allow = %q (present %v), want POST", got, ok)
				}
				if !strings.Contains(string(response.Data), "POST") {
					t.Errorf("405 body does not name POST: %q", response.Data)
				}
				if strings.Contains(string(response.Data), "upstream-secret") {
					t.Error("the 405 body leaked the platform credential")
				}
				for _, name := range []string{"authorization", "x-api-key", "cookie", "mcp-session-id"} {
					mustNotHaveHeader(t, host.GetRequestHeaders(), name)
				}
			})
		}
	})
}

// OPTIONS is the CORS preflight verb. The CORS filter runs earlier in AUTHZ
// when CORS is enabled; when it is not, the request must still reach the
// hub's transport instead of a 405 from this plugin.
func TestHubOptionsPassesThrough(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, hubConfigJSON, hubRouteName)
		if a := host.CallOnHttpRequestHeaders(rpcHeaders("OPTIONS", "sess-1", false),
			wasmtest.WithEndOfStream(true)); a != types.ActionContinue {
			t.Fatalf("request headers action = %v; want Continue", a)
		}
		if host.GetLocalResponse() != nil {
			t.Fatalf("OPTIONS was answered locally: %+v", host.GetLocalResponse())
		}
		mustNotHaveHeader(t, host.GetRequestHeaders(), "mcp-session-id")
		mustHeader(t, host.GetRequestHeaders(), "authorization", "Bearer gpustack_client")
	})
}

// The hub is stateless, so an initialize response must not carry a session
// id. The plugin drops a stray upstream value and never adds one; the
// control-plane transport is stateless as well (server/mcp_hub.py).
func TestHubInitializeResponseHasNoSessionID(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, hubConfigJSON, hubRouteName)
		if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "sess-1", true)); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		if a := host.CallOnHttpRequestBody([]byte(initializeBody)); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
		// The hub authenticates the caller itself, so the caller's
		// credential survives; the session id does not.
		mustHeader(t, host.GetRequestHeaders(), "authorization", "Bearer gpustack_client")
		mustNotHaveHeader(t, host.GetRequestHeaders(), "mcp-session-id")

		if a := host.CallOnHttpResponseHeaders([][2]string{
			{":status", "200"},
			{"content-type", "application/json"},
			{"mcp-session-id", "stray"},
		}); a != types.ActionContinue {
			t.Fatalf("response headers action = %v; want Continue", a)
		}
		mustNotHaveHeader(t, host.GetResponseHeaders(), "mcp-session-id")
	})
}

// The hub answers discovery from its own governed catalog. Filtering that
// response with the hub route's empty tool table would empty it, so the hub's
// tools/list is neither buffered nor rewritten.
func TestHubToolsListIsNotFiltered(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newHostAt(t, hubConfigJSON, hubRouteName)
		if a := host.CallOnHttpRequestHeaders(rpcHeaders("POST", "", true)); a != types.HeaderStopIteration {
			t.Fatalf("request headers action = %v; want HeaderStopIteration", a)
		}
		if a := host.CallOnHttpRequestBody([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)); a != types.ActionContinue {
			t.Fatalf("request body action = %v; want Continue", a)
		}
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
			t.Errorf("hub tools/list was filtered:\n got %q\nwant %q", got, body)
		}
	})
}
