// GPUStack-local test (no upstream counterpart): the header side of
// gpustack_model.go -- host attribution and the credential. Replaces
// openai_host_test.go, which covered the same behaviour while these
// deployments rode `type: openai`.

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
