package main

import (
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// Envoy's 4xx/5xx redirect replays the original request. The context rule
// must never publish the failed branch again, even on a shared cluster.
func TestContextLengthFallback(t *testing.T) {
	for _, tc := range []struct{ prompt, model string }{{"[1,2]", "small"}, {"[1,2,3]", "large"}} {
		t.Run(tc.model, func(t *testing.T) {
			body := []byte(`{"model":"client","prompt":` + tc.prompt + `}`)
			headers := [][2]string{
				{":method", "POST"}, {":authority", "example.org"},
				{":path", "/v1/completions"}, {"content-type", "application/json"},
				{"x-higress-llm-model", "client"},
			}
			redirect := append(headers, [2]string{fallbackFromHeader, "route.internal"}, [2]string{targetClusterHeader, "shared"})
			run := func(config string, headers [][2]string, check func(wasmtest.TestHost)) {
				t.Helper()
				host, status := wasmtest.NewTestHost([]byte(config))
				defer host.Reset()
				if status != types.OnPluginStartStatusOK {
					t.Fatal("plugin startup failed")
				}
				host.CallOnHttpRequestHeaders(append([][2]string(nil), headers...))
				host.CallOnHttpRequestBody(body)
				check(host)
			}
			mixed := strings.Replace(contextRule, `"kind":"provider","targetId":"21"`, `"kind":"instance","targetId":"21"`, 1)
			run(mixed, headers, func(host wasmtest.TestHost) {
				raw, _ := host.GetProperty([]string{FilterStateCandidates})
				if gjson.GetBytes(raw, "candidates.0.modelName").String() != tc.model {
					t.Fatalf("wrong primary %s", raw)
				}
			})
			checkRedirect := func(host wasmtest.TestHost) {
				if raw, _ := host.GetProperty([]string{FilterStateCandidates}); len(raw) > 0 {
					t.Fatalf("redirect reselected primary: %s", raw)
				}
				for _, h := range host.GetRequestHeaders() {
					if h[0] == targetClusterHeader {
						t.Fatal("fallback retained primary cluster")
					}
				}
			}
			run(mixed, redirect, checkRedirect)
			run(`{"modelMapping":{"client":"reserve"},"enableOnPathSuffix":["*"]}`, redirect, func(host wasmtest.TestHost) {
				if got := gjson.GetBytes(host.GetRequestBody(), "model").String(); got != "reserve" {
					t.Fatalf("fallback model = %q", got)
				}
			})
			run(`{"mode":"finisher"}`, redirect, checkRedirect)
		})
	}
}
