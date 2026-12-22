// GPUStack-local test (no upstream counterpart): `gpustack-model` end to end
// on the in-process wasm host -- provider/gpustack_model.go.
//
// The type carries the behaviour these deployments had while they rode
// `type: openai`, and is now its own provider, so what is pinned is the
// behaviour itself, per provider shape (what core renders) and per request:
// the cluster Host, the path by capability, the systemone asset drop, the
// max_tokens rewrite, the developer-role conversion, the Claude conversion
// (or its absence when the field says both protocols are native), and the
// request-priority injection. The same host calls under `go` and under a real
// wasm build. The field's own states are in
// gpustack_model_protocols_integration_test.go.

package main

import (
	"encoding/json"
	"sort"
	"testing"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/provider"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmhost "github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	gpustackModelCluster       = "outbound|80||model-7-3.static"
	gpustackModelClusterAsHost = "outbound-80--model-7-3.static"
)

type gpustackModelShape struct {
	config           map[string]interface{} // the provider entry, without type/apiTokens
	priority         bool                   // engine set: body carries priority
	claudeTranslated bool                   // upstreamProtocols [openai]: a Claude request is translated to chat completions
}

type gpustackModelRequest struct {
	name  string
	path  string
	body  string
	check func(t *testing.T, s gpustackModelShape, headers [][2]string, body []byte)
}

func gpustackModelConfig(s gpustackModelShape) json.RawMessage {
	provider := map[string]interface{}{
		"type":      "gpustack-model",
		"apiTokens": []string{"sk-shape"},
	}
	for k, v := range s.config {
		provider[k] = v
	}
	data, _ := json.Marshal(map[string]interface{}{"provider": provider})
	return data
}

// exchange runs one request through a fresh host and returns what the plugin
// did: the body-phase action, the final request headers (sorted: the host
// stores them in a map, so their order is not part of the contract) and the
// final body.
func gpustackModelExchange(t *testing.T, cfg json.RawMessage, path string, headers [][2]string, body string) (types.Action, [][2]string, []byte) {
	t.Helper()
	host, status := wasmhost.NewTestHost(cfg)
	defer host.Reset()
	require.Equal(t, types.OnPluginStartStatusOK, status)

	all := append([][2]string{
		{":authority", "example.com"},
		{":path", path},
		{":method", "POST"},
		{"Content-Type", "application/json"},
		{provider.TargetClusterHeader, gpustackModelCluster},
	}, headers...)
	host.CallOnHttpRequestHeaders(all)
	action := host.CallOnHttpRequestBody([]byte(body))
	out := host.GetRequestHeaders()
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return action, out, host.GetRequestBody()
}

func TestGpustackModelBehaviour(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		shapes := map[string]gpustackModelShape{
			"plain": {},
			"sglang priority": {
				config:   map[string]interface{}{"engine": "sglang"},
				priority: true,
			},
			// The field absent means both protocols native; saying [openai]
			// alone is what turns the Claude -> OpenAI translation on.
			"openai only": {
				config:           map[string]interface{}{"upstreamProtocols": []string{"openai"}},
				claudeTranslated: true,
			},
			// Core never renders a custom url for a model deployment; if one
			// is present anyway it must not redirect a self-hosted request.
			"custom base url is ignored": {
				config: map[string]interface{}{"openaiCustomUrl": "http://upstream.local/api"},
			},
		}

		// Invariants of every processed request.
		common := func(t *testing.T, headers [][2]string, wantPath string) {
			require.Equal(t, gpustackModelClusterAsHost, headerValue(headers, ":authority"),
				"the gpustack-lb cluster is the Host, for worker-side attribution")
			require.Equal(t, wantPath, headerValue(headers, ":path"))
			require.Equal(t, "Bearer sk-shape", headerValue(headers, "authorization"))
			require.Empty(t, headerValue(headers, "x-gpustack-request-priority"),
				"the internal source header must not reach the upstream")
		}
		// The body carries a priority only for a shape with a target.
		priority := func(t *testing.T, s gpustackModelShape, body []byte) {
			if s.priority {
				require.Equal(t, int64(20), gjson.GetBytes(body, "priority").Int(), "%s", body)
			} else {
				require.False(t, gjson.GetBytes(body, "priority").Exists(), "%s", body)
			}
		}
		anthropicBody := `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
		requests := []gpustackModelRequest{
			{
				name: "chat completion",
				path: "/v1/chat/completions",
				body: `{"model":"o3","max_tokens":50,"messages":[{"role":"developer","content":"d"},{"role":"user","content":"hi"}]}`,
				check: func(t *testing.T, s gpustackModelShape, headers [][2]string, body []byte) {
					common(t, headers, "/v1/chat/completions")
					require.Equal(t, int64(50), gjson.GetBytes(body, "max_completion_tokens").Int(), "%s", body)
					require.False(t, gjson.GetBytes(body, "max_tokens").Exists(), "%s", body)
					require.Equal(t, "system", gjson.GetBytes(body, "messages.0.role").String(), "%s", body)
					priority(t, s, body)
				},
			},
			{
				name: "embeddings",
				path: "/v1/embeddings",
				body: `{"model":"m","input":"x"}`,
				check: func(t *testing.T, s gpustackModelShape, headers [][2]string, body []byte) {
					common(t, headers, "/v1/embeddings")
					priority(t, s, body)
				},
			},
			{
				name: "systemone",
				path: "/v1/systemone",
				body: `{"images":["http://i/1.png"],"assets":{"a":"http://i/1.png"},"question":"q"}`,
				check: func(t *testing.T, s gpustackModelShape, headers [][2]string, body []byte) {
					common(t, headers, "/v1/systemone")
					require.True(t, gjson.GetBytes(body, "images").Exists(), "%s", body)
					require.False(t, gjson.GetBytes(body, "assets").Exists(), "%s", body)
				},
			},
			{
				name: "anthropic messages",
				path: "/v1/messages",
				body: anthropicBody,
				check: func(t *testing.T, s gpustackModelShape, headers [][2]string, body []byte) {
					if s.claudeTranslated {
						// Translated to chat completions by the framework.
						common(t, headers, "/v1/chat/completions")
						require.True(t, gjson.GetBytes(body, "messages").Exists(), "%s", body)
						return
					}
					// Both protocols native: path and body pass through.
					common(t, headers, "/v1/messages")
					require.JSONEq(t, anthropicBody, string(body))
				},
			},
		}

		for name, s := range shapes {
			for _, r := range requests {
				t.Run(name+"/"+r.name, func(t *testing.T) {
					action, headers, body := gpustackModelExchange(t, gpustackModelConfig(s), r.path,
						[][2]string{{"x-gpustack-request-priority", "20"}}, r.body)
					require.Equal(t, types.ActionContinue, action)
					r.check(t, s, headers, body)
				})
			}
		}
	})
}

// A path the framework does not classify stays unread: no body copy, the
// body passes through byte for byte, engine declared or not. (/v1/rerank is
// classified and /v2/rerank claimed, so both are read when an engine is
// declared -- gpustack_model_dialect_integration_test.go.)
func TestGpustackModelUnprocessedPathIsUntouched(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		body := `{"model":"m","query":"q","documents":[{"content":[{"type":"text","text":"a"}]}]}`
		cfg := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{"engine": "sglang"}})
		action, headers, out := gpustackModelExchange(t, cfg, "/v1/score", nil, body)
		require.Equal(t, types.ActionContinue, action)
		require.Equal(t, gpustackModelClusterAsHost, headerValue(headers, ":authority"))
		require.Equal(t, "/v1/score", headerValue(headers, ":path"))
		require.Equal(t, body, string(out))
		require.Empty(t, gjson.GetBytes(out, "priority").Raw, "an unread body gets no priority")
	})
}

// protocol "original" + basePathHandling removePrefix: handleRequestHeaders
// puts the stripped original path back after TransformRequestHeaders, which
// used to undo the tokenize normalization and send /v1/tokenize to vLLM as a
// 404. RestoreRequestPath re-applies it after that restoration.
func TestGpustackModelTokenizePathSurvivesBasePathRestore(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		cfg := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{
			"protocol":         "original",
			"basePath":         "/gateway",
			"basePathHandling": "removePrefix",
		}})
		for _, tt := range []struct{ in, want string }{
			{"/gateway/v1/tokenize?x=1", "/tokenize?x=1"},
			{"/gateway/v1/detokenize?x=1", "/detokenize?x=1"},
		} {
			_, headers, _ := gpustackModelExchange(t, cfg, tt.in, nil, `{"model":"m","prompt":"hi"}`)
			require.Equal(t, tt.want, headerValue(headers, ":path"), "request path %s", tt.in)
		}
	})
}

// With no apiTokens the inbound credential is forwarded, resolved the way the
// openai entry did: x-api-key becomes a Bearer Authorization.
func TestGpustackModelForwardsInboundCredential(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		data, _ := json.Marshal(map[string]interface{}{"provider": map[string]interface{}{"type": "gpustack-model"}})
		_, headers, _ := gpustackModelExchange(t, data, "/v1/embeddings",
			[][2]string{{"x-api-key", "inbound-key"}}, `{"model":"m","input":"x"}`)
		require.Equal(t, "Bearer inbound-key", headerValue(headers, "authorization"))
	})
}

// An older plugin treats an unknown type as a config error, which is why the
// type has to ship before GPUStack renders it: pin that the new one loads.
func TestGpustackModelLoadsOnItsOwn(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		host, status := wasmhost.NewTestHost(gpustackModelConfig(gpustackModelShape{}))
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)
	})
}
