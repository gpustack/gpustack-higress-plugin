// GPUStack-local request header handling (no upstream counterpart).

package provider

import (
	"net/http"
	"strings"

	"github.com/higress-group/wasm-go/pkg/wrapper"
)

// Apply the same upstream protocol on the initial request, retries and health checks.
// Some providers redirect HTTPS requests when Envoy forwards the HTTP ingress scheme.
func (c *ProviderConfig) transformRequestHeaders(p Provider, ctx wrapper.HttpContext, apiName ApiName, headers http.Header) {
	if handler, ok := p.(TransformRequestHeadersHandler); ok {
		handler.TransformRequestHeaders(ctx, apiName, headers)
	}
	if c.usesHTTPS() {
		headers.Set("X-Forwarded-Proto", "https")
	}
}

func (c *ProviderConfig) usesHTTPS() bool {
	var endpoint string
	switch c.typ {
	case providerTypeOpenAI:
		// GPUStack also uses the OpenAI adapter for its own model deployments.
		if c.openaiCustomUrl == "" && (strings.HasPrefix(c.id, "gpustack-model-") || strings.HasPrefix(c.id, "ai-route-route-")) {
			return false
		}
		endpoint = c.openaiCustomUrl
	case providerTypeAzure:
		endpoint = c.azureServiceUrl
	case providerTypeDify:
		endpoint = c.difyApiUrl
	case providerTypeVllm:
		endpoint = c.vllmCustomUrl
		if endpoint == "" {
			return false
		}
	case providerTypeOllama, providerTypeGeneric, "":
		return false
	}
	if endpoint != "" {
		scheme, rest, ok := strings.Cut(endpoint, "://")
		return ok && strings.EqualFold(scheme, "https") && rest != "" && rest[0] != '/'
	}
	// GPUStack registers hosted providers over HTTPS. A bare providerDomain
	// override carries no scheme, so preserve the incoming header in that case.
	return c.providerDomain == ""
}
