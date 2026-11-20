package main

import "testing"

// The vectors are computed by the collector's Python implementation
// (gpustack/worker/kv_event_collector.py:compute_standardized_hash). If they
// ever diverge, every lookup misses -- which is why they are pinned here.
func TestStandardizedHashVectors(t *testing.T) {
	for _, tc := range []struct {
		tokens []int64
		want   uint64
	}{
		{[]int64{1, 2, 3, 4}, 4233425515844289900},
		{[]int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 6615856733697512468},
		{[]int64{0}, 6863311662677045211},
	} {
		got, ok := standardizedHash(tc.tokens)
		if !ok {
			t.Fatalf("standardizedHash(%v) rejected the token block", tc.tokens)
		}
		if got != tc.want {
			t.Errorf("standardizedHash(%v) = %d, want %d", tc.tokens, got, tc.want)
		}
	}
}

func TestStandardizedHashRejectsOutOfRange(t *testing.T) {
	if _, ok := standardizedHash([]int64{-1}); ok {
		t.Error("a negative token id must be rejected")
	}
	if _, ok := standardizedHash([]int64{1 << 32}); ok {
		t.Error("a token id above uint32 must be rejected")
	}
	if _, ok := standardizedHash(nil); ok {
		t.Error("an empty block must be rejected")
	}
}

func TestBlockHashesKeepsPartialTail(t *testing.T) {
	tokens := make([]int64, 33)
	for i := range tokens {
		tokens[i] = int64(i + 1)
	}
	// 33 tokens = two full blocks and one partial block, as Kthena's
	// chunkTokens produces.
	if got := blockHashes(tokens, 16); len(got) != 3 {
		t.Fatalf("33 tokens in blocks of 16 = %d hashes, want 3", len(got))
	}
	if got := blockHashes(tokens[:15], 16); len(got) != 1 {
		t.Fatalf("a short prompt must yield its partial block, got %d", len(got))
	}
	if got := blockHashes(tokens, 0); len(got) != 0 {
		t.Fatalf("blockSize 0 = %d hashes, want none", len(got))
	}
	if got := blockHashes(nil, 16); len(got) != 0 {
		t.Fatalf("no tokens = %d hashes, want none", len(got))
	}
}

func TestBlockKeyFormat(t *testing.T) {
	if got := blockKey("qwen3-0.6b", 42); got != "gpustack:kv:block:qwen3-0.6b@42" {
		t.Fatalf("blockKey = %q", got)
	}
}

func TestRegistryFromCluster(t *testing.T) {
	for _, tc := range []struct{ cluster, want string }{
		{"outbound|80||model-2-12.static", "model-2-12"},
		{"outbound|80||model-2-12.dns", "model-2-12"},
		{"outbound|443||api.example.com", "api.example.com"},
		{"model-2-12", "model-2-12"},
	} {
		if got := registryFromCluster(tc.cluster); got != tc.want {
			t.Errorf("registryFromCluster(%q) = %q, want %q", tc.cluster, got, tc.want)
		}
	}
}

func TestServedModelFallsBackToClientModel(t *testing.T) {
	if got := servedModel(candidate{ModelName: "qwen3"}, "route-model"); got != "qwen3" {
		t.Errorf("resolved name = %q", got)
	}
	if got := servedModel(candidate{}, "route-model"); got != "route-model" {
		t.Errorf("bypass name = %q", got)
	}
}
