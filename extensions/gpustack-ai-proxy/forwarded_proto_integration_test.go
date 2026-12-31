// GPUStack-local test (no upstream counterpart).

package main

import (
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmhost "github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/require"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/util"
)

func TestForwardedProto(t *testing.T) {
	const qiniu = `{"providers":[{"type":"openai","id":"provider-3","openaiCustomUrl":"https://api.qnaigc.com/v1","apiTokens":["test"]}],"activeProviderId":"provider-3"}`
	wasmhost.RunTest(t, func(t *testing.T) {
		for _, tc := range []struct {
			name, config string
			in, want     []string
		}{
			{"Qiniu via HTTP ingress", qiniu, []string{"http"}, []string{"https"}},
			{"nonstandard HTTPS port", `{"provider":{"type":"openai","openaiCustomUrl":"https://example.com:8443/v1"}}`, nil, []string{"https"}},
			{"HTTP on port 443", `{"provider":{"type":"openai","openaiCustomUrl":"http://example.com:443/v1"}}`, []string{"http"}, []string{"http"}},
			{"HTTP behind HTTPS ingress", `{"provider":{"type":"openai","openaiCustomUrl":"http://example.com/v1"}}`, []string{"https"}, []string{"https"}},
			{"Azure HTTPS", `{"provider":{"type":"azure","azureServiceUrl":"https://example.com/openai/v1","apiTokens":["test"]}}`, nil, []string{"https"}},
			{"Dify HTTP", `{"provider":{"type":"dify","difyApiUrl":"http://example.com","apiTokens":["test"]}}`, []string{"http"}, []string{"http"}},
			{"default OpenAI", `{"provider":{"type":"openai","id":"provider-1"}}`, []string{"http"}, []string{"https"}},
			{"HTTP without header", `{"provider":{"type":"openai","openaiCustomUrl":"http://example.com/v1"}}`, nil, nil},
			{"OpenRouter repeated header", `{"provider":{"type":"openrouter","apiTokens":["test"]}}`, []string{"http", "https"}, []string{"https"}},
			{"self-hosted deployment", `{"provider":{"type":"openai","id":"gpustack-model-1"}}`, []string{"http"}, []string{"http"}},
			{"vLLM HTTPS", `{"provider":{"type":"vllm","vllmCustomUrl":"https://example.com/v1"}}`, []string{"http"}, []string{"https"}},
			{"host without scheme", `{"provider":{"type":"openai","providerDomain":"example.com"}}`, []string{"http"}, []string{"http"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				host, status := wasmhost.NewTestHost([]byte(tc.config))
				defer host.Reset()
				require.Equal(t, types.OnPluginStartStatusOK, status)
				headers := [][2]string{
					{":authority", "gateway.example.com"}, {":method", "POST"},
					{":scheme", "http"}, {":path", "/v1/chat/completions"},
					{"content-type", "application/json"},
				}
				for _, proto := range tc.in {
					headers = append(headers, [2]string{"x-forwarded-proto", proto})
				}
				host.CallOnHttpRequestHeaders(headers)
				got := util.SliceToHeader(host.GetRequestHeaders())
				require.Equal(t, tc.want, got.Values("X-Forwarded-Proto"))
				require.Equal(t, "http", got.Get(":scheme"))
				if tc.config == qiniu {
					require.Equal(t, "api.qnaigc.com", got.Get(":authority"))
					require.Equal(t, "/v1/chat/completions", got.Get(":path"))
					require.Equal(t, "Bearer test", got.Get("Authorization"))
				}
			})
		}
	})
}
