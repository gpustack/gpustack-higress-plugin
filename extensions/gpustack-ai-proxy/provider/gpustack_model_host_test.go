// GPUStack-local test (no upstream counterpart): the header side of
// gpustack_model.go -- host attribution, the credential and the
// tokenize/detokenize path normalization. Replaces openai_host_test.go,
// which covered the same behaviour while these deployments rode
// `type: openai`.

package provider

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func gpustackModelHostSubject(apiTokens []string) *gpustackModelProvider {
	p := &gpustackModelProvider{
		config: ProviderConfig{
			protocol:  protocolOpenAI,
			apiTokens: apiTokens,
			failover:  &failover{ctxApiTokenInUse: "openai-token-key"},
		},
	}
	p.config.setDefaultCapabilities((&gpustackModelProviderInitializer{}).DefaultCapabilities())
	return p
}

func gpustackModelHostCtx() *mockMultipartHttpContext {
	ctx := newMockMultipartHttpContext()
	ctx.SetContext("openai-token-key", "test-token")
	return ctx
}

// The header side reads live request headers through proxywasm for the path
// mapping (util.OverwriteRequestPathHeaderByCapability) and the credential,
// which nil-derefs outside a VM; so the path is exercised only on the
// in-process host (gpustack_model_integration_test.go), and here the
// credential comes from apiTokens via the ctx. apiName is "" throughout.
func TestGpustackModelTransformRequestHeadersHost(t *testing.T) {
	t.Run("the gpustack-lb cluster becomes the Host, sanitized", func(t *testing.T) {
		p := gpustackModelHostSubject([]string{"test-token"})
		headers := http.Header{}
		headers.Set(":authority", "gateway.example.com")
		headers.Set(TargetClusterHeader, "outbound|8080||instance-1")
		headers.Set("Content-Length", "12")

		p.TransformRequestHeaders(gpustackModelHostCtx(), "", headers)

		assert.Equal(t, "outbound-8080--instance-1", headers.Get(":authority"))
		assert.Equal(t, "Bearer test-token", headers.Get("Authorization"))
		assert.Empty(t, headers.Get("Content-Length"), "the body may be rewritten")
	})

	t.Run("without a selection the inbound authority is left alone", func(t *testing.T) {
		p := gpustackModelHostSubject([]string{"test-token"})
		headers := http.Header{}
		headers.Set(":authority", "gateway.example.com")

		p.TransformRequestHeaders(gpustackModelHostCtx(), "", headers)

		// openai writes api.openai.com here; a self-hosted upstream is not
		// OpenAI, and the Envoy route addresses it regardless.
		assert.Equal(t, "gateway.example.com", headers.Get(":authority"))
	})
	// The "no apiTokens" branch resolves the credential from live request
	// headers, which also nil-derefs outside a VM: covered on the in-process
	// host by TestGpustackModelForwardsInboundCredential.
}

// The path normalization touches only the passed header map, so unlike the
// capability path rewrite it is unit-testable here.
func TestGpustackModelTransformRequestHeadersTokenizePaths(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"/v1/tokenize -> /tokenize", "/v1/tokenize", "/tokenize"},
		{"/v1/detokenize -> /detokenize", "/v1/detokenize", "/detokenize"},
		{"query preserved on tokenize", "/v1/tokenize?model=foo&x=1", "/tokenize?model=foo&x=1"},
		{"query preserved on detokenize", "/v1/detokenize?x=1", "/detokenize?x=1"},
		{"bare /tokenize unchanged", "/tokenize", "/tokenize"},
		{"bare /detokenize unchanged", "/detokenize", "/detokenize"},
		{"bare path with query unchanged", "/tokenize?x=1", "/tokenize?x=1"},
		{"sub-path unchanged", "/v1/tokenize/foo", "/v1/tokenize/foo"},
		{"trailing slash unchanged", "/v1/tokenize/", "/v1/tokenize/"},
		{"other path unchanged", "/v1/models", "/v1/models"},
		{"other path with query unchanged", "/v1/models?x=1", "/v1/models?x=1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := gpustackModelHostSubject([]string{"test-token"})
			headers := http.Header{}
			headers.Set(":path", tt.in)

			p.TransformRequestHeaders(gpustackModelHostCtx(), "", headers)

			assert.Equal(t, tt.want, headers.Get(":path"))
		})
	}

	t.Run("nil headers is a no-op", func(t *testing.T) {
		assert.NotPanics(t, func() { normalizeTokenizePath(nil) })
	})

	t.Run("the rewrite is idempotent", func(t *testing.T) {
		p := gpustackModelHostSubject([]string{"test-token"})
		headers := http.Header{}
		headers.Set(":path", "/v1/tokenize")

		p.TransformRequestHeaders(gpustackModelHostCtx(), "", headers)
		p.TransformRequestHeaders(gpustackModelHostCtx(), "", headers)

		assert.Equal(t, "/tokenize", headers.Get(":path"))
	})
}
