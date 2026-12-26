package main

import (
	"testing"

	wasmhost "github.com/higress-group/wasm-go/pkg/test"
)

func TestFallbackModelIsNamedOnlyForADeploymentThatWasStarting(t *testing.T) {
	cases := []struct {
		name   string
		tried  string
		backup bool
		want   string
	}{
		{"starting", "model-1-0.static", true, "backup"},
		{"starting, by name", "model-1-0.dns", true, "backup"},
		{"failed instance", "model-1-11.static", true, ""},
		{"instance with a similar id", "model-1-10.static", true, ""},
		{"another main deployment", "model-1-0.static", false, ""},
	}
	wasmhost.RunGoTest(t, func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetHandles()
				host := finisherHost(t)
				defer host.Reset()
				host.InitHttp()
				publish(t, host, Candidate{Cluster: clusterB1, Kind: KindInstance, ModelName: "backup", Fallback: tc.backup})
				host.CallOnHttpRequestHeaders(request(
					[2]string{fallbackFromHeader, "route"},
					[2]string{triedClustersHeader, tc.tried},
				))
				host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}})
				got := ""
				for _, h := range host.GetResponseHeaders() {
					if h[0] == fallbackModelHeader || h[0] == "x-gpustack-fallback-model" {
						got = h[1]
					}
				}
				if got != tc.want {
					t.Errorf("%s = %q, want %q", fallbackModelHeader, got, tc.want)
				}
				host.CompleteHttp()
			})
		}
	})
}
