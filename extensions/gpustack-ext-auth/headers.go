// Header plumbing shared by the request-building and response-applying halves
// of the authorization call.
//
// reconvertHeaders / extractHeader / sendResponse are derived from the Higress
// ext-auth plugin's `util` package.
// Upstream: https://github.com/alibaba/higress/blob/c8b82797c51a97faca46e2ae12990453f5026802/plugins/wasm-go/extensions/ext-auth/util/utils.go
// Keep this attribution when editing.

package main

import (
	"net/http"
	"sort"
	"strings"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
)

// Request headers this plugin reads or writes. Lower-case: Envoy normalises
// header names on the way in, and every comparison below assumes it.
const (
	headerAuthorization = "authorization"
	headerXAPIKey       = "x-api-key"
	headerCookie        = "cookie"

	// headerLLMModel names the model the request is for. Injected upstream of
	// this plugin; the marker is bound to its value.
	headerLLMModel = "x-higress-llm-model"

	// headerFallbackFrom marks a request Envoy re-ran through the chain after
	// an internal redirect: the fallback plugin sets it on the redirected
	// request, so its presence is what tells a redirect pass from a first one.
	headerFallbackFrom = "x-higress-fallback-from"

	// headerConsumer is the caller identity the authorization service returns
	// and ai-statistics writes into the access log.
	headerConsumer = "x-mse-consumer"

	// headerKeyRef asserts a `refs`-table identity, the counterpart of
	// headerAccessKey for credentials the plugin cannot verify itself. The
	// server also returns it on a form-A response so the plugin has something
	// to index a resolved identity by.
	headerKeyRef = "x-gpustack-key-ref"

	// headerAccessKey carries the identity the plugin resolved locally, so the
	// server can skip authentication and evaluate policy only (design form B).
	//
	// It must be unforgeable from outside: the transformer plugin strips any
	// client-supplied copy at priority 810, this plugin re-injects a trusted
	// value at 360, and the server only honours it when the gateway token
	// validates. Adding it here without the matching strip rule would let any
	// client claim any access key.
	headerAccessKey = "x-gpustack-access-key"

	// headerAPIKeyID carries the id of the API key the caller presented, as an
	// integer, so the usage report can name the key by its row rather than by
	// its access key. A custom key recreated under the same access key is a
	// new row, and only the id tells the two apart when the flush settles the
	// report (gpustack/gpustack#7584, #7860).
	//
	// Produced by the server on every /token-auth 200 whose caller is a key,
	// and by this plugin on the local-skip path from the entry's `id`. Like
	// headerAccessKey it is unforgeable from outside: the transformer strips a
	// client-supplied copy at 810, this plugin drops it again at 360, and only
	// an authoritative value is ever written back. token-usage reads it and
	// strips it before the request continues, so it never reaches the model.
	headerAPIKeyID = "x-gpustack-api-key-id"

	// headerDownstreamConn carries this request's client connection address to
	// the authorization call, so the server can bind the marker it mints to it
	// and refuse that marker on any other connection.
	//
	// The plugin is the only party that can read `source.address`, so the
	// server never derives this -- it embeds whatever value arrives here at
	// mint time and compares against whatever arrives on the pass that presents
	// the marker. Both values come from this plugin, set fresh on every call
	// from `source.address`, which is why a client-supplied copy is worthless:
	// it is overwritten with the connection the client is actually on. This
	// closes the gap that the plugin's own marker binding cannot reach -- the
	// server's marker carries no such claim, the plugin cannot verify it
	// locally and forwards it, and without this the server accepts it on any
	// connection. Not declared in allowed_headers for the same reason the
	// marker is not: it is protocol between this plugin and the server, not a
	// client header an operator opted into.
	headerDownstreamConn = "x-gpustack-downstream-conn"

	// headerRouteName carries the matched Envoy route_name on the outbound
	// authorization call, raw (including any namespace prefix), so the server
	// can resolve the target resource with the same key the gateway uses
	// (route_name -> prefix -> record id) instead of inferring it from a model
	// header or request path.
	//
	// Lives only on the authorization call: never added to the downstream or
	// upstream request, and never declared in allowed_headers. Read from the
	// route_name already resolved and pinned by DisableReroute(); any
	// client-supplied copy is dropped/overwritten so a caller cannot spoof
	// another route.
	headerRouteName = "x-gpustack-route-name"

	// headerRequestPriority carries the caller's inference request priority,
	// as GPustack defines it: an integer, larger meaning more urgent, 0 the
	// baseline and a negative value below it, absent meaning "no priority
	// configured". ai-proxy translates it
	// into the backend's own form (gpustack/gpustack#6739); this plugin only
	// answers "how urgent is this caller", never "how does vLLM want it".
	//
	// Written only when the resolved identity's entry carries a priority. A
	// client-supplied copy is dropped at the start of the request phase, and
	// on the server-authorised path the server's own response header of the
	// same name is relayed via allowed_upstream_headers, so an absent header
	// always means "unconfigured" and never "forged".
	headerRequestPriority = "x-gpustack-request-priority"
)

// credentialHeaders are the request headers that carry an end-user credential.
// Form B strips all of them from the authorization call: having asserted an
// identity, forwarding the credential too would make the server authenticate
// it anyway, which is exactly the work form B exists to avoid.
var credentialHeaders = []string{headerAuthorization, headerXAPIKey, headerCookie}

// Forward-auth headers, set when endpoint_mode is forward_auth.
const (
	headerOriginalMethod   = "x-original-method"
	headerOriginalURI      = "x-original-uri"
	headerXForwardedProto  = "x-forwarded-proto"
	headerXForwardedMethod = "x-forwarded-method"
	headerXForwardedURI    = "x-forwarded-uri"
	headerXForwardedHost   = "x-forwarded-host"
)

// reconvertHeaders flattens an http.Header into the [][2]string shape the
// wasm host call expects, sorted for a stable request line ordering.
func reconvertHeaders(headers http.Header) [][2]string {
	var ret [][2]string
	if headers == nil {
		return ret
	}
	for k, vs := range headers {
		for _, v := range vs {
			ret = append(ret, [2]string{k, v})
		}
	}
	sort.SliceStable(ret, func(i, j int) bool {
		return ret[i][0] < ret[j][0]
	})
	return ret
}

// extractHeader returns the first value for headerKey, which must be
// lower-case. Empty string when absent.
func extractHeader(headers [][2]string, headerKey string) string {
	for _, header := range headers {
		if strings.EqualFold(header[0], headerKey) {
			return strings.TrimSpace(header[1])
		}
	}
	return ""
}

func sendResponse(statusCode uint32, detail string, headers http.Header, body []byte) error {
	return proxywasm.SendHttpResponseWithDetail(statusCode, detail, reconvertHeaders(headers), body, -1)
}
