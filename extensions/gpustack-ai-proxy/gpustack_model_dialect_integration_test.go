// GPUStack-local test (no upstream counterpart): the engine payload dialects
// end to end on the in-process wasm host -- provider/payload_dialect.go.
//
// What is pinned is where the conversion sits as much as what it does: it
// runs ahead of handleRequestBody and writes the host body itself, so it
// holds on the paths that never reach the transform -- the rerank paths
// (not processed by handleRequestBody at all) and an original entry's early
// return -- and the priority member is still written after it, onto the
// converted body. The same host calls under `go` and under a real wasm build.

package main

import (
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmhost "github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGpustackModelEngineDialect(t *testing.T) {
	wasmhost.RunTest(t, func(t *testing.T) {
		sglangEmbeddings := `{"model":"m","input":[{"text":"what is this","image":"http://i/1.png"}],"dimensions":4}`
		vllmEmbeddings := `{"model":"m","messages":[[{"role":"user","content":[{"type":"text","text":"what is this"},{"type":"image_url","image_url":{"url":"http://i/1.png"}}]}]],"dimensions":4}`
		sglangRerank := `{"model":"m","query":[{"type":"text","text":"q"}],"documents":[[{"type":"text","text":"a"}],"plain"]}`
		vllmRerank := `{"model":"m","query":{"content":[{"type":"text","text":"q"}]},"documents":[{"content":[{"type":"text","text":"a"}]},"plain"]}`
		vllm := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{"engine": "vllm"}})
		sglang := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{"engine": "sglang"}})
		none := gpustackModelConfig(gpustackModelShape{})
		priority := [][2]string{{"x-gpustack-request-priority", "20"}}

		t.Run("vLLM engine: the SGLang embeddings shape is converted, priority included", func(t *testing.T) {
			action, headers, out := gpustackModelExchange(t, vllm, "/v1/embeddings", priority, sglangEmbeddings)
			require.Equal(t, types.ActionContinue, action)
			require.Equal(t, "/v1/embeddings", headerValue(headers, ":path"))
			require.Equal(t, "what is this", gjson.GetBytes(out, "messages.0.0.content.0.text").String(), "%s", out)
			require.Equal(t, "http://i/1.png", gjson.GetBytes(out, "messages.0.0.content.1.image_url.url").String(), "%s", out)
			require.False(t, gjson.GetBytes(out, "input").Exists(), "%s", out)
			require.Equal(t, int64(4), gjson.GetBytes(out, "dimensions").Int(), "%s", out)
			// Written after the conversion, onto the converted body.
			require.Equal(t, int64(-20), gjson.GetBytes(out, "priority").Int(), "%s", out)
			require.Equal(t, "-20", headerValue(headers, "x-vllm-priority"))
		})

		t.Run("SGLang engine: the vLLM embeddings shape is converted, priority included", func(t *testing.T) {
			action, headers, out := gpustackModelExchange(t, sglang, "/v1/embeddings", priority, vllmEmbeddings)
			require.Equal(t, types.ActionContinue, action)
			require.Equal(t, "/v1/embeddings", headerValue(headers, ":path"))
			require.Equal(t, "what is this", gjson.GetBytes(out, "input.0.text").String(), "%s", out)
			require.Equal(t, "http://i/1.png", gjson.GetBytes(out, "input.0.image").String(), "%s", out)
			require.False(t, gjson.GetBytes(out, "messages").Exists(), "%s", out)
			require.Equal(t, int64(20), gjson.GetBytes(out, "priority").Int(), "%s", out)
			require.Empty(t, headerValue(headers, "x-vllm-priority"))
		})

		t.Run("rerank, both spellings, both directions; the path is not rewritten", func(t *testing.T) {
			for _, path := range []string{"/v1/rerank", "/v2/rerank"} {
				action, headers, out := gpustackModelExchange(t, vllm, path, nil, sglangRerank)
				require.Equal(t, types.ActionContinue, action, path)
				require.Equal(t, path, headerValue(headers, ":path"))
				require.Equal(t, "q", gjson.GetBytes(out, "query.content.0.text").String(), "%s: %s", path, out)
				require.Equal(t, "a", gjson.GetBytes(out, "documents.0.content.0.text").String(), "%s: %s", path, out)
				require.Equal(t, "plain", gjson.GetBytes(out, "documents.1").String(), "%s: %s", path, out)
				require.False(t, gjson.GetBytes(out, "return_documents").Exists(), "%s: %s", path, out)

				action, headers, out = gpustackModelExchange(t, sglang, path, nil, vllmRerank)
				require.Equal(t, types.ActionContinue, action, path)
				require.Equal(t, path, headerValue(headers, ":path"))
				require.Equal(t, "q", gjson.GetBytes(out, "query.0.text").String(), "%s: %s", path, out)
				require.Equal(t, "a", gjson.GetBytes(out, "documents.0.0.text").String(), "%s: %s", path, out)
				require.Equal(t, "plain", gjson.GetBytes(out, "documents.1").String(), "%s: %s", path, out)
				require.False(t, gjson.GetBytes(out, "return_documents").Bool(), "%s: %s", path, out)
				require.True(t, gjson.GetBytes(out, "return_documents").Exists(), "%s: %s", path, out)
			}
		})

		t.Run("no engine declared: every shape passes byte for byte", func(t *testing.T) {
			for _, r := range []struct{ path, body string }{
				{"/v1/embeddings", sglangEmbeddings},
				{"/v1/embeddings", vllmEmbeddings},
				{"/v1/rerank", sglangRerank},
				{"/v2/rerank", vllmRerank},
			} {
				action, _, out := gpustackModelExchange(t, none, r.path, nil, r.body)
				require.Equal(t, types.ActionContinue, action, r.path)
				require.Equal(t, r.body, string(out), r.path)
			}
		})

		t.Run("a text-only body is untouched with an engine declared", func(t *testing.T) {
			for _, cfg := range []map[string]interface{}{{"engine": "vllm"}, {"engine": "sglang"}} {
				for _, r := range []struct{ path, body, want string }{
					// An engine also turns the priority on, and embeddings is an
					// endpoint that carries the member; rerank is not.
					{"/v1/embeddings", `{"model":"m","input":"x"}`, `{"model":"m","input":"x","priority":0}`},
					{"/v1/rerank", `{"model":"m","query":"q","documents":["a"]}`, `{"model":"m","query":"q","documents":["a"]}`},
					{"/v2/rerank", `{"model":"m","query":"q","documents":["a"]}`, `{"model":"m","query":"q","documents":["a"]}`},
				} {
					action, _, out := gpustackModelExchange(t, gpustackModelConfig(gpustackModelShape{config: cfg}), r.path, nil, r.body)
					require.Equal(t, types.ActionContinue, action, r.path)
					require.JSONEq(t, r.want, string(out), "%s %s", cfg["engine"], r.path)
				}
			}
		})

		// An original entry returns early inside handleRequestBody, before any
		// transform: the conversion has to have happened by then.
		t.Run("an original entry is converted too", func(t *testing.T) {
			cfg := gpustackModelConfig(gpustackModelShape{config: map[string]interface{}{"engine": "sglang", "protocol": "original"}})
			action, headers, out := gpustackModelExchange(t, cfg, "/v1/embeddings", nil, vllmEmbeddings)
			require.Equal(t, types.ActionContinue, action)
			require.Equal(t, "/v1/embeddings", headerValue(headers, ":path"))
			require.Equal(t, "what is this", gjson.GetBytes(out, "input.0.text").String(), "%s", out)
			require.False(t, gjson.GetBytes(out, "messages").Exists(), "%s", out)
		})
	})
}
