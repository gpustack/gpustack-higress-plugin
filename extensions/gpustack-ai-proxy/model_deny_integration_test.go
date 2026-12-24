// GPUStack-local test (no upstream counterpart): pins the deny hook wiring on
// the in-process wasm host -- sentinel config -> local 404 with the exclusion
// header and the requested-model message, declared models passing, and the
// unset-sentinel default staying dormant. The host observes the local reply's
// status / headers / body; it cannot exercise real Envoy flush, so end-to-end
// flush verification still needs a test cluster (README divergence 17).

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmhost "github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// modelDenyConfig renders an openai-type provider entry -- the type the server
// writes for external providers -- with identity entries for declared models
// and the wildcard mapped to the sentinel. sentinel == "" leaves
// modelDenySentinel unset (the dormant default) while keeping the mapping.
func modelDenyConfig(sentinel string) json.RawMessage {
	provider := map[string]interface{}{
		"type":      "openai",
		"apiTokens": []string{"sk-deny"},
		"modelMapping": map[string]interface{}{
			"gpt-4o": "gpt-4o",
			"*":      "not-found-model",
		},
	}
	if sentinel != "" {
		provider["modelDenySentinel"] = sentinel
	}
	data, _ := json.Marshal(map[string]interface{}{"provider": provider})
	return data
}

func modelDenyHeaderValue(headers [][2]string, key string) (string, bool) {
	for _, kv := range headers {
		if strings.EqualFold(kv[0], key) {
			return kv[1], true
		}
	}
	return "", false
}

func TestModelDenyHook(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		chatBody := func(model string) string {
			return `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
		}
		exchange := func(t *testing.T, cfg json.RawMessage, body string) (types.Action, *proxytest.LocalHttpResponse) {
			t.Helper()
			host, status := wasmhost.NewTestHost(cfg)
			defer host.Reset()
			require.Equal(t, types.OnPluginStartStatusOK, status)
			host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "example.com"},
				{":path", "/v1/chat/completions"},
				{":method", "POST"},
				{"Content-Type", "application/json"},
			})
			action := host.CallOnHttpRequestBody([]byte(body))
			return action, host.GetLocalResponse()
		}

		t.Run("undeclared model is denied with the exclusion header", func(t *testing.T) {
			action, reply := exchange(t, modelDenyConfig("not-found-model"), chatBody("gpt-4o-mini"))
			require.Equal(t, types.ActionPause, action)
			require.NotNil(t, reply)
			require.Equal(t, uint32(404), reply.StatusCode)
			require.Equal(t, "ai-proxy.model_denied", reply.StatusCodeDetail)

			ct, ok := modelDenyHeaderValue(reply.Headers, "Content-Type")
			require.True(t, ok, "content-type header missing: %v", reply.Headers)
			require.Equal(t, "application/json", ct)
			reject, ok := modelDenyHeaderValue(reply.Headers, "x-gpustack-lb-reject")
			require.True(t, ok, "exclusion header missing: %v", reply.Headers)
			require.Equal(t, "model_denied", reject)

			require.True(t, json.Valid(reply.Data), "reply body is not valid JSON: %s", reply.Data)
			doc := gjson.ParseBytes(reply.Data)
			require.Equal(t, "model_not_found", doc.Get("error.code").String())
			require.Equal(t, "invalid_request_error", doc.Get("error.type").String())
			msg := doc.Get("error.message").String()
			require.Contains(t, msg, "gpt-4o-mini", "message must name the requested model")
			require.NotContains(t, msg, "not-found-model", "message must not leak the sentinel")
		})

		t.Run("declared model passes untouched", func(t *testing.T) {
			action, reply := exchange(t, modelDenyConfig("not-found-model"), chatBody("gpt-4o"))
			require.Equal(t, types.ActionContinue, action)
			require.Nil(t, reply)
		})

		t.Run("unset sentinel stays dormant even with the wildcard mapping", func(t *testing.T) {
			action, reply := exchange(t, modelDenyConfig(""), chatBody("gpt-4o-mini"))
			require.Equal(t, types.ActionContinue, action)
			require.Nil(t, reply)
		})
	})
}
