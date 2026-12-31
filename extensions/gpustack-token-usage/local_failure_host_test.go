package main

import (
	"encoding/json"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

var tokenHostConfig = json.RawMessage(`{
	"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"},
	"header_add": {"X-GPUStack-Auth-Token": "gateway-secret"}
}`)

// A request that reached an engine is reported however it ended. Only an
// HTTP 2xx response that came from the engine and reached its end is a completed one:
// the error body the gateway writes for an engine that hung up ends just as
// well, but nobody was served.
func TestOutcomeOfARequestInItsReport(t *testing.T) {
	const usage = `{"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	const hungUp = "upstream_reset_before_response_started{connection_termination}"
	for _, c := range []struct {
		name, details, status, contentType string
		// chunks of the response body; nil for a header-only response.
		chunks []string
		// cut stops before the end of the body.
		cut           bool
		wantStatus    int64
		wantCompleted bool
		wantTokens    int64
	}{
		{"engine hung up", hungUp, "503", "text/plain", []string{"upstream connect error"}, false, 503, false, 0},
		{"engine hung up on a stream request", hungUp, "503", "text/event-stream", []string{"upstream connect error"}, false, 503, false, 0},
		{"engine hung up, no body", hungUp, "503", "text/plain", nil, false, 503, false, 0},
		{"engine took too long", "response_timeout", "504", "text/plain", []string{"upstream request timeout"}, false, 504, false, 0},
		{"no content", "via_upstream", "204", "application/json", nil, false, 204, true, 0},
		{"redirect", "via_upstream", "302", "text/plain", []string{"redirect"}, false, 302, false, 0},
		{"answered", "via_upstream", "200", "application/json", []string{usage}, false, 200, true, 7},
		{"streamed", "via_upstream", "200", "text/event-stream", []string{"data: " + usage + "\n\n", "data: [DONE]\n\n"}, false, 200, true, 7},
		{"stream cut", "via_upstream", "200", "text/event-stream", []string{"data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"}, true, 200, false, 0},
		{"engine says 503", "via_upstream", "503", "application/json", []string{`{"error":"busy"}`}, false, 503, false, 0},
		// Whatever holds a request until its model serves may give up on it.
		{"too many wait", "via_upstream", "429", "application/json", []string{`{"error":{"code":"too_many_waiting"}}`}, false, 429, false, 0},
		{"waited too long", "via_upstream", "504", "application/json", []string{`{"error":{"code":"model_starting"}}`}, false, 504, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			host, status := wasmtest.NewTestHost(tokenHostConfig)
			if status != types.OnPluginStartStatusOK {
				t.Fatalf("plugin start: %v", status)
			}
			defer host.Reset()
			host.InitHttp()
			if err := host.SetClusterName("outbound|80||model-7-0.static"); err != nil {
				t.Fatal(err)
			}
			for path, value := range map[[2]string]string{
				{"upstream", "address"}:      "10.0.0.1:80",
				{"response", "code_details"}: c.details,
			} {
				if err := host.SetProperty(path[:], []byte(value)); err != nil {
					t.Fatal(err)
				}
			}
			host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "gateway"}, {":method", "POST"}, {":path", "/v1/chat/completions"},
				{"content-type", "application/json"},
			})
			host.CallOnHttpRequestBody([]byte(`{"model":"qwen","messages":[]}`))
			host.CallOnHttpResponseHeaders([][2]string{{":status", c.status}, {"content-type", c.contentType}},
				wasmtest.WithEndOfStream(c.chunks == nil))
			for i, chunk := range c.chunks {
				host.CallOnHttpStreamingResponseBody([]byte(chunk), i == len(c.chunks)-1 && !c.cut)
			}
			host.CompleteHttp()

			callouts := drainPendingReports(t, host)
			if len(callouts) != 1 {
				t.Fatalf("got %d usage reports; want 1", len(callouts))
			}
			report := firstReport(t, callouts[0].Body)
			if got := report.Get("status_code").Int(); got != c.wantStatus {
				t.Errorf("status_code = %d; want %d", got, c.wantStatus)
			}
			if got := report.Get("completed").Bool(); got != c.wantCompleted {
				t.Errorf("completed = %v; want %v", got, c.wantCompleted)
			}
			if got := report.Get("total_token").Int(); got != c.wantTokens {
				t.Errorf("total_token = %d; want %d", got, c.wantTokens)
			}
		})
	}
}
