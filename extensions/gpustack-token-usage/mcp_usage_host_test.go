package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

var mcpHostConfig = json.RawMessage(`{
	"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"},
	"header_add": {"X-GPUStack-Auth-Token": "forward-token"},
	"report_header_add": {"X-GPUStack-Auth-Token": "report-token"},
	"mcp": {"enabled": true, "pathPrefixes": ["/mcp"], "maxResponseBodyBytes": 1048576}
}`)

type mcpExchange struct {
	body                []byte
	respHeaders         [][2]string
	resp                []byte
	contentType         string
	httpStatus, details string
}

// runMcpExchange drives one MCP tools/call to stream done and returns its
// usage report, or false when none was produced.
func runMcpExchange(t *testing.T, x mcpExchange) (gjson.Result, bool) {
	t.Helper()
	host, status := wasmtest.NewTestHost(mcpHostConfig)
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	t.Cleanup(host.Reset)
	host.InitHttp()
	if err := host.SetRouteName("gpustack/mcp-server-7"); err != nil {
		t.Fatal(err)
	}
	if err := host.SetClusterName("outbound|80||mcp-server-7.static"); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"upstream", "address"}, []byte("10.0.0.1:80")); err != nil {
		t.Fatal(err)
	}
	if x.details == "" {
		x.details = "via_upstream"
	}
	if x.httpStatus == "" {
		x.httpStatus = "200"
	}
	if err := host.SetProperty([]string{"response", "code_details"}, []byte(x.details)); err != nil {
		t.Fatal(err)
	}

	host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"},
		{":method", "POST"},
		{":path", "/mcp/default/weather"},
		{"content-type", "application/json"},
		{"x-request-id", "req-1"},
		{"x-mse-consumer", "key.gpustack-7"},
		{"mcp-session-id", "sess-1"},
	})
	host.CallOnHttpRequestBody(x.body)

	contentType := x.contentType
	if contentType == "" {
		contentType = "application/json"
	}
	respHeaders := append([][2]string{{":status", x.httpStatus}, {"content-type", contentType}}, x.respHeaders...)
	host.CallOnHttpResponseHeaders(respHeaders)
	host.CallOnHttpStreamingResponseBody(x.resp, true)
	host.CompleteHttp()

	callouts := drainPendingReports(t, host)
	if len(callouts) == 0 {
		return gjson.Result{}, false
	}
	if len(callouts) != 1 {
		t.Fatalf("got %d usage reports; want 1", len(callouts))
	}
	var tokens []string
	for _, h := range callouts[0].Headers {
		if strings.EqualFold(h[0], "X-GPUStack-Auth-Token") {
			tokens = append(tokens, h[1])
		}
	}
	if len(tokens) != 1 || tokens[0] != "report-token" {
		t.Fatalf("MCP report credentials = %v, want only report-token", tokens)
	}
	return firstReport(t, callouts[0].Body), true
}

// A successful tools/call produces one mcp_tool row carrying the server, the
// namespaced tool, both byte counts and the session id.
func TestMcpToolCallIsReported(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup","arguments":{"city":"Sz"}}}`)
		resp := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"sunny"}]}}`)
		report, ok := runMcpExchange(t, mcpExchange{body: body, resp: resp})
		if !ok {
			t.Fatal("no usage report for a tools/call")
		}

		if got := report.Get("call_type").String(); got != "mcp_tool" {
			t.Errorf("call_type = %q, want mcp_tool (%s)", got, report.Raw)
		}
		if got := report.Get("mcp_server_id").Int(); got != 7 {
			t.Errorf("mcp_server_id = %d, want 7", got)
		}
		if got := report.Get("tool_name").String(); got != "weather___lookup" {
			t.Errorf("tool_name = %q, want weather___lookup", got)
		}
		if got := report.Get("mcp_session_id").String(); got != "sess-1" {
			t.Errorf("mcp_session_id = %q, want sess-1", got)
		}
		if got := report.Get("input_bytes").Int(); got != int64(len(body)) {
			t.Errorf("input_bytes = %d, want %d", got, len(body))
		}
		if got := report.Get("output_bytes").Int(); got != int64(len(resp)) {
			t.Errorf("output_bytes = %d, want %d", got, len(resp))
		}
		if got := report.Get("status_code").Int(); got != 200 {
			t.Errorf("status_code = %d, want 200", got)
		}
		if !report.Get("completed").Bool() {
			t.Error("completed = false, want true")
		}
		if report.Get("mcp_error").Exists() {
			t.Error("mcp_error present on a successful call")
		}
		if got := report.Get("user_id").Int(); got != 7 {
			t.Errorf("user_id = %d, want 7", got)
		}
		if got := report.Get("access_key").String(); got != "key" {
			t.Errorf("access_key = %q, want key", got)
		}
		if got := report.Get("model").String(); got != "weather" {
			t.Errorf("model = %q, want the server slug", got)
		}
		if got := report.Get("request_path").String(); got != "/mcp/default/weather" {
			t.Errorf("request_path = %q", got)
		}
		if got := report.Get("request_method").String(); got != "POST" {
			t.Errorf("request_method = %q", got)
		}
	})
}

// An HTTP 200 whose body is a JSON-RPC error is a failed call: the row
// carries the resolved 500 and the explicit mcp_error flag.
func TestMcpToolCallRPCErrorIsFailure(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`)
		resp := []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown tool"}}`)
		report, ok := runMcpExchange(t, mcpExchange{body: body, resp: resp})
		if !ok {
			t.Fatal("no usage report for a failed tools/call")
		}
		if got := report.Get("status_code").Int(); got != 500 {
			t.Errorf("status_code = %d, want 500 for a JSON-RPC error", got)
		}
		if !report.Get("mcp_error").Bool() {
			t.Error("mcp_error = false, want true")
		}
		if !report.Get("completed").Bool() {
			t.Error("completed = false; the response did reach its end")
		}
	})
}

// A tool reports its own failure with result.isError rather than a JSON-RPC
// error. Both response shapes have to count as a failed call.
func TestMcpToolCallResultIsErrorIsFailure(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`)
		resp := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"boom"}],"isError":true}}`)
		report, ok := runMcpExchange(t, mcpExchange{body: body, resp: resp})
		if !ok {
			t.Fatal("no usage report for a failed tools/call")
		}
		if got := report.Get("status_code").Int(); got != 500 {
			t.Errorf("status_code = %d, want 500 for isError=true", got)
		}
		if !report.Get("mcp_error").Bool() {
			t.Error("mcp_error = false, want true")
		}
	})
}

// Streamable HTTP may answer with an event stream instead of one JSON body.
// The isError flag has to be read from the event payload as well.
func TestMcpToolCallResultIsErrorInSSEIsFailure(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`)
		resp := []byte("event: message\n" +
			`data: {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"boom"}],"isError":true}}` + "\n\n")
		report, ok := runMcpExchange(t, mcpExchange{
			body:        body,
			resp:        resp,
			contentType: "text/event-stream",
		})
		if !ok {
			t.Fatal("no usage report for a failed SSE tools/call")
		}
		if got := report.Get("status_code").Int(); got != 500 {
			t.Errorf("status_code = %d, want 500 for isError=true", got)
		}
		if !report.Get("mcp_error").Bool() {
			t.Error("mcp_error = false, want true")
		}
	})
}

// An explicit false is a successful call, not an absent flag.
func TestMcpToolCallResultIsErrorFalseIsSuccess(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`)
		resp := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}],"isError":false}}`)
		report, ok := runMcpExchange(t, mcpExchange{body: body, resp: resp})
		if !ok {
			t.Fatal("no usage report for a successful tools/call")
		}
		if got := report.Get("status_code").Int(); got != 200 {
			t.Errorf("status_code = %d, want 200 for isError=false", got)
		}
		if report.Get("mcp_error").Exists() {
			t.Error("mcp_error present on a successful call")
		}
	})
}

// The upstream may issue a session id on the response; it replaces the one
// the request carried.
func TestMcpSessionIDFromResponse(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`)
		report, ok := runMcpExchange(t, mcpExchange{
			body:        body,
			respHeaders: [][2]string{{"mcp-session-id", "sess-2"}},
			resp:        []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`),
		})
		if !ok {
			t.Fatal("no usage report")
		}
		if got := report.Get("mcp_session_id").String(); got != "sess-2" {
			t.Errorf("mcp_session_id = %q, want sess-2", got)
		}
	})
}

// Discovery is not a call: no row at all, not even an empty one.
func TestMcpDiscoveryIsNotReported(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		report, ok := runMcpExchange(t, mcpExchange{
			body: []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`),
			resp: []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`),
		})
		if ok {
			t.Fatalf("tools/list produced a usage report: %s", report.Raw)
		}
	})
}

func TestMcpHTTPOutcome(t *testing.T) {
	for _, tc := range []struct {
		status, details string
		completed       bool
	}{
		{"201", "via_upstream", true},
		{"429", "via_upstream", false},
		{"503", "upstream_reset_before_response_started{connection_termination}", false},
		{"504", "response_timeout", false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			wasmtest.RunGoTest(t, func(t *testing.T) {
				report, ok := runMcpExchange(t, mcpExchange{
					body:       []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`),
					httpStatus: tc.status, details: tc.details, resp: []byte("response"), contentType: "text/plain",
				})
				if !ok || report.Get("status_code").Raw != tc.status || !report.Get("completed").Exists() || report.Get("completed").Bool() != tc.completed {
					t.Fatalf("want status %s, completed %v, got %s", tc.status, tc.completed, report.Raw)
				}
			})
		})
	}
}
