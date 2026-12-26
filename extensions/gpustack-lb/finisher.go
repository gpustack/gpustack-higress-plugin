package main

import (
	"cmp"
	"encoding/json"
	"math/rand"
	"slices"
	"strconv"
	"strings"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

// ctxKeyIsFallback marks a fallback (internal-redirect) re-entry pass, set
// by finisherOnHeaders for needsRewrite.
const ctxKeyIsFallback = "gpustack_lb_is_fallback"

const (
	targetClusterHeader = "x-higress-target-cluster"
	fallbackFromHeader  = "x-higress-fallback-from"
	// triedClustersHeader accumulates every cluster this request was
	// dispatched to, across internal-redirect passes, so a re-selection
	// pass can exclude them all (see recordTriedCluster).
	triedClustersHeader = "x-gpustack-lb-tried"

	ctxKeyChosen        = "gpustack_lb_chosen"
	ctxKeyInflightToken = "gpustack_lb_inflight_token"
	ctxKeyContentType   = "gpustack_lb_content_type"
)

type chosen struct {
	cluster   string
	key       string
	modelName string
	kind      string
	probation bool
}

func finisherOnHeaders(ctx wrapper.HttpContext, config Config) types.Action {
	// A fallback is an internal redirect that re-runs the whole filter chain.
	// With the context role re-publishing an exclusion-filtered candidate set
	// on that pass, selection proceeds normally here and the header it writes
	// simply points at a different cluster. The header only has to be handled
	// explicitly when **no** candidate set came down: a legacy fallback
	// deployment (its fallback ingress steers by this marker) or a non-LB
	// route, where any surviving x-higress-target-cluster is client-supplied
	// or stale and must not reach cluster_header routing.
	//
	// ⚠️ The marker is **trusted, and it is an ordinary request header**, so a
	// client that sets it on a non-LB route gets the header stripped here --
	// and with cluster_header in place that means no cluster at all, i.e. the
	// 503 that does not flush. Nothing here can tell it apart from one Envoy
	// set (that is precisely what makes it usable as a redirect marker), so
	// the listener has to strip it: internal_only_headers. The README records
	// this as a prerequisite next to the cluster_header patch.
	isFallback := false
	if v, err := proxywasm.GetHttpRequestHeader(fallbackFromHeader); err == nil && v != "" {
		isFallback = true
	}
	ctx.SetContext(ctxKeyIsFallback, isFallback)

	set, ok := readCandidateSet()
	if !ok {
		if isFallback {
			_ = proxywasm.RemoveHttpRequestHeader(targetClusterHeader)
		}
		// No candidate set means LB is not enabled on this route (or this is a
		// legacy fallback pass). Pass through untouched -- except that this
		// is still the last pre-router hop, so the route-target headers are
		// published from Envoy's own route entry here (see routetarget.go).
		if config.routeTargetHeadersOn() {
			cluster, have := routeTargetCluster()
			writeRouteTargetHeaders(config, cluster, have)
		}
		// Requests on routes without LB are demand like any other.
		if raw, err := proxywasm.GetProperty([]string{"cluster_name"}); err == nil {
			trackDemand(ctx, "", string(raw))
		}
		passBody(ctx)
		return types.ActionContinue
	}

	// A pin names its own target and is answered before any selection --
	// and before the empty-set rejection: when health filtering or a group
	// removed every candidate, a pinned request must still get the promised
	// 404 with `pin_miss`, not the generic no-candidate 503.
	//
	// A job follow-up (PinModeJob) stops here: see pinCandidate for why it
	// must not go through the reserve walk. A client-selected request
	// (PinModeSelect) only fixes the candidate list to the one named
	// instance and then takes the ordinary reserve path below, so the
	// instance's maxRunningRequests still applies to it.
	var ordered []Candidate
	if pin, ok := readVideoPin(); ok {
		if pin.Mode != PinModeSelect {
			return pinCandidate(ctx, config, set, pin)
		}
		c := pinnedCandidate(set, pin, config.targetRules)
		if c == nil {
			proxywasm.LogInfof("%s: pin miss: %s is not a candidate of this route", pluginName, pin.Target)
			_ = proxywasm.RemoveHttpRequestHeader(targetClusterHeader)
			return rejectPinMiss(ctx)
		}
		ordered = []Candidate{*c}
	}

	// The candidate set is empty. **We must answer ourselves**: on this route
	// Envoy's own 503 for a missing cluster measurably fails to flush to the
	// client, and the request hangs until the client times out. Removing the
	// header is only cleanup; the line below is what actually makes this
	// fail-closed.
	if len(set.Candidates) == 0 {
		_ = proxywasm.RemoveHttpRequestHeader(targetClusterHeader)
		return reject(ctx, config)
	}

	if ordered == nil {
		// The reserve walk order: the winner of the usual selection first,
		// then the rest -- so "the best candidate is momentarily full"
		// degrades to the second-best rather than to a rejection.
		pick, totals, reqID := selectCandidate(set)
		ordered = reserveOrder(set, pick, totals, reqID)
	}
	targets := make([]reserveTarget, 0, len(ordered))
	for i := range ordered {
		targets = append(targets, reserveTarget{
			targetRef: targetRef{Key: ordered[i].Key(), Cluster: ordered[i].Cluster},
			MaxRun:    ordered[i].MaxRunningRequests,
		})
	}

	// Check-and-reserve replaces the old "pick, then +1 unconditionally": the
	// cap check and the in-flight entry are now one atomic operation in the
	// store, so concurrent requests can no longer all observe room that only
	// existed once. The store's action is returned verbatim -- on redis it
	// pauses under watermark and finalizeSelection runs from the callback.
	return config.stateBackend().Reserve(targets, nowMillis(), config.maxInflightAgeMs,
		func(pick int, token string) types.Action {
			return finalizeSelection(ctx, config, ordered, pick, token)
		})
}

// reserveOrder fixes the order the finisher tries targets in: the usual
// selection's winner first, then every other candidate by descending score,
// de-duplicated by Candidate.Key() (same target = same budget, trying it
// twice can only waste a round-trip). Without scores, retain published order.
//
// A **weighted** set used to stop at the winner: weight was read as a business
// traffic split, and "the canary is full, send to stable instead" was taken to
// rewrite the split the route promised. That made a weighted route the one
// place where "the best candidate is momentarily full" degraded to a 429
// while the other targets idled (gpustack/gpustack#7224) -- and `maxRunningRequests`
// is a cap on a target, not a promise to reject. Since 0.4.0 the walk
// continues through the remaining candidates by successive weighted draws,
// so a full target's share is redistributed over the rest in proportion to
// their weights. A target that must not take more traffic says so with its
// own cap, which the reserve enforces all the same. See weightedSpillOrder.
//
// A pure function (the winner and the request id are passed in because
// selectCandidate reads them through host calls), so the ordering is
// unit-testable.
func reserveOrder(set CandidateSet, pick *Candidate, totals []float64, reqID string) []Candidate {
	if pick == nil {
		return nil
	}
	out := []Candidate{*pick}
	if isWeighted(set.Candidates) {
		return weightedSpillOrder(set.Candidates, reqID, pick)
	}
	indices := make([]int, len(set.Candidates))
	for i := range indices {
		indices[i] = i
	}
	if len(totals) > 0 {
		// Shuffle before stable sorting so equal-score fallbacks share traffic.
		rand.Shuffle(len(indices), func(i, j int) { indices[i], indices[j] = indices[j], indices[i] })
		slices.SortStableFunc(indices, func(a, b int) int { return cmp.Compare(totals[b], totals[a]) })
	}
	seen := map[string]struct{}{pick.Key(): {}}
	for _, i := range indices {
		k := set.Candidates[i].Key()
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, set.Candidates[i])
	}
	return out
}

// finalizeSelection is the tail of the decision, run synchronously on the
// shared-data backend and from the redis callback on the async one -- the
// action it returns is what the sync path hands back to the filter chain.
//
// pick comes from the store's Reserve: a 1-based index into ordered on
// success, reserveExhausted (every target full), or reserveFailOpen (the
// backend degraded -- route the preferred candidate without a reservation,
// the old soft-cap behaviour, rather than take the route down over a cache
// blip).
func finalizeSelection(ctx wrapper.HttpContext, config Config, ordered []Candidate, pick int, token string) types.Action {
	if len(ordered) == 0 {
		// Nothing to route to: answer like an empty candidate set.
		_ = proxywasm.RemoveHttpRequestHeader(targetClusterHeader)
		return reject(ctx, config)
	}
	var c *Candidate
	switch {
	case pick == reserveExhausted:
		_ = proxywasm.RemoveHttpRequestHeader(targetClusterHeader)
		countRejection(ctx, &ordered[0])
		return rejectCap(ctx, config)
	case pick == reserveFailOpen:
		c = &ordered[0]
		token = "" // nothing was reserved, so there must be nothing to release
	default:
		c = &ordered[pick-1]
	}

	// Overwrite unconditionally if the client sent the header -- this plugin
	// is the only writer, so there is no ambiguity about its origin.
	if err := proxywasm.ReplaceHttpRequestHeader(targetClusterHeader, c.Cluster); err != nil {
		proxywasm.LogErrorf("%s: write %s failed: %v", pluginName, targetClusterHeader, err)
	}
	// Accumulate the attempt on the tried-clusters header so a redirect
	// re-entry pass can exclude EVERY attempted cluster, not just the
	// last one: two main clusters returning application-level 503s would
	// otherwise alternate A -> B -> A -> B until the redirect budget
	// expires without ever draining to the fallback tier (application
	// errors do not trigger passive-health ejection, so nothing else
	// breaks the cycle). An ordinary request header, same trust caveat as
	// x-higress-fallback-from: strip it at the listener if clients must
	// not influence the exclusion set.
	if ctx.GetBoolContext(ctxKeyIsFallback, false) {
		noteColdFallback(ctx, c, triedClusters())
	}
	recordTriedCluster(triedKey(*c))

	// Publish the decision for the hops that cannot read Envoy properties
	// (see routetarget.go). The candidate's own cluster is the source: it is
	// the value just written to x-higress-target-cluster, so the two headers
	// cannot disagree.
	writeRouteTargetHeaders(config, c.Cluster, true)
	trackDemand(ctx, c.ModelID, c.Cluster)

	// The token identifies this request's in-flight entry; the store hands it
	// back at onHttpStreamDone so exactly this entry is released. An empty
	// token means nothing was written, and the release is skipped.
	ctx.SetContext(ctxKeyChosen, chosen{cluster: c.Cluster, key: c.Key(), modelName: c.ModelName, kind: c.Kind, probation: c.Probation})
	ctx.SetContext(ctxKeyInflightToken, token)
	proxywasm.LogDebugf("%s: selected %s (model=%s, reserve=%d)",
		pluginName, c.Cluster, c.ModelName, pick)

	// By this point the selection is done and the header is written -- so
	// **requests with no body, non-JSON bodies, or non-matching paths still
	// get a decision**. This route's weighted_clusters has been displaced by
	// cluster_header, so no header means no cluster: the decision must never
	// return early.
	if !needsRewrite(ctx, config, c) {
		passBody(ctx)
		return types.ActionContinue
	}

	contentType, _ := proxywasm.GetHttpRequestHeader("content-type")
	ctx.SetContext(ctxKeyContentType, contentType)
	proxywasm.RemoveHttpRequestHeader("content-length")
	ctx.BufferRequestBody()
	ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
	return types.HeaderStopIteration
}

// needsRewrite decides whether this request needs its body buffered to
// rewrite the model name. A candidate with no modelName is a by-pass (passed
// through verbatim), so the body is never read.
// needsRewrite reports whether the finisher has to read the body. The last
// check is the one that matters for memory: when the router has already
// read the body and published the model name it carries
// (wire.RequestContext.BodyModel, read from the same field this plugin
// would rewrite, BodyModelKey), and that name is exactly the chosen
// candidate's, the rewrite would be a no-op -- so the body is not copied
// into this VM at all. That is the common case on a route without a model
// mapping, and on a multimodal request it is the difference between a
// 50 MB copy per worker VM and none.
//
// The skip is never taken on a fallback re-entry pass: the previous pass
// may already have rewritten the body to the candidate that failed, so the
// body's model name is not what the router saw. Unknown BodyModel (the
// router did not buffer, or the body is multipart) keeps the old behaviour.
func needsRewrite(ctx wrapper.HttpContext, config Config, pick *Candidate) bool {
	isFallback := ctx.GetBoolContext(ctxKeyIsFallback, false)
	if pick.ModelName == "" {
		return false
	}
	path, err := proxywasm.GetHttpRequestHeader(":path")
	if err != nil {
		return false
	}
	if idx := strings.Index(path, "?"); idx != -1 {
		path = path[:idx]
	}
	matched := false
	for _, suffix := range config.enableOnPathSuffix {
		if suffix == "*" || strings.HasSuffix(path, suffix) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	contentType, _ := proxywasm.GetHttpRequestHeader("content-type")
	mt := baseMediaType(contentType)
	if !(mt == mtJSON || mt == mtMultipart) || !ctx.HasRequestBody() {
		return false
	}
	if !isFallback && mt == mtJSON {
		if rc, ok := readRequestContext(); ok && rc.BodyModel != "" && rc.BodyModel == pick.ModelName && rc.BodyModelKey == config.modelKey {
			// Only when the router read the same field this plugin would
			// rewrite: equal values under different keys prove nothing.
			proxywasm.LogInfof("%s: body model %q already equals the chosen candidate's; body not read", pluginName, rc.BodyModel)
			// The rewrite path publishes modelToHeader even when the body is
			// left alone; keep that contract here, with the same value (the
			// resolved model).
			if config.modelToHeader != "" {
				_ = proxywasm.ReplaceHttpRequestHeader(config.modelToHeader, pick.ModelName)
			}
			return false
		}
	}
	return true
}

func finisherOnBody(ctx wrapper.HttpContext, config Config, body []byte) types.Action {
	uploadDone(ctx)
	pick, ok := ctx.GetContext(ctxKeyChosen).(chosen)
	if !ok || pick.modelName == "" || len(body) == 0 {
		return types.ActionContinue
	}
	contentType, _ := ctx.GetContext(ctxKeyContentType).(string)
	// The finisher's resolver is the simple one: whatever the client sent, it
	// is rewritten to the chosen candidate's modelName (the publisher already
	// resolved the mapping via modelMappers).
	return rewriteBody(config, body, contentType, func(string) string { return pick.modelName })
}

// finisherOnStreamDone does two things at once because they already share the
// same hook: release the in-flight entry, and read the response properties for
// passive health marking. They go to the store as one record, which lets the
// redis backend settle both in a single round-trip.
func finisherOnStreamDone(ctx wrapper.HttpContext, config Config) {
	releaseDemand(ctx)
	pick, ok := ctx.GetContext(ctxKeyChosen).(chosen)
	if !ok {
		return
	}
	now := nowMillis()
	token, _ := ctx.GetContext(ctxKeyInflightToken).(string)

	// provider candidates take no part in passive health marking: their single
	// DNS cluster has many endpoints, so ejecting the whole cluster is an
	// over-reaction -- leave the choice within the cluster to Envoy. The
	// in-flight entry is still released; only the health verdict is skipped.
	oc := outcomeIgnored
	if pick.kind != KindProvider {
		oc = outcomeSuccess
		if isConnectivityFailure() {
			oc = outcomeFailure
		}
	}

	// The threshold is resolved **here**, not in the store: normally
	// unhealthyThreshold, tightened to 1 when this request was admitted during
	// a recovery window. Deciding it once, on this side, is what keeps the two
	// backends from being able to answer the question differently.
	threshold := config.unhealthyThreshold
	if pick.probation {
		threshold = 1
	}

	config.stateBackend().Done(doneRecord{
		Cluster:     pick.cluster,
		InflightKey: pick.key,
		Token:       token,
		Outcome:     oc,
		NowMs:       now,
		MaxAgeMs:    config.maxInflightAgeMs,
		Threshold:   threshold,
		CooldownMs:  config.cooldownMs,
		RampMs:      config.rampMs,
	})
	// One line per filter-chain run. An internal-redirect re-selection runs
	// this once per pass (verified on a live gateway), so the pair
	// "selected ... / stream done ..." repeats per attempt and the in-flight
	// accounting stays per-attempt without compensation.
	proxywasm.LogDebugf("%s: stream done: cluster=%s outcome=%d", pluginName, pick.cluster, oc)
}

// recordTriedCluster appends the cluster to the tried-clusters header,
// comma-separated, deduplicated. The header survives internal redirects
// (Envoy replays the request headers), which is exactly what makes the
// accumulated set readable on every later pass.
func recordTriedCluster(cluster string) {
	existing, _ := proxywasm.GetHttpRequestHeader(triedClustersHeader)
	for _, c := range strings.Split(existing, ",") {
		if c == cluster {
			return
		}
	}
	v := cluster
	if existing != "" {
		v = existing + "," + cluster
	}
	_ = proxywasm.ReplaceHttpRequestHeader(triedClustersHeader, v)
}

func readCandidateSet() (CandidateSet, bool) {
	var set CandidateSet
	data, err := proxywasm.GetProperty([]string{FilterStateCandidates})
	if err != nil || len(data) == 0 {
		return set, false
	}
	if err := json.Unmarshal(data, &set); err != nil {
		proxywasm.LogWarnf("%s: unparseable candidate set: %v", pluginName, err)
		return set, false
	}
	return set, true
}

// requestID is the hash source for the weighted dice roll.
//
// **When it is missing it must fall back to a random value, not the empty
// string**: the hash of "" is a constant, so every request lacking the header
// lands on the same candidate -- a 70/30 split silently becomes 100/0, with no
// signal at all. Envoy normally supplies the header, but
// `generate_request_id: false` or an upstream stripping it both trigger this.
//
// The random fallback loses nothing: determinism matters so that a retry of
// the *same* request lands in the same place, and with no request id there is
// no notion of the same request to begin with.
func requestID() string {
	if v, err := proxywasm.GetHttpRequestHeader("x-request-id"); err == nil && v != "" {
		return v
	}
	return strconv.FormatUint(rand.Uint64(), 36)
}
