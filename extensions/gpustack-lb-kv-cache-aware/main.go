// gpustack-lb-kv-cache-aware is a **capability plugin** of the LB framework: it
// prefers the instance whose engine already holds the longest prefix of the
// request in its KV cache.
//
//	340 gpustack-lb (mode: context)   publishes the candidate set
//	332 this plugin                   tokenize -> block hashes -> Redis index ->
//	                                  appends one opinion
//	325 gpustack-lb (mode: finisher)  weighted sum -> picks a candidate
//
// This is the read half of the KV index whose write half is the worker's
// kv_event_collector: the collector turns engine block events into
// `gpustack:kv:block:{model}@{hash}` hashes (field = the instance's McpBridge
// registry name), and this plugin checks which candidate's field is present.
//
// Two facts shape the implementation:
//
//   - The hash has to be the **engine's**, not an estimate. Token ids come from
//     the candidate's own /tokenize endpoint (chosen before selection), then
//     are hashed exactly as the collector does it. A tiktoken estimate would
//     silently invalidate the whole index instead of degrading.
//   - Every failure means "no opinion": no body, no tokenizer, a bad reply, an
//     unreachable Redis. The other capability entries -- or round-robin --
//     decide, and the route stays up.
package main

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-lb/wire"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

const pluginName = "gpustack-lb-kv-cache-aware"

type (
	candidate    = wire.Candidate
	candidateSet = wire.CandidateSet
	rankEntry    = wire.RankEntry
)

func main() {}

func init() {
	wrapper.SetCtx(
		pluginName,
		wrapper.ParseOverrideConfig(parseConfig, parseOverrideConfig),
		wrapper.ProcessRequestHeaders(onHttpRequestHeaders),
		wrapper.ProcessRequestBody(onHttpRequestBody),
	)
}

func onHttpRequestHeaders(ctx wrapper.HttpContext, config Config) types.Action {
	// No Redis client means the deployment cannot read the index (the control
	// plane strips the rule in the same condition). Stay inert rather than
	// pay for a body read that cannot produce an opinion.
	if !config.shouldEnable() || config.client == nil {
		return skip(ctx)
	}

	set, ok := readCandidates()
	if !ok || len(set.Candidates) == 0 {
		return skip(ctx)
	}
	if isWeighted(set.Candidates) {
		return skip(ctx)
	}
	if !ctx.HasRequestBody() || !isJSONMediaType(requestContentType()) {
		return skip(ctx)
	}

	// The prompt is in the body, and this plugin runs before the finisher
	// raises the buffer limit.
	ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
	return types.HeaderStopIteration
}

func onHttpRequestBody(ctx wrapper.HttpContext, config Config, body []byte) types.Action {
	if len(body) == 0 {
		return types.ActionContinue
	}
	set, ok := readCandidates()
	if !ok || len(set.Candidates) == 0 || isWeighted(set.Candidates) {
		return types.ActionContinue
	}

	prompt, messages, _ := tokenizeInput(body)
	if prompt == "" && messages == nil {
		return types.ActionContinue
	}
	clientModel, _ := proxywasm.GetHttpRequestHeader("x-higress-llm-model")

	// One candidate tokenizes for the route. Prefer an instance: a provider
	// candidate is an external DNS cluster that usually has no /tokenize, and
	// picking it would make the plugin abstain even when instances exist.
	target := tokenizeTarget(set.Candidates)
	tokenModel := servedModel(target, clientModel)

	reqBody, err := buildTokenizeRequest(tokenModel, prompt, messages)
	if err != nil {
		return types.ActionContinue
	}

	call := wrapper.NewClusterClient(wrapper.TargetCluster{
		Host:    hostOfCluster(target.Cluster),
		Cluster: target.Cluster,
	})
	err = call.Post("/tokenize", [][2]string{{"content-type", "application/json"}}, reqBody,
		func(statusCode int, _ http.Header, responseBody []byte) {
			onTokenized(ctx, config, set, clientModel, tokenModel, statusCode, responseBody)
		}, config.tokenizeTimeoutMs)
	if err != nil {
		// The dispatch never happened, so no callback is coming.
		proxywasm.LogWarnf("%s: tokenize dispatch failed, abstaining: %v", pluginName, err)
		return types.ActionContinue
	}

	// The request is parked until the tokenize call (and then the Redis call)
	// finishes; every callback path resumes exactly once.
	return types.ActionPause
}

func onTokenized(ctx wrapper.HttpContext, config Config, set candidateSet,
	clientModel, tokenModel string, statusCode int, body []byte) {

	tokens, err := decodeTokens(statusCode, body)
	if err != nil {
		proxywasm.LogWarnf("%s: tokenize failed, abstaining: %v", pluginName, err)
		resume()
		return
	}
	hashes := blockHashes(tokens, config.blockSize)
	if len(hashes) == 0 {
		resume()
		return
	}

	models := servedModels(set.Candidates, clientModel)
	keys, keyIndex := buildBlockKeys(tokenModel, hashes)
	if len(keys) == 0 {
		resume()
		return
	}

	dispatchErr := config.client.Eval(blockLookupScript, len(keys), toInterfaces(keys), nil,
		func(response respValue) {
			fields, decodeErr := decodeBlockReply(len(keys), response)
			if decodeErr != nil {
				proxywasm.LogWarnf("%s: kv index read failed, abstaining: %v", pluginName, decodeErr)
				resume()
				return
			}
			scores := kvScores(set.Candidates, models, tokenModel, hashes, keyIndex, fields)
			if len(scores) == 0 {
				resume()
				return
			}
			appendRank(rankEntry{Name: pluginName, Weight: config.weight, Scores: scores})
			proxywasm.LogDebugf("%s: ranked %d/%d candidates (weight %.2f, blocks=%d)",
				pluginName, len(scores), len(set.Candidates), config.weight, len(hashes))
			resume()
		})
	if dispatchErr != nil {
		proxywasm.LogWarnf("%s: kv index dispatch failed, abstaining: %v", pluginName, dispatchErr)
		resume()
	}
}

func resume() {
	if err := proxywasm.ResumeHttpRequest(); err != nil {
		proxywasm.LogWarnf("%s: ResumeHttpRequest failed: %v", pluginName, err)
	}
}

func skip(ctx wrapper.HttpContext) types.Action {
	ctx.DontReadRequestBody()
	return types.ActionContinue
}

func requestContentType() string {
	v, _ := proxywasm.GetHttpRequestHeader("content-type")
	return v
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

func isWeighted(cands []candidate) bool {
	for i := range cands {
		if cands[i].Weight != nil {
			return true
		}
	}
	return false
}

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

func isJSONMediaType(contentType string) bool {
	mt := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	return mt == "application/json"
}
