package main

import (
	"regexp"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

// A deployment that scaled itself to zero is published as one candidate that
// leads back to the GPUStack Server, named like an instance with the id 0. The
// Server starts the deployment and holds the request, or answers 503, and then
// the request may go to the route's backup like after any other failure.

// fallbackModelHeader tells the client which model answered while the one it
// asked for was starting.
const fallbackModelHeader = "X-GPUStack-Fallback-Model"

const ctxKeyFallbackModel = "gpustack_lb_fallback_model"

var coldStartPattern = regexp.MustCompile(`^model-\d+-0\.(static|dns)$`)

// noteColdFallback remembers the model that stands in for a deployment that is
// not running. tried are the services the request was sent to before.
func noteColdFallback(ctx wrapper.HttpContext, pick *Candidate, tried []string) {
	if !pick.Fallback || pick.ModelName == "" {
		return
	}
	for _, service := range tried {
		if coldStartPattern.MatchString(service) {
			ctx.SetContext(ctxKeyFallbackModel, pick.ModelName)
			return
		}
	}
}

func onHttpResponseHeaders(ctx wrapper.HttpContext, _ Config) types.Action {
	uploadDone(ctx)
	if model := ctx.GetStringContext(ctxKeyFallbackModel, ""); model != "" {
		_ = proxywasm.ReplaceHttpResponseHeader(fallbackModelHeader, model)
	}
	return types.ActionContinue
}
