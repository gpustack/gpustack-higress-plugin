package main

import (
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

// Clients send a content-type with requests that have no body, a DELETE or a
// cancel for instance. Envoy never calls the body callback for those, so a
// request that is held at its headers is held forever.
func TestARequestWithoutABodyIsNotHeld(t *testing.T) {
	const path = "/v1/chat/completions"
	for _, contentType := range []string{"application/json", "multipart/form-data; boundary=x"} {
		for _, method := range []string{"GET", "DELETE", "POST"} {
			for _, ended := range []bool{true, false} {
				host, status := wasmtest.NewTestHost(tokenHostConfig)
				if status != types.OnPluginStartStatusOK {
					t.Fatalf("plugin start: %v", status)
				}
				host.InitHttp()
				if err := host.SetClusterName("outbound|80||gpustack.static"); err != nil {
					t.Fatal(err)
				}
				action := host.CallOnHttpRequestHeaders([][2]string{
					{":authority", "gateway"}, {":method", method}, {":path", path},
					{"content-type", contentType},
				}, wasmtest.WithEndOfStream(ended))
				if ended && action != types.ActionContinue {
					t.Errorf("%s %s without a body is held: %v", method, contentType, action)
				}
				if !ended && contentType == "application/json" && action == types.ActionContinue {
					t.Errorf("%s %s with a body is not read", method, contentType)
				}
				if !wasmtest.HasHeaderWithValue(host.GetRequestHeaders(), "X-GPUStack-Auth-Token", "gateway-secret") {
					t.Errorf("%s %s lacks the gateway token", method, contentType)
				}
				host.CompleteHttp()
				if n := len(drainPendingReports(t, host)); ended && n != 0 {
					t.Errorf("%s %s without a body was reported %d times", method, contentType, n)
				}
				host.Reset()
			}
		}
	}
}
