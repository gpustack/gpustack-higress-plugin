package main

import (
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// The header is read as a plain positive integer or not at all: a sign
// prefix, a fraction, zero and a negative are all "unknown", never an
// error the request would be failed over.
func TestParseAPIKeyID(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"58", 58, true},
		{"1", 1, true},
		{"9223372036854775807", 9223372036854775807, true},
		{" 58 ", 58, true},
		{"", 0, false},
		{"   ", 0, false},
		{"0", 0, false},
		{"-58", 0, false},
		{"+58", 0, false},
		{"58.0", 0, false},
		{"1e3", 0, false},
		{"0x1", 0, false},
		{"abc", 0, false},
		{"9223372036854775808", 0, false},
	}
	for _, c := range cases {
		got := parseAPIKeyID(c.raw)
		switch {
		case c.ok && got == nil:
			t.Errorf("parseAPIKeyID(%q) = nil, want %d", c.raw, c.want)
		case !c.ok && got != nil:
			t.Errorf("parseAPIKeyID(%q) = %d, want nil", c.raw, *got)
		case c.ok && got != nil && *got != c.want:
			t.Errorf("parseAPIKeyID(%q) = %d, want %d", c.raw, *got, c.want)
		}
	}
}

// apiKeyIDHostConfig is the plain model-path report endpoint.
var apiKeyIDHostConfig = `{
	"endpoint": {"service_name": "metrics", "service_port": 80, "path": "/usage"},
	"mcp": {"enabled": true, "pathPrefixes": ["/mcp"]}
}`

// newAPIKeyIDHost starts the plugin on a fresh mock host. The mock holds the
// SDK's global lock until Reset, so only one host can be live at a time:
// a caller that loops must Reset each host before creating the next.
func newAPIKeyIDHost(t *testing.T) wasmtest.TestHost {
	t.Helper()
	host, status := wasmtest.NewTestHost([]byte(apiKeyIDHostConfig))
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	host.InitHttp()
	if err := host.SetProperty([]string{"upstream", "address"}, []byte("127.0.0.1:8000")); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"response", "code_details"}, []byte("via_upstream")); err != nil {
		t.Fatal(err)
	}
	return host
}

// headerValue finds one header in a list, case-insensitively.
func headerValue(headers [][2]string, name string) (string, bool) {
	for _, h := range headers {
		if strings.EqualFold(h[0], name) {
			return h[1], true
		}
	}
	return "", false
}

// runModelExchange drives one chat completion (streaming or not) to
// completion and returns its usage report.
func runModelExchange(t *testing.T, apiKeyID string, stream bool) gjson.Result {
	t.Helper()
	host := newAPIKeyIDHost(t)
	// Released here rather than at subtest cleanup so a caller can run
	// several exchanges in a loop (see newAPIKeyIDHost).
	defer host.Reset()
	if err := host.SetClusterName("outbound|80||model-4-1.static"); err != nil {
		t.Fatal(err)
	}
	if err := host.SetRouteName("gpustack/ai-route-route-9.internal"); err != nil {
		t.Fatal(err)
	}
	reqHeaders := [][2]string{
		{":method", "POST"}, {":path", "/v1/chat/completions"},
		{":authority", "gpustack"}, {"content-type", "application/json"},
		{"x-request-id", "req-1"},
		{"x-mse-consumer", "mykey.gpustack-42"},
	}
	if apiKeyID != "" {
		reqHeaders = append(reqHeaders, [2]string{"X-GPUStack-Api-Key-Id", apiKeyID})
	}
	host.CallOnHttpRequestHeaders(reqHeaders)

	// The header must already be gone from the upstream request, before the
	// body phase runs.
	forwarded := host.GetRequestHeaders()
	if v, ok := headerValue(forwarded, "X-GPUStack-Api-Key-Id"); ok {
		t.Errorf("the key id reached the upstream request: %q (headers %v)", v, forwarded)
	}
	// Everything else the provider needs is still there.
	if _, ok := headerValue(forwarded, "content-type"); !ok {
		t.Errorf("stripping the key id disturbed the other headers: %v", forwarded)
	}

	request := `{"model":"test","messages":[{"role":"user","content":"hello"}]}`
	contentType := "application/json"
	response := `{"model":"test","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107}}`
	if stream {
		request = strings.TrimSuffix(request, "}") + `,"stream":true}`
		contentType = "text/event-stream"
		response = "data: " + response + "\n\ndata: [DONE]\n\n"
	}
	host.CallOnHttpRequestBody([]byte(request))
	// And after the body phase rewrote the headers once more.
	if v, ok := headerValue(host.GetRequestHeaders(), "X-GPUStack-Api-Key-Id"); ok {
		t.Errorf("the key id came back after the body phase: %q", v)
	}
	host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", contentType}})
	host.CallOnHttpStreamingResponseBody([]byte(response), true)
	host.CompleteHttp()

	calls := drainPendingReports(t, host)
	if len(calls) != 1 {
		t.Fatalf("report count = %d, want 1", len(calls))
	}
	return firstReport(t, calls[0].Body)
}

// Both the streaming and the non-streaming model report carry the id when
// the header was present, and omit the field entirely when it was not.
func TestModelReportCarriesAPIKeyID(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			report := runModelExchange(t, "58", stream)
			if got := report.Get("api_key_id"); !got.Exists() || got.Int() != 58 {
				t.Errorf("stream=%v: api_key_id = %s, want 58 (%s)", stream, got.Raw, report.Raw)
			}
			// The access key is still reported beside it: the id refines the
			// row, it does not replace the key the consumer knows.
			if got := report.Get("access_key").String(); got != "mykey" {
				t.Errorf("stream=%v: access_key = %q, want mykey", stream, got)
			}
		}
	})
}

func TestModelReportOmitsAPIKeyIDWhenAbsent(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		report := runModelExchange(t, "", false)
		if report.Get("api_key_id").Exists() {
			t.Errorf("api_key_id present without the header: %s", report.Raw)
		}
		if strings.Contains(report.Raw, "api_key_id") {
			t.Errorf("the serialized payload names api_key_id without a value: %s", report.Raw)
		}
	})
}

// A garbage value is treated as absent -- never reported, never an error.
func TestModelReportTreatsGarbageAPIKeyIDAsAbsent(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, raw := range []string{"abc", "0", "-58", "+58", "58.0", "1e3"} {
			report := runModelExchange(t, raw, false)
			if report.Get("api_key_id").Exists() {
				t.Errorf("api_key_id present for header %q: %s", raw, report.Raw)
			}
		}
	})
}

// The header is stripped even on a request this plugin does not track: it is
// the gateway's channel, not the provider's. A path with no metrics endpoint
// match still passes through the header phase.
func TestAPIKeyIDIsStrippedFromUntrackedRequests(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host := newAPIKeyIDHost(t)
		defer host.Reset()
		if err := host.SetClusterName("outbound|80||some-other-svc.static"); err != nil {
			t.Fatal(err)
		}
		host.CallOnHttpRequestHeaders([][2]string{
			{":method", "POST"}, {":path", "/v1/chat/completions"},
			{":authority", "gpustack"}, {"content-type", "application/json"},
			{"X-GPUStack-Api-Key-Id", "58"},
		})
		if v, ok := headerValue(host.GetRequestHeaders(), "X-GPUStack-Api-Key-Id"); ok {
			t.Errorf("the key id reached the upstream request on an untracked route: %q", v)
		}
	})
}

// runMcpAPIKeyIDExchange drives one MCP tools/call to completion and returns
// its usage report.
func runMcpAPIKeyIDExchange(t *testing.T, apiKeyID string) gjson.Result {
	t.Helper()
	host := newAPIKeyIDHost(t)
	defer host.Reset()
	if err := host.SetRouteName("gpustack/mcp-server-7"); err != nil {
		t.Fatal(err)
	}
	if err := host.SetClusterName("outbound|80||mcp-server-7.static"); err != nil {
		t.Fatal(err)
	}
	reqHeaders := [][2]string{
		{":authority", "gateway"},
		{":method", "POST"},
		{":path", "/mcp/default/weather"},
		{"content-type", "application/json"},
		{"x-request-id", "req-1"},
		{"x-mse-consumer", "mykey.gpustack-42"},
	}
	if apiKeyID != "" {
		reqHeaders = append(reqHeaders, [2]string{"X-GPUStack-Api-Key-Id", apiKeyID})
	}
	host.CallOnHttpRequestHeaders(reqHeaders)
	if v, ok := headerValue(host.GetRequestHeaders(), "X-GPUStack-Api-Key-Id"); ok {
		t.Errorf("the key id reached the MCP upstream: %q", v)
	}
	host.CallOnHttpRequestBody([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`))
	host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "application/json"}})
	host.CallOnHttpStreamingResponseBody([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`), true)
	host.CompleteHttp()

	calls := drainPendingReports(t, host)
	if len(calls) != 1 {
		t.Fatalf("report count = %d, want 1", len(calls))
	}
	report := firstReport(t, calls[0].Body)
	if got := report.Get("call_type").String(); got != "mcp_tool" {
		t.Fatalf("call_type = %q, want mcp_tool", got)
	}
	return report
}

// The MCP report carries the id too: it is built from the same base metrics.
func TestMcpReportCarriesAPIKeyID(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		report := runMcpAPIKeyIDExchange(t, "58")
		if got := report.Get("api_key_id"); !got.Exists() || got.Int() != 58 {
			t.Errorf("api_key_id = %s, want 58 (%s)", got.Raw, report.Raw)
		}
		if got := report.Get("access_key").String(); got != "mykey" {
			t.Errorf("access_key = %q, want mykey", got)
		}
	})
}

func TestMcpReportOmitsAPIKeyIDWhenAbsent(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		report := runMcpAPIKeyIDExchange(t, "")
		if report.Get("api_key_id").Exists() {
			t.Errorf("api_key_id present without the header: %s", report.Raw)
		}
		if strings.Contains(report.Raw, "api_key_id") {
			t.Errorf("the serialized payload names api_key_id without a value: %s", report.Raw)
		}
	})
}
