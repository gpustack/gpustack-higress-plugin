// GPUStack-local test (no upstream counterpart): `upstreamProtocols` on the
// gpustack-model provider, end to end on the in-process wasm host.
//
//   [openai]     a Claude request is translated to chat completions by the
//                framework (the pre-existing path, pinned here so the field
//                cannot lose it);
//   [anthropic]  an OpenAI chat request goes to the engine as a Claude request
//                (path, headers, body), a Claude request passes through, the
//                other OpenAI endpoints are refused with a gateway 400, and
//                the request-priority body member is not written into a
//                Claude body.
//
// The reverse response conversion is pinned at the provider level
// (provider/gpustack_model_test.go): claude.go makes no host calls.

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/config"
	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/provider"
	plugintest "github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/test"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmhost "github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func gpustackModelProtocolConfig(protocols string, engine string) json.RawMessage {
	entry := map[string]interface{}{
		"type":      "gpustack-model",
		"apiTokens": []string{"sk-proto"},
	}
	if protocols != "" {
		entry["upstreamProtocols"] = json.RawMessage(protocols)
	}
	if engine != "" {
		entry["engine"] = engine
	}
	data, _ := json.Marshal(map[string]interface{}{"provider": entry})
	return data
}

func TestGpustackModelOpenAIOnlyTranslatesClaudeInbound(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		body := `{"model":"m","max_tokens":10,"system":"s","messages":[{"role":"user","content":"hi"}]}`
		action, headers, out := gpustackModelExchange(t, gpustackModelProtocolConfig(`["openai"]`, ""),
			"/v1/messages", nil, body)
		require.Equal(t, types.ActionContinue, action)
		require.Equal(t, "/v1/chat/completions", headerValue(headers, ":path"))
		require.Equal(t, gpustackModelClusterAsHost, headerValue(headers, ":authority"))
		// The framework's Claude -> OpenAI request conversion ran.
		require.Equal(t, "system", gjson.GetBytes(out, "messages.0.role").String(), "%s", out)
		require.Equal(t, "user", gjson.GetBytes(out, "messages.1.role").String(), "%s", out)
		require.False(t, gjson.GetBytes(out, "system").Exists(), "%s", out)
	})
}

func TestGpustackModelAnthropicOnly(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		chat := `{"model":"m","max_tokens":50,"stream":false,"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`

		t.Run("an OpenAI chat request reaches the engine as a Claude request", func(t *testing.T) {
			action, headers, out := gpustackModelExchange(t, gpustackModelProtocolConfig(`["anthropic"]`, ""),
				"/v1/chat/completions", nil, chat)
			require.Equal(t, types.ActionContinue, action)
			require.Equal(t, "/v1/messages", headerValue(headers, ":path"))
			require.Equal(t, "2023-06-01", headerValue(headers, "anthropic-version"))
			require.Equal(t, gpustackModelClusterAsHost, headerValue(headers, ":authority"))
			require.Equal(t, "Bearer sk-proto", headerValue(headers, "authorization"))
			require.Equal(t, "s", gjson.GetBytes(out, "system").String(), "%s", out)
			require.Equal(t, int64(50), gjson.GetBytes(out, "max_tokens").Int(), "%s", out)
			require.Equal(t, int64(1), gjson.GetBytes(out, "messages.#").Int(), "%s", out)
			require.Equal(t, "user", gjson.GetBytes(out, "messages.0.role").String(), "%s", out)
			require.Equal(t, "hi", gjson.GetBytes(out, "messages.0.content").String(), "%s", out)
		})

		// (The legacy /v1-openai prefix is not classified by the plugin at all
		// -- ClassifyPath knows no such prefix -- so it gets no apiName and no
		// translation, for every provider alike; not this field's concern.)

		t.Run("a Claude request is native and passes through", func(t *testing.T) {
			body := `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
			action, headers, out := gpustackModelExchange(t, gpustackModelProtocolConfig(`["anthropic"]`, ""),
				"/v1/messages", nil, body)
			require.Equal(t, types.ActionContinue, action)
			require.Equal(t, "/v1/messages", headerValue(headers, ":path"))
			require.Empty(t, headerValue(headers, "anthropic-version"), "an inbound header is not decorated")
			require.JSONEq(t, body, string(out))
		})

		// An explicit Anthropic capability path is where a native Claude
		// request goes, so it is where a translated one has to land too.
		t.Run("an explicit anthropic capability path is the translated destination", func(t *testing.T) {
			cfg := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{
				"upstreamProtocols": []string{"anthropic"},
				"capabilities":      map[string]interface{}{"anthropic/v1/messages": "/api/v1/messages"},
			}})
			action, headers, out := gpustackModelExchange(t, cfg, "/v1/chat/completions", nil, chat)
			require.Equal(t, types.ActionContinue, action)
			require.Equal(t, "/api/v1/messages", headerValue(headers, ":path"))
			require.Equal(t, "s", gjson.GetBytes(out, "system").String(), "%s", out)

			native := `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
			_, headers, _ = gpustackModelExchange(t, cfg, "/v1/messages", nil, native)
			require.Equal(t, "/api/v1/messages", headerValue(headers, ":path"))
		})

		// An endpoint the operator declared explicitly passes through
		// natively on this entry -- and still gets what the framework writes
		// into a native body: the engine payload dialect, and the priority
		// member (the exclusion is for the translated chat request alone).
		declared := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{
			"upstreamProtocols": []string{"anthropic"},
			"engine":            "sglang",
			"capabilities": map[string]interface{}{
				"openai/v1/embeddings": "/v1/embeddings",
				"cohere/v1/rerank":     "/v1/rerank",
			},
		}})
		t.Run("a declared OpenAI endpoint is native and takes the engine dialect and the priority", func(t *testing.T) {
			_, _, out := gpustackModelExchange(t, declared, "/v1/embeddings", [][2]string{{"x-gpustack-request-priority", "20"}},
				`{"model":"m","messages":[[{"role":"user","content":[{"type":"text","text":"a"}]}]]}`)
			require.Equal(t, "a", gjson.GetBytes(out, "input.0.text").String(), "%s", out)
			require.Equal(t, int64(20), gjson.GetBytes(out, "priority").Int(), "%s", out)

			_, headers, out := gpustackModelExchange(t, declared, "/v1/rerank", nil,
				`{"model":"m","query":{"content":[{"type":"text","text":"q"}]},"documents":[{"content":[{"type":"text","text":"a"}]}]}`)
			require.Equal(t, "/v1/rerank", headerValue(headers, ":path"))
			require.Equal(t, "q", gjson.GetBytes(out, "query.0.text").String(), "%s", out)
			require.False(t, gjson.GetBytes(out, "return_documents").Bool(), "%s", out)
		})

		t.Run("a bodyless undeclared endpoint is refused, chat declared native or not", func(t *testing.T) {
			cfg := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{
				"upstreamProtocols": []string{"anthropic"},
				"capabilities":      map[string]interface{}{"openai/v1/chatcompletions": "/v1/chat/completions"},
			}})
			t.Run("a bodyless undeclared endpoint is refused", func(t *testing.T) {
				host, status := wasmhost.NewTestHost(cfg)
				defer host.Reset()
				require.Equal(t, types.OnPluginStartStatusOK, status)
				action := host.CallOnHttpRequestHeaders([][2]string{{":authority", "example.com"}, {":path", "/v1/models"}, {":method", "GET"}})
				require.Equal(t, types.ActionPause, action)
				reply := host.GetLocalResponse()
				require.NotNil(t, reply)
				require.Equal(t, "upstream_protocol_anthropic_only", reply.StatusCodeDetail)
			})
			// A second host only after the first is reset: the emulator routes
			// go-mode host calls globally, and two live hosts hang.
			t.Run("the declared one is native: the chat body passes as is", func(t *testing.T) {
				chatNative := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":5}`
				_, headers, out := gpustackModelExchange(t, cfg, "/v1/chat/completions", nil, chatNative)
				require.Equal(t, "/v1/chat/completions", headerValue(headers, ":path"))
				require.JSONEq(t, chatNative, string(out))
			})
		})

		t.Run("the other OpenAI endpoints are refused, not forwarded", func(t *testing.T) {
			for _, path := range []string{"/v1/embeddings", "/v1/completions", "/v1/images/generations", "/v1/responses"} {
				action, _, _ := gpustackModelExchange(t, gpustackModelProtocolConfig(`["anthropic"]`, ""),
					path, nil, `{"model":"m","input":"x"}`)
				require.Equal(t, types.ActionPause, action, "%s", path)
			}
		})

		t.Run("systemone still rides the entry", func(t *testing.T) {
			action, headers, out := gpustackModelExchange(t, gpustackModelProtocolConfig(`["anthropic"]`, ""),
				"/v1/systemone", nil, `{"images":["http://i/1.png"],"assets":{"a":"http://i/1.png"},"question":"q"}`)
			require.Equal(t, types.ActionContinue, action)
			require.Equal(t, "/v1/systemone", headerValue(headers, ":path"))
			require.False(t, gjson.GetBytes(out, "assets").Exists(), "%s", out)
		})

		t.Run("the priority body member is not written into a Claude body", func(t *testing.T) {
			simple := `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`
			_, _, out := gpustackModelExchange(t, gpustackModelProtocolConfig(`["anthropic"]`, "sglang"),
				"/v1/chat/completions", [][2]string{{"x-gpustack-request-priority", "20"}}, simple)
			require.False(t, gjson.GetBytes(out, "priority").Exists(), "%s", out)
			require.Equal(t, "hi", gjson.GetBytes(out, "messages.0.content").String(), "%s", out)

			// The header half is unaffected.
			_, headers, _ := gpustackModelExchange(t, gpustackModelProtocolConfig(`["anthropic"]`, "vllm"),
				"/v1/chat/completions", [][2]string{{"x-gpustack-request-priority", "20"}}, simple)
			require.Equal(t, "-20", headerValue(headers, "x-vllm-priority"))
		})
	})
}

// The translated stream through main.go's streaming branch itself (the host
// emulator drops the modified chunk, so the function is called directly): the
// OpenAI terminal marker is present exactly once, at the end -- which the
// converter alone does not produce, and a client waiting for it would hang.
func TestGpustackModelAnthropicTranslatedStreamEndsWithDone(t *testing.T) {
	var pc config.PluginConfig
	require.NoError(t, ParseGlobalConfigForTest(gjson.Parse(string(gpustackModelProtocolConfig(`["anthropic"]`, ""))), &pc))
	ctx := plugintest.NewMockHttpContext()
	ctx.SetContext(provider.CtxKeyApiName, provider.ApiNameChatCompletion)

	first := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":7,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}` + "\n\n"
	out := string(OnStreamingResponseBodyForTest(ctx, pc, []byte(first), false))
	require.Contains(t, out, `"content":"Hello"`, out)
	require.NotContains(t, out, "[DONE]", "a stream that has not ended carries no terminal marker: %s", out)

	last := "event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}` + "\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	out = string(OnStreamingResponseBodyForTest(ctx, pc, []byte(last), true))
	require.Contains(t, out, `"finish_reason":"stop"`, out)
	require.Equal(t, 1, strings.Count(out, "data: [DONE]"), out)
	require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), out)

	// A native Claude stream is returned as is, marker included or not.
	ctx.SetContext(provider.CtxKeyApiName, provider.ApiNameAnthropicMessages)
	require.Equal(t, last, string(OnStreamingResponseBodyForTest(ctx, pc, []byte(last), true)))
}

// The refusal is answered in the headers phase too: a bodyless GET /v1/models
// never reaches the body callback, and must not be forwarded to a 404.
func TestGpustackModelAnthropicOnlyRefusesBodylessRequest(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		host, status := wasmhost.NewTestHost(gpustackModelProtocolConfig(`["anthropic"]`, ""))
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		action := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "example.com"},
			{":path", "/v1/models"},
			{":method", "GET"},
		})
		require.Equal(t, types.ActionPause, action)

		reply := host.GetLocalResponse()
		require.NotNil(t, reply, "no local reply")
		require.Equal(t, uint32(400), reply.StatusCode)
		require.Equal(t, "upstream_protocol_anthropic_only", reply.StatusCodeDetail)
		require.Contains(t, string(reply.Data), string(provider.ApiNameModels))
	})
}

// The refusal itself: a 400 whose detail names the cause and whose body names
// the API, so a client can tell the model's engine from a gateway fault.
func TestGpustackModelAnthropicOnlyRefusalReply(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		host, status := wasmhost.NewTestHost(gpustackModelProtocolConfig(`["anthropic"]`, ""))
		defer host.Reset()
		require.Equal(t, types.OnPluginStartStatusOK, status)

		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "example.com"},
			{":path", "/v1/embeddings"},
			{":method", "POST"},
			{"Content-Type", "application/json"},
			{provider.TargetClusterHeader, gpustackModelCluster},
		})
		action := host.CallOnHttpRequestBody([]byte(`{"model":"m","input":"x"}`))
		require.Equal(t, types.ActionPause, action)

		reply := host.GetLocalResponse()
		require.NotNil(t, reply, "no local reply")
		require.Equal(t, uint32(400), reply.StatusCode)
		require.Equal(t, "upstream_protocol_anthropic_only", reply.StatusCodeDetail)
		require.Contains(t, string(reply.Data), string(provider.ApiNameEmbeddings))
	})
}
