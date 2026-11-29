package main

import (
	"errors"
	"strings"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
)

// Route-target headers.
//
// The finisher is the last point on the chain that decides where a request
// goes: by design nothing after it may change the target, so it is also
// where the decision is published for the hops that cannot read Envoy
// properties. The reader is gpustack's worker middleware
// (routes/worker/proxy.py, set_port_from_model_name): a worker can host
// several instances of one model, Envoy picked exactly one of them by the
// route's weighted destinations, and the worker cannot see that choice
// unless it travels as a header.
//
// This replaces gpustack-set-header-pre-route (AUTHN/90), which did the same
// projection from the cluster_name property as the last AUTHN hop. Three
// write points, one function:
//
//   - finalizeSelection: the chosen candidate's own cluster.
//   - pinCandidate: the pinned candidate's own cluster.
//   - finisherOnHeaders with no candidate set (a non-LB route): Envoy's own
//     route entry, read from the cluster_name property as before.
//
// On an LB route the value comes from the candidate rather than from the
// property: it is the string just written to x-higress-target-cluster, so
// the two headers cannot disagree whatever the property says under a
// cluster_header override.
//
// The feature is off until a header name is configured, so an existing
// finisher CR behaves exactly as before.

// routeTargetHeadersOn reports whether any route-target header is
// configured. Checked before any host call so an unconfigured finisher pays
// nothing -- and logs nothing -- on this path.
func (c Config) routeTargetHeadersOn() bool {
	return c.clusterNameHeader != "" || c.routeNameHeader != ""
}

// writeRouteTargetHeaders publishes the routing target into the configured
// request headers. cluster is the full Envoy cluster name; haveCluster false
// means no decision could be read, in which case only the route name is
// written.
//
// The gate is the route, and nothing else: the finisher only runs on a
// matched route, so every path that route carries gets the headers with no
// path configuration at all. enableOnPathSuffix is the body rewrite's and
// deliberately does not narrow this write.
//
// Replace rather than Add: an internal redirect replays the request headers
// through the whole chain, and an append would stack one value per attempt
// under the same name. It also overwrites any client-supplied copy -- strip
// it at the listener (internal_only_headers) or in the transformer if clients
// must not influence it, as before.
//
// A header whose value cannot be derived is removed, never written empty.
// The worker parses a present header as a target and answers 404 to an
// unparsable one, where an absent header is a plain pass-through -- so the
// predecessor's habit of writing an empty value turned a diagnostic into an
// outage. Removing rather than merely skipping also covers the re-entry
// pass: an internal redirect replays the request headers, so the previous
// attempt's value would otherwise survive under the same name and send the
// worker to a target nobody chose.
func writeRouteTargetHeaders(config Config, cluster string, haveCluster bool) {
	if !config.routeTargetHeadersOn() {
		return
	}

	if config.clusterNameHeader != "" {
		service, err := clusterServiceName(cluster)
		switch {
		case !haveCluster:
			proxywasm.LogWarnf("%s: no routing target to publish under %s; removed", pluginName, config.clusterNameHeader)
			_ = proxywasm.RemoveHttpRequestHeader(config.clusterNameHeader)
		case err != nil:
			proxywasm.LogWarnf("%s: %v; %s removed", pluginName, err, config.clusterNameHeader)
			_ = proxywasm.RemoveHttpRequestHeader(config.clusterNameHeader)
		default:
			if err := proxywasm.ReplaceHttpRequestHeader(config.clusterNameHeader, service); err != nil {
				proxywasm.LogWarnf("%s: write %s failed: %v", pluginName, config.clusterNameHeader, err)
			}
		}
	}

	if config.routeNameHeader != "" {
		raw, err := proxywasm.GetProperty([]string{"route_name"})
		if err != nil {
			proxywasm.LogWarnf("%s: route_name property unavailable: %v", pluginName, err)
			return
		}
		if err := proxywasm.ReplaceHttpRequestHeader(config.routeNameHeader, string(raw)); err != nil {
			proxywasm.LogWarnf("%s: write %s failed: %v", pluginName, config.routeNameHeader, err)
		}
	}
}

// routeTargetCluster reads the routing target the way the predecessor did,
// from the cluster_name property. Only meaningful where nothing on this
// chain selected a cluster (a non-LB route): there Envoy's own route entry
// -- including its weighted pick -- IS the decision.
func routeTargetCluster() (string, bool) {
	raw, err := proxywasm.GetProperty([]string{"cluster_name"})
	if err != nil {
		proxywasm.LogWarnf("%s: cluster_name property unavailable: %v", pluginName, err)
		return "", false
	}
	return string(raw), true
}

// clusterServiceName reduces an Envoy cluster name to its service segment:
// the fourth `|`-separated field, whatever the direction or the subset
// (`outbound|80||model-2-12.static` -> `model-2-12.static`,
// `outbound|80|v1|model-2-12.static` -> `model-2-12.static`).
//
// This is gpustack-set-header-pre-route's derivation verbatim, because the
// worker parses exactly this string (parse_model_instance_target). It is
// therefore deliberately neither serviceKey (keeps a subset cluster whole)
// nor clusterFQDN (also drops the resolution suffix): both answer different
// questions for the pin and re-selection paths.
//
// Any other shape, or an empty service segment, is an error.
func clusterServiceName(cluster string) (string, error) {
	parts := strings.SplitN(cluster, "|", 4)
	if len(parts) != 4 || parts[3] == "" {
		return "", errors.New("the cluster_name is not in the right format, expected format xxxx|xx||xxx")
	}
	return parts[3], nil
}
