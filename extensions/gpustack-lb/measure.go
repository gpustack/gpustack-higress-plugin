package main

// Request measurements for the group conditions that only the body can
// answer -- `contextTokens` (the estimated token count of the request
// text) and `hasImage` (image content parts). See routegroups.go for the
// conditions themselves.
//
// **This role never reads the body.** The measurement is made by
// generic-proxy-router (AUTHN/900), the one filter on the chain that
// already buffers the body to find the model name, and published in the
// request context it writes to filter state (wire.RequestContext, alongside
// the body length and model name it always carried). Before the measurement
// moved up, the context role buffered the body itself on routes with a
// token or image condition -- a third copy of every multimodal request on
// the chain (router, context, finisher), in a VM with no rebuild policy, so
// the copy stayed as high-water memory for the worker's life. Reading a
// filter-state property costs nothing and keeps this role's contract what it
// was: stay in the header phase.

import (
	"encoding/json"
	"strconv"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
)

// requestMeasurements is what the group evaluation knows about the request
// body. Each value travels with a "measured" flag, because zero is a real
// measurement (an empty prompt, a body without images) and must not be read
// as "unknown". All of it comes from the router's request context.
type requestMeasurements struct {
	length    int64
	hasLength bool
	tokens    int64
	hasTokens bool
	// image is whether the request carries image parts; hasImage is whether
	// that was measured at all.
	image    bool
	hasImage bool
}

// readRequestContext reads the router's request context from filter state.
// ok is false when the router did not buffer the body (nothing published) or
// the value is unreadable; both mean "fall back to Content-Length".
func readRequestContext() (rc RequestContext, ok bool) {
	data, err := proxywasm.GetProperty([]string{FilterStateRequestContext})
	if err != nil || len(data) == 0 {
		return rc, false
	}
	if err := json.Unmarshal(data, &rc); err != nil {
		return RequestContext{}, false
	}
	return rc, true
}

// readRequestMeasurements is what handleLBMode evaluates groups with: the
// router's context, plus the Content-Length fallback for the length on paths
// the router did not buffer.
func readRequestMeasurements() requestMeasurements {
	rc, ok := readRequestContext()
	m := measurementsFromContext(rc)
	if !ok || rc.LengthBytes == nil {
		m.length, m.hasLength = contentLengthBytes()
	}
	return m
}

// measurementsFromContext is the pure half: a request context becomes the
// group evaluation's view. An absent or malformed part is "no measurement":
// the condition it feeds does not match, which routes to the full pool rather
// than blocking the request.
func measurementsFromContext(rc RequestContext) requestMeasurements {
	var m requestMeasurements
	if rc.LengthBytes != nil && *rc.LengthBytes >= 0 {
		m.length, m.hasLength = *rc.LengthBytes, true
	}
	if rc.EstimatedTokens != nil && *rc.EstimatedTokens >= 0 {
		m.tokens, m.hasTokens = *rc.EstimatedTokens, true
	}
	if rc.HasImage != nil {
		m.image, m.hasImage = *rc.HasImage, true
	}
	return m
}

// contentLengthBytes reads the Content-Length header; false when absent or
// malformed.
func contentLengthBytes() (int64, bool) {
	v, err := proxywasm.GetHttpRequestHeader("content-length")
	if err != nil || v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
