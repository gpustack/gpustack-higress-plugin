// GPUStack-local file: no upstream counterpart in the Higress ai-proxy plugin.
// Sentinel-triggered model deny: when the provider's modelMapping maps the
// requested model to a configured sentinel (the server writes {"*": sentinel}
// for external providers whose declared models are the exact identity entries),
// the request is answered with a local OpenAI-style 404 instead of being
// forwarded to a provider 404 that names a model the client never requested.
// See gpustack/gpustack#6847 (phase 2).

package main

import (
	"fmt"
	"net/http"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/config"
	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/provider"
	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/util"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The deny reply must carry the LB rejection header with a reason the route's
// custom_response redirect predicate excludes, or it re-enters fallback / LB
// re-selection: gpustack renders that policy with only_redirect_upstream_code
// deliberately false (Envoy-synthesised 503s of dead endpoints must still
// re-select), and local replies traverse the encoder filters, so a bare 404
// matches the 4xx predicate. The reason value must be added to
// LB_REJECTION_REASONS on the server (gpustack gateway/client/
// networking_istio_io_v1alpha3_api.py) and deployed BEFORE or with this plugin;
// until then a deny reply on a fallback-enabled route re-enters the route.
// Same contract as gpustack-lb's reject.go rejectionHeader.
const (
	modelDenyRejectionHeader = "x-gpustack-lb-reject"
	modelDenyRejectionReason = "model_denied"
)

// modelDenyDecision is the pure gate: deny only when a sentinel is configured
// AND the final mapped model equals it. An unset sentinel (self-hosted entries,
// every pre-phase-2 config) keeps the deny off; an empty final model means no
// mapping recorded a name (protocol original, a transform that bypasses the
// mapping sites) and is deliberately not denied -- the check is fail-open in
// those corners, documented in the README.
func modelDenyDecision(sentinel, finalModel string) bool {
	return sentinel != "" && finalModel == sentinel
}

// modelDenyErrorBody renders the OpenAI-style error envelope, mirroring what
// OpenAI itself answers for an unknown or inaccessible model. The message names
// the CLIENT-requested model -- never the sentinel, which is an internal
// mapping artifact the caller must not see. Built with sjson so a model name
// carrying quotes or backslashes is escaped rather than hand-formatted into
// the JSON (same shape as toolPairingErrorBody). A request whose model member
// is not `model` -- a bodyless-model request the wildcard still mapped to the
// sentinel, or a multipart / kling `model_name` request -- gets the unnamed
// wording, since gjson reads `model` here.
func modelDenyErrorBody(requestedModel string) []byte {
	message := fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", requestedModel)
	if requestedModel == "" {
		message = "The model does not exist or you do not have access to it."
	}
	body, err := sjson.SetBytes(
		[]byte(`{"error":{"type":"invalid_request_error","param":null,"code":"model_not_found"}}`),
		"error.message", message)
	if err != nil {
		// The body must stay non-empty valid JSON (the local-reply flush
		// discipline, gpustack-lb/reject.go); fall back to the unnamed wording.
		return []byte(`{"error":{"message":"The model does not exist or you do not have access to it.","type":"invalid_request_error","param":null,"code":"model_not_found"}}`)
	}
	return body
}

// enforceModelDeny runs the deny check for the current request and reports
// whether it already sent a local reply (in which case the caller must stop
// the filter chain with types.ActionPause).
//
// It runs AFTER the provider's OnRequestBody succeeded, so the final model is
// the name the provider recorded -- the post-mapping name for every type that
// applies modelMapping, via any of the three mapping sites (mapModel,
// defaultTransformRequestBody, its multipart sibling); deepl records the raw
// unmapped name, the documented exception (README divergence 17). The requested
// name for the message comes from the body as it entered the provider
// transform: customSettings and stream-options normalization already ran, so
// an operator's customSettings model override is what gets named -- never the
// sentinel the mapping produced.
//
// Ordering note, same as enforceToolCallPairing: everything that can wait runs
// after SendHttpResponseWithDetail; the one host call before it is the consumer
// header read, because a header read is not guaranteed to still resolve once
// the local reply is queued and attribution is the point of the log line.
// ctx.DisableReroute() already ran at header entry (onHttpRequestHeader), so no
// extra host call is needed here. ActionPause -- not ActionContinue -- after the
// send is the flush discipline documented under gpustack-rate-limit / gpustack-lb.
func enforceModelDeny(ctx wrapper.HttpContext, pluginConfig config.PluginConfig, body []byte) bool {
	sentinel := pluginConfig.GetProviderConfig().GetModelDenySentinel()
	if !modelDenyDecision(sentinel, provider.GetFinalRequestModel(ctx)) {
		return false
	}

	requestedModel := gjson.GetBytes(body, "model").String()
	consumer, _ := proxywasm.GetHttpRequestHeader(headerConsumer)

	_ = proxywasm.SendHttpResponseWithDetail(
		http.StatusNotFound,
		"ai-proxy.model_denied",
		util.CreateHeaders(
			util.HeaderContentType, util.MimeTypeApplicationJson,
			modelDenyRejectionHeader, modelDenyRejectionReason,
		),
		modelDenyErrorBody(requestedModel),
		-1,
	)

	// The model and consumer live on the log line rather than on the metric:
	// both are request-controlled, and a label a caller can pick freely would
	// grow Envoy's stat registry without bound (see emitModelDenied).
	log.Warnf("[%s] rejected request: model denied by mapping sentinel: model=%q, consumer=%q",
		pluginName, requestedModel, consumer)
	emitModelDenied()
	return true
}
