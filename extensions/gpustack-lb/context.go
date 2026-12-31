package main

import (
	"encoding/json"
	"strings"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

const ctxKeyPromptModel = "gpustack_lb_prompt_model"
const ctxKeyCtxContentType = "gpustack_lb_ctx_content_type"

// contextOnHeaders splits two ways: with candidates configured it takes the LB
// path, otherwise it degrades to model-mapper's existing behaviour (for routes
// where LB is not enabled).
func contextOnHeaders(ctx wrapper.HttpContext, config Config) types.Action {
	if config.lbMode {
		return handleLBMode(ctx, config)
	}
	return handleLegacyMode(ctx, config)
}

// Redirects replay the original body. Drop the failed cluster before any
// prompt counting or scoring, and also at the finisher in case the fallback
// ingress used the legacy model mapper instead of the LB context role.
func skipSelectionOnFallback(ctx wrapper.HttpContext) bool {
	from, err := proxywasm.GetHttpRequestHeader(fallbackFromHeader)
	if err != nil || from == "" {
		return false
	}
	_ = proxywasm.RemoveHttpRequestHeader(targetClusterHeader)
	ctx.DontReadRequestBody()
	return true
}

// Only context-length routes need to buffer a request before publishing candidates.
func handleLBMode(ctx wrapper.HttpContext, config Config) types.Action {
	if skipSelectionOnFallback(ctx) {
		return types.ActionContinue
	}

	// The client's model name comes from the x-higress-llm-model header, which
	// model-router (priority 900) sets from the body's model field -- so it is
	// available here **without reading the body**. (This route's
	// exact-match-header-x-higress-llm-model annotation is itself proof the
	// header exists before 795, otherwise the route would not match at all.)
	clientModel, _ := proxywasm.GetHttpRequestHeader("x-higress-llm-model")

	if config.contextLength != nil {
		contentType, _ := proxywasm.GetHttpRequestHeader("content-type")
		if ctx.HasRequestBody() && baseMediaType(contentType) == mtJSON {
			ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
			ctx.SetContext(ctxKeyPromptModel, clientModel)
			return types.HeaderStopIteration
		}
		ctx.DontReadRequestBody()
		return publishBranch(config, clientModel, nil)
	}
	ctx.DontReadRequestBody()
	return loadAndPublishCandidates(config, clientModel)
}

func publishBranch(config Config, clientModel string, body []byte) types.Action {
	config = config.contextLength.selectBranch(config, body)
	// A single provider needs no instance health or ranking snapshot.
	// The finisher still reserves its concurrency budget.
	if len(config.candidates) == 1 && config.candidates[0].Kind == KindProvider {
		publishCandidates(buildCandidateSet(config, 0, clientModel, nil))
		return types.ActionContinue
	}
	return loadAndPublishCandidates(config, clientModel)
}

func loadAndPublishCandidates(config Config, clientModel string) types.Action {
	// **Do not call ctx.DisableReroute()**: it stops the route from being
	// re-evaluated after the headers change, which is exactly what the
	// finisher's x-higress-target-cluster write depends on. Calling it makes
	// the override silently ineffective -- the request keeps using
	// weighted_clusters with no error anywhere.
	//
	// The action comes from the store, because whether this request has to wait
	// decides it: shared data answers in-process and returns ActionContinue,
	// redis pauses under watermark and resumes from the callback. Everything
	// below the load is identical either way, which is what keeps the two
	// backends from drifting apart.
	nowMs := nowMillis()
	return config.stateBackend().LoadStates(candidateRefs(config.candidates), nowMs, config.maxInflightAgeMs,
		func(states map[string]clusterState) {
			set := buildCandidateSet(config, nowMs, clientModel, states)
			publishCandidates(set)
			proxywasm.LogDebugf("%s: published %d/%d candidates (weighted=%t)",
				pluginName, len(set.Candidates), len(config.candidates), isWeighted(set.Candidates))
		})
}

// handleLegacyMode is higress model-mapper's existing path, preserving its
// decision order verbatim.
func handleLegacyMode(ctx wrapper.HttpContext, config Config) types.Action {
	path, err := proxywasm.GetHttpRequestHeader(":path")
	if err != nil {
		ctx.DontReadRequestBody()
		return types.ActionContinue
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

	contentType, _ := proxywasm.GetHttpRequestHeader("content-type")
	mediaType := baseMediaType(contentType)
	bodyCapable := (mediaType == mtJSON || mediaType == mtMultipart) && ctx.HasRequestBody()

	if !matched || !bodyCapable {
		ctx.DontReadRequestBody()
		return types.ActionContinue
	}

	// Verbatim from higress: on a non-LB route the routing decision was
	// already made by an earlier plugin and this path only edits the body, so
	// reroute is disabled. In LB mode this **must not** happen (see
	// handleLBMode).
	ctx.DisableReroute()
	proxywasm.RemoveHttpRequestHeader("content-length")
	ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
	ctx.SetContext(ctxKeyCtxContentType, contentType)

	return types.HeaderStopIteration
}

func contextOnBody(ctx wrapper.HttpContext, config Config, body []byte) types.Action {
	if config.contextLength != nil {
		if clientModel, ok := ctx.GetContext(ctxKeyPromptModel).(string); ok {
			// Redis resumes the stream after loading the selected instances.
			// The body callback must return a data status while waiting.
			if publishBranch(config, clientModel, body) != types.ActionContinue {
				return types.DataStopIterationAndWatermark
			}
		}
		return types.ActionContinue
	}
	if config.lbMode || len(body) == 0 {
		return types.ActionContinue
	}
	contentType, _ := ctx.GetContext(ctxKeyCtxContentType).(string)
	// The non-LB resolver is model-mapper's existing priority order:
	// exact -> first matching prefix -> defaultModel -> unchanged.
	return rewriteBody(config, body, contentType, func(old string) string {
		return resolveModel(config, old)
	})
}

// buildCandidateSet applies every **health** filter to the state the store
// just loaded and produces the candidate set to publish.
//
// The concurrency cap is **deliberately not applied here**. Filtering on the
// loaded snapshot is a read-then-decide: requests on different workers (or
// different gateway replicas) can all observe inflight < maxRun and all be
// published, overshooting the cap by the number of admissions in the window.
// The cap is enforced by the finisher's atomic check-and-reserve instead
// (store.Reserve), where the check and the +1 are one operation; what this
// function publishes is the candidate's **cap itself** (MaxRunningRequests)
// alongside its load, so the finisher knows each target's budget. Stale
// snapshots therefore only affect *ranking*, never correctness of the cap.
//
// It takes the state as an argument rather than reading it, which makes it a
// **pure function**: the whole filter -- ejection, the penalty curve,
// fail-open re-admission -- is unit-testable without a wasm host, and it is
// the same code on both backends.
//
// A key missing from states has no state yet, which reads as zero in-flight
// requests and a clean health record. That is also exactly what a failed redis
// load produces, which is the fail-open posture: no state means nothing is
// filtered out.
func buildCandidateSet(config Config, nowMs int64, clientModel string, states map[string]clusterState) CandidateSet {
	var out CandidateSet

	type scratch struct {
		c       Candidate
		ejected bool
	}

	items := make([]scratch, 0, len(config.candidates))
	var maxLoad float64

	for _, c := range config.candidates {
		s := scratch{c: c.Candidate}

		// The rewrite target is resolved here: look up the mapping group for
		// this candidate's target and resolve the name the client sent. The
		// finisher receives a settled value and needs no mapping logic.
		s.c.ModelName = resolveCandidateModel(config, c.TargetID, clientModel)

		// The cap rides on the candidate so the finisher can reserve against
		// it; the load snapshot rides along for ranking only.
		s.c.MaxRunningRequests = c.maxRunningRequests
		state := states[c.Key()]
		s.c.Inflight = state.Inflight

		// provider candidates take no part in passive health marking: their
		// single DNS cluster has many endpoints, so ejecting the whole cluster
		// is an over-reaction.
		if c.Kind != KindProvider {
			h := state.Health
			// Both instants were stamped by the finisher at the moment of
			// ejection; this side only reads them and never computes a window
			// -- which is why cooldownMs / rampMs live in one place only.
			if nowMs < h.EjectedUntil {
				s.ejected = true
			} else if h.RampUntil > h.EjectedUntil && nowMs < h.RampUntil {
				// Recovery: a just-released instance has zero in-flight
				// requests, so without a penalty it is immediately the optimal
				// choice and gets saturated the moment it returns. The penalty
				// decays linearly from 1 to 0.
				s.c.Penalty = float64(h.RampUntil-nowMs) / float64(h.RampUntil-h.EjectedUntil)
				s.c.Probation = true
			}
		}

		// maxLoad only counts candidates that will actually be **published**.
		// Ejected ones take no part in the selection that follows, and
		// including them inflates P₀ -- especially an ejected instance, whose
		// in-flight count is often a batch of hung requests that never
		// returned: a high, stale number that would hold a recovering
		// candidate down far longer than it should.
		if !s.ejected {
			if l := float64(state.Inflight); l > maxLoad {
				maxLoad = l
			}
		}
		items = append(items, s)
	}

	// P₀ is the maximum load among the live candidates, plus 1 -- adaptive,
	// with no extra knob. At t=0 a recovering candidate sorts behind everyone
	// else, then linearly returns to normal.
	for i := range items {
		if items[i].c.Penalty > 0 {
			items[i].c.Penalty = items[i].c.Penalty * (maxLoad + 1)
		}
	}

	alive := make([]Candidate, 0, len(items))
	for _, s := range items {
		if s.ejected {
			continue
		}
		alive = append(alive, s.c)
	}

	// When everything is ejected, failOpen re-admits them all: with a
	// misconfigured path, or engines restarting en masse, it is better to send
	// the request and fail than to take the whole route out of service. (The
	// concurrency cap needs no equivalent here: over-cap is no longer a
	// publish filter, and the finisher's reserve answers "everything full"
	// with the cap-reject response on its own.)
	if len(alive) == 0 && config.shouldFailOpen() {
		for _, s := range items {
			alive = append(alive, s.c)
		}
	}

	out.Candidates = alive
	return out
}

func publishCandidates(set CandidateSet) {
	data, err := json.Marshal(set)
	if err != nil {
		proxywasm.LogErrorf("%s: marshal candidates failed: %v", pluginName, err)
		return
	}
	if err := proxywasm.SetProperty([]string{FilterStateCandidates}, data); err != nil {
		proxywasm.LogErrorf("%s: publish candidates failed: %v", pluginName, err)
	}
}
