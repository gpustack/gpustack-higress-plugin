// gpustack-lb-prefix-cache is a **capability plugin** of the LB framework: it
// prefers the instance that most likely already holds the request's prompt
// prefix in its KV cache.
//
//	340 gpustack-lb (mode: context)   publishes the candidate set
//	336 session-affinity              session stickiness (when deployed)
//	331 this plugin                   reads the prompt -> hashes its blocks ->
//	                                  matches the per-VM LRU -> appends one
//	                                  opinion
//	325 gpustack-lb (mode: finisher)  weighted sum -> picks a candidate ->
//	                                  writes the cluster header
//
// The algorithm is Kthena's prefix-cache scorer: the prompt is cut into
// fixed-size byte blocks and each block is hashed together with the previous
// block's hash, so a matching hash at position i proves every earlier block
// matched too. Matching therefore starts at the **last** hash and the first
// hit gives the matched prefix length.
//
// Unlike kv-cache-aware this needs no engine cooperation and no Redis: the
// only writer is this plugin, on the stream-done path, recording which
// instance the finisher picked for the prompt it just scored. That asymmetry
// is why the two hash systems are separate -- see the design doc §4.5.
//
// The cache is **per VM**, which is exactly what makes it dependency-free: it
// only ever learns from this worker's own traffic, so it is an approximation
// whose cost of being wrong is a missed hint, not a misroute. Every failure
// path abstains from voting (the other entries decide) rather than failing the
// request.
package main

import (
	"encoding/json"
	"strings"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-lb/wire"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

type (
	candidate    = wire.Candidate
	candidateSet = wire.CandidateSet
	rankEntry    = wire.RankEntry
)

const pluginName = "gpustack-lb-prefix-cache"

// ctxKeyHashes carries the request's block hashes from the body phase (where
// they are computed) to the stream-done phase (where the chosen instance is
// known). Recomputing there would need the body again.
const ctxKeyHashes = "gpustack_lb_prefix_cache_hashes"

// store is the per-VM prefix cache.
//
// One store per VM, shared by every route the VM serves: a hash chain already
// starts with the model name (see hashPrompt), so blocks of different models
// cannot collide, and the capacity is a deployment-wide memory bound rather
// than a per-route one.
var store = newPrefixStore(defaultMaxHashCacheSize)

func main() {}

func init() {
	wrapper.SetCtx(
		pluginName,
		wrapper.ParseOverrideConfig(parseConfig, parseOverrideConfig),
		wrapper.ProcessRequestHeaders(onHttpRequestHeaders),
		wrapper.ProcessRequestBody(onHttpRequestBody),
		wrapper.ProcessStreamDone(onHttpStreamDone),
	)
}

func onHttpRequestHeaders(ctx wrapper.HttpContext, config Config) types.Action {
	if !config.shouldEnable() {
		return skip(ctx)
	}

	set, ok := readCandidates()
	if !ok || len(set.Candidates) == 0 {
		// No candidate set means LB is not enabled on this route (or this is
		// the fallback redirect pass).
		return skip(ctx)
	}

	// Weighted routes: the finisher ignores every scoring opinion, so reading
	// the body would be pure cost.
	if isWeighted(set.Candidates) {
		return skip(ctx)
	}

	// A bodyless request has no prompt to hash. This is part of the gate, not
	// an optimisation: returning HeaderStopIteration when end_of_stream
	// already arrived would stall the request.
	if !ctx.HasRequestBody() || !isJSONMediaType(requestContentType()) {
		return skip(ctx)
	}

	// Path gate: buffering is the expensive part (up to maxBodyBytes of wasm
	// memory), so only the text-generation endpoints pay for it.
	if !requestPathAllowed(config.enableOnPathSuffix) {
		return skip(ctx)
	}

	// Raise the limit here rather than leave it to the finisher: this plugin
	// stops iteration at 331, before the finisher's header phase runs.
	ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
	return types.HeaderStopIteration
}

func onHttpRequestBody(ctx wrapper.HttpContext, config Config, body []byte) types.Action {
	if len(body) == 0 {
		return types.ActionContinue
	}

	// Read the candidate set again: the body buffering sits in between, and
	// stashing it on the context would keep a second copy of the same JSON.
	set, ok := readCandidates()
	if !ok || len(set.Candidates) == 0 || isWeighted(set.Candidates) {
		return types.ActionContinue
	}

	model, _ := proxywasm.GetHttpRequestHeader("x-higress-llm-model")
	hashes := hashPrompt(model, promptFromBody(body), config.blockSize, config.maxBlocksToMatch)
	if len(hashes) == 0 {
		return types.ActionContinue
	}
	ctx.SetContext(ctxKeyHashes, hashes)

	scores := prefixScores(store, hashes, set.Candidates)
	if len(scores) == 0 {
		// No candidate has any of these blocks. Publishing an all-zero entry
		// would change nothing (the finisher skips entries summing to zero),
		// so abstain and keep the logs honest.
		return types.ActionContinue
	}
	appendRank(rankEntry{Name: pluginName, Weight: config.weight, Scores: scores})
	proxywasm.LogDebugf("%s: ranked %d/%d candidates (weight %.2f, blocks=%d)",
		pluginName, len(scores), len(set.Candidates), config.weight, len(hashes))
	return types.ActionContinue
}

// onHttpStreamDone records the prompt's blocks against the instance the
// finisher picked. This is the write half of the scorer; the finisher publishes
// the choice as FilterStateChosen because it runs later in the chain.
func onHttpStreamDone(ctx wrapper.HttpContext, config Config) {
	hashes, ok := ctx.GetContext(ctxKeyHashes).([]uint64)
	if !ok || len(hashes) == 0 {
		return
	}
	raw, err := proxywasm.GetProperty([]string{wire.FilterStateChosen})
	if err != nil || len(raw) == 0 {
		// No selection happened (no candidate set, or a fallback pass): there
		// is no instance to attribute the blocks to.
		return
	}
	chosen := decodeChosen(raw)
	if chosen == "" {
		return
	}
	store.add(chosen, hashes)
}

// decodeChosen turns the property value back into a candidate key.
//
// The finisher writes the key JSON-encoded because a key carrying a targetId
// contains NUL, and a raw property value containing NUL is not readable through
// the host. The plain-string fallback keeps the two sides compatible during a
// rolling upgrade of the two modules.
func decodeChosen(raw []byte) string {
	var key string
	if err := json.Unmarshal(raw, &key); err == nil {
		return key
	}
	return string(raw)
}

// skip is the common "no opinion this time" tail.
func skip(ctx wrapper.HttpContext) types.Action {
	ctx.DontReadRequestBody()
	return types.ActionContinue
}

func requestContentType() string {
	v, _ := proxywasm.GetHttpRequestHeader("content-type")
	return v
}

func requestPathAllowed(suffixes []string) bool {
	path, err := proxywasm.GetHttpRequestHeader(":path")
	if err != nil {
		return false
	}
	if idx := strings.Index(path, "?"); idx != -1 {
		path = path[:idx]
	}
	return matchPathSuffix(path, suffixes)
}

func readCandidates() (candidateSet, bool) {
	var set candidateSet
	data, err := proxywasm.GetProperty([]string{wire.FilterStateCandidates})
	if err != nil || len(data) == 0 {
		return set, false
	}
	if err := json.Unmarshal(data, &set); err != nil {
		proxywasm.LogWarnf("%s: unparseable candidate set: %v", pluginName, err)
		return set, false
	}
	return set, true
}

// isWeighted uses the same criterion as the finisher: if any candidate
// carries a weight, the whole set is a business split.
func isWeighted(cands []candidate) bool {
	for i := range cands {
		if cands[i].Weight != nil {
			return true
		}
	}
	return false
}

// appendRank appends this plugin's opinion to the shared ranking array.
// Read-modify-write is safe: one request's filter chain runs serially.
func appendRank(entry rankEntry) {
	var ranks []rankEntry
	if data, err := proxywasm.GetProperty([]string{wire.FilterStateRanks}); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &ranks); err != nil {
			proxywasm.LogWarnf("%s: discarding unparseable rank list: %v", pluginName, err)
			ranks = nil
		}
	}
	ranks = append(ranks, entry)

	data, err := json.Marshal(ranks)
	if err != nil {
		proxywasm.LogWarnf("%s: marshal ranks failed: %v", pluginName, err)
		return
	}
	if err := proxywasm.SetProperty([]string{wire.FilterStateRanks}, data); err != nil {
		proxywasm.LogWarnf("%s: publish ranks failed: %v", pluginName, err)
	}
}

// A single trimmed-media-type check: only JSON carries an extractable prompt,
// and `application/jsonx` must not pass (it would buffer a body this plugin
// cannot read).
func isJSONMediaType(contentType string) bool {
	mt := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	return mt == "application/json"
}
