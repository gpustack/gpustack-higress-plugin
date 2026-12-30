package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

func TestReportCredentialsAreNotForwarded(t *testing.T) {
	wasmtest.RunTest(t, checkReportCredentials)
}

func checkReportCredentials(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stream     bool
		reportAuth bool
	}{
		{name: "non-streaming", reportAuth: true},
		{name: "streaming", stream: true, reportAuth: true},
		{name: "no report credential"},
		{name: "streaming without report credential", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := `{"endpoint":{"service_name":"metrics","service_port":80,"path":"/usage"},"header_add":{"X-GPUStack-Auth-Token":"forward-token"}}`
			if tc.reportAuth {
				config = strings.TrimSuffix(config, "}") + `,"report_header_add":{"X-GPUStack-Auth-Token":"report-token"}}`
			}
			host, status := wasmtest.NewTestHost(json.RawMessage(config))
			if status != types.OnPluginStartStatusOK {
				t.Fatal("token usage plugin failed to start")
			}
			defer host.Reset()
			host.InitHttp()
			if err := host.SetClusterName("outbound|80||model-4-1.static"); err != nil {
				t.Fatal(err)
			}
			if err := host.SetProperty([]string{"upstream", "address"}, []byte("127.0.0.1:8000")); err != nil {
				t.Fatal(err)
			}
			host.CallOnHttpRequestHeaders([][2]string{
				{":method", "POST"}, {":path", "/v1/chat/completions"},
				{":authority", "gpustack"}, {"content-type", "application/json"},
				{"X-GPUStack-Auth-Token", "client-supplied"},
			})
			var forwarded []string
			for _, h := range host.GetRequestHeaders() {
				if strings.EqualFold(h[0], "X-GPUStack-Auth-Token") {
					forwarded = append(forwarded, h[1])
				}
			}
			if len(forwarded) != 1 || forwarded[0] != "forward-token" {
				t.Fatalf("forwarded credentials = %v, want only forward-token", forwarded)
			}
			request := `{"model":"test","messages":[{"role":"user","content":"hello"}]}`
			contentType := "application/json"
			response := `{"model":"test","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107}}`
			if tc.stream {
				request = strings.TrimSuffix(request, "}") + `,"stream":true}`
				contentType = "text/event-stream"
				response = "data: " + response + "\n\ndata: [DONE]\n\n"
			}
			host.CallOnHttpRequestBody([]byte(request))
			host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", contentType}})
			host.CallOnHttpStreamingResponseBody([]byte(response), true)
			host.CompleteHttp()
			calls := drainPendingReports(t, host)
			if len(calls) != 1 {
				t.Fatalf("report count = %d, want 1", len(calls))
			}
			var credentials []string
			for _, h := range calls[0].Headers {
				if strings.EqualFold(h[0], "X-GPUStack-Auth-Token") {
					credentials = append(credentials, h[1])
				}
			}
			if tc.reportAuth && (len(credentials) != 1 || credentials[0] != "report-token") {
				t.Fatalf("report credentials = %v, want only report-token", credentials)
			}
			if !tc.reportAuth && len(credentials) != 0 {
				t.Fatalf("report inherited forwarding credentials: %v", credentials)
			}
			var metrics ModelUsageMetrics
			if err := json.Unmarshal([]byte(firstReport(t, calls[0].Body).Raw), &metrics); err != nil {
				t.Fatal(err)
			}
			if metrics.InputToken != 100 || metrics.OutputToken != 7 || metrics.TotalToken != 107 {
				t.Fatalf("incorrect usage report: %+v", metrics)
			}
		})
	}
}
