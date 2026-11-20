package main

// The standardized block hash, byte-for-byte the collector's Python
// implementation (gpustack/worker/kv_event_collector.py):
//
//	sha256(concat(big-endian uint32 token ids))[:8] & 0x7FFF_FFFF_FFFF_FFFF
//
// The two sides must agree exactly, or every lookup misses; see design §4.5.
// The test file pins the vector computed by the Python side.

import (
	"crypto/sha256"
	"strconv"
)

// MAX_TOKEN_ID mirrors the collector's guard: a uint32 on the wire, and a
// value outside it cannot be hashed.
const maxTokenID = 1<<32 - 1

// blockHashes splits the tokens into blocks of blockSize and hashes each one.
//
// The final partial block is kept, as Kthena's chunkTokens does: dropping it
// would make the block count (the score's denominator) disagree with the
// reference implementation for every prompt whose length is not a multiple of
// blockSize. A partial block can still represent cached content, and when it
// does not, the lookup simply misses.
//
// The engine's blocks need no previous-hash chaining: they are already
// delimited by token boundaries.
func blockHashes(tokens []int64, blockSize int) []uint64 {
	if blockSize <= 0 || len(tokens) == 0 {
		return nil
	}
	out := make([]uint64, 0, (len(tokens)+blockSize-1)/blockSize)
	for start := 0; start < len(tokens); start += blockSize {
		end := start + blockSize
		if end > len(tokens) {
			end = len(tokens)
		}
		if h, ok := standardizedHash(tokens[start:end]); ok {
			out = append(out, h)
		}
	}
	return out
}

func standardizedHash(tokens []int64) (uint64, bool) {
	if len(tokens) == 0 {
		return 0, false
	}
	payload := make([]byte, 0, len(tokens)*4)
	var word [4]byte
	for _, token := range tokens {
		if token < 0 || token > maxTokenID {
			return 0, false
		}
		word[0] = byte(token >> 24)
		word[1] = byte(token >> 16)
		word[2] = byte(token >> 8)
		word[3] = byte(token)
		payload = append(payload, word[:]...)
	}
	digest := sha256.Sum256(payload)
	var value uint64
	for i := 0; i < 8; i++ {
		value = value<<8 | uint64(digest[i])
	}
	return value & 0x7FFFFFFFFFFFFFFF, true
}

// blockKey is the collector's key format. The braces in the design document
// are placeholders, not literal Redis hash tags.
func blockKey(model string, hash uint64) string {
	return "gpustack:kv:block:" + model + "@" + strconv.FormatUint(hash, 10)
}

// registryFromCluster derives the instance identity the collector writes as
// the hash field: the McpBridge registry name, which is also the Envoy cluster
// name's DNS host (`outbound|80||model-2-12.static`).
//
// Only the two registry suffixes Higress appends are stripped. A provider's
// DNS host (api.example.com) keeps its dots -- but provider candidates have no
// KV events, so they simply score nothing.
func registryFromCluster(cluster string) string {
	host := cluster
	if i := lastIndexDoublePipe(cluster); i >= 0 {
		host = cluster[i+2:]
	}
	host = trimSuffix(host, ".static")
	host = trimSuffix(host, ".dns")
	return host
}

func lastIndexDoublePipe(s string) int {
	for i := len(s) - 2; i >= 0; i-- {
		if s[i] == '|' && s[i+1] == '|' {
			return i
		}
	}
	return -1
}

func trimSuffix(s, suffix string) string {
	if len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix {
		return s[:len(s)-len(suffix)]
	}
	return s
}

// hostOfCluster is the authority the tokenizer call uses: the same registry
// name, which resolves through the cluster the request would have taken.
func hostOfCluster(cluster string) string {
	if i := lastIndexDoublePipe(cluster); i >= 0 {
		return cluster[i+2:]
	}
	return cluster
}

// servedModel is the model name the engine knows the candidate by: the
// publisher's resolved rewrite target, or the client's model when no mapping
// applies (the request is passed through unchanged).
func servedModel(c candidate, clientModel string) string {
	if c.ModelName != "" {
		return c.ModelName
	}
	return clientModel
}
