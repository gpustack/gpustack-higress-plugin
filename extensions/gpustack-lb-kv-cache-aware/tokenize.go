package main

// The tokenizer call: request shape, response parsing, and the block-key
// construction the Redis read uses.

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-lb/wire"
)

// tokenizeTimeoutMs bounds the callout. It is deliberately larger than the
// wrapper's 500ms default: this is an engine endpoint, not a cache, and a
// timeout simply means "no opinion".
const tokenizeTimeoutMs uint32 = 1000

// tokenizeRequest is vLLM's /tokenize shape, which SGLang also serves.
//
// Completion requests carry `prompt`; chat requests carry the **original**
// `messages` plus add_generation_prompt, so the engine applies its own chat
// template. Sending a client-rendered string here would make the token ids
// differ from what the engine actually processed.
type tokenizeRequest struct {
	Model               string          `json:"model,omitempty"`
	Prompt              string          `json:"prompt,omitempty"`
	Messages            json.RawMessage `json:"messages,omitempty"`
	AddSpecialTokens    bool            `json:"add_special_tokens"`
	AddGenerationPrompt *bool           `json:"add_generation_prompt,omitempty"`
}

func buildTokenizeRequest(model, prompt string, messages json.RawMessage) ([]byte, error) {
	req := tokenizeRequest{
		Model:            model,
		Prompt:           prompt,
		Messages:         messages,
		AddSpecialTokens: false,
	}
	if messages != nil {
		addGenerationPrompt := true
		req.AddGenerationPrompt = &addGenerationPrompt
	}
	return json.Marshal(req)
}

type tokenizeResponse struct {
	Tokens []int64 `json:"tokens"`
}

// decodeTokens turns the callout reply into token ids, rejecting a non-200, a
// malformed body, an empty list and any id outside uint32.
//
// Pure, so the reply contract is testable without a wasm host.
func decodeTokens(statusCode int, body []byte) ([]int64, error) {
	if statusCode != 200 {
		return nil, fmt.Errorf("unexpected status %d", statusCode)
	}
	var reply tokenizeResponse
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, fmt.Errorf("unparseable tokenize reply: %w", err)
	}
	if len(reply.Tokens) == 0 {
		return nil, errors.New("tokenize reply carries no tokens")
	}
	for _, token := range reply.Tokens {
		if token < 0 || token > maxTokenID {
			return nil, fmt.Errorf("token id %d out of range", token)
		}
	}
	return reply.Tokens, nil
}

// servedModels returns the model name per candidate -- the namespace the
// collector wrote the blocks under.
func servedModels(cands []candidate, clientModel string) []string {
	models := make([]string, len(cands))
	for i := range cands {
		models[i] = servedModel(cands[i], clientModel)
	}
	return models
}

// tokenizeTarget picks the candidate whose /tokenize is called. Instances are
// preferred: a provider candidate is a DNS cluster for an external service and
// generally does not expose /tokenize, so choosing it would make the scorer
// abstain on a mixed route even though the instances are readable.
func tokenizeTarget(cands []candidate) candidate {
	for i := range cands {
		if cands[i].Kind == wire.KindInstance {
			return cands[i]
		}
	}
	return cands[0]
}

// buildBlockKeys builds the deduplicated key list and its position index for
// one model. Callers only ever query the model the tokenizer was asked about:
// token ids are model-specific, so reusing them under another model's keys
// would be meaningless.
func buildBlockKeys(model string, hashes []uint64) ([]string, map[string]int) {
	keys := make([]string, 0, len(hashes))
	index := make(map[string]int, len(hashes))
	if model == "" {
		return keys, index
	}
	for _, hash := range hashes {
		key := blockKey(model, hash)
		if _, seen := index[key]; seen {
			continue
		}
		index[key] = len(keys)
		keys = append(keys, key)
	}
	return keys, index
}

// kvScores computes each candidate's matched-prefix ratio from the decoded
// index replies.
//
// Matching is **contiguous from the first block**: a candidate only advances
// while every previous block is also present. The standardized hashes are
// computed per block and carry no chaining, so "block 5 is cached" says
// nothing about blocks 0..4 -- a pod may hold a later block from an unrelated
// request. Kthena intersects candidates block by block from the start for the
// same reason.
//
// Only candidates whose served model equals the tokenizer's model are scored:
// the same tokens do not describe another model's blocks.
func kvScores(cands []candidate, models []string, tokenModel string,
	hashes []uint64, keyIndex map[string]int, fields []map[string]string) map[string]float64 {

	total := len(hashes)
	if total == 0 || tokenModel == "" {
		return nil
	}
	scores := make(map[string]float64, len(cands))
	for i := range cands {
		if i >= len(models) || models[i] != tokenModel {
			continue
		}
		field := registryFromCluster(cands[i].Cluster)
		if field == "" {
			continue
		}
		matched := 0
		for j := 0; j < total; j++ {
			pos, ok := keyIndex[blockKey(tokenModel, hashes[j])]
			if !ok {
				break
			}
			if _, hit := fields[pos][field]; !hit {
				break
			}
			matched++
		}
		if matched > 0 {
			scores[cands[i].Key()] = float64(matched) / float64(total)
		}
	}
	return scores
}
