package main

import (
	"strconv"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// completionExchange drives the plugin through the host emulator with an
// explicit upstream address, so the same helper covers upstream responses
// and Envoy local replies. incomplete leaves the last body chunk with
// endOfStream=false, modelling a stream cut before its normal terminus.
type completionExchange struct {
	path            string
	reqBody         string
	status          string
	contentType     string
	chunks          [][]byte
	upstreamAddress string
	incomplete      bool
}

func runCompletionExchange(t *testing.T, x completionExchange) []proxytest.HttpCalloutAttribute {
	t.Helper()
	host, status := wasmtest.NewTestHost(imageHostConfig)
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	defer host.Reset()
	host.InitHttp()
	if err := host.SetClusterName("outbound|80||model-7-flux.static"); err != nil {
		t.Fatal(err)
	}
	if x.upstreamAddress != "" {
		if err := host.SetProperty([]string{"upstream", "address"}, []byte(x.upstreamAddress)); err != nil {
			t.Fatal(err)
		}
	}
	host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"},
		{":method", "POST"},
		{":path", x.path},
		{"content-type", "application/json"},
	})
	host.CallOnHttpRequestBody([]byte(x.reqBody))
	host.CallOnHttpResponseHeaders([][2]string{
		{":status", x.status},
		{"content-type", x.contentType},
	}, wasmtest.WithEndOfStream(len(x.chunks) == 0 && !x.incomplete))
	for i, chunk := range x.chunks {
		host.CallOnHttpStreamingResponseBody(chunk, i == len(x.chunks)-1 && !x.incomplete)
	}
	host.CompleteHttp()
	return drainPendingReports(t, host)
}

// completed is true only for a 2xx response that reached its normal terminus.
// A non-2xx body that reaches end-of-stream reports the raw status and
// completed=false; a 2xx response keeps completed=true on both the streaming
// and non-streaming paths.
func TestCompletedRequires2xx(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		chatBody := `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`
		streamBody := `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`
		streamOK := [][]byte{
			[]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n"),
			[]byte("data: [DONE]\n\n"),
		}
		cases := []struct {
			name      string
			x         completionExchange
			completed bool
			status    int64
		}{
			{
				name: "upstream 429 non-streaming body reaches endOfStream",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: chatBody,
					status: "429", contentType: "application/json",
					chunks:          [][]byte{[]byte(`{"error":{"message":"rate limited"}}`)},
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 429,
			},
			{
				name: "upstream 404 non-streaming body reaches endOfStream",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: chatBody,
					status: "404", contentType: "application/json",
					chunks:          [][]byte{[]byte(`{"error":{"message":"not found"}}`)},
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 404,
			},
			{
				name: "upstream 503 streaming body reaches endOfStream",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: streamBody,
					status: "503", contentType: "text/event-stream",
					chunks:          [][]byte{[]byte("data: {\"error\":{\"message\":\"busy\"}}\n\n")},
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 503,
			},
			{
				name: "embeddings 500 reports raw status and incomplete",
				x: completionExchange{
					path: "/v1/embeddings", reqBody: `{"model":"m","input":"hi"}`,
					status: "500", contentType: "application/json",
					chunks:          [][]byte{[]byte(`{"error":{"message":"failed"}}`)},
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 500,
			},
			{
				name: "rerank 500 reports raw status and incomplete",
				x: completionExchange{
					path: "/v1/rerank", reqBody: `{"model":"m","query":"hi","documents":["a"]}`,
					status: "500", contentType: "application/json",
					chunks:          [][]byte{[]byte(`{"error":{"message":"failed"}}`)},
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 500,
			},
			{
				name: "header-only 404 reports status and incomplete",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: chatBody,
					status: "404", contentType: "application/json",
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 404,
			},
			{
				name: "non-2xx TTS response reports raw status and incomplete",
				x: completionExchange{
					path: "/v1/audio/speech", reqBody: `{"model":"m","input":"hi"}`,
					status: "503", contentType: "application/json",
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 503,
			},
			{
				name: "2xx TTS streaming passthrough reaching endOfStream reports completed",
				x: completionExchange{
					path: "/v1/audio/speech", reqBody: `{"model":"m","input":"hi"}`,
					status: "200", contentType: "audio/mpeg",
					chunks:          [][]byte{[]byte("audio bytes")},
					upstreamAddress: "10.0.0.1:80",
				},
				completed: true, status: 200,
			},
			{
				name: "2xx TTS streaming passthrough cut mid-body reports incomplete with status 200",
				x: completionExchange{
					path: "/v1/audio/speech", reqBody: `{"model":"m","input":"hi"}`,
					status: "200", contentType: "audio/mpeg",
					chunks:          [][]byte{[]byte("partial audio")},
					upstreamAddress: "10.0.0.1:80", incomplete: true,
				},
				completed: false, status: 200,
			},
			{
				name: "non-2xx unconfigured body-skip path reports raw status and incomplete",
				x: completionExchange{
					path: "/v1/custom/predict", reqBody: `{"model":"m","input":"hi"}`,
					status: "503", contentType: "application/json",
					upstreamAddress: "10.0.0.1:80",
				},
				completed: false, status: 503,
			},
			{
				name: "2xx unconfigured body-skip path stays completed when body stops before endOfStream",
				x: completionExchange{
					path: "/v1/custom/predict", reqBody: `{"model":"m","input":"hi"}`,
					status: "200", contentType: "application/octet-stream",
					chunks:          [][]byte{[]byte("partial payload")},
					upstreamAddress: "10.0.0.1:80", incomplete: true,
				},
				completed: true, status: 200,
			},
			{
				name: "2xx non-streaming stays completed",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: chatBody,
					status: "200", contentType: "application/json",
					chunks:          [][]byte{[]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)},
					upstreamAddress: "10.0.0.1:80",
				},
				completed: true, status: 200,
			},
			{
				name: "2xx streaming stays completed",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: streamBody,
					status: "200", contentType: "text/event-stream", chunks: streamOK,
					upstreamAddress: "10.0.0.1:80",
				},
				completed: true, status: 200,
			},
			{
				name: "2xx streaming cut before endOfStream reports incomplete with status 200",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: streamBody,
					status: "200", contentType: "text/event-stream",
					chunks:          [][]byte{[]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")},
					upstreamAddress: "10.0.0.1:80", incomplete: true,
				},
				completed: false, status: 200,
			},
			{
				name: "2xx non-streaming cut mid-body reports incomplete with status 200",
				x: completionExchange{
					path: "/v1/chat/completions", reqBody: chatBody,
					status: "200", contentType: "application/json",
					chunks:          [][]byte{[]byte(`{"id":"chatcmpl-1","choices":[{"index":0,"message":{"role":"assistant","content":"hi"`)},
					upstreamAddress: "10.0.0.1:80", incomplete: true,
				},
				completed: false, status: 200,
			},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				callouts := runCompletionExchange(t, c.x)
				if len(callouts) != 1 {
					t.Fatalf("got %d usage reports; want 1", len(callouts))
				}
				report := firstReport(t, callouts[0].Body)
				if report.Get("completed").Bool() != c.completed {
					t.Errorf("completed = %v; want %v (%s)", report.Get("completed").Bool(), c.completed, report.Raw)
				}
				if report.Get("status_code").Int() != c.status {
					t.Errorf("status_code = %d; want %d (%s)", report.Get("status_code").Int(), c.status, report.Raw)
				}
			})
		}
	})
}

// Envoy synthesises a 503/504 local reply after an upstream connection was
// opened (reset or timeout). upstream.address alone makes the row reported;
// status comes from :status without consulting response_code_details, and
// completed=false.
func TestEnvoyLocalStatusIsReported(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		for _, status := range []string{"503", "504"} {
			t.Run(status, func(t *testing.T) {
				callouts := runCompletionExchange(t, completionExchange{
					path:            "/v1/chat/completions",
					reqBody:         `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`,
					status:          status,
					contentType:     "application/json",
					chunks:          [][]byte{[]byte("upstream reset")},
					upstreamAddress: "10.0.0.1:80",
				})
				if len(callouts) != 1 {
					t.Fatalf("got %d usage reports; want 1", len(callouts))
				}
				report := firstReport(t, callouts[0].Body)
				want, _ := strconv.Atoi(status)
				if report.Get("status_code").Int() != int64(want) {
					t.Errorf("status_code = %d; want %d (%s)", report.Get("status_code").Int(), want, report.Raw)
				}
				if report.Get("completed").Bool() {
					t.Errorf("local reply must report completed=false: %s", report.Raw)
				}
			})
		}
	})
}

// A non-2xx image response still reports its status, completed=false, and
// zero metered media units.
func TestImageNon2xxReportsStatusAndIncomplete(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		callouts := runCompletionExchange(t, completionExchange{
			path:            "/v1/images/generations",
			reqBody:         `{"model":"flux","prompt":"a cat","n":2,"size":"512x512"}`,
			status:          "503",
			contentType:     "application/json",
			chunks:          [][]byte{[]byte(`{"error":{"message":"busy"}}`)},
			upstreamAddress: "10.0.0.1:80",
		})
		if len(callouts) != 1 {
			t.Fatalf("got %d usage reports; want 1", len(callouts))
		}
		report := firstReport(t, callouts[0].Body)
		if report.Get("status_code").Int() != 503 {
			t.Errorf("status_code = %d; want 503 (%s)", report.Get("status_code").Int(), report.Raw)
		}
		if report.Get("completed").Bool() {
			t.Errorf("non-2xx image response must report completed=false: %s", report.Raw)
		}
		if !report.Get("media_count").Exists() || !report.Get("media_pixels").Exists() {
			t.Errorf("image report missing media_count/media_pixels: %s", report.Raw)
		}
		if report.Get("media_count").Int() != 0 || report.Get("media_pixels").Int() != 0 {
			t.Errorf("non-2xx image response must meter nothing: %s", report.Raw)
		}
	})
}

// A local reply raised before an upstream connection was opened (empty
// upstream.address) produces no report.
func TestLocalReplyWithoutUpstreamProducesNoReport(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		callouts := runCompletionExchange(t, completionExchange{
			path:    "/v1/chat/completions",
			reqBody: `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`,
			status:  "429", contentType: "application/json",
			chunks: [][]byte{[]byte(`{"error":{"message":"too many requests"}}`)},
		})
		if len(callouts) != 0 {
			t.Fatalf("got %d reports for a local reply with no upstream connection; want 0", len(callouts))
		}
	})
}

// runMcpCompletionExchange drives one MCP tools/call with a configurable
// response status, optional body, and optional mid-stream cut, returning the
// report and whether one was produced.
func runMcpCompletionExchange(t *testing.T, status string, respBody []byte, incomplete bool) (gjson.Result, bool) {
	t.Helper()
	host, st := wasmtest.NewTestHost(mcpHostConfig)
	if st != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", st)
	}
	defer host.Reset()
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
	host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"},
		{":method", "POST"},
		{":path", "/mcp/default/weather"},
		{"content-type", "application/json"},
		{"x-request-id", "req-1"},
		{"x-mse-consumer", "key.gpustack-7"},
		{"mcp-session-id", "sess-1"},
	})
	host.CallOnHttpRequestBody([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup"}}`))
	host.CallOnHttpResponseHeaders([][2]string{
		{":status", status},
		{"content-type", "application/json"},
	}, wasmtest.WithEndOfStream(len(respBody) == 0 && !incomplete))
	if len(respBody) > 0 {
		host.CallOnHttpStreamingResponseBody(respBody, !incomplete)
	}
	host.CompleteHttp()
	callouts := drainPendingReports(t, host)
	if len(callouts) == 0 {
		return gjson.Result{}, false
	}
	if len(callouts) != 1 {
		t.Fatalf("got %d usage reports; want 1", len(callouts))
	}
	return firstReport(t, callouts[0].Body), true
}

// MCP follows the same 2xx completion and raw HTTP status rules as model rows:
// non-2xx responses report completed=false with their raw status even when the
// error body reaches end-of-stream; header-only 2xx (e.g. 204) reports
// completed=true; mid-stream 2xx cuts report completed=false with status 200;
// and a JSON-RPC body failure on a 2xx transport maps status_code to 500 while
// a non-2xx HTTP status wins over the body error.
func TestMcpCompletionAndStatus(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		t.Run("503 body reaching endOfStream keeps raw status and reports incomplete", func(t *testing.T) {
			report, ok := runMcpCompletionExchange(t, "503", []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`), false)
			if !ok {
				t.Fatal("no usage report for an MCP response with a body")
			}
			if got := report.Get("status_code").Int(); got != 503 {
				t.Errorf("status_code = %d; want 503 (%s)", got, report.Raw)
			}
			if report.Get("completed").Bool() {
				t.Errorf("completed = true; want false for non-2xx MCP response (%s)", report.Raw)
			}
		})
		t.Run("503 body carrying a JSON-RPC error keeps the HTTP status and reports incomplete", func(t *testing.T) {
			report, ok := runMcpCompletionExchange(t, "503", []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"boom"}}`), false)
			if !ok {
				t.Fatal("no usage report for an MCP error response with a body")
			}
			if got := report.Get("status_code").Int(); got != 503 {
				t.Errorf("status_code = %d; want 503 (%s)", got, report.Raw)
			}
			if !report.Get("mcp_error").Bool() {
				t.Errorf("mcp_error = false; want true (%s)", report.Raw)
			}
			if report.Get("completed").Bool() {
				t.Errorf("completed = true; want false for non-2xx MCP response (%s)", report.Raw)
			}
		})
		t.Run("200 body carrying a JSON-RPC error maps to 500 and stays completed", func(t *testing.T) {
			report, ok := runMcpCompletionExchange(t, "200", []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"boom"}}`), false)
			if !ok {
				t.Fatal("no usage report for an MCP error response with a 200 status")
			}
			if got := report.Get("status_code").Int(); got != 500 {
				t.Errorf("status_code = %d; want 500 (%s)", got, report.Raw)
			}
			if !report.Get("mcp_error").Bool() {
				t.Errorf("mcp_error = false; want true (%s)", report.Raw)
			}
			if !report.Get("completed").Bool() {
				t.Errorf("completed = false; 200 MCP body reaching end-of-stream sets true (%s)", report.Raw)
			}
		})
		t.Run("200 body cut mid-stream reports incomplete with status 200", func(t *testing.T) {
			report, ok := runMcpCompletionExchange(t, "200", []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":`), true)
			if !ok {
				t.Fatal("no usage report for a cut 200 MCP response")
			}
			if got := report.Get("status_code").Int(); got != 200 {
				t.Errorf("status_code = %d; want 200 (%s)", got, report.Raw)
			}
			if report.Get("completed").Bool() {
				t.Errorf("completed = true; want false for mid-stream MCP cut (%s)", report.Raw)
			}
		})
		t.Run("header-only 503 keeps raw status and stays incomplete", func(t *testing.T) {
			report, ok := runMcpCompletionExchange(t, "503", nil, false)
			if !ok {
				t.Fatal("no usage report for a header-only MCP 503 response")
			}
			if report.Get("completed").Bool() {
				t.Errorf("completed = true; header-only MCP 503 stays false (%s)", report.Raw)
			}
			if got := report.Get("status_code").Int(); got != 503 {
				t.Errorf("status_code = %d; want 503 (%s)", got, report.Raw)
			}
		})
		t.Run("header-only 204 keeps raw status and reports completed", func(t *testing.T) {
			report, ok := runMcpCompletionExchange(t, "204", nil, false)
			if !ok {
				t.Fatal("no usage report for a header-only MCP 204 response")
			}
			if !report.Get("completed").Bool() {
				t.Errorf("completed = false; header-only 2xx MCP response sets true (%s)", report.Raw)
			}
			if got := report.Get("status_code").Int(); got != 204 {
				t.Errorf("status_code = %d; want 204 (%s)", got, report.Raw)
			}
		})
	})
}

// A fallback pass is another filter-chain run of the same downstream request.
// Each pass emits its own report carrying the status that pass saw, even when
// request_id is shared.
func TestFallbackPassesReportTheirOwnStatus(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host, st := wasmtest.NewTestHost(imageHostConfig)
		if st != types.OnPluginStartStatusOK {
			t.Fatalf("plugin start: %v", st)
		}
		defer host.Reset()
		host.InitHttp()
		if err := host.SetClusterName("outbound|80||model-7-flux.static"); err != nil {
			t.Fatal(err)
		}
		if err := host.SetProperty([]string{"upstream", "address"}, []byte("10.0.0.1:80")); err != nil {
			t.Fatal(err)
		}
		pass := func(responseStatus string, chunk []byte) {
			t.Helper()
			host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "gateway"},
				{":method", "POST"},
				{":path", "/v1/chat/completions"},
				{"content-type", "application/json"},
				{"x-request-id", "req-fallback-1"},
			})
			host.CallOnHttpRequestBody([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`))
			host.CallOnHttpResponseHeaders([][2]string{
				{":status", responseStatus},
				{"content-type", "application/json"},
			}, wasmtest.WithEndOfStream(false))
			host.CallOnHttpStreamingResponseBody(chunk, true)
			host.CompleteHttp()
		}
		pass("503", []byte(`{"error":{"message":"busy"}}`))
		pass("200", []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
		callouts := drainPendingReports(t, host)
		if len(callouts) != 1 {
			t.Fatalf("got %d callout batches; want 1", len(callouts))
		}
		reports := gjson.ParseBytes(callouts[0].Body).Array()
		if len(reports) != 2 {
			t.Fatalf("got %d reports; want 2 (%s)", len(reports), callouts[0].Body)
		}
		if got := reports[0].Get("status_code").Int(); got != 503 {
			t.Errorf("first pass status_code = %d; want 503 (%s)", got, reports[0].Raw)
		}
		if got := reports[1].Get("status_code").Int(); got != 200 {
			t.Errorf("second pass status_code = %d; want 200 (%s)", got, reports[1].Raw)
		}
		if reports[0].Get("completed").Bool() {
			t.Errorf("first pass completed = true; want false (%s)", reports[0].Raw)
		}
		if !reports[1].Get("completed").Bool() {
			t.Errorf("second pass completed = false; want true (%s)", reports[1].Raw)
		}
		for i, report := range reports {
			if got := report.Get("request_id").String(); got != "req-fallback-1" {
				t.Errorf("report %d request_id = %q; want req-fallback-1", i, got)
			}
		}
	})
}
